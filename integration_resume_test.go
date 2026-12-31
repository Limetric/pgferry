//go:build integration

package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Both resume scenarios go through runMigration, because the bug they guard
// against (issue #329) lived between the CLI entry point and migrateData.

func TestIntegration_SQLite_ResumeFullMigration(t *testing.T) {
	pgDSN := os.Getenv("POSTGRES_DSN")
	if pgDSN == "" {
		t.Skip("POSTGRES_DSN env var required")
	}
	sqliteFile := filepath.Join(t.TempDir(), "resume_full.db")
	runResumeFullMigrationScenario(t, pgDSN, "sqlite", sqliteFile, "none")
}

func TestIntegration_MySQL_ResumeFullMigrationSingleTx(t *testing.T) {
	mysqlDSN, pgDSN := requireMySQLAndPostgresDSNs(t)
	// Other MySQL tests count the tables in this shared database.
	t.Cleanup(func() {
		execResumeSource(t, "mysql", mysqlDSN, "DROP TABLE IF EXISTS resume_audit, resume_events")
	})
	runResumeFullMigrationScenario(t, pgDSN, "mysql", mysqlDSN, "single_tx")
}

func execResumeSource(t *testing.T, driver, dsn string, stmts ...string) {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatalf("open %s: %v", driver, err)
	}
	defer db.Close()
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("source %q: %v", stmt, err)
		}
	}
}

const insertResumeEvents = "INSERT INTO resume_events (id, note) VALUES (1,'one'), (2,'two'), (3,'three'), (4,'four'), (5,'five'), (7,'seven')"

// resumeFullBeforeData fails until its gate table has a row, seeds a row into a
// key the source does not use, then makes the load fail on the third chunk. It is
// deliberately not idempotent: a resume that applied it again after it completed
// would fail.
const resumeFullBeforeData = `
SELECT 1 / count(*) FROM public.{{schema}}_gate;
CREATE TABLE {{schema}}.hook_runs (ran integer);
INSERT INTO {{schema}}.hook_runs VALUES (1);
INSERT INTO {{schema}}.resume_events VALUES (6, 'seeded');
CREATE FUNCTION {{schema}}.interrupt_load() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NEW.id > 4 THEN RAISE EXCEPTION 'interrupted'; END IF;
	RETURN NEW;
END $$;
CREATE TRIGGER interrupt_load BEFORE INSERT ON {{schema}}.resume_events
	FOR EACH ROW EXECUTE FUNCTION {{schema}}.interrupt_load();
`

