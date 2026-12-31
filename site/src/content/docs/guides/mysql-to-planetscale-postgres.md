---
title: MySQL to PlanetScale Postgres
description: MySQL to PlanetScale Postgres playbook — pgferry moves MySQL to PlanetScale for Postgres (not Vitess) via the direct port 5432, verify-full TLS, not PgBouncer.
---

This is an operator's playbook for a **MySQL to PlanetScale Postgres** migration — moving a MySQL database into **PlanetScale for Postgres**, PlanetScale's PostgreSQL product (generally available since September 2025), **not** PlanetScale's MySQL-compatible Vitess product.

If you searched for how to **migrate MySQL to PlanetScale Postgres** or **move MySQL to PlanetScale for Postgres**, the short version is: point `pgferry` at PlanetScale's **direct port (5432)** with `sslmode=verify-full sslrootcert=system`, not the PgBouncer pooler, and let pgferry's [MySQL type mapping](/reference/type-mapping/) handle enums, sets, and unsigned integers.

## What this guide is for

Use this guide when your source is **MySQL** and your destination is **PlanetScale for Postgres**. Two common points of confusion:

- This is **not** about PlanetScale's MySQL/Vitess product. If you are staying on MySQL, no cross-engine migration is needed. This guide is for teams deliberately moving onto PlanetScale's PostgreSQL offering.
- PlanetScale for Postgres is real PostgreSQL running on PlanetScale Metal or network-attached storage — so a MySQL → PlanetScale Postgres move is a genuine MySQL-to-PostgreSQL migration, with all the type and DDL translation that implies.

For source-side behavior that is not PlanetScale-specific, read the generic [MySQL to PostgreSQL guide](/guides/mysql/) alongside this page.

## Why use pgferry instead of generic pgloader advice

PlanetScale's Postgres import tools (`pg_dump`/`pg_restore`, WAL streaming, pgcopydb) need a Postgres source, so they do nothing for MySQL. The generic cross-engine tool is `pgloader`. With `pgferry` you get:

- MySQL enums, sets, unsigned integers, `tinyint(1)`, and zero dates as explicit, documented knobs.
- `pgferry` streams with chunked `COPY` and runs a [`plan`](/operations/how-to-read-plan-output/) preflight.
- `pgferry` creates objects as the connecting role, so you avoid the ownership/`SET ROLE` errors PlanetScale's docs warn about for non-superuser restores (their guidance to use `--no-owner --no-privileges` is a `pg_dump` concern that simply does not arise with pgferry).

## Destination prerequisites

- A PlanetScale for Postgres database and branch.
- A role created from **Connect** or **Settings → Roles**. Save its password then (passwords are prefixed `pscale_pw_`); it is not shown again. PlanetScale recommends a dedicated role rather than the default `postgres` role for ongoing app traffic.
- The default `postgres` role is `NOSUPERUSER` but has `CREATEDB`/`CREATEROLE` and can create schemas, tables, indexes, FKs, sequences, and allow-listed extensions — everything pgferry needs.

## Recommended pgferry config

