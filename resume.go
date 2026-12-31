package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// resumeLedger is a table that a resumable full migration keeps in the schema it
// created until the data load succeeds. Every COPY records itself there in its
// own transaction, so the ledger says exactly what the target holds, and its
// primary key makes it impossible to commit the same chunk or table twice. Its
// name carries a random marker that the checkpoint file also stores, which ties
// a checkpoint to one schema in one target.
type resumeLedger struct {
	pgSchema string
	name     string
}

// ledgerWholeTable is the chunk_index of a table that is copied in one pass.
const ledgerWholeTable = -1

func newResumeLedger(pgSchema, marker string) *resumeLedger {
	return &resumeLedger{pgSchema: pgSchema, name: "pgferry_resume_" + marker}
}

func (l *resumeLedger) ident() string {
	return pgIdent(l.pgSchema) + "." + pgIdent(l.name)
}

// record adds a chunk, or with a nil chunk a whole table, to the ledger inside
// the transaction that copied its rows.
func (l *resumeLedger) record(ctx context.Context, tx statementExecutor, sourceTable string, chunk *Chunk, rows int64) error {
	recorded := Chunk{Index: ledgerWholeTable}
	if chunk != nil {
		recorded = *chunk
	}
	_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s
(source_table, chunk_index, lower_bound, upper_bound, is_last, rows_copied)
VALUES ($1, $2, $3, $4, $5, $6)`, l.ident()),
		sourceTable, recorded.Index, recorded.LowerBound, recorded.UpperBound, recorded.IsLast, rows)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return fmt.Errorf("these rows are already loaded, by another run with resume = true or an earlier attempt; run the migration again to continue: %w", err)
	}
	if err != nil {
		return fmt.Errorf("record in resume ledger: %w", err)
	}
	return nil
}

// restore replaces the progress in state with what the target committed. The
// file is written after the fact and in batches, so it can lag behind. What was
// planned is kept: key ranges to detect a source that changed between runs, and
// chunk counts to report progress against.
func (l *resumeLedger) restore(ctx context.Context, pool *pgxpool.Pool, state *CheckpointState) error {
	for name, tc := range state.Tables {
		state.Tables[name] = &TableCheckpoint{
			ChunkCount:      tc.ChunkCount,
			CompletedChunks: make(map[int]ChunkResult),
			KeyRange:        tc.KeyRange,
		}
	}

	rows, err := pool.Query(ctx, fmt.Sprintf(
		"SELECT source_table, chunk_index, lower_bound, upper_bound, is_last, rows_copied FROM %s", l.ident()))
	if err != nil {
		return err
	}
	var (
		table  string
		chunk  Chunk
		copied int64
	)
	_, err = pgx.ForEachRow(rows, []any{&table, &chunk.Index, &chunk.LowerBound, &chunk.UpperBound, &chunk.IsLast, &copied}, func() error {
		if chunk.Index == ledgerWholeTable {
			state.recordFullTable(table, copied)
		} else {
			state.recordChunk(table, chunk, copied, 0)
		}
		return nil
	})
	return err
}

func (l *resumeLedger) drop(ctx context.Context, exec statementExecutor) error {
	_, err := exec.Exec(ctx, "DROP TABLE "+l.ident())
	return err
}

// startResumableRun creates the ledger in a freshly created schema and writes the
// first checkpoint, so that any later interruption of the data load can be resumed.
func startResumableRun(ctx context.Context, exec statementExecutor, path, pgSchema string, compat checkpointCompatibility) (*resumeLedger, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate resume marker: %w", err)
	}
	state := newCheckpointStateWithCompatibility(&compat)
	state.SchemaMarker = hex.EncodeToString(raw)

	ledger := newResumeLedger(pgSchema, state.SchemaMarker)
	if _, err := exec.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s (
	source_table text NOT NULL,
	chunk_index integer NOT NULL,
	lower_bound bigint NOT NULL,
	upper_bound bigint NOT NULL,
	is_last boolean NOT NULL,
	rows_copied bigint NOT NULL,
	PRIMARY KEY (source_table, chunk_index)
)`, ledger.ident())); err != nil {
		return nil, fmt.Errorf("create resume ledger: %w", err)
	}
	return ledger, saveCheckpoint(path, state)
}

// loadInterruptedRun returns the checkpoint of an interrupted full migration
// whose tables are still in the target, brought up to date from the ledger, or
// nil when there is no checkpoint. A checkpoint that does not match the current
// migration or target is an error.
func loadInterruptedRun(ctx context.Context, pool *pgxpool.Pool, path, pgSchema string, compat checkpointCompatibility) (*CheckpointState, *resumeLedger, error) {
	state, err := loadCheckpoint(path)
	if err != nil || state == nil {
		return nil, nil, err
	}
	if err := validateCheckpointCompatibility(path, state, compat); err != nil {
		return nil, nil, err
	}

	ledger := newResumeLedger(pgSchema, state.SchemaMarker)
	var schemaExists, ledgerExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regnamespace($1) IS NOT NULL, to_regclass($2) IS NOT NULL",
		pgIdent(pgSchema), ledger.ident()).Scan(&schemaExists, &ledgerExists); err != nil {
		return nil, nil, fmt.Errorf("check target schema for resume: %w", err)
	}
	if !schemaExists {
		return nil, nil, fmt.Errorf("checkpoint %s records a partial load, but schema %q does not exist in the target; delete %s to start over", path, pgSchema, path)
	}
	if state.SchemaMarker == "" || !ledgerExists {
		return nil, nil, fmt.Errorf("checkpoint %s does not belong to schema %q in this target, so pgferry will not load into it; "+
			"check the target DSN, or delete %s and use a schema that does not exist yet", path, pgSchema, path)
	}

	if err := ledger.restore(ctx, pool, state); err != nil {
		return nil, nil, fmt.Errorf("read resume ledger: %w", err)
	}
	if err := saveCheckpoint(path, state); err != nil {
		return nil, nil, err
	}
	return state, ledger, nil
}

// lockResumeTarget refuses a second resumable run on the same target schema up
// front. It is a courtesy, not the safeguard: if the connection is lost the
// ledger still keeps any rows from being loaded twice. The advisory lock is held
// by an open transaction, so it also works through a transaction-pooling proxy
// and is released when the process dies.
func lockResumeTarget(ctx context.Context, pool *pgxpool.Pool, pgSchema string) (func(), error) {
	pooled, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire resume lock connection: %w", err)
	}
	// Hijack so the lock does not take a connection away from the COPY workers.
	conn := pooled.Hijack()
	release := func() {
		if err := conn.Close(context.Background()); err != nil {
			log.Printf("WARN: failed to close resume lock connection: %v", err)
		}
	}

	locked, err := tryResumeLock(ctx, conn, pgSchema)
	if err != nil {
		release()
		return nil, fmt.Errorf("lock target schema for resume: %w", err)
	}
	if !locked {
		release()
		return nil, fmt.Errorf("another pgferry run with resume = true is loading into schema %q; wait for it to finish or stop it first", pgSchema)
	}
	return release, nil
}

func tryResumeLock(ctx context.Context, conn *pgx.Conn, pgSchema string) (bool, error) {
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		return false, err
	}
	// The transaction stays idle for the whole migration.
	if _, err := conn.Exec(ctx, `SELECT set_config(name, '0', true) FROM pg_settings
WHERE name IN ('idle_in_transaction_session_timeout', 'transaction_timeout')`); err != nil {
		return false, err
	}
	var locked bool
	err := conn.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtext('pgferry resume'), hashtext($1))", pgSchema).Scan(&locked)
	return locked, err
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
