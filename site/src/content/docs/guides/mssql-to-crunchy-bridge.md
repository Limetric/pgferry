---
title: MSSQL to Crunchy Bridge
description: MSSQL to Crunchy Bridge playbook — pgferry moves SQL Server over the direct port with required TLS, covering type caveats, role choice, and disk size.
---

This is an operator's playbook for an **MSSQL to Crunchy Bridge** migration. It pairs the SQL Server type caveats with the few things that are specific to [Crunchy Bridge](https://www.crunchydata.com/products/crunchy-bridge): which role to load with, which port to use, and how to size the disk.

## When this guide is the right fit

Use it when you have a Microsoft SQL Server database — on-prem, Azure SQL, or AWS RDS for SQL Server — and want it on an existing Crunchy Bridge cluster. The generic [MSSQL to PostgreSQL guide](/guides/mssql/) covers source behavior in more depth. If your source is MySQL, use [MySQL to Crunchy Bridge](/guides/mysql-to-crunchy-bridge/).

## Destination prerequisites and connection details

- A Standard or Memory cluster for production. Hobby plans are not intended for it, top out at 100 GB, and have no connection pooler.
- The connection string from the cluster's dashboard. Hosts look like `p.<id>.db.postgresbridge.com`, the port is `5432`, and the default database is `postgres`.
- Two roles matter here: `postgres`, the superuser, and `application`, the role Crunchy intends your application to use.

```bash
export PGFERRY_TARGET_DSN='postgres://application:<password>@p.<id>.db.postgresbridge.com:5432/postgres?sslmode=require'
export PGFERRY_SOURCE_DSN='sqlserver://user:pass@mssql-host:1433?database=source_db'
```

- **TLS is required** and cannot be turned off. To verify the server as well, download your team's root certificate from **Team Settings** and use `?sslmode=verify-ca&sslrootcert=/path/to/root.crt`.
- **Firewall:** a new cluster allows all addresses. If you replaced the default rules, add your migration host in CIDR form (`/32` for one address) under **Networking**.
- **Use port `5432`.** Port `5431` is PgBouncer, which runs in transaction mode by default and does not keep session state.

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

### Load as the role that should own the data

pgferry creates every object as the role it connects with, so loading as `application` leaves your application owning its tables. Crunchy Bridge enables extensions through `postgres`, so create any that `pgferry plan` asks for first; pgferry skips extensions that are already installed.

If the run fails with `permission denied for database`, load as `postgres` instead and then give your application access through the cluster's **Roles** settings, or through a role you create yourself. Avoid plain `GRANT`s to `application`: Crunchy Bridge resynchronizes the roles it manages and can revert permission changes made with SQL.

### Size the disk before the load

Crunchy Bridge resizes a filling disk automatically, once usage passes 90% (or 85% with under 50 GB free). A fast load can get ahead of that, and a critically full cluster goes read-only until the resize finishes. SQL Server databases with compressed tables or columnstore indexes can grow a lot in PostgreSQL, so resize beforehand with that in mind.

### Failover and maintenance

A failover or instance resize drops open connections. Avoid scheduling one during the migration. If it interrupts the data load, run the same command again to resume; if it hits a later step, drop the schema that run created and start again.

## Step-by-step migration flow

1. Create the cluster, size its disk for the dataset, and copy the connection string.
2. Check the firewall rules, and confirm your migration host can reach SQL Server too.
3. Generate a config with `pgferry wizard` or start from the snippet above, then export both DSNs.
4. Run `pgferry plan migration.toml`, resolve every warning, and create required extensions as `postgres`.
5. Run `pgferry migrate migration.toml`. If the data load is interrupted, run the same command again to continue it. After a failure that [resume does not cover](/operations/when-resume-is-worth-it/#what-resume-covers), drop the schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
6. Recreate views, routines, triggers, and sequence defaults via [hooks](/reference/hooks/).

## Validation and cutover notes

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Verify computed columns and sequence-backed columns on the target.
- Connect as the application's own role and read and write a test row before cutover.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| `permission denied for database` | The role cannot create the schema | Load as `postgres`, then set up application access |
| Writes fail in a read-only transaction | Disk critically full | Wait for the resize, or resize manually, then run again to resume the load (if the load had finished, drop the schema that run created first) |
| Connection times out from your host | Address not covered by a firewall rule | Add it under **Networking** |
| `single_tx` fails at the start | Snapshot isolation is off and the login cannot enable it | Enable `ALLOW_SNAPSHOT_ISOLATION` on the source (see [MSSQL guide](/guides/mssql/)) |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MSSQL to PostgreSQL](/guides/mssql/) — generic SQL Server source guide
- [Configuration reference](/reference/configuration/) · [Type mapping](/reference/type-mapping/)
- [MSSQL minimal-safe example](/examples/mssql/minimal-safe/)
- [Operator tuning](/operations/operator-tuning/) · [Common failures and recovery](/operations/common-failures-and-recovery/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [MSSQL to Aiven for PostgreSQL](/guides/mssql-to-aiven-postgresql/) · [MSSQL to Supabase](/guides/mssql-to-supabase/) · [MSSQL to Neon](/guides/mssql-to-neon/) · [MSSQL to Render Postgres](/guides/mssql-to-render-postgres/)
