---
title: When Resume Is Worth It
description: Decide when pgferry resume earns its cost — long runs and large chunkable tables where restart pain outweighs raw bulk-load speed.
---

`resume = true` is valuable when redoing work is expensive. It is not the default fastest path.

## Use resume when

- the migration is long enough that a restart would be painful
- large chunkable tables dominate runtime
- network or maintenance-window reliability is uncertain
- you need a documented recovery story for operations

## Do not reach for resume automatically when

- the target schema is disposable and cheap to recreate
- the migration is short enough that a full rerun is acceptable
- you are optimizing for the fastest possible dev or staging loop

## Required pairing

```toml
resume = true
unlogged_tables = false
```

Why: checkpoints only make sense when the target data survives a crash.

If you use table or column filters, treat `table_filter_mode`, `include_tables`, `exclude_tables`, `column_filter_mode`, and `exclude_columns` as part of the checkpoint contract. Changing them between runs can change the selected migration scope, and pgferry will reject the old checkpoint when the resolved migration scope no longer matches.

## What resume covers

Resume covers the **data load**. pgferry writes the checkpoint as soon as it has created the tables, and deletes it once the load succeeds.

In a full migration pgferry also keeps a ledger table, `pgferry_resume_<id>`, in the target schema. Every chunk and table is recorded there in the same transaction that loads it, so a crash cannot duplicate or lose rows, even when `pgferry_checkpoint.json` lags behind. The table is dropped once the load succeeds.

| The run stopped... | What to do |
| --- | --- |
| while creating the schema and tables | there is no checkpoint yet. Drop the schema that run created and run again |
| during `before_data` hooks or the data copy (error, `Ctrl+C`, crash, lost connection) | run the same config again |
| later: `after_data` hooks, validation, primary keys, indexes, `before_fk` hooks, foreign keys, sequences, `after_all` hooks | not resumable. Fix the cause, drop the schema that run created and migrate again |

On a resumed full migration pgferry:

- keeps the schema and tables of the interrupted run instead of creating them
- skips the tables and chunks the ledger records, and copies the rest without deleting anything, so rows your `before_data` hooks added stay
- does not run `before_data` hooks again if they completed. If the run failed inside them, every `before_data` file runs again from the start, so write those statements to tolerate that
- then validates and runs the post-load steps as usual

Hook files are part of the checkpoint: after editing one, you have to start over.

pgferry only continues into a schema that the checkpointed run created, which it recognizes by that run's ledger table. Without a checkpoint, with an incompatible one, or against a target without the ledger, an existing schema is left untouched and the run fails. Only one run with `resume = true` can load into a schema at a time.

To start over on purpose, delete `pgferry_checkpoint.json` and drop the schema that pgferry created.

In `data_only`, pgferry resumes into your existing tables. There is no ledger, only the checkpoint file, and `before_data` hooks run on every attempt.

## Tables without a primary key

A table with no single-column integer primary key is copied in one pass rather than in chunks. In a full migration the ledger records that copy together with its rows, so a resume knows whether to repeat it.

In `data_only` there is no ledger: the `COPY` commits before the checkpoint can record it. If the machine dies in that window, the rows are in the target but the checkpoint does not know — and with no primary key, nothing would reject the duplicates a second copy would create.

pgferry writes a durable marker before starting such a copy. A `data_only` resume that finds the marker refuses to continue, because it cannot tell whether zero rows or every row was committed. Deleting the checkpoint discards the progress of every table, so first return all target tables of the migration to their state before it (usually empty), then delete the file and rerun.

Chunked tables are marked the same way, from their first chunk until every chunk is recorded, because progress is saved in batches and a hard stop can leave committed chunks out of the checkpoint.

A clean interrupt (one `Ctrl+C`, or a failed run) saves the progress and clears the marker, since an unfinished `COPY` is rolled back. It stays after a hard crash, a killed process or a second `Ctrl+C`, and when the connection failed while a `COPY` was committing.

## Resume assumes a stable source

Chunks are planned over the primary key's `MIN`..`MAX` range, and progress is recorded per chunk. If rows are inserted or deleted between the interrupted run and the resumed one, that range moves and the recorded chunks no longer describe the same rows.

pgferry records the key range it planned over and refuses to resume when it has changed, rather than silently skipping or duplicating rows. If that happens, [start over](#what-resume-covers), or resume against a source that is not being written to.

For a source that is still taking writes, use `source_snapshot_mode = "single_tx"` for a consistent snapshot within a run.

## Practical tradeoff

You give up the fastest `UNLOGGED` full-load path, but you gain:

- chunk-level restartability
- lower cost after interruptions
- a safer operational story for large runs

If you are deciding between `recreate-fast` and `chunked-resume`, ask one question first: is the real risk load time, or is the real risk having to start over?
