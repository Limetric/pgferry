//go:build integration

package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// commitDroppingProxy forwards to PostgreSQL and, once, loses the connection
// after the server has committed a COPY but before the client hears of it.
// onDrop, when not nil, runs first, while the client still waits.
func commitDroppingProxy(t *testing.T, pgDSN string, onDrop func()) (string, *atomic.Bool) {
	t.Helper()
	target, err := url.Parse(pgDSN)
	if err != nil || target.Host == "" {
		t.Skip("POSTGRES_DSN must be a URL with a TCP host")
	}
	if target.Query().Get("sslmode") != "disable" {
		t.Skip("POSTGRES_DSN must set sslmode=disable")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	var dropped atomic.Bool
	serve := func(client net.Conn) {
		defer client.Close()
		server, err := net.Dial("tcp", target.Host)
		if err != nil {
			return
		}
		defer server.Close()

		var copied, swallow atomic.Bool
		go func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := server.Read(buf)
				if swallow.Load() {
					// The server has answered the commit; hang up instead.
					if onDrop != nil {
						onDrop()
					}
					_ = client.Close()
					return
				}
				if n > 0 {
					if _, werr := client.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					_ = client.Close()
					return
				}
			}
		}()
		buf := make([]byte, 32<<10)
		for {
			n, err := client.Read(buf)
			if n > 0 {
				if bytes.Contains(buf[:n], []byte("copy ")) {
					copied.Store(true)
				}
				if copied.Load() && bytes.Contains(buf[:n], []byte("commit\x00")) && dropped.CompareAndSwap(false, true) {
					swallow.Store(true)
				}
				if _, werr := server.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				_, _ = io.Copy(io.Discard, client)
				return
			}
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(client)
		}
	}()

	proxied := *target
	proxied.Host = listener.Addr().String()
	return proxied.String(), &dropped
}

