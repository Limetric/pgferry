---
title: MySQL to Neon
description: MySQL to Neon migration playbook — pgferry moves MySQL to Neon serverless Postgres via the direct (unpooled) endpoint, mandatory TLS, and scale-to-zero.
---

This is an operator's playbook for a **MySQL to Neon** migration. It covers the Neon-specific endpoint, scale-to-zero, and TLS details that get MySQL into [Neon](https://neon.com/)'s serverless PostgreSQL — the parts generic import tutorials quietly skip.

If you searched for how to **migrate MySQL to Neon** or **move a MySQL database to Neon Postgres**, the short version is: point `pgferry` at the **unpooled (direct)** Neon endpoint, disable scale-to-zero for the load, and let the [MySQL type mapping](/reference/type-mapping/) handle enums, sets, and unsigned integers.

## What this guide is for

Use this guide when you have a live MySQL database (self-hosted, RDS, Aurora MySQL, Cloud SQL, PlanetScale MySQL, etc.) and want it on Neon Postgres. It assumes you have a Neon project and branch. For source-side behavior that is not Neon-specific, read the generic [MySQL to PostgreSQL guide](/guides/mysql/) alongside this page.

## Why use pgferry instead of generic pgloader advice

The usual "mysql to neon" advice is `pgloader`. With `pgferry` you get:

- MySQL enums, sets, unsigned integers, `tinyint(1)`, and zero dates are explicit, documented knobs in `pgferry`.
- `pgferry` streams with chunked `COPY` and runs a [`plan`](/operations/how-to-read-plan-output/) preflight that surfaces skipped indexes, generated columns, and required extensions before PostgreSQL is touched.
- `pgferry` creates objects as the connecting role, avoiding the ownership/`SET ROLE` errors that `pg_dump`/`pg_restore` hit against Neon's non-superuser role.

## Destination prerequisites

- A Neon project and branch. Note the default database (`neondb`) and the owner role (`neondb_owner` by default), or create your own.
- The connection string from the Neon console (**Connect** button), which gives you both pooled and direct host forms.
- Neon's owner role is a member of `neon_superuser` — **not a true superuser**, but it can create databases, schemas, tables, indexes, FKs, sequences, and allow-listed extensions. That is everything pgferry needs.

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

Use `source_snapshot_mode = "single_tx"` for one consistent read view on a live MySQL source. It copies tables one at a time; if source writes are paused, `"none"` copies them in parallel.

## Neon DSN, TLS, pooling, and firewall notes

Neon endpoints differ only by a `-pooler` suffix on the endpoint ID:

| Endpoint | Host shape | Use for |
| --- | --- | --- |
| Direct (unpooled) | `ep-<id>.<region>.aws.neon.tech` | **Migrations, DDL, bulk load** |
| Pooled | `ep-<id>-pooler.<region>.aws.neon.tech` | App runtime / many short connections |

- **Use the direct (unpooled) endpoint for the migration.** The pooled endpoint is PgBouncer in transaction mode and does not keep session state between transactions. Neon's own import guidance says to avoid the pooled string for bulk load. The direct endpoint's connection count scales with compute size, which is far more than pgferry needs.
- **TLS is mandatory.** Neon rejects non-TLS connections. Use `?sslmode=require` at minimum; `sslmode=verify-full` is better and works against the system trust store (Neon uses a public CA). Neon's console strings also add `channel_binding=require`, which the Go/`pgx` driver pgferry uses supports.
- **IP Allow** is available only on the Scale plan and is open by default. If you have it enabled, add your migration host's egress IP/CIDR before starting.

Example direct-endpoint target DSN:

```bash
export PGFERRY_TARGET_DSN='postgresql://neondb_owner:<password>@ep-<id>.<region>.aws.neon.tech/neondb?sslmode=require'
export PGFERRY_SOURCE_DSN='user:pass@tcp(mysql-host:3306)/source_db'
```

### Scale-to-zero — the Neon-specific gotcha

Neon computes suspend after 5 minutes of inactivity by default. **On a paid plan, disable scale-to-zero for the migration window** (select the branch, then **Postgres database → Computes → Edit**) and re-enable it afterwards. The Free plan cannot disable it. For large datasets, also bump the compute size — more RAM means more `max_connections` and more local disk for index builds.

Neon's `idle_in_transaction_session_timeout` defaults to 5 minutes; keep transactions moving so an idle gap does not terminate one mid-migration.

## Source-specific caveats (MySQL)

Decide these on the MySQL side; they are not Neon-specific:

- `enum_mode` / `set_mode` — how `ENUM` and `SET` land in PostgreSQL.
- `tinyint1_as_boolean` — only if `tinyint(1)` truly means boolean.
- `widen_unsigned_integers` / `add_unsigned_checks` — preserve unsigned ranges.
- `zero_date_mode` — `0000-00-00` → `NULL` or error.
- Generated columns copy as values, not expressions.
- `FULLTEXT`, prefix, and expression indexes are reported and skipped.
- For `_ci` collations, `ci_as_citext = true` needs the `citext` extension — pgferry creates it automatically when a column needs it, and Neon supports it.

See the [MySQL guide](/guides/mysql/) and [type mapping](/reference/type-mapping/) for the complete picture.

## Step-by-step MySQL to Neon migration flow

1. Create the Neon project/branch and copy the **direct** connection string (no `-pooler`).
2. Disable scale-to-zero for the target branch if your plan allows it and, for large data, raise the compute size.
3. Generate a config with `pgferry wizard` or start from the snippet above.
4. Export `PGFERRY_SOURCE_DSN` and `PGFERRY_TARGET_DSN`.
5. Run `pgferry plan migration.toml` and resolve every warning.
6. Run `pgferry migrate migration.toml`. If a run fails after creating the schema, drop that schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
7. Recreate views, routines, and triggers via [hooks](/reference/hooks/).

## Validation and cutover checklist

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Confirm required extensions exist (`CREATE EXTENSION` for anything `plan` flagged).
- Re-enable scale-to-zero and restore the compute size if you changed it.
- Spot-check enum/set and `tinyint(1)` columns.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| Session or prepared-statement errors | Connected via the `-pooler` endpoint | Use the direct (unpooled) endpoint |
| Connection refused / SSL required | Missing TLS | Append `?sslmode=require` |
| Compute suspended mid-load | Scale-to-zero fired during a quiet gap | Disable scale-to-zero for the migration window |
| `extension "..." is not available` | Extension not in Neon's supported set | Map the type differently or recreate manually |
| Slow index builds / OOM | Compute too small | Raise the compute size for the load |

See [common failures and recovery](/operations/common-failures-and-recovery/) for the general catalog.

## Related

- [MySQL to PostgreSQL](/guides/mysql/) — generic source guide
- [Configuration reference](/reference/configuration/)
- [Type mapping](/reference/type-mapping/)
- [MySQL minimal-safe example](/examples/mysql/minimal-safe/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [MySQL to Supabase](/guides/mysql-to-supabase/) · [MySQL to Railway Postgres](/guides/mysql-to-railway-postgres/) · [MySQL to Render Postgres](/guides/mysql-to-render-postgres/) · [MySQL to PlanetScale Postgres](/guides/mysql-to-planetscale-postgres/) · [MSSQL to Neon](/guides/mssql-to-neon/) · [MySQL to Aiven for PostgreSQL](/guides/mysql-to-aiven-postgresql/) · [MySQL to Crunchy Bridge](/guides/mysql-to-crunchy-bridge/) · [MySQL to Timescale](/guides/mysql-to-timescale/)
