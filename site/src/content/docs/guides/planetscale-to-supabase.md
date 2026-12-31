---
title: PlanetScale to Supabase
description: PlanetScale to Supabase playbook — pgferry moves a PlanetScale MySQL/Vitess DB to Supabase Postgres via tls=true, Vitess snapshot caveats, and session pooling.
---

This is an operator's playbook for a **PlanetScale to Supabase** migration — moving a **PlanetScale (MySQL/Vitess) database** into [Supabase](https://supabase.com/) PostgreSQL with `pgferry`. PlanetScale's classic product is MySQL on Vitess, so this is a cross-engine MySQL → PostgreSQL migration, with one twist: Vitess imposes connection and transaction constraints that plain self-hosted MySQL does not.

If you searched for how to **migrate PlanetScale to Supabase** or move **PlanetScale MySQL to Supabase Postgres**, the short version is: connect to PlanetScale over TLS (`tls=true`), stop writes for the load (Vitess limits rule out a long consistent snapshot), point `pgferry` at Supabase's session pooler, and raise the `postgres` role statement timeout for the load.

## What this guide is for

Use this guide when your source is a **PlanetScale MySQL/Vitess** database and your destination is Supabase Postgres. This page is **not** about [PlanetScale for Postgres](/guides/mysql-to-planetscale-postgres/) (their newer PostgreSQL product) — here PlanetScale is the *source* and Supabase is the *destination*. For source-side type behavior that is not PlanetScale-specific (enums, sets, unsigned integers, zero dates), read the generic [MySQL to PostgreSQL guide](/guides/mysql/) alongside this page.

## Why use pgferry instead of generic pgloader advice

Much "planetscale to postgres" advice points at `pgloader`. With `pgferry` you get:

- `pgloader` has no resume; with `resume = true`, `pgferry` continues an interrupted data load.
- MySQL enums, sets, unsigned integers, `tinyint(1)`, and zero dates are explicit, documented knobs in `pgferry`.
- `pgferry` streams with chunked `COPY` and runs a [`plan`](/operations/how-to-read-plan-output/) preflight that surfaces skipped indexes, generated columns, and required extensions before PostgreSQL is touched.
- `pgferry` creates objects as the connecting role, avoiding the ownership/`SET ROLE` errors `pg_dump`/`pg_restore` hit against Supabase's non-superuser role.

## Destination prerequisites

- A Supabase project (note its **project ref**) and the database password (reset it under **Database → Settings** if you never saved it).
- Decide the target schema. Supabase uses `public` by default; pgferry can create and own a dedicated schema instead.
- The Supabase `postgres` role is **not a superuser** but can create schemas, tables, indexes, FKs, sequences, and allow-listed extensions — everything pgferry needs.

## Recommended pgferry config

