---
title: AWS RDS MySQL to Neon
description: AWS RDS MySQL to Neon migration playbook — pgferry moves RDS or Aurora MySQL to Neon serverless Postgres via security groups, RDS CA TLS, and scale-to-zero.
---

This is an operator's playbook for an **AWS RDS MySQL to Neon** migration. It covers the RDS side — security-group access, the Amazon RDS certificate authority, and reading from a replica — together with the Neon endpoint and scale-to-zero details that carry [Amazon RDS for MySQL](https://aws.amazon.com/rds/mysql/) (or Aurora MySQL) into [Neon](https://neon.com/)'s serverless PostgreSQL in one piece.

If you searched for how to **migrate RDS MySQL to Neon** or move **AWS RDS MySQL to Neon Postgres**, the short version is: open the RDS security group to your migration host, connect with TLS, optionally read from an RDS read replica, point `pgferry` at Neon's **unpooled (direct)** endpoint, and disable scale-to-zero for the load.

## What this guide is for

Use this guide when your source is **Amazon RDS for MySQL** or **Aurora MySQL** and your destination is Neon Postgres. RDS MySQL is standard MySQL with AWS-managed access and TLS, so the type behavior is identical to self-hosted MySQL — read the generic [MySQL to PostgreSQL guide](/guides/mysql/) for that. This page focuses on the AWS access and TLS specifics. It assumes you have a Neon project and branch.

## Why use pgferry instead of generic pgloader advice

Many "rds mysql to postgres" walkthroughs reach for `pgloader`. With `pgferry` you get:

- MySQL enums, sets, unsigned integers, `tinyint(1)` booleans, and zero dates need deliberate decisions; `pgferry` exposes each as an explicit, documented knob.
- `pgferry` streams with chunked `COPY` and runs a [`plan`](/operations/how-to-read-plan-output/) preflight surfacing skipped indexes, generated columns, and required extensions first.
- `pgferry` creates objects as the connecting role, avoiding the ownership/`SET ROLE` errors `pg_dump`/`pg_restore` hit against Neon's non-superuser role.

## Destination prerequisites

- A Neon project and branch. Note the default database (`neondb`) and owner role (`neondb_owner`), or create your own.
- The connection string from the Neon console (**Connect**), which gives both pooled and direct host forms.
- Neon's owner role is a member of `neon_superuser` — not a true superuser, but it can create schemas, tables, indexes, FKs, sequences, and allow-listed extensions. That covers pgferry's needs.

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

`source_snapshot_mode = "single_tx"` gives one consistent read view while the RDS source stays live. It copies tables one at a time; if source writes are paused, `"none"` copies them in parallel.

## AWS RDS source access, TLS, and replica notes

RDS MySQL is reached on `<id>.<account-id>.<region>.rds.amazonaws.com:3306` (copy the endpoint from **Connectivity & security**). pgferry uses the `go-sql-driver/mysql` driver, so the source DSN is:

```bash
export PGFERRY_SOURCE_DSN='<user>:<password>@tcp(<id>.<account-id>.<region>.rds.amazonaws.com:3306)/<db>?tls=skip-verify'
```

