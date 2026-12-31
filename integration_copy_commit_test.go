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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// commitDroppingProxy forwards to PostgreSQL and, once, loses the connection
// after the server has committed a COPY but before the client hears of it.
func commitDroppingProxy(t *testing.T, pgDSN string) (string, *atomic.Bool) {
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

			proxyDSN, dropped := commitDroppingProxy(t, pgDSN)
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
			if !strings.Contains(err.Error(), "empty the target table") {
				t.Fatalf("resume error = %v, want a refusal", err)
			}
			if got := rows(); got != 2 {
				t.Fatalf("rows after the refused resume = %d, want 2", got)
			}
		})
	}
}
