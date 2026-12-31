---
title: MySQL to Aiven for PostgreSQL
description: MySQL to Aiven PostgreSQL playbook — pgferry loads MySQL into Aiven over TLS with the avnadmin user, covering CA verification, IP filter, and disk limits.
---

This is an operator's playbook for a **MySQL to Aiven PostgreSQL** migration. It covers the parts that are specific to [Aiven](https://aiven.io/postgresql) — the Service URI, the project CA, the IP filter, and what happens when the disk fills — and leaves source behavior to the generic [MySQL to PostgreSQL guide](/guides/mysql/).

## When this guide is the right fit

Use it when you have a live MySQL database and want it on an Aiven for PostgreSQL service, in any of the clouds Aiven runs on. It assumes the service already exists. If your source is SQL Server, use [MSSQL to Aiven for PostgreSQL](/guides/mssql-to-aiven-postgresql/).

## Destination prerequisites and connection details

- A service plan whose storage holds your data plus indexes, with headroom. The Free plan has 1 GB of storage and the Developer plan 8 GB.
- The **Service URI** from the service's **Overview** page. The default user is `avnadmin`, the default database is `defaultdb`, and each service has its own port.
- `avnadmin` is **not a superuser**. It can still create schemas, tables, indexes, foreign keys, sequences, and supported extensions such as `citext` and `postgis`.

```bash
export PGFERRY_TARGET_DSN='postgres://avnadmin:<password>@<host>.aivencloud.com:<port>/defaultdb?sslmode=require'
export PGFERRY_SOURCE_DSN='user:pass@tcp(mysql-host:3306)/source_db'
```

- **TLS:** all connections are encrypted. `sslmode=require` does not verify the server; for that, download the project's CA certificate from the Overview page and use `?sslmode=verify-full&sslrootcert=/path/to/ca.pem`. Aiven rotates this CA, so fetch a current copy.
- **IP filter:** a new service accepts `0.0.0.0/0`. If you have narrowed it, add your migration host's address.
- **Direct connection:** use the Service URI, not a PgBouncer pool. Pools have their own port and default to transaction mode, which does not keep session state.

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
json_as_jsonb = true
enum_mode = "check"
set_mode = "text"
sanitize_json_null_bytes = true
```

`resume = true` lets an interrupted data load continue when you run the same config again ([what resume covers](/operations/when-resume-is-worth-it/#what-resume-covers)). It requires `unlogged_tables = false`, which also keeps loaded rows durable if the server restarts or fails over during the run.

## Source-specific caveats (MySQL)

Decide these on the MySQL side (full detail in the [MySQL guide](/guides/mysql/)):

- `enum_mode` / `set_mode` — how `ENUM` and `SET` land in PostgreSQL.
- `tinyint1_as_boolean` — only if `tinyint(1)` really means boolean.
- `widen_unsigned_integers` / `add_unsigned_checks` — preserve unsigned ranges.
- `zero_date_mode` — `0000-00-00` becomes `NULL` or an error.
- Generated columns copy as values; `FULLTEXT`, prefix, and expression indexes are reported and skipped.

## Provider-specific gotchas

- **A full disk turns the service read-only.** Aiven sets `default_transaction_read_only = on` when space runs low, and the load stops with `cannot execute ... in a read-only transaction`. Size the plan or add storage before you start. Disk autoscaling helps, but the service can still go read-only while it catches up.
- **Connection limits follow the plan.** `max_connections` ranges from 15 on Developer and 20 on Free to 100 on the 4 GB Startup, Business, and Premium plans and higher above that, with a few reserved for Aiven. pgferry runs at most 8 workers by default; lower `workers` and `index_workers` on the small plans if anything else is connected.
- **Extensions:** run `pgferry plan` to see which ones your options need. `SHOW extwlist.extensions;` lists the ones Aiven allows through its allowlist in addition to trusted extensions.
- **Object ownership:** pgferry creates everything as the connecting user. If your application connects as a different one, grant it access in an `after_all` [hook](/reference/hooks/).

## Step-by-step migration flow

1. Create the service on a plan with enough storage, and copy the Service URI.
2. Check the IP filter if you have restricted it.
3. Generate a config with `pgferry wizard` or start from the snippet above, then export both DSNs.
4. Run `pgferry plan migration.toml` and resolve every warning.
5. Run `pgferry migrate migration.toml`. If the data load is interrupted, run the same command again to continue it. After a failure that [resume does not cover](/operations/when-resume-is-worth-it/#what-resume-covers), drop the schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
6. Recreate views, routines, and triggers via [hooks](/reference/hooks/).

## Validation and cutover notes

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Check disk usage after the load; index builds and WAL add to the table size.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/), then point the application at the Service URI or a connection pool you have tested.

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| `cannot execute ... in a read-only transaction` | Disk nearly full | Move to a larger plan or add storage, then run again to resume the load (if the load had finished, drop the schema that run created first) |
| Connection times out from your host | Address blocked by the IP filter | Add it to the service's allowed addresses |
| Certificate signed by unknown authority | `verify-ca` / `verify-full` without the project CA | Set `sslrootcert` to the downloaded `ca.pem` |
| `too many connections` | Small plan with other clients connected | Lower `workers` / `index_workers` |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MySQL to PostgreSQL](/guides/mysql/) — generic source guide
- [Configuration reference](/reference/configuration/) · [Type mapping](/reference/type-mapping/)
- [MySQL minimal-safe example](/examples/mysql/minimal-safe/)
- [Operator tuning](/operations/operator-tuning/) · [Common failures and recovery](/operations/common-failures-and-recovery/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [MySQL to Timescale](/guides/mysql-to-timescale/) · [MySQL to Crunchy Bridge](/guides/mysql-to-crunchy-bridge/) · [MySQL to Supabase](/guides/mysql-to-supabase/) · [MySQL to Neon](/guides/mysql-to-neon/)
