---
title: Azure SQL to Supabase
description: Azure SQL to Supabase migration playbook — pgferry moves Azure SQL Database to Supabase Postgres via firewall rules, encrypt=true TLS, and snapshot isolation.
---

This is an operator's playbook for an **Azure SQL to Supabase** migration. It covers the Azure SQL Database side — server-level firewall rules, mandatory encryption, and the snapshot-isolation setting `single_tx` relies on — together with the Supabase connection and timeout setup that land [Azure SQL Database](https://learn.microsoft.com/en-us/azure/azure-sql/database/) on [Supabase](https://supabase.com/) PostgreSQL without the dead ends.

If you searched for how to **migrate Azure SQL to Supabase** or move **Azure SQL Database to Supabase Postgres**, the short version is: open the Azure server firewall to your migration host, connect with `encrypt=true`, use `single_tx` for a consistent read, point `pgferry` at Supabase's session pooler, and raise the `postgres` role statement timeout for the load.

## What this guide is for

Use this guide when your source is **Azure SQL Database** (the managed PaaS offering on `*.database.windows.net`) and your destination is Supabase Postgres. Azure SQL Database is SQL Server's T-SQL engine, so this is a real cross-engine SQL Server → PostgreSQL migration. For source-side type behavior that is not Azure-specific, read the generic [MSSQL to PostgreSQL guide](/guides/mssql/) alongside this page. If you have a Supabase project already, you are ready to start.

## Why use pgferry instead of generic pgloader advice

Most `pgloader` tutorials assume MySQL, so generic advice for SQL Server sources is thin. `pgferry` is built for this pair:

- It introspects Azure SQL through `sys.*` catalog views and applies SQL Server-specific conversions (UUID byte reordering, `datetime2`/`time` scale clamping, `money` → `numeric`).
- It streams rows from SQL Server straight into PostgreSQL with chunked `COPY`, with no intermediate dump files.
- `pgferry plan` reports computed columns, skipped non-B-tree/filtered indexes, temporal tables, and `NEXT VALUE FOR` defaults *before* PostgreSQL is touched. See [how to read plan output](/operations/how-to-read-plan-output/).
- It creates objects as the connecting role, sidestepping the ownership/`SET ROLE` errors a `pg_dump`-style restore hits against Supabase's non-superuser role.

## Destination prerequisites

- A Supabase project (note its **project ref**) and the database password (reset it under **Database → Settings** if you never saved it).
- Decide the target schema. Azure SQL commonly uses `dbo`; pgferry can create and own any PostgreSQL schema name.
- The Supabase `postgres` role is **not a superuser** but can create schemas, tables, indexes, FKs, sequences, and allow-listed extensions — everything pgferry needs.

## Recommended pgferry config

```toml
schema = "app"
on_schema_exists = "error"
unlogged_tables = false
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

`resume` is left off on purpose: a rerun of a full migration currently stops at the existing schema, so it cannot continue from the checkpoint ([#329](https://github.com/Limetric/pgferry/issues/329)). `unlogged_tables = false` keeps loaded rows durable if the server restarts or fails over during the run.

`source_snapshot_mode = "single_tx"` uses SQL Server `SNAPSHOT` isolation — see the snapshot isolation note below. It copies tables one at a time; if source writes are paused, `"none"` copies them in parallel.

## Azure SQL source connection, TLS, and firewall notes

Azure SQL Database is reached on `<server>.database.windows.net:1433`. pgferry uses the `go-mssqldb` driver, so the source DSN is a `sqlserver://` URL:

```bash
export PGFERRY_SOURCE_DSN='sqlserver://<user>:<password>@<server>.database.windows.net:1433?database=<db>&encrypt=true'
```

- **Encryption is mandatory.** Azure SQL refuses unencrypted connections — keep `encrypt=true`. Azure presents a certificate that chains to a public CA, so you do **not** need `TrustServerCertificate=true`; leaving it off gives you real verification.
- **Server-level firewall.** Azure SQL blocks all client IPs by default. In the portal under **Networking → Firewall rules** , add a server-level rule for your migration host's **public** IP before starting. Once you can connect to `master`, further rules can be added with `sp_set_firewall_rule`. The "Allow Azure services and resources to access this server" toggle (the `0.0.0.0` rule) only helps if you run pgferry from inside Azure.
- **Login form.** The `sqlserver://` URL takes the bare login as the username. Some SQL Server tools want the `<login>@<server>` form instead — that is a tool quirk, not something the `go-mssqldb` URL needs.
- **Read scale-out.** If your tier offers a read-only replica (`ApplicationIntent=ReadOnly`), point the migration there to keep load off the primary.

### Snapshot isolation

`single_tx` reads everything in one `SNAPSHOT`-isolation transaction. Azure SQL Database enables both `READ_COMMITTED_SNAPSHOT` and `ALLOW_SNAPSHOT_ISOLATION` by default, so it normally works with a read-only login as-is. To check:

```sql
SELECT name, snapshot_isolation_state_desc FROM sys.databases WHERE name = DB_NAME();
```

If someone has turned it off, run `ALTER DATABASE [<db>] SET ALLOW_SNAPSHOT_ISOLATION ON;` with a login that can alter the database. (See the [MSSQL guide](/guides/mssql/) for the full behavior.)