```toml
schema = "app"
on_schema_exists = "error"
unlogged_tables = false
resume = true
validation = "row_count"
chunk_size = 100000
source_snapshot_mode = "none"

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

`resume = true` requires `unlogged_tables = false` (see the [configuration reference](/reference/configuration/#important-incompatibilities)). On a Vitess source, read the snapshot strategy below before changing `source_snapshot_mode`.

## PlanetScale source connection, TLS, and Vitess constraints

PlanetScale connection credentials come from the database's **Connect** dialog; passwords are prefixed `pscale_pw_`, and the host is typically `aws.connect.psdb.cloud` or `gcp.connect.psdb.cloud`. pgferry uses the `go-sql-driver/mysql` driver, so the source DSN is:

```bash
export PGFERRY_SOURCE_DSN='<user>:pscale_pw_<...>@tcp(aws.connect.psdb.cloud:3306)/<db>?tls=true'
```

- **TLS is mandatory.** PlanetScale rejects unencrypted connections (`client must use SSL/TLS`). Use `?tls=true` — PlanetScale's certificate chains to a public CA, so the driver verifies against the system trust store with no CA file to download.
- **Vitess is not plain MySQL.** PlanetScale runs MySQL behind Vitess (VTGate). Two consequences for a migration source:
  - Stored procedures, functions, triggers, and events are unsupported, and **foreign keys** were unsupported for most of PlanetScale's history (they require opt-in on recent versions). Your schema may have *no* FKs to migrate — that is expected, not a pgferry omission.
  - PlanetScale caps a query at 100,000 returned rows and 64 MiB of results, and a transaction at 20 seconds ([system limits](https://planetscale.com/docs/vitess/troubleshooting/system-limits)).
- **Snapshot strategy.** Use `source_snapshot_mode = "none"` and pause writes for a consistent copy. `single_tx` only works if the whole copy finishes within the 20-second transaction limit.
- **Chunking and the row cap.** pgferry reads a table with a single-column integer primary key, other than `bigint unsigned`, in ranges of `chunk_size` keys, so the default `100000` stays within the row cap; lower it if wide rows exceed 64 MiB. A key range spanning more than a million chunks (100 billion keys at the default) is split into wider ranges, with a warning, and those can exceed the cap. Any other table, including one keyed on `bigint unsigned`, is read with one query, which fails above either limit. PlanetScale's `OLAP` workload mode lifts these limits and can be set by appending `&workload=%27olap%27` to the source DSN. PlanetScale advises against it and pgferry is not tested against it, so rehearse first.
- **Keeping load off production.** A plain development branch copies the schema only. To read from a copy, use Data Branching or restore a backup into a branch; it holds data as of that backup and is billed.
- **IP restrictions** are an opt-in PlanetScale feature (default open). If you have enabled them, add your migration host's egress IP.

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

## Source-specific caveats (MySQL family)

PlanetScale is MySQL, so the MySQL decisions apply — decide them deliberately (full detail in the [MySQL guide](/guides/mysql/)):

- `enum_mode` / `set_mode` — how `ENUM` and `SET` columns land in PostgreSQL.
- `tinyint1_as_boolean` — only if `tinyint(1)` truly means boolean in your data.
- `widen_unsigned_integers` / `add_unsigned_checks` — preserve unsigned ranges.
- `zero_date_mode` — convert `0000-00-00` to `NULL` or error.
- Generated columns copy as values; `FULLTEXT`, prefix, and expression indexes are reported and skipped.
- `ci_as_citext = true` needs the `citext` extension (pgferry creates it automatically when a column needs it).

## Step-by-step PlanetScale to Supabase migration flow

1. Copy a PlanetScale connection string (`pscale_pw_` password) and confirm `tls=true` connects.
2. Plan a write pause, and check for large tables that are not chunked: those without a single-column integer primary key, and those keyed on `bigint unsigned`.
3. Create the Supabase project, copy the session-pooler string, and `alter role postgres set statement_timeout = '0';`.
4. Generate a config with `pgferry wizard` or start from the snippet above; export `PGFERRY_SOURCE_DSN` and `PGFERRY_TARGET_DSN`.
5. Run `pgferry plan migration.toml` and resolve every warning (skipped indexes, generated columns, required extensions).
6. Run `pgferry migrate migration.toml`. If the data load is interrupted, rerun the same command — `resume = true` [continues it](/operations/when-resume-is-worth-it/#what-resume-covers).
7. Recreate views and triggers via [hooks](/reference/hooks/) (PlanetScale supports no stored procedures or triggers, so there are none to port).

## Validation and cutover checklist

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Confirm Supabase **Database → Extensions** has every extension your schema needs.
- Spot-check enum/set columns and any `tinyint(1)` columns for the mapping you chose.
- Restore the `postgres` role `statement_timeout`.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| `client must use SSL/TLS` on the source | Missing TLS on the PlanetScale DSN | Append `?tls=true` |
| Source query or transaction killed, or result too large | Vitess limits (20 s transaction, 100,000 rows, 64 MiB) | Use `source_snapshot_mode = "none"`, lower `chunk_size`, or see the OLAP note above |
| No foreign keys appear on the target | PlanetScale schema had none (Vitess default) | Expected; add FKs on PostgreSQL via hooks if desired |
| `canceling statement due to statement timeout` | Supabase 2-min role timeout | `alter role postgres set statement_timeout = '0'` |
| `prepared statement ... does not exist` | Connected via transaction pooler (6543) | Use session pooler (5432) or direct |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MySQL to PostgreSQL](/guides/mysql/) — generic MySQL source guide
- [Configuration reference](/reference/configuration/)
- [Type mapping](/reference/type-mapping/)
- [MySQL minimal-safe example](/examples/mysql/minimal-safe/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [PlanetScale to Neon](/guides/planetscale-to-neon/) · [MySQL to Supabase](/guides/mysql-to-supabase/) · [AWS RDS MySQL to Supabase](/guides/aws-rds-mysql-to-supabase/) · [Cloud SQL for MySQL to Supabase](/guides/cloud-sql-mysql-to-supabase/)