- **Network access.** To reach RDS from an external migration host, the instance must be **publicly accessible** *and* the attached **security group** must allow inbound TCP `3306` from your migration host's IP/CIDR. The cleanest path is to run pgferry on an EC2 instance in the same VPC and allow that instance's security group — no public exposure, lower latency.
- **TLS.** RDS for MySQL 9.7 and Aurora MySQL 8.4 require TLS by default; earlier versions also accept unencrypted connections. The server certificate is signed by the **Amazon RDS CA** (e.g. `rds-ca-rsa2048-g1`), which is not in the OS trust store. With a plain DSN, `tls=skip-verify` encrypts the connection in transit (full chain verification would require registering the downloaded RDS CA bundle, which a bare DSN can't do). To force encryption on an earlier version, set `require_secure_transport=ON` in the DB parameter group (Aurora: the DB cluster parameter group).
- **Read from a replica.** For a large or busy database, create an **RDS read replica** and point the source DSN at the replica's endpoint so the migration's reads don't load the primary. Quiesce writes or accept the replica's snapshot point for consistency.
- **Aurora MySQL.** Use the cluster **reader endpoint** for the same effect; it only offloads the writer if the cluster has at least one Aurora Replica.

## Neon DSN, TLS, pooling, and firewall notes

Neon endpoints differ only by a `-pooler` suffix:

| Endpoint | Host shape | Use for |
| --- | --- | --- |
| Direct (unpooled) | `ep-<id>.<region>.aws.neon.tech` | **Migrations, DDL, bulk load** |
| Pooled | `ep-<id>-pooler.<region>.aws.neon.tech` | App runtime |

- **Use the direct (unpooled) endpoint.** The pooled endpoint is PgBouncer in transaction mode and does not keep session state between transactions.
- **TLS is mandatory.** Neon rejects non-TLS connections. Use `?sslmode=require` at minimum; `verify-full` works against the system trust store. Neon's console strings also include `channel_binding=require`, supported by the `pgx` driver pgferry uses.
- **IP Allow** is available only on the Scale plan and is open by default. If enabled, add your migration host's egress IP/CIDR first. (If you run pgferry on EC2, that is the egress IP to allow.)

Example direct-endpoint target DSN:

```bash
export PGFERRY_TARGET_DSN='postgresql://neondb_owner:<password>@ep-<id>.<region>.aws.neon.tech/neondb?sslmode=require'
```

### Scale-to-zero — the Neon-specific gotcha

Neon computes suspend after 5 minutes of inactivity by default. **On a paid plan, disable scale-to-zero for the migration window** (select the branch, then **Postgres database → Computes → Edit**) and re-enable it afterwards. The Free plan cannot disable it. For large datasets, raise the compute size for more `max_connections` and index-build headroom. Keep transactions moving so the 5-minute `idle_in_transaction_session_timeout` does not terminate one mid-load. (Co-locating the Neon project in the same AWS region as the RDS source keeps transfer fast and cheap.)

## Source-specific caveats (MySQL family)

RDS MySQL is standard MySQL — decide these deliberately (full detail in the [MySQL guide](/guides/mysql/)):

- `enum_mode` / `set_mode` — how `ENUM` and `SET` columns land in PostgreSQL.
- `tinyint1_as_boolean` — only if `tinyint(1)` truly means boolean in your data.
- `widen_unsigned_integers` / `add_unsigned_checks` — preserve unsigned ranges.
- `zero_date_mode` — convert `0000-00-00` to `NULL` or error.
- Generated columns copy as values; `FULLTEXT`, prefix, and expression indexes are reported and skipped.
- `ci_as_citext = true` needs the `citext` extension — pgferry creates it automatically when a column needs it, and Neon supports it.

## Step-by-step AWS RDS MySQL to Neon migration flow

1. Add your migration host to the RDS security group inbound rules and confirm a TLS connection works.
2. (Optional) Create a read replica and point the source DSN at it.
3. Create the Neon project/branch, copy the **direct** connection string, and disable scale-to-zero if your plan allows it (raise the compute size for large data).
4. Generate a config with `pgferry wizard` or start from the snippet above; export `PGFERRY_SOURCE_DSN` and `PGFERRY_TARGET_DSN`.
5. Run `pgferry plan migration.toml` and resolve every warning (skipped indexes, generated columns, required extensions).
6. Run `pgferry migrate migration.toml`. If a run fails after creating the schema, drop that schema before running again. Only drop a schema that a pgferry run created: if the first run stopped because `app` already existed, it holds something else, so set a different `schema`.
7. Recreate views, routines, and triggers via [hooks](/reference/hooks/).

## Validation and cutover checklist

- pgferry copies what it reads and does not replicate later changes. Stop writes to the source before the final run, and keep them stopped until the application uses the new database.
- `pgferry validate migration.toml` re-runs validation without redoing DDL or `COPY`.
- Confirm required extensions exist (`CREATE EXTENSION` for anything `plan` flagged).
- Spot-check enum/set columns and any `tinyint(1)` columns for the mapping you chose.
- Re-enable scale-to-zero and restore the compute size if you changed it.
- Walk the [cutover checklist](/operations/cutover-checklist/) and [first production migration checklist](/operations/first-production-migration-checklist/).

## Common failures for this provider pair

| Symptom | Cause | Fix |
| --- | --- | --- |
| Connection times out to the RDS endpoint | Security group / public accessibility blocks your IP | Allow inbound `3306` from your host, or run inside the VPC |
| TLS handshake / cert verification error | RDS CA not in the system trust store | Use `tls=skip-verify` (or register the RDS CA bundle) |
| Session or prepared-statement errors | Connected via the Neon `-pooler` endpoint | Use the direct (unpooled) endpoint |
| Compute suspended mid-load | Scale-to-zero fired during a quiet gap | Disable scale-to-zero for the load |
| Stale rows on the target | Read replica lag during the snapshot | Quiesce writes or migrate from the primary |

See [common failures and recovery](/operations/common-failures-and-recovery/).

## Related

- [MySQL to PostgreSQL](/guides/mysql/) — generic MySQL source guide
- [Configuration reference](/reference/configuration/)
- [Type mapping](/reference/type-mapping/)
- [MySQL minimal-safe example](/examples/mysql/minimal-safe/)
- [Cutover checklist](/operations/cutover-checklist/) · [First production migration checklist](/operations/first-production-migration-checklist/)
- Other destinations: [AWS RDS MySQL to Supabase](/guides/aws-rds-mysql-to-supabase/) · [MySQL to Neon](/guides/mysql-to-neon/) · [Cloud SQL for MySQL to Neon](/guides/cloud-sql-mysql-to-neon/) · [PlanetScale to Neon](/guides/planetscale-to-neon/)