## Supabase DSN, TLS, pooling, and firewall notes

These are the three connection types that matter here; paid plans also have a transaction-mode dedicated pooler, which is no use for a migration either. Database name is always `postgres`.

| Type | Host | Port | Username |
| --- | --- | --- | --- |
| Direct | `db.<ref>.supabase.co` | `5432` | `postgres` |
| Session pooler (Supavisor) | `aws-<n>-<region>.pooler.supabase.com` | `5432` | `postgres.<ref>` |
| Transaction pooler (Supavisor) | `aws-<n>-<region>.pooler.supabase.com` | `6543` | `postgres.<ref>` |

- **Use the session pooler (5432) or the direct connection.** Both keep prepared statements and session state that pgferry's `COPY` and DDL pipeline need.
- **Never use the transaction pooler (6543) for a migration** — transaction mode disables prepared statements and drops session settings.
- **IPv4-only host?** The direct connection is IPv6-only without the paid IPv4 add-on; the **session pooler is IPv4-native**, so prefer it. Copy the exact host from the dashboard **Connect** dialog.
- **TLS:** use `?sslmode=require`, or `sslmode=verify-full&sslrootcert=...` with the CA cert from **Database → Settings → SSL Configuration**.

Example session-pooler target DSN:

```bash
export PGFERRY_TARGET_DSN='postgresql://postgres.<ref>:<password>@aws-<n>-<region>.pooler.supabase.com:5432/postgres?sslmode=require'
```

### Statement timeout — the most common Supabase migration failure

Supabase caps the `postgres` role at a **2-minute statement timeout** by default. A large `COPY` chunk or index build dies with `canceling statement due to statement timeout`. Disable it for the load, then restore:

```sql
alter role postgres set statement_timeout = '0';   -- before
alter role postgres reset statement_timeout;        -- after cutover
```

Reconnect for it to take effect.

## Source-specific caveats (Azure SQL / SQL Server)

These come from the SQL Server side (full detail in the [MSSQL guide](/guides/mssql/)):

- Choose the right `source_schema` instead of relying on `dbo` blindly.
- Decide `datetime_as_timestamptz`; `datetime` and `datetime2` carry no zone, so keeping it `false` (→ `timestamp`) is usually correct.
- `datetime2`/`time` fractional precision is clamped to PostgreSQL's max scale of **6** (SQL Server allows 7).
- `uniqueidentifier` values are byte-reordered into standard UUID order.
- Computed (and persisted computed) columns are materialized as values and reported for manual recreation — Azure schemas lean on these heavily.
- Non-B-tree indexes (columnstore, hash, XML, spatial) and filtered indexes are skipped with warnings.
- `NEXT VALUE FOR` sequence defaults, system-versioned temporal tables, and `sql_variant` columns produce semantic warnings — recreate via [hooks](/reference/hooks/) or manual DDL.

## Step-by-step Azure SQL to Supabase migration flow

1. Add your migration host's IP to the Azure server firewall and confirm `encrypt=true` connects.
2. Confirm snapshot isolation is still on (the Azure SQL default) so `single_tx` works.
3. Create the Supabase project and copy the session-pooler connection string; `alter role postgres set statement_timeout = '0';`.
4. Generate a config with `pgferry wizard` or start from the snippet above; export `PGFERRY_SOURCE_DSN` and `PGFERRY_TARGET_DSN`.
5. Run `pgferry plan migration.toml` and resolve every warning (computed columns, skipped indexes, sequence defaults, temporal tables).
6. Run `pgferry migrate migration.toml`. If a run fails after creating the schema, drop that schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
7. Recreate views, routines, triggers, and `NEXT VALUE FOR` defaults via [hooks](/reference/hooks/).

## Validation and cutover checklist

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Verify computed columns and sequence-backed columns behave correctly on the target.
- Confirm required extensions are enabled in **Database → Extensions**.
- Restore the `postgres` role `statement_timeout`.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| `Cannot open server ... requested by the login` | Migration host IP not in the Azure firewall | Add a server-level firewall rule for your IP |
| TLS / login fails on connect | `encrypt` not set | Use `encrypt=true` in the `sqlserver://` DSN |
| `single_tx` fails / snapshot isolation error | `ALLOW_SNAPSHOT_ISOLATION` is off | `ALTER DATABASE [<db>] SET ALLOW_SNAPSHOT_ISOLATION ON` |
| `canceling statement due to statement timeout` | Supabase 2-min role timeout | `alter role postgres set statement_timeout = '0'` |
| `prepared statement ... does not exist` | Connected via transaction pooler (6543) | Use session pooler (5432) or direct |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MSSQL to PostgreSQL](/guides/mssql/) — generic SQL Server source guide
- [Configuration reference](/reference/configuration/)
- [Type mapping](/reference/type-mapping/)
- [MSSQL minimal-safe example](/examples/mssql/minimal-safe/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [Azure SQL to Neon](/guides/azure-sql-to-neon/) · [MSSQL to Supabase](/guides/mssql-to-supabase/) · [MSSQL to Neon](/guides/mssql-to-neon/) · [MSSQL to PlanetScale Postgres](/guides/mssql-to-planetscale-postgres/)
