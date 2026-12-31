//go:build integration

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Both resume scenarios go through runMigration, because the bug they guard
// against (issue #329) lived between the CLI entry point and migrateData.

func TestIntegration_SQLite_ResumeFullMigration(t *testing.T) {
	pgDSN := os.Getenv("POSTGRES_DSN")
	if pgDSN == "" {
		t.Skip("POSTGRES_DSN env var required")
	}
	sqliteFile := filepath.Join(t.TempDir(), "resume_full.db")
	db, err := sql.Open("sqlite", sqliteFile)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	seedResumeFullFixture(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}

	runResumeFullMigrationScenario(t, pgDSN, "sqlite", sqliteFile, "none")
}

func TestIntegration_MySQL_ResumeFullMigrationSingleTx(t *testing.T) {
	mysqlDSN, pgDSN := requireMySQLAndPostgresDSNs(t)
	db, err := sql.Open("mysql", mysqlDSN)
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	// Other MySQL tests count the tables in this shared database.
	t.Cleanup(func() {
		defer db.Close()
		if _, err := db.Exec("DROP TABLE IF EXISTS resume_audit, resume_events"); err != nil {
			t.Errorf("drop source tables: %v", err)
		}
	})
	seedResumeFullFixture(t, db)

	runResumeFullMigrationScenario(t, pgDSN, "mysql", mysqlDSN, "single_tx")
}