func TestIntegration_SQLite_UncertainCopyCommit(t *testing.T) {
	pgDSN := os.Getenv("POSTGRES_DSN")
	if pgDSN == "" {
		t.Skip("POSTGRES_DSN env var required")
	}
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		table  string
		ddl    string
		resume bool
	}{
		{name: "retry of a one-pass copy", table: "logs", ddl: "(line TEXT)", resume: false},
		{name: "retry of a chunk", table: "events", ddl: "(id INTEGER PRIMARY KEY, note TEXT)", resume: false},
		{name: "resume of a one-pass copy", table: "logs", ddl: "(line TEXT)", resume: true},
		{name: "resume of a chunk", table: "events", ddl: "(id INTEGER PRIMARY KEY, note TEXT)", resume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqliteFile := filepath.Join(t.TempDir(), "commit.db")
			db, err := sql.Open("sqlite", sqliteFile)
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			insert := "INSERT INTO logs VALUES ('a'), ('b')"
			if tc.table == "events" {
				insert = "INSERT INTO events VALUES (1,'a'), (2,'b')"
			}
			for _, stmt := range []string{"CREATE TABLE " + tc.table + " " + tc.ddl, insert} {
				if _, err := db.Exec(stmt); err != nil {
					t.Fatalf("seed %q: %v", stmt, err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close sqlite: %v", err)
			}

			pool := openIntegrationPGPool(t, pgDSN)
			t.Cleanup(pool.Close)
			pgSchema := integrationSchemaName("inttest_commit")
			ensureDroppedSchema(t, pool, pgSchema)
			t.Cleanup(func() { dropSchema(t, pool, pgSchema) })
			// No primary key on the target, so nothing would reject a second copy.
			columns := strings.ReplaceAll(tc.ddl, " PRIMARY KEY", "")
			for _, stmt := range []string{
				"CREATE SCHEMA " + pgIdent(pgSchema),
				"CREATE TABLE " + pgIdent(pgSchema) + "." + tc.table + " " + columns,
			} {
				if _, err := pool.Exec(ctx, stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			rows := func() (n int) {
				t.Helper()
				if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgIdent(pgSchema)+"."+tc.table).Scan(&n); err != nil {
					t.Fatalf("count: %v", err)
				}
				return n
			}

			proxyDSN, dropped := commitDroppingProxy(t, pgDSN, nil)
			cfgPath := writeIntegrationConfig(t, t.TempDir(), fmt.Sprintf(`
schema = %q
data_only = true
unlogged_tables = false
resume = %t
workers = 1

[source]
type = "sqlite"
dsn = %q

[target]
dsn = %q
`, pgSchema, tc.resume, sqliteFile, proxyDSN))

			err = runMigrationFromConfigExpectError(t, cfgPath)
			if !dropped.Load() || !strings.Contains(err.Error(), "may or may not be loaded") {
				t.Fatalf("error = %v (connection dropped: %t), want an unknown commit outcome", err, dropped.Load())
			}
			if got := rows(); got != 2 {
				t.Fatalf("rows after the lost commit = %d, want 2", got)
			}
			if !tc.resume {
				return
			}
			err = runMigrationFromConfigExpectError(t, cfgPath)
			if !strings.Contains(err.Error(), "all target tables") {
				t.Fatalf("resume error = %v, want a refusal", err)
			}
			if got := rows(); got != 2 {
				t.Fatalf("rows after the refused resume = %d, want 2", got)
			}
		})
	}
}

const hardStopConfigEnv = "PGFERRY_TEST_HARD_STOP_CONFIG"

// TestHardStopMigrationProcess is the process that
// TestIntegration_SQLite_ResumeAfterHardStop kills.
func TestHardStopMigrationProcess(t *testing.T) {
	cfgPath := os.Getenv(hardStopConfigEnv)
	if cfgPath == "" {
		t.Skip("only runs as a child process")
	}
	runMigrationFromConfig(t, cfgPath)
}

func TestIntegration_SQLite_ResumeAfterHardStop(t *testing.T) {
	pgDSN := os.Getenv("POSTGRES_DSN")
	if pgDSN == "" {
		t.Skip("POSTGRES_DSN env var required")
	}
	runResumeAfterHardStopScenario(t, pgDSN, "sqlite", filepath.Join(t.TempDir(), "hard_stop.db"), "none")
}

func TestIntegration_MySQL_ResumeAfterHardStopSingleTx(t *testing.T) {
	mysqlDSN, pgDSN := requireMySQLAndPostgresDSNs(t)
	// Other MySQL tests count the tables in this shared database.
	t.Cleanup(func() { execResumeSource(t, "mysql", mysqlDSN, "DROP TABLE IF EXISTS hard_stop_events") })
	runResumeAfterHardStopScenario(t, pgDSN, "mysql", mysqlDSN, "single_tx")
}

func runResumeAfterHardStopScenario(t *testing.T, pgDSN, sourceType, sourceDSN, snapshotMode string) {
	t.Helper()
	ctx := context.Background()

	execResumeSource(t, sourceType, sourceDSN,
		"DROP TABLE IF EXISTS hard_stop_events",
		"CREATE TABLE hard_stop_events (id INT NOT NULL PRIMARY KEY, note VARCHAR(10))",
		"INSERT INTO hard_stop_events VALUES (1,'a'), (2,'b'), (3,'c'), (4,'d')",
	)

	pool := openIntegrationPGPool(t, pgDSN)
	t.Cleanup(pool.Close)
	pgSchema := integrationSchemaName("inttest_hard_stop")
	ensureDroppedSchema(t, pool, pgSchema)
	t.Cleanup(func() { dropSchema(t, pool, pgSchema) })
	// No primary key on the target, so nothing would reject a second copy.
	for _, stmt := range []string{
		"CREATE SCHEMA " + pgIdent(pgSchema),
		"CREATE TABLE " + pgIdent(pgSchema) + ".hard_stop_events (id INTEGER, note TEXT)",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	rows := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgIdent(pgSchema)+".hard_stop_events").Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	// The child is killed between the first chunk's commit and anything it could
	// record about it.
	started := make(chan *os.Process, 1)
	killed := make(chan error, 1)
	proxyDSN, dropped := commitDroppingProxy(t, pgDSN, func() { killed <- (<-started).Kill() })
	cfgPath := writeIntegrationConfig(t, t.TempDir(), fmt.Sprintf(`
schema = %q
data_only = true
unlogged_tables = false
resume = true
chunk_size = 2
workers = 1
source_snapshot_mode = %q
include_tables = ["hard_stop_events"]

[source]
type = %q
dsn = %q

[target]
dsn = %q
`, pgSchema, snapshotMode, sourceType, sourceDSN, proxyDSN))
	var output bytes.Buffer
	child := exec.Command(os.Args[0], "-test.run=^TestHardStopMigrationProcess$")
	child.Env = append(os.Environ(), hardStopConfigEnv+"="+cfgPath)
	child.Stdout, child.Stderr = &output, &output
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	started <- child.Process
	err := child.Wait()
	if !dropped.Load() {
		t.Fatalf("child never committed a copy (%v):\n%s", err, output.String())
	}
	// A killed test binary reports nothing; one that saw the lost connection and
	// wound down reports a failure.
	if killErr := <-killed; killErr != nil || err == nil || strings.Contains(output.String(), "--- FAIL") {
		t.Fatalf("child was not killed (kill: %v, exit: %v):\n%s", killErr, err, output.String())
	}
	if got := rows(); got != 2 {
		t.Fatalf("rows after the hard stop = %d, want 2", got)
	}

	err = runMigrationFromConfigExpectError(t, cfgPath)
	if !strings.Contains(err.Error(), "all target tables") {
		t.Fatalf("resume error = %v, want a refusal", err)
	}
	if got := rows(); got != 2 {
		t.Fatalf("rows after the refused resume = %d, want 2", got)
	}
}
