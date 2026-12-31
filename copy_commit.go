package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// copyCommitTimeout bounds a COPY's commit, which ignores cancellation so that
// Ctrl+C or another worker's failure cannot leave its outcome unknown.
const copyCommitTimeout = 5 * time.Minute

// uncertainCommitError reports a commit that may or may not have taken effect.
// Repeating its COPY could load the rows twice.
type uncertainCommitError struct{ err error }

func (e *uncertainCommitError) Error() string {
	return fmt.Sprintf("the commit failed without saying whether it took effect, so these rows may or may not be loaded; "+
		"before running again, check the target table and empty it (or recreate the schema) if they are there: %v", e.err)
}

func (e *uncertainCommitError) Unwrap() error { return e.err }

func commitCopy(ctx context.Context, tx pgx.Tx) error {
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), copyCommitTimeout)
	defer cancel()
	return tx.Commit(commitCtx)
}

// commitRolledBack reports whether a failed commit is known to have committed
// nothing: it was never sent, or the server answered that the transaction failed.
// A FATAL error says only that the session ended, which can follow the commit.
func commitRolledBack(err error) bool {
	if errors.Is(err, pgx.ErrTxCommitRollback) || pgconn.SafeToRetry(err) {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	severity := pgErr.SeverityUnlocalized
	if severity == "" {
		severity = pgErr.Severity
	}
	return severity == "ERROR"
}

// noteUncertainCommit marks the table so that a resume does not copy it again.
func noteUncertainCommit(mgr checkpointManager, table string, err error) {
	var uncertain *uncertainCommitError
	if errors.As(err, &uncertain) {
		mgr.MarkUncertain(table)
	}
}