```toml
schema = "app"
on_schema_exists = "error"
unlogged_tables = false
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

`resume` is left off on purpose: a rerun of a full migration currently stops at the existing schema, so it cannot continue from the checkpoint ([#329](https://github.com/Limetric/pgferry/issues/329)). `unlogged_tables = false` keeps loaded rows durable if the server restarts or fails over during the run.

`source_snapshot_mode = "single_tx"` gives one consistent read view of a live source. It copies tables one at a time; if source writes are paused, `"none"` copies them in parallel.

## PlanetScale Postgres DSN, TLS, pooling, and firewall notes

| Endpoint | Port | Use for |
| --- | --- | --- |
| Direct Postgres | `5432` | **Migrations, DDL, bulk load** |
| PgBouncer (pooler) | `6432` | App runtime |

- **Use the direct port (5432) for the migration.** PgBouncer runs in transaction mode, so session state does not persist across transactions; PlanetScale recommends the direct connection for schema changes, ETL and data streaming, and long-running transactions.
- **TLS is required.** PlanetScale documents `sslmode=verify-full` with `sslrootcert=system` (their certs chain to a public CA, so the OS trust store works — no CA file download). They also document `sslnegotiation=direct`.
- **Host shape:** `{identifier}-{region}-{instance}.horizon.psdb.cloud`. Read the exact host, port, user, and dbname from the generated connection string.
- **IP restrictions** are an opt-in, database-wide allowlist (default open) under **Settings → IP restrictions** that applies to every branch. If you enable them, add your migration host's egress IP. Private connectivity is available via AWS PrivateLink / GCP Private Service Connect.
- **Capacity:** PlanetScale advises the target have disk capacity around **150% of the source size**.

Example direct target DSN:

```bash
export PGFERRY_TARGET_DSN='postgres://postgres.<branch_id>:pscale_pw_<...>@<identifier>-<region>-1.horizon.psdb.cloud:5432/<dbname>?sslmode=verify-full&sslrootcert=system&sslnegotiation=direct'
export PGFERRY_SOURCE_DSN='user:pass@tcp(mysql-host:3306)/source_db'
```

## Source-specific caveats (MySQL)

Decide these on the MySQL side (full detail in the [MySQL guide](/guides/mysql/)):

- `enum_mode` / `set_mode` — how `ENUM`/`SET` land in PostgreSQL.
- `tinyint1_as_boolean` — only if `tinyint(1)` means boolean.
- `widen_unsigned_integers` / `add_unsigned_checks` — preserve unsigned ranges.
- `zero_date_mode` — `0000-00-00` → `NULL` or error.
- Generated columns copy as values; `FULLTEXT`, prefix, and expression indexes are reported and skipped.
- `ci_as_citext = true` needs `citext` — PlanetScale supports it, and pgferry creates it automatically when a column needs it.

## Step-by-step MySQL to PlanetScale Postgres migration flow

1. Create the PlanetScale Postgres database/branch and copy a role's **direct** (5432) connection string.
2. Pre-create any required extensions on the target (within PlanetScale's supported set).
3. Generate a config with `pgferry wizard` or start from the snippet above.
4. Export `PGFERRY_SOURCE_DSN` and `PGFERRY_TARGET_DSN`.
5. Run `pgferry plan migration.toml` and resolve every warning.
6. Run `pgferry migrate migration.toml`. If a run fails after creating the schema, drop that schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
7. Recreate views, routines, and triggers via [hooks](/reference/hooks/).

## Validation and cutover checklist

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Confirm every required extension installed (some PlanetScale extensions need elevated handling).
- Verify you connected on 5432, not 6432, throughout.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| Session-state errors | Connected via PgBouncer (6432) | Use the direct port (5432) |
| TLS handshake / cert error | Missing verify-full params | Use `sslmode=verify-full&sslrootcert=system` |
| Connection refused after enabling IP restrictions | Migration host not allow-listed | Add your egress IP to the database's IP restrictions |
| `extension ... must be installed` | Extension not pre-created/unsupported | Create supported extensions first; map type differently otherwise |
| Out of disk near the end | Target undersized | Provision ~150% of source size |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MySQL to PostgreSQL](/guides/mysql/) — generic source guide
- [Configuration reference](/reference/configuration/)
- [Type mapping](/reference/type-mapping/)
- [MySQL minimal-safe example](/examples/mysql/minimal-safe/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [MySQL to Supabase](/guides/mysql-to-supabase/) · [MySQL to Neon](/guides/mysql-to-neon/) · [MySQL to Railway Postgres](/guides/mysql-to-railway-postgres/) · [MySQL to Render Postgres](/guides/mysql-to-render-postgres/) · [MSSQL to PlanetScale Postgres](/guides/mssql-to-planetscale-postgres/) · [MySQL to Aiven for PostgreSQL](/guides/mysql-to-aiven-postgresql/) · [MySQL to Crunchy Bridge](/guides/mysql-to-crunchy-bridge/) · [MySQL to Timescale](/guides/mysql-to-timescale/)
