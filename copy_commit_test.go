package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestCommitRolledBack(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "server error", err: &pgconn.PgError{Severity: "ERROR", Code: "40001"}, want: true},
		{name: "resolution unknown", err: &pgconn.PgError{Severity: "ERROR", Code: "08007"}, want: false},
		{name: "completion unknown", err: &pgconn.PgError{Severity: "ERROR", Code: "40003"}, want: false},
		{name: "commit turned into rollback", err: pgx.ErrTxCommitRollback, want: true},
		{name: "session ended", err: &pgconn.PgError{Severity: "FATAL", Code: "57P01"}, want: false},
		{name: "localized session end", err: &pgconn.PgError{Severity: "FATALE", SeverityUnlocalized: "FATAL"}, want: false},
		{name: "connection dropped", err: io.ErrUnexpectedEOF, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := commitRolledBack(fmt.Errorf("commit: %w", tt.err)); got != tt.want {
				t.Errorf("commitRolledBack() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestUncertainCommitIsNotRetried(t *testing.T) {
	if !isTransientError(fmt.Errorf("begin copy: %w", pgconn.ErrConnClosed)) {
		t.Fatal("isTransientError() = false for a connection closed before the COPY")
	}
	err := fmt.Errorf("copy: %w", &uncertainCommitError{err: pgconn.ErrConnClosed})
	if isTransientError(err) {
		t.Fatal("isTransientError() = true for a commit of unknown outcome")
	}
}

func TestResumeRefusesTableWithUncertainCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pgferry_checkpoint.json")
	uncertain := &uncertainCommitError{err: errors.New("lost")}
	chunks := planChunks(1, 4, 2)

	first, err := newPersistentCheckpointManager(path, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if err := first.BeginFullTable("logs"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	noteUncertainCommit(first, "logs", uncertain)
	noteUncertainCommit(first, "events", uncertain)
	noteUncertainCommit(first, "users", io.EOF)
	// The mark is on disk at once, in case the process dies before it winds down.
	saved, err := loadCheckpoint(path)
	if err != nil || saved.Tables["events"] == nil || !saved.Tables["events"].InFlight {
		t.Fatalf("checkpoint after marking = %+v, %v, want events marked", saved, err)
	}
	first.ClearInFlight()
	if err := first.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	next, err := newPersistentCheckpointManager(path, nil)
	if err != nil {
		t.Fatalf("load manager: %v", err)
	}
	for table, got := range map[string]error{
		"logs":   next.BeginFullTable("logs"),
		"events": next.PrepareTablePlan("events", 1, 4, chunks),
	} {
		if got == nil || !strings.Contains(got.Error(), "all target tables") {
			t.Errorf("resume of %s: error = %v, want a refusal", table, got)
		}
	}
	if err := next.PrepareTablePlan("users", 1, 4, chunks); err != nil {
		t.Errorf("resume of users after a certain failure: %v", err)
	}
}
