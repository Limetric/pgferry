---
title: Chunked-resume
description: Resumable SQLite-to-PostgreSQL config with chunking, checkpoints, and row-count validation so large single-worker SQLite files restart safely.
---

## When to use it

- one or two large SQLite tables dominate the run
- you want checkpoints and row-count validation
- restart safety matters more than raw speed

## `migration.toml`

```toml
schema = "app"
on_schema_exists = "error"
unlogged_tables = false
chunk_size = 100000
resume = true
validation = "row_count"

[source]
type = "sqlite"
dsn = "/path/to/database.db"

[target]
dsn = "postgres://postgres:postgres@127.0.0.1:5432/target_db?sslmode=disable"
```

If the data load is interrupted, run `pgferry migrate migration.toml` again to continue it. See [what resume covers](/operations/when-resume-is-worth-it/#what-resume-covers).

## SQLite note

SQLite still runs with one effective worker, but chunking keeps resume and progress tracking useful.

Raw files: [migration.toml](https://github.com/Limetric/pgferry/blob/main/examples/sqlite/chunked-resume/migration.toml)
