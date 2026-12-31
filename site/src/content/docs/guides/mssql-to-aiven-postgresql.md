---
title: MSSQL to Aiven for PostgreSQL
description: MSSQL to Aiven PostgreSQL playbook — pgferry moves SQL Server to Aiven over TLS as avnadmin, with type caveats, CA verification, and disk-full behavior.
---

This is an operator's playbook for an **MSSQL to Aiven PostgreSQL** migration. It pairs the SQL Server type caveats with the [Aiven](https://aiven.io/postgresql)-specific setup: the Service URI, the project CA, the IP filter, and disk limits.

## When this guide is the right fit

Use it when you have a Microsoft SQL Server database — on-prem, Azure SQL, or AWS RDS for SQL Server — and want it on an Aiven for PostgreSQL service that already exists. The generic [MSSQL to PostgreSQL guide](/guides/mssql/) covers source behavior in more depth. If your source is MySQL, use [MySQL to Aiven for PostgreSQL](/guides/mysql-to-aiven-postgresql/).

## Destination prerequisites and connection details

- A service plan whose storage holds your data plus indexes, with headroom. The Free plan has 1 GB of storage and the Developer plan 8 GB.
- The **Service URI** from the service's **Overview** page. The default user is `avnadmin`, the default database is `defaultdb`, and each service has its own port.
- `avnadmin` is **not a superuser**, but it can create schemas, tables, indexes, foreign keys, sequences, and supported extensions.

```bash
export PGFERRY_TARGET_DSN='postgres://avnadmin:<password>@<host>.aivencloud.com:<port>/defaultdb?sslmode=require'
export PGFERRY_SOURCE_DSN='sqlserver://user:pass@mssql-host:1433?database=source_db'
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
type = "mssql"
source_schema = "dbo"
# dsn supplied via PGFERRY_SOURCE_DSN

[target]
# dsn supplied via PGFERRY_TARGET_DSN

[type_mapping]
datetime_as_timestamptz = false
money_as_numeric = true
```

`resume = true` lets an interrupted data load continue when you run the same config again ([what resume covers](/operations/when-resume-is-worth-it/#what-resume-covers)). It requires `unlogged_tables = false`, which also keeps loaded rows durable if the server restarts or fails over during the run.

On SQL Server, `source_snapshot_mode = "single_tx"` uses `SNAPSHOT` isolation, which the source database must allow; the [MSSQL guide](/guides/mssql/) explains when pgferry can enable it for you.

## Source-specific caveats (SQL Server)

- Set `source_schema` deliberately instead of assuming `dbo`.
- `datetime2` and `time` precision is clamped to PostgreSQL's maximum of 6.
- `uniqueidentifier` values are reordered into standard UUID byte order.
- Computed columns are copied as values and reported for manual recreation.
- Columnstore, hash, XML, spatial, and filtered indexes are skipped with warnings.
- `NEXT VALUE FOR` defaults, temporal tables, and `sql_variant` columns produce warnings; handle them with [hooks](/reference/hooks/) or manual DDL.

## Provider-specific gotchas

- **A full disk turns the service read-only.** Aiven sets `default_transaction_read_only = on` when space runs low, and the load stops with `cannot execute ... in a read-only transaction`. A SQL Server database with compressed tables or columnstore indexes can grow a lot in PostgreSQL, so leave more headroom than the source size suggests.
- **Connection limits follow the plan.** `max_connections` ranges from 15 on Developer and 20 on Free to 100 on the 4 GB Startup, Business, and Premium plans and higher above that, with a few reserved for Aiven. pgferry runs at most 8 workers by default; lower `workers` and `index_workers` on the small plans if anything else is connected.
- **Object ownership:** pgferry creates everything as the connecting user. If your application connects as a different one, grant it access in an `after_all` [hook](/reference/hooks/).

## Step-by-step migration flow

1. Create the service on a plan with enough storage, and copy the Service URI.
2. Check the IP filter, and confirm your migration host can reach SQL Server too.
3. Generate a config with `pgferry wizard` or start from the snippet above, then export both DSNs.
4. Run `pgferry plan migration.toml` and resolve every warning.
5. Run `pgferry migrate migration.toml`. If the data load is interrupted, run the same command again to continue it. After a failure that [resume does not cover](/operations/when-resume-is-worth-it/#what-resume-covers), drop the schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
6. Recreate views, routines, triggers, and sequence defaults via [hooks](/reference/hooks/).

## Validation and cutover notes

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Verify computed columns and sequence-backed columns on the target; they need manual follow-up.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| `cannot execute ... in a read-only transaction` | Aiven disk nearly full | Move to a larger plan or add storage, then run again to resume the load (if the load had finished, drop the schema that run created first) |
| Connection times out from your host | Address blocked by the IP filter | Add it to the service's allowed addresses |
| Certificate signed by unknown authority | `verify-ca` / `verify-full` without the project CA | Set `sslrootcert` to the downloaded `ca.pem` |
| `single_tx` fails at the start | Snapshot isolation is off and the login cannot enable it | Enable `ALLOW_SNAPSHOT_ISOLATION` on the source (see [MSSQL guide](/guides/mssql/)) |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MSSQL to PostgreSQL](/guides/mssql/) — generic SQL Server source guide
- [Configuration reference](/reference/configuration/) · [Type mapping](/reference/type-mapping/)
- [MSSQL minimal-safe example](/examples/mssql/minimal-safe/)
- [Operator tuning](/operations/operator-tuning/) · [Common failures and recovery](/operations/common-failures-and-recovery/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [MSSQL to Crunchy Bridge](/guides/mssql-to-crunchy-bridge/) · [MSSQL to Supabase](/guides/mssql-to-supabase/) · [MSSQL to Neon](/guides/mssql-to-neon/) · [MSSQL to Render Postgres](/guides/mssql-to-render-postgres/)