// seedResumeFullFixture creates a chunkable table and one without a primary key,
// which is copied in one pass.
func seedResumeFullFixture(t *testing.T, db *sql.DB) {
	t.Helper()

	for _, stmt := range []string{
		"DROP TABLE IF EXISTS resume_audit",
		"DROP TABLE IF EXISTS resume_events",
		"CREATE TABLE resume_audit (label VARCHAR(20) NOT NULL)",
		"CREATE TABLE resume_events (id INTEGER PRIMARY KEY, note VARCHAR(20) NOT NULL)",
		"INSERT INTO resume_audit (label) VALUES ('a'), ('b')",
		"INSERT INTO resume_events (id, note) VALUES (1,'one'), (2,'two'), (3,'three'), (4,'four'), (5,'five'), (6,'six')",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
}

// resumeFullBeforeData fails until its gate table has a row, then makes the load
// fail on the third chunk. It is deliberately not idempotent: a resume that
// applied it again after it completed would fail.
const resumeFullBeforeData = `
SELECT 1 / count(*) FROM public.{{schema}}_gate;
CREATE TABLE {{schema}}.hook_runs (ran integer);
INSERT INTO {{schema}}.hook_runs VALUES (1);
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
validation = "row_count"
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
	const comment = "SELECT coalesce(obj_description('{{schema}}'::regnamespace, 'pg_namespace'), '')"
	expectRefusal := func(path, want string) {
		t.Helper()
		before := scalar(events)
		if err := runMigrationFromConfigExpectError(t, path); !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to contain %q", err, want)
		}
		if after := scalar(events); after != before {
			t.Fatalf("refused run changed the target: %q -> %q", before, after)
		}
	}

	exec("CREATE TABLE public.{{schema}}_gate (open boolean)")
	t.Cleanup(func() { exec("DROP TABLE public.{{schema}}_gate") })

	// A run that fails inside before_data applies the hooks again on resume.
	if err := runMigrationFromConfigExpectError(t, cfgPath); !strings.Contains(err.Error(), "division by zero") {
		t.Fatalf("first run error = %v, want the closed gate", err)
	}
	exec("INSERT INTO public.{{schema}}_gate VALUES (true)")
	if err := runMigrationFromConfigExpectError(t, cfgPath); !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("second run error = %v, want the injected interruption", err)
	}
	if got, want := scalar(events), "1:one,2:two,3:three,4:four"; got != want {
		t.Fatalf("after interruption events = %q, want %q", got, want)
	}
	exec("DROP TRIGGER interrupt_load ON {{schema}}.resume_events")
	// What a hard crash leaves behind: a chunk committed but never recorded.
	exec("INSERT INTO {{schema}}.resume_events VALUES (5, 'unrecorded'), (6, 'unrecorded')")

	expectRefusal(config(3), "incompatible")

	marker := scalar(comment)
	exec("COMMENT ON SCHEMA {{schema}} IS 'someone else''s'")
	expectRefusal(cfgPath, "does not belong")
	exec(fmt.Sprintf("COMMENT ON SCHEMA {{schema}} IS '%s'", marker))

	_, unlock, err := lockResumeTarget(ctx, pool, pgSchema)
	if err != nil {
		t.Fatalf("lock target: %v", err)
	}
	expectRefusal(cfgPath, "another pgferry run")
	unlock()

	runMigrationFromConfig(t, cfgPath)

	if got, want := scalar(events), "1:one,2:two,3:three,4:four,5:five,6:six"; got != want {
		t.Fatalf("after resume events = %q, want %q", got, want)
	}
	if got := scalar("SELECT count(*)::text FROM {{schema}}.resume_audit"); got != "2" {
		t.Fatalf("after resume audit rows = %s, want 2", got)
	}
	if got := scalar("SELECT count(*)::text FROM {{schema}}.hook_runs"); got != "1" {
		t.Fatalf("before_data ran %s times, want 1", got)
	}
	if got := scalar(comment); got != "" {
		t.Fatalf("schema comment after success = %q, want none", got)
	}
	if _, err := os.Stat(cpPath); !os.IsNotExist(err) {
		t.Fatalf("checkpoint still present after success: %v", err)
	}

	// Without a checkpoint an existing schema is refused as before.
	expectRefusal(cfgPath, "already exists")

	// A checkpoint whose schema was dropped must not skip rows in a new one.
	exec("DROP SCHEMA {{schema}} CASCADE")
	if err := runMigrationFromConfigExpectError(t, cfgPath); !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("run error = %v, want the injected interruption", err)
	}
	exec("DROP SCHEMA {{schema}} CASCADE")
	if err := runMigrationFromConfigExpectError(t, cfgPath); !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("run error = %v, want a refusal for the missing schema", err)
	}
}

func TestIntegration_SQLite_ResumeLockSurvivesLostConnection(t *testing.T) {
	pgDSN := os.Getenv("POSTGRES_DSN")
	if pgDSN == "" {
		t.Skip("POSTGRES_DSN env var required")
	}
	ctx := context.Background()
	pool := openIntegrationPGPool(t, pgDSN)
	t.Cleanup(pool.Close)
	pgSchema := integrationSchemaName("inttest_resume_lock")

	previous := resumeLockCheckInterval
	resumeLockCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { resumeLockCheckInterval = previous })

	runCtx, release, err := lockResumeTarget(ctx, pool, pgSchema)
	if err != nil {
		t.Fatalf("lock target: %v", err)
	}
	defer release()

	// backend returns the pid holding (or waiting for) the lock, or 0.
	backend := func(granted bool) int {
		t.Helper()
		var pid int
		if err := pool.QueryRow(ctx, `SELECT coalesce(max(pid), 0) FROM pg_locks
WHERE locktype = 'advisory' AND objsubid = 2 AND granted = $2
	AND objid::bigint = (hashtext($1)::bigint & 4294967295)`, pgSchema, granted).Scan(&pid); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		return pid
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !done(); {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	terminate := func(pid int) {
		t.Helper()
		if _, err := pool.Exec(ctx, "SELECT pg_terminate_backend($1)", pid); err != nil {
			t.Fatalf("terminate backend: %v", err)
		}
	}

	first := backend(true)
	terminate(first)
	waitFor("the lock to be taken again", func() bool {
		pid := backend(true)
		return pid != 0 && pid != first
	})
	if err := runCtx.Err(); err != nil {
		t.Fatalf("run cancelled after regaining the lock: %v", err)
	}

	// A queued waiter gets the lock the moment its holder dies.
	rival, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire rival: %v", err)
	}
	conn := rival.Hijack()
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		t.Fatalf("begin rival: %v", err)
	}
	locked := make(chan error, 1)
	go func() {
		_, err := conn.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('pgferry resume'), hashtext($1))", pgSchema)
		locked <- err
	}()
	waitFor("the rival to queue", func() bool { return backend(false) != 0 })
	terminate(backend(true))
	if err := <-locked; err != nil {
		t.Fatalf("rival lock: %v", err)
	}

	select {
	case <-runCtx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("run not cancelled although another one holds the lock")
	}
}

func TestIntegration_SQLite_ResumeLockHeldUntilReleased(t *testing.T) {
	pgDSN := os.Getenv("POSTGRES_DSN")
	if pgDSN == "" {
		t.Skip("POSTGRES_DSN env var required")
	}
	pool := openIntegrationPGPool(t, pgDSN)
	t.Cleanup(pool.Close)
	pgSchema := integrationSchemaName("inttest_resume_lock_held")

	ctx, interrupt := context.WithCancel(context.Background())
	runCtx, release, err := lockResumeTarget(ctx, pool, pgSchema)
	if err != nil {
		t.Fatalf("lock target: %v", err)
	}
	// Ctrl+C: the run is cancelled but has not saved its checkpoint yet.
	interrupt()
	<-runCtx.Done()
	time.Sleep(100 * time.Millisecond)
	if _, _, err := lockResumeTarget(context.Background(), pool, pgSchema); !errors.Is(err, errResumeLockHeld) {
		t.Fatalf("second lock during wind-down: %v, want %v", err, errResumeLockHeld)
	}

	release()
	waitCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	// The server frees the lock shortly after the connection closes.
	for {
		_, again, err := lockResumeTarget(waitCtx, pool, pgSchema)
		if err == nil {
			again()
			return
		}
		if !errors.Is(err, errResumeLockHeld) {
			t.Fatalf("lock after release: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
