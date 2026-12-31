---
title: MySQL to Timescale
description: MySQL to Timescale playbook — pgferry moves MySQL into a Tiger Cloud service, then an optional hook converts time-series tables into hypertables.
---

This is an operator's playbook for a **MySQL to Timescale** migration into [Tiger Cloud](https://www.tigerdata.com/), the hosted TimescaleDB service formerly called Timescale Cloud. pgferry loads ordinary PostgreSQL tables; turning the time-series ones into hypertables is a separate, deliberate step covered below.

## When this guide is the right fit

Use it when you have a live MySQL database, you want it on Tiger Cloud, and at least some of its tables are time-series data: events, metrics, readings, or logs that keep growing and are queried by time range. For a schema with no such tables, any of the other [managed Postgres destinations](/guides/#by-managed-postgres-destination) works just as well. Read the generic [MySQL to PostgreSQL guide](/guides/mysql/) for source behavior.

## Destination prerequisites and connection details

- A Tiger Cloud service sized for the dataset. A Free service holds only 1 GiB and turns read-only when full, so keep it for schema rehearsals.
- The connection details from `<service name>-credentials.txt`, downloaded when you create the service, or from **Connect** in Tiger Console. The default user is `tsdbadmin` and the default database is `tsdb`.
- `tsdbadmin` is **not a superuser**, but it can create schemas, tables, indexes, foreign keys, sequences, and the extensions pgferry may ask for, such as `citext` and `postgis`.

```bash
export PGFERRY_TARGET_DSN='postgres://tsdbadmin:<password>@<host>:<port>/tsdb?sslmode=require'
export PGFERRY_SOURCE_DSN='user:pass@tcp(mysql-host:3306)/source_db'
```

- **TLS:** keep `sslmode=require` at minimum. To also verify the server, use `sslmode=verify-full`; pgferry checks the certificate against your system trust store, so there is no CA file to download.
- **Direct connection:** use the service's own port, not a connection pooler's. A transaction pool (the `tsdb_transaction` database) does not keep session state.
- **IP allow list:** if you attached one to the service, add your migration host's address first.

## Recommended pgferry config

```toml
schema = "app"
on_schema_exists = "error"
unlogged_tables = false
resume = true
validation = "row_count"
chunk_size = 100000
source_snapshot_mode = "single_tx"

[source]
type = "mysql"
# dsn supplied via PGFERRY_SOURCE_DSN

[target]
# dsn supplied via PGFERRY_TARGET_DSN

[type_mapping]
tinyint1_as_boolean = false
datetime_as_timestamptz = true
json_as_jsonb = true
enum_mode = "check"
set_mode = "text"
sanitize_json_null_bytes = true
```

`datetime_as_timestamptz = true` is the main difference from a plain destination: TimescaleDB recommends `timestamptz` for the column a hypertable is partitioned on, and pgferry otherwise maps MySQL `DATETIME` to `timestamp`. Only enable it if your `DATETIME` values can be read as instants; see the [type mapping reference](/reference/type-mapping/).

`resume = true` lets an interrupted data load continue when you run the same config again ([what resume covers](/operations/when-resume-is-worth-it/#what-resume-covers)). It requires `unlogged_tables = false`, which also keeps loaded rows durable if the server restarts or fails over during the run.

## Source-specific caveats (MySQL)

The usual MySQL decisions still apply (full detail in the [MySQL guide](/guides/mysql/)):

- `enum_mode` / `set_mode` — how `ENUM` and `SET` land in PostgreSQL.
- `widen_unsigned_integers` / `add_unsigned_checks` — preserve unsigned ranges.
- `zero_date_mode` — `0000-00-00` becomes `NULL` or an error. A hypertable's time column cannot be `NULL`, so find zero dates in that column before you convert.
- Generated columns copy as values; `FULLTEXT`, prefix, and expression indexes are reported and skipped.

## Provider-specific gotchas

### Keep your data out of `public`

Tiger Cloud installs TimescaleDB in the `public` schema. Migrate into your own schema, such as `app`, and never combine `schema = "public"` with `on_schema_exists = "recreate"`: that drops the schema with `CASCADE`, extension included. If your application uses unqualified table names, add the new schema to its `search_path`.

### Converting tables to hypertables

Every primary key and unique index on a hypertable must include the partitioning column. A typical MySQL table with `PRIMARY KEY (id)` therefore needs its key widened first. Do it in an `after_all` [hook](/reference/hooks/), after pgferry has built the keys and indexes:

```toml
[hooks]
after_all = ["sql/hypertables.sql"]
```

```sql
ALTER TABLE {{schema}}.events DROP CONSTRAINT events_pkey;
ALTER TABLE {{schema}}.events ADD PRIMARY KEY (id, created_at);
SELECT create_hypertable('{{schema}}.events', by_range('created_at'), migrate_data => true);
```

Check these before running it:

- Widening the key changes what it guarantees: `id` alone is no longer enforced as unique.
- Any other unique index on the table also has to include the time column.
- A foreign key that references the table blocks dropping its primary key. TimescaleDB also limits foreign keys involving hypertables, so read [its constraint rules](https://www.tigerdata.com/docs/reference/timescaledb/hypertables/create_hypertable) for related tables.
- `migrate_data => true` rewrites the loaded rows into chunks while holding a lock. It takes time and temporary disk space on large tables, so rehearse it.

If the hook fails, the data is already loaded, and running `pgferry migrate` again stops because the schema exists. Statements that ran before the failure stay applied. Fix the cause and finish the conversion with `psql` (replacing `{{schema}}` yourself), or drop the schema that run created and migrate again.

### Disk growth during a fast load

Tiger Cloud grows the disk for you, but a Standard service can only be resized once every six hours. A load that outruns that limit fails with `FATAL: terminating connection due to administrator command`. Tiger Data asks you to have storage pre-allocated by support for migrations over 400 GB.

## Step-by-step migration flow

1. Create the service and save the credentials file.
2. Generate a config with `pgferry wizard` or start from the snippet above, then export both DSNs.
3. Run `pgferry plan migration.toml` and resolve every warning.
4. Decide which tables become hypertables, and on which column; write the hook.
5. Run `pgferry migrate migration.toml`. If the data load is interrupted, run the same command again to continue it. After a failure that [resume does not cover](/operations/when-resume-is-worth-it/#what-resume-covers), drop the schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
6. Recreate views, routines, and triggers via [hooks](/reference/hooks/).

## Validation and cutover notes

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Confirm the conversions with `SELECT * FROM timescaledb_information.hypertables;`.
- Compare your most important time-range queries with `EXPLAIN` before cutover.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| `cannot create a unique index without the column ...` | A key or unique index omits the partitioning column | Add the column to it, or leave the table as a plain table |
| `terminating connection due to administrator command` | The load outran disk resizing | Wait and run again to resume the load (if the load had finished, drop the schema that run created first); ask support to pre-allocate storage |
| Writes rejected on a Free service | 1 GiB limit reached | Convert the service to Standard |
| Connection refused or times out | Host missing from the IP allow list | Add your address to the attached list |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MySQL to PostgreSQL](/guides/mysql/) — generic source guide
- [Configuration reference](/reference/configuration/) · [Type mapping](/reference/type-mapping/) · [Hooks](/reference/hooks/)
- [Operator tuning](/operations/operator-tuning/) · [Common failures and recovery](/operations/common-failures-and-recovery/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [MySQL to Aiven for PostgreSQL](/guides/mysql-to-aiven-postgresql/) · [MySQL to Crunchy Bridge](/guides/mysql-to-crunchy-bridge/) · [MySQL to Supabase](/guides/mysql-to-supabase/) · [MySQL to Neon](/guides/mysql-to-neon/)
