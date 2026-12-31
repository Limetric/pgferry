package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Resuming a full migration means loading into tables that an earlier run
// created, and removing the rows that run committed without recording. Both are
// only safe on tables pgferry itself created, so a checkpoint is tied to its
// target schema by a random marker stored in the checkpoint file and in the
// schema's comment.
const schemaMarkerPrefix = "pgferry resume "

// resumeLockCheckInterval is how often a run verifies it still holds its lock.
// Tests shorten it.
var resumeLockCheckInterval = 5 * time.Second

var errResumeLockHeld = errors.New("another pgferry run with resume = true is loading into this schema; wait for it to finish or stop it first")

// lockResumeTarget keeps two resumable runs off the same target schema: the
// second would otherwise delete and re-copy rows the first is still loading. The
// advisory lock is held by an open transaction, so it also works through a
// transaction-pooling proxy and is released when the process dies.
//
// The lock goes with its connection, for example in a failover that the data copy
// itself survives by retrying. It is then taken again, and the returned context
// is cancelled if another run got there first. Only release frees the lock: an
// interrupted run keeps it while it winds down and saves its checkpoint.
func lockResumeTarget(ctx context.Context, pool *pgxpool.Pool, pgSchema string) (context.Context, func(), error) {
	conn, err := acquireResumeLock(ctx, pool, pgSchema)
	if err != nil {
		return nil, nil, fmt.Errorf("lock target schema %q for resume: %w", pgSchema, err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	interval := resumeLockCheckInterval
	go func() {
		defer close(done)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			}
			if conn != nil {
				pingCtx, stop := context.WithTimeout(runCtx, 10*time.Second)
				err := conn.Ping(pingCtx)
				stop()
				if err == nil || runCtx.Err() != nil {
					continue
				}
				log.Printf("WARN: lost the resume lock connection: %v; taking the lock again", err)
				closeResumeLock(conn)
				conn = nil
			}
			next, err := acquireResumeLock(runCtx, pool, pgSchema)
			switch {
			case errors.Is(err, errResumeLockHeld):
				log.Printf("ERROR: stopping: %v", err)
				cancel()
				return
			case err != nil:
				// The target may still be unreachable; try again on the next tick.
				log.Printf("WARN: could not take the resume lock again: %v", err)
			default:
				conn = next
			}
		}
	}()

	return runCtx, func() {
		cancel()
		<-done
		closeResumeLock(conn)
	}, nil
}

// acquireResumeLock takes the lock on a connection of its own, or returns
// errResumeLockHeld.
func acquireResumeLock(ctx context.Context, pool *pgxpool.Pool, pgSchema string) (*pgx.Conn, error) {
	pooled, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	// Hijack so the lock does not take a connection away from the COPY workers.
	conn := pooled.Hijack()
	locked, err := tryResumeLock(ctx, conn, pgSchema)
	if err == nil && !locked {
		err = errResumeLockHeld
	}
	if err != nil {
		closeResumeLock(conn)
		return nil, err
	}
	return conn, nil
}

func closeResumeLock(conn *pgx.Conn) {
	if conn == nil {
		return
	}
	// Closing ends the transaction and with it the lock.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := conn.Close(ctx); err != nil {
		log.Printf("WARN: failed to close resume lock connection: %v", err)
	}
}

func tryResumeLock(ctx context.Context, conn *pgx.Conn, pgSchema string) (bool, error) {
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		return false, err
	}
	// The transaction stays idle for the whole data load.
	if _, err := conn.Exec(ctx, `SELECT set_config(name, '0', true) FROM pg_settings
WHERE name IN ('idle_in_transaction_session_timeout', 'transaction_timeout')`); err != nil {
		return false, err
	}
	var locked bool
	err := conn.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtext('pgferry resume'), hashtext($1))", pgSchema).Scan(&locked)
	return locked, err
}