func runResumeFullMigrationScenario(t *testing.T, pgDSN, sourceType, sourceDSN, snapshotMode string) {
	t.Helper()
	ctx := context.Background()

	// A chunkable table, and one without a primary key that is copied in one pass.
	execResumeSource(t, sourceType, sourceDSN,
		"DROP TABLE IF EXISTS resume_audit",
		"DROP TABLE IF EXISTS resume_events",
		"CREATE TABLE resume_audit (label VARCHAR(20) NOT NULL)",
		"CREATE TABLE resume_events (id INTEGER PRIMARY KEY, note VARCHAR(20) NOT NULL)",
		"INSERT INTO resume_audit (label) VALUES ('a'), ('b')",
		insertResumeEvents,
	)

	pool := openIntegrationPGPool(t, pgDSN)
	t.Cleanup(pool.Close)
	pgSchema := integrationSchemaName("inttest_resume_full")
	ensureDroppedSchema(t, pool, pgSchema)
	t.Cleanup(func() { dropSchema(t, pool, pgSchema) })

	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, "before_data.sql"), []byte(resumeFullBeforeData), 0o644); err != nil {
		t.Fatalf("write hook: %v", err)
	}
	config := func(chunkSize int) string {
		return writeIntegrationConfig(t, cfgDir, fmt.Sprintf(`
schema = %q
on_schema_exists = "error"
unlogged_tables = false
resume = true
chunk_size = %d
workers = 1
source_snapshot_mode = %q
include_tables = ["resume_audit", "resume_events"]

[source]
type = %q
dsn = %q

[target]
dsn = %q

[hooks]
before_data = ["before_data.sql"]
`, pgSchema, chunkSize, snapshotMode, sourceType, sourceDSN, pgDSN))
	}
	cfgPath := config(2)
	cpPath := checkpointPath(cfgDir)

	exec := func(query string) {
		t.Helper()
		if _, err := pool.Exec(ctx, strings.ReplaceAll(query, "{{schema}}", pgSchema)); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	scalar := func(query string) string {
		t.Helper()
		var out string
		if err := pool.QueryRow(ctx, strings.ReplaceAll(query, "{{schema}}", pgSchema)).Scan(&out); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return out
	}
	const events = "SELECT coalesce(string_agg(id || ':' || note, ',' ORDER BY id), '') FROM {{schema}}.resume_events"
	expectError := func(path, want string) {
		t.Helper()
		if err := runMigrationFromConfigExpectError(t, path); !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to contain %q", err, want)
		}
	}
	expectRefusal := func(path, want string) {
		t.Helper()
		before := scalar(events)
		expectError(path, want)
		if after := scalar(events); after != before {
			t.Fatalf("refused run changed the target: %q -> %q", before, after)
		}
	}

	exec("CREATE TABLE public.{{schema}}_gate (open boolean)")
	t.Cleanup(func() { exec("DROP TABLE public.{{schema}}_gate") })

	// A run that fails inside before_data applies the hooks again on resume.
	expectError(cfgPath, "division by zero")
	exec("INSERT INTO public.{{schema}}_gate VALUES (true)")
	expectError(cfgPath, "interrupted")
	if got, want := scalar(events), "1:one,2:two,3:three,4:four,6:seeded"; got != want {
		t.Fatalf("after interruption events = %q, want %q", got, want)
	}

	// An emptied source table leaves no plan to check the copied rows against.
	execResumeSource(t, sourceType, sourceDSN, "DELETE FROM resume_events")
	expectRefusal(cfgPath, "source table is empty now")
	execResumeSource(t, sourceType, sourceDSN, insertResumeEvents)
	exec("DROP TRIGGER interrupt_load ON {{schema}}.resume_events")

	state, err := loadCheckpoint(cpPath)
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}
	ledger := newResumeLedger(pgSchema, state.SchemaMarker)

	// Both the interrupted run and what a resume rebuilds from the ledger keep
	// the planned chunk count.
	wantChunkCount := func(state *CheckpointState) {
		t.Helper()
		if got := state.tableCheckpoint("resume_events").ChunkCount; got != 4 {
			t.Fatalf("planned chunks = %d, want 4", got)
		}
	}
	wantChunkCount(state)
	if err := ledger.restore(ctx, pool, state); err != nil {
		t.Fatalf("restore from ledger: %v", err)
	}
	wantChunkCount(state)

	// A hard crash can leave the file behind what was committed, and a one-pass
	// copy marked in flight. Here the audit copy never committed.
	for _, tc := range state.Tables {
		tc.CompletedChunks = map[int]ChunkResult{}
		tc.FullTableDone = false
		tc.TotalRowsCopied = 0
	}
	state.tableCheckpoint("resume_audit").InFlight = true
	if err := saveCheckpoint(cpPath, state); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}
	exec("TRUNCATE {{schema}}.resume_audit")
	exec("DELETE FROM " + ledger.ident() + " WHERE source_table = 'resume_audit'")

	// The ledger refuses to load a chunk a second time, whoever tries.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	err = ledger.record(ctx, tx, "resume_events", &Chunk{Index: 0}, 0)
	_ = tx.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "already loaded") {
		t.Fatalf("second record of a chunk: %v, want a refusal", err)
	}

	expectRefusal(config(3), "incompatible")

	// A schema without this run's ledger is someone else's.
	exec("ALTER TABLE " + ledger.ident() + " RENAME TO elsewhere")
	expectRefusal(cfgPath, "does not belong")
	exec("ALTER TABLE {{schema}}.elsewhere RENAME TO " + pgIdent(ledger.name))

	unlock, err := lockResumeTarget(ctx, pool, pgSchema)
	if err != nil {
		t.Fatalf("lock target: %v", err)
	}
	expectRefusal(cfgPath, "another pgferry run")
	unlock()

	// A run that cannot drop the ledger stops there and can be resumed.
	exec("CREATE VIEW {{schema}}.blocker AS SELECT * FROM " + ledger.ident())
	expectError(cfgPath, "drop resume ledger")
	exec("DROP VIEW {{schema}}.blocker")

	runMigrationFromConfig(t, cfgPath)

	if got, want := scalar(events), "1:one,2:two,3:three,4:four,5:five,6:seeded,7:seven"; got != want {
		t.Fatalf("after resume events = %q, want %q", got, want)
	}
	if got := scalar("SELECT count(*)::text FROM {{schema}}.resume_audit"); got != "2" {
		t.Fatalf("after resume audit rows = %s, want 2", got)
	}
	if got := scalar("SELECT count(*)::text FROM {{schema}}.hook_runs"); got != "1" {
		t.Fatalf("before_data ran %s times, want 1", got)
	}
	if got := scalar(fmt.Sprintf("SELECT coalesce(to_regclass('%s')::text, '')", ledger.ident())); got != "" {
		t.Fatalf("ledger %s still present after success", got)
	}
	if _, err := os.Stat(cpPath); !os.IsNotExist(err) {
		t.Fatalf("checkpoint still present after success: %v", err)
	}

	// Without a checkpoint an existing schema is refused as before.
	expectRefusal(cfgPath, "already exists")

	// A checkpoint whose schema was dropped must not skip rows in a new one.
	exec("DROP SCHEMA {{schema}} CASCADE")
	expectError(cfgPath, "interrupted")
	exec("DROP SCHEMA {{schema}} CASCADE")
	expectError(cfgPath, "does not exist")
}
