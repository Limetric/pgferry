---
title: MySQL to Railway Postgres
description: MySQL to Railway Postgres playbook — pgferry moves MySQL to a Railway PostgreSQL service via the public TCP proxy, TLS, and private networking.
---

This is an operator's playbook for a **MySQL to Railway Postgres** migration. It covers the Railway-specific connection details — the public TCP proxy, TLS, and private networking — that get MySQL into a [Railway](https://railway.com/) PostgreSQL service without surprises.

If you searched for how to **migrate MySQL to Railway Postgres** or **move a MySQL database to Railway**, the short version is: use Railway's **public proxy URL** (`DATABASE_PUBLIC_URL`) with `sslmode=require` from an external host, run the migration **inside Railway** for lower latency when you can, and let pgferry's [MySQL type mapping](/reference/type-mapping/) handle enums, sets, and unsigned integers.

## What this guide is for

Use this guide when you have a live MySQL database and want it on a Railway-hosted PostgreSQL service. It assumes you have added a Postgres database to a Railway project. For source-side behavior that is not Railway-specific, read the generic [MySQL to PostgreSQL guide](/guides/mysql/) alongside this page.

## Why use pgferry instead of generic pgloader advice

`pgloader` is the usual "mysql to railway postgres" suggestion. With `pgferry` you get:

- MySQL enums, sets, unsigned integers, `tinyint(1)`, and zero dates are explicit, documented knobs in `pgferry`.
- `pgferry` streams with chunked `COPY` and runs a [`plan`](/operations/how-to-read-plan-output/) preflight that surfaces skipped indexes, generated columns, and required extensions first.

## Destination prerequisites

- A Railway project with a Postgres service. Default database is `railway`, default user is `postgres`.
- The connection variables from the service's **Variables** tab. Railway's Postgres image runs as a single-tenant container, so the `postgres` role has broad privileges — `CREATE SCHEMA`, `CREATE EXTENSION` (for extensions whose binaries ship in the image), etc.
- The standard image ships the contrib modules plus pgvector, PostGIS, pgaudit, pg_cron, and pgmq (PostgreSQL 15+). Redeploy an older database if one is missing; TimescaleDB needs its own template.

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

## Railway DSN, TLS, proxy, and networking notes

Railway databases are private by default. For an external host, add **Public Access** under the Postgres service's **Settings → Networking**, which creates the TCP proxy and `DATABASE_PUBLIC_URL`. The two URLs are:

| Variable | Host shape | Use from |
| --- | --- | --- |
| `DATABASE_URL` (private) | `postgres.railway.internal:5432` | Another service in the same Railway project and environment |
| `DATABASE_PUBLIC_URL` (public) | `<name>.proxy.rlwy.net:<random-port>` | An **external** migration host |

- **From your laptop or any external host, use `DATABASE_PUBLIC_URL`.** The `.railway.internal` host is not routable outside Railway. The public proxy port is **randomly assigned** — never hardcode `5432` for the external endpoint; read it from the variable.
- **TLS:** Railway's Postgres image signs its certificate with a per-database CA. `?sslmode=require` encrypts without verifying it. `?sslmode=verify-full&sslrootcert=/path/to/root.crt` also works once you copy the database's `root.crt` from the service (`railway ssh`, then `cat /var/lib/postgresql/data/certs/root.crt`).
- **Egress:** Railway bills outbound traffic only, so loading data in through the public proxy costs little. What the database sends back, such as `validate` query results, is billed as egress.
- **Private networking:** if you run pgferry as a service **inside the same Railway project**, use `DATABASE_URL` (the internal host) — no egress charges, lower latency. The private network is dual-stack (IPv6-only in environments created before October 16, 2025); the `pgx` driver pgferry uses handles either.

Example external (public proxy) target DSN:

```bash
export PGFERRY_TARGET_DSN='postgres://postgres:<password>@<name>.proxy.rlwy.net:<proxy-port>/railway?sslmode=require'
export PGFERRY_SOURCE_DSN='user:pass@tcp(mysql-host:3306)/source_db'
```

Inside Railway (same project, no egress):

```bash
export PGFERRY_TARGET_DSN='postgres://postgres:<password>@postgres.railway.internal:5432/railway?sslmode=require'
```

The private network is isolated to one environment of your Railway project, so `sslmode=disable` also connects internally — but Railway's image serves SSL on the same port, so keep `sslmode=require` to encrypt the wire with no practical downside.

### Capacity gotcha

The Railway Postgres service is backed by a volume with a plan-dependent size cap, and WAL plus indexes built during the load consume extra space transiently. Pre-size or upgrade the volume before a large import so you do not run out mid-load.

## Source-specific caveats (MySQL)

Decide these on the MySQL side (full detail in the [MySQL guide](/guides/mysql/)):

- `enum_mode` / `set_mode` — how `ENUM`/`SET` land in PostgreSQL.
- `tinyint1_as_boolean` — only if `tinyint(1)` means boolean.
- `widen_unsigned_integers` / `add_unsigned_checks` — preserve unsigned ranges.
- `zero_date_mode` — `0000-00-00` → `NULL` or error.
- Generated columns copy as values; `FULLTEXT`, prefix, and expression indexes are reported and skipped.
- `ci_as_citext = true` needs the `citext` extension (present in Railway's image, and pgferry creates it automatically when a column needs it).

## Step-by-step MySQL to Railway Postgres migration flow

1. Add Postgres to your Railway project, enable **Public Access**, and copy `DATABASE_PUBLIC_URL` (or use the internal URL if running inside Railway).
2. Confirm the volume is large enough for the dataset plus index/WAL overhead.
3. Generate a config with `pgferry wizard` or start from the snippet above.
4. Export `PGFERRY_SOURCE_DSN` and `PGFERRY_TARGET_DSN`.
5. Run `pgferry plan migration.toml` and resolve every warning.
6. Run `pgferry migrate migration.toml`. If a run fails after creating the schema, drop that schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
7. Recreate views, routines, and triggers via [hooks](/reference/hooks/).

## Validation and cutover checklist

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Confirm required extensions exist.
- Verify the volume has headroom after the load.
- Spot-check enum/set and `tinyint(1)` columns.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| `could not translate host name "postgres.railway.internal"` | Used the private host from outside Railway | Use `DATABASE_PUBLIC_URL` |
| TLS / certificate verification error | `verify-full` without the database's `root.crt` | Set `sslrootcert`, or use `sslmode=require` |
| Connection refused on `:5432` externally | Hardcoded port instead of proxy port | Use the random proxy port from `DATABASE_PUBLIC_URL` |
| `No space left on device` mid-load | Volume too small for data + indexes | Pre-size/upgrade the volume |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MySQL to PostgreSQL](/guides/mysql/) — generic source guide
- [Configuration reference](/reference/configuration/)
- [Type mapping](/reference/type-mapping/)
- [MySQL minimal-safe example](/examples/mysql/minimal-safe/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [MySQL to Supabase](/guides/mysql-to-supabase/) · [MySQL to Neon](/guides/mysql-to-neon/) · [MySQL to Render Postgres](/guides/mysql-to-render-postgres/) · [MySQL to PlanetScale Postgres](/guides/mysql-to-planetscale-postgres/) · [MySQL to Aiven for PostgreSQL](/guides/mysql-to-aiven-postgresql/) · [MySQL to Crunchy Bridge](/guides/mysql-to-crunchy-bridge/) · [MySQL to Timescale](/guides/mysql-to-timescale/)