// loadInterruptedRun returns the checkpoint of an interrupted full migration
// whose tables are still in the target, or nil when there is no checkpoint. A
// checkpoint that does not match the current migration or target is an error.
func loadInterruptedRun(ctx context.Context, exec queryExecutor, path, pgSchema string, compat checkpointCompatibility) (*CheckpointState, error) {
	state, err := loadCheckpoint(path)
	if err != nil || state == nil {
		return nil, err
	}
	if err := validateCheckpointCompatibility(path, state, compat); err != nil {
		return nil, err
	}

	var exists bool
	var comment string
	if err := exec.QueryRow(ctx, `
SELECT count(*) > 0, coalesce(max(obj_description(oid, 'pg_namespace')), '')
FROM pg_namespace
WHERE nspname = $1`, pgSchema).Scan(&exists, &comment); err != nil {
		return nil, fmt.Errorf("check target schema for resume: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("checkpoint %s records a partial load, but schema %q does not exist in the target; delete %s to start over", path, pgSchema, path)
	}
	if state.SchemaMarker == "" || comment != schemaMarkerPrefix+state.SchemaMarker {
		return nil, fmt.Errorf("checkpoint %s does not belong to schema %q in this target, so pgferry will not load into it; "+
			"check the target DSN, or delete %s and use a schema that does not exist yet", path, pgSchema, path)
	}
	return state, nil
}

// startResumableRun marks a freshly created schema and writes the first
// checkpoint, so that any later interruption of the data load can be resumed.
func startResumableRun(ctx context.Context, exec statementExecutor, path, pgSchema string, compat checkpointCompatibility) error {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("generate schema marker: %w", err)
	}
	state := newCheckpointStateWithCompatibility(&compat)
	state.SchemaMarker = hex.EncodeToString(raw)

	// The marker is hex, so it needs no quoting; COMMENT takes no parameters.
	if _, err := exec.Exec(ctx, fmt.Sprintf("COMMENT ON SCHEMA %s IS '%s%s'", pgIdent(pgSchema), schemaMarkerPrefix, state.SchemaMarker)); err != nil {
		return fmt.Errorf("mark target schema for resume: %w", err)
	}
	return saveCheckpoint(path, state)
}

// recordBeforeDataDone notes that the before_data hooks completed, so a resumed
// run does not apply them a second time.
func recordBeforeDataDone(path string) error {
	state, err := loadCheckpoint(path)
	if err != nil {
		return err
	}
	if state == nil {
		return errors.New("checkpoint disappeared during before_data hooks")
	}
	state.BeforeDataDone = true
	return saveCheckpoint(path, state)
}

// clearSchemaMarker removes the marker once the data load has succeeded and
// there is nothing left to resume.
func clearSchemaMarker(ctx context.Context, exec statementExecutor, pgSchema string) error {
	_, err := exec.Exec(ctx, fmt.Sprintf("COMMENT ON SCHEMA %s IS NULL", pgIdent(pgSchema)))
	return err
}

// discardKeyExpr returns the target expression that compares a chunk key with the
// integer bounds it was planned over. tinyint1_as_boolean turns an integer key
// into a boolean column, which needs a cast back.
func discardKeyExpr(src SourceDB, table Table, key ChunkKey, typeMap TypeMappingConfig) (string, error) {
	for _, col := range table.Columns {
		if col.PGName != key.PGColumn {
			continue
		}
		pgType, err := src.MapType(col, typeMap)
		if err != nil {
			return "", fmt.Errorf("table %s column %s: %w", table.SourceName, col.SourceName, err)
		}
		if pgType == "boolean" {
			return pgIdent(key.PGColumn) + "::integer", nil
		}
	}
	return pgIdent(key.PGColumn), nil
}

// discardChunkRows deletes the target rows in the key ranges of chunks that are
// about to be copied. A chunk commits before the checkpoint records it, so after
// a hard crash those ranges may already hold rows, and the tables have no primary
// key yet to reject a second copy. chunks must be in plan order.
func discardChunkRows(ctx context.Context, exec statementExecutor, src SourceDB, typeMap TypeMappingConfig, pgSchema string, table Table, key ChunkKey, chunks []Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	column, err := discardKeyExpr(src, table, key, typeMap)
	if err != nil {
		return err
	}
	tag, err := exec.Exec(ctx, discardChunkRowsSQL(pgSchema, table, column, chunks))
	if err != nil {
		return fmt.Errorf("table %s: discard unrecorded rows: %w", table.SourceName, err)
	}
	if n := tag.RowsAffected(); n > 0 {
		log.Printf("  [%s] discarded %d rows the interrupted run copied but did not record", table.SourceName, n)
	}
	return nil
}

func discardChunkRowsSQL(pgSchema string, table Table, column string, chunks []Chunk) string {
	var ranges []string
	// Merge neighbouring chunks, so the usual case is one contiguous range.
	for i := 0; i < len(chunks); {
		last := i
		for last+1 < len(chunks) && chunks[last+1].Index == chunks[last].Index+1 {
			last++
		}
		upperOp := "<"
		if chunks[last].IsLast {
			upperOp = "<="
		}
		ranges = append(ranges, fmt.Sprintf("(%s >= %d AND %s %s %d)",
			column, chunks[i].LowerBound, column, upperOp, chunks[last].UpperBound))
		i = last + 1
	}
	return fmt.Sprintf("DELETE FROM %s.%s WHERE %s", pgIdent(pgSchema), pgIdent(table.PGName), strings.Join(ranges, " OR "))
}
