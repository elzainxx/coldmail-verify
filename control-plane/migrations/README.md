# Phase 1 Database Migrations

**Status:** Forward-only SQL DDL translating the approved Phase-1 spec (§3.2–§4.7).  
**Target:** PostgreSQL 14+ via Supabase.  
**Principle:** Append-only log + Door 2 grant enforcement.

---

## Migration Files (apply in order)

| File | Implements | Key Tables |
|---|---|---|
| `0001_verifications.sql` | §3.2 (Door 2), §4.1 | `verifications` (THE LOG), `verification_raw` (sidecar, partitioned) |
| `0002_cache.sql` | §4.2 | `cache` (composite key: `email_hash`, `config_fingerprint`) |
| `0003_lists_nodes_policies.sql` | §4.3–§4.6 | `catchall_domains`, `disposable_domains`, `spam_trap_domains`, `nodes`, `policies` |
| `0004_outcomes_seam.sql` | §4.7 (Phase 7 seam) | `send_outcomes`, `verification_outcomes` (empty in P1) |
| `0005_grants.sql` | §3.2.1 (PN-9, Door 2 enforcement) | Role grants: `cp_runtime` (INSERT+SELECT only), `cp_admin` (DDL owner) |
| `0006_catchall_write.sql` | P2 §5.6 (brain writes the catch-all probe result) | Grants `cp_runtime` INSERT+UPDATE on `catchall_domains` (DELETE stays `cp_admin`). Additive — NOT the append-only LOG. |
| `0007_node_audits_warmup.sql` | P3 §4.3/§4.5 (audit history + gate), §5.2 (warmup) | `node_audits` (APPEND-ONLY audit history, OQ-P3-5), `node_warmup` (durable per-node/per-window ramp counter, §5.2). Grants `cp_runtime` INSERT+SELECT on `node_audits` (DELETE revoked — LOG posture), SELECT+INSERT+UPDATE on `node_warmup`, and INSERT+UPDATE on `nodes` (DELETE stays `cp_admin`). Additive — new tables, reserved `nodes` columns populated, no frozen-schema change. |
| `0008_rate_budgets_recovering.sql` | P4 §4.4 (durable rate budget), §5.4/GAP-30 (canary sub-state) | `rate_budgets` (durable per-(node×provider) token-bucket spend — restart-safe, §4.4). Grants `cp_runtime` SELECT+INSERT+UPDATE on `rate_budgets` (DELETE revoked — counter posture, mirrors `node_warmup`). Widens the `nodes.status` CHECK to add `recovering` (the canary sub-state — a NODE-LIFECYCLE value, NOT verdict vocab; ADR-0010). Additive — new table + a strict CHECK widening, no frozen-schema change. |
| `0009_work_items_jobs.sql` | P5 §3–§10 (the durable queue) | `work_items` (UNIQUE idempotency key; `addr_ciphertext` AES-256-GCM, the one bounded plaintext exception; lease `locked_by`/`locked_at`), `jobs`, `work_item_attempts` (APPEND-ONLY transcripts). `cp_runtime` SELECT+INSERT+UPDATE on the first two (DELETE stays `cp_admin`); INSERT+SELECT only on the attempts. |
| `0010_api_callers.sql` | P5 §7.5 / PN-13 (per-caller front-door keys + rotation) | `api_callers` (per-caller key, stored `key_sha256` HASHED, validity window `[not_before, not_after)` for zero-downtime rotation). Grants `cp_runtime` **SELECT only** (hot auth read); INSERT/UPDATE/DELETE stay `cp_admin` (key issuance + rotation are admin-audited, DR-3). Additive — new table; auth is a header check, `caller_id` is key-derived (never from the body), so **no Door-1/Door-4 change**. |
| `0011_external_calls.sql` … `0013_job_owner.sql` | P6 external calls, P7 flywheel/calibration, job owner | see each file header (not re-indexed here) |
| `0014_raw_partition_maintenance.sql` | ADR-0017 (partition cliff fix) | `ensure_verification_raw_partitions(n)` (SECURITY DEFINER, granted to `cp_runtime`) + `ensure_verification_raw_partitions_at(ts, n)` (admin/test core, NOT granted to `cp_runtime`); bootstraps the current month. Future headroom is the `TM_RAW_PARTITION_MONTHS_AHEAD` dial |
| `0015_non_public_mx_reason.sql` | ADR-0021 (additive reason `non_public_mx`) | widens the `valid_reason` CHECK on `verifications` and `cache` (NOT VALID + VALIDATE) |
| `0016_verify_schema.sql` | Platform Phase 1 (one schema per module) | Moves all 21 tables, every `verification_raw` partition and both partition functions from `public` into schema **`verify`**; renames `cp_runtime` → **`verify_app`** (now `LOGIN`) and `cp_admin` → **`verify_admin`**; creates **`verify_owner`** (owns the schema and everything in it); rebuilds the two partition functions for `verify`. Adds exactly two privileges: `INSERT` and `UPDATE (is_default)` on `verify.policies` for `verify_app` (startup `EnsurePolicy` needs them), plus `USAGE` on the schema. See "Since 0016" below. |
| `0017_schema_migrations.sql` | Owner ruling "M1 migration tracker" ([`../../Docs/future-work.md`](../../Docs/future-work.md) FW-3) | Creates **`verify.schema_migrations`** (`version`, `checksum`, `how`, `applied_at`, `applied_by`), owned by `verify_owner`; `verify_app` holds nothing on it, `verify_admin` may `SELECT`. Idempotent and harmless under the old psql loop; it fails naming `0016` if `0016` has not run. The runner fills it. See "The runner and the tracker" below. |

| `0018_per_job_dedup.sql` | Owner rulings A1 (per-item identity on bulk) and A2 (dedup scope); research gaps M1-G1, M1-G2. See [`../../Docs/bulk-item-identity.md`](../../Docs/bulk-item-identity.md) | Creates **`verify.job_rows`** (one row per INPUT row of a bulk job: `(job_id, ordinal)` PK, optional `item_id` unique per job, `work_item_id`, `duplicate_of_ordinal` (the first row with the same address), `malformed` with `verification_id` (the row's own `invalid_syntax` LOG row); CHECKs, NULL-safe: `ordinal >= 0`, a malformed row has a `verification_id` and no work item and every other row the reverse, `duplicate_of_ordinal` is below the ordinal and never on a malformed row, `item_id` 1..200 bytes; no address and no hash), owned by `verify_owner`; `verify_app` holds `SELECT, INSERT` only, `verify_admin` `ALL`. **Backfills** one row per work item for every job that has none yet (legacy jobs keep serving results). Replaces the **global** `UNIQUE` on `work_items.idempotency_key` (`work_items_idempotency_key_key`, from `0009`) by uniqueness **per job**: partial unique index `uq_work_items_job_idem (job_id, idempotency_key) WHERE job_id IS NOT NULL` and `uq_work_items_unjobbed_idem (idempotency_key) WHERE job_id IS NULL` (a job-less check keeps its old semantics). Idempotent; refuses (SQLSTATE `55000`) where `0009`/`0016` have not run; ends with a self-check that no global unique index on the key survives. Adds **no** `REVOKE`. See "Since 0018" below. |
| `0019_idempotent_jobs_and_node_promotion.sql` | Owner rulings OD-6/OD-8 (partial Tier 4: an idempotent bulk create) and OD-4 (node self-promotion). See [`../../Docs/api-contract.md`](../../Docs/api-contract.md) "Idempotent bulk create" and [`../../Docs/install-and-deploy.md`](../../Docs/install-and-deploy.md) §3.2 d.4 | **Additive only.** `verify.jobs` gains three NULLable columns (`idem_caller_id`, `idempotency_key`, `request_fingerprint`), a NULL-safe CHECK `jobs_idempotency_shape` (all three or none; the key is 1..128 characters of `[A-Za-z0-9._:-]`; the fingerprint 32 bytes) and the **partial unique index** `uq_jobs_caller_idempotency_key (idem_caller_id, idempotency_key) WHERE idempotency_key IS NOT NULL`; every existing job, and every job created without the header, has all three NULL. `verify.nodes` gains `registered_at timestamptz` and `promoted_by_audit_id uuid` (both NULL on a node never registered by this code). No new privilege (the table-level grants of `0007`/`0009` cover the new columns) and no `REVOKE`. Idempotent (`ADD COLUMN IF NOT EXISTS`, the CHECK added once, `CREATE UNIQUE INDEX IF NOT EXISTS`); refuses (SQLSTATE `55000`) where `0009`/`0016`/`0018` have not run; ends with a self-check. See "Since 0019" below. |
| `0020_cancel_bulk_job.sql` | Owner ruling C2 (cancel a bulk job; [ADR-0023](../../Docs/adr/ADR-0023-cancel-a-bulk-job-and-vendor-reachability.md); [`../../Docs/api-contract.md`](../../Docs/api-contract.md) "Cancelling a job") | **Additive only.** `verify.jobs` gains one NULLable column, **`cancelled_at`** (set once by the cancel transaction; NULL on every job that exists and every job never cancelled), and the `valid_work_item_status` CHECK of `verify.work_items` is replaced by the old five values plus **`cancelled`** (`DROP IF EXISTS`, then `ADD ... NOT VALID`, then `VALIDATE`, the pattern of `0015`). **Not touched:** the CHECKs of `verify.verifications` and `verify.cache` (a verdict is never `cancelled`: the append-only LOG must keep refusing it) and `jobs.status` (`cancel_requested` is a boolean derived from `cancelled_at`, never a fifth job status). No new privilege (the table-level grants of `0009` cover the column and the value) and no `REVOKE`. Idempotent; refuses (SQLSTATE `55000`) where `0009`/`0016`/`0018` have not run; ends with a self-check. **No down file**, deliberately (forward-only, "No Down Migrations" below). See "Since 0020" below. |
| `0021_operator_api.sql` | The operator API ([ADR-0026](../../Docs/adr/ADR-0026-operator-api.md); [`../../Docs/operator-api.md`](../../Docs/operator-api.md)) | **Additive only: three new tables, nothing that exists changes.** **`verify.operator_audit`** (one row per change the API makes, in the same transaction as the change; **append-only by privilege** (`verify_app` and `verify_admin` hold `SELECT` and `INSERT` only) **and by two `ENABLE ALWAYS` triggers** that refuse `UPDATE`, `DELETE` and `TRUNCATE` even to the owner and a superuser; unique `idempotency_key`), **`verify.config_overrides`** (the dial overrides in force) and **`verify.node_operator_state`** (a node's drain note, operator quarantine hold, per-node warm-up cap, re-audit request time; the drain FLAG is the existing `nodes.enabled`). Owned by `verify_owner`; `verify_app`: `SELECT, INSERT` on the audit, `SELECT, INSERT, UPDATE, DELETE` on the overrides, `SELECT, INSERT, UPDATE` on the node state. Fails, naming the missing piece (SQLSTATE 55000), if 0003, 0007 or 0016 has not run. |

Rows `0005`–`0015` describe those files as they were written, so they still say `cp_runtime` / `cp_admin` and unqualified table names; `0016` is what renames the roles and moves the tables.

> **Migration `0009_work_items_jobs.sql` (P5 queue tables) is added by task #84** — it applies before `0010` in lexical order. `0010` (auth) is independent of `0009` and lands first in the P5 gate sequence (PN-13 before the bulk endpoint).

**Apply order:** zero-padded filename order (`0001` → … → `0021`). **The way to apply them is the runner, `cmd/migrate` (see "The runner and the tracker" and "How to Apply" below):** it applies each file exactly once, in order, and records it. A plain `psql` loop over `NNNN_*.sql` is still valid, but **only on an empty database** (CI uses it that way to build its test database, and then runs the runner over it); it records nothing and cannot tell what a database has already run. A new migration is picked up by both automatically.

---

## Since 0016: schema `verify` and three roles

After `0016`, **nothing of module 1 is left in `public`** (that schema belongs to the platform; modules 2 and 3 use `send_managed` and `send_byo`). Every object is in schema `verify`, owned by `verify_owner`, and the control plane writes every SQL statement `verify.`-qualified (`verify.cache`, `verify.ensure_verification_raw_partitions(n)`) — no `search_path` setting, no `SET ROLE`, no pool configuration — exactly as modules 2 and 3 write `send_managed.config`.

| Role | Login | Holds |
|---|---|---|
| `verify_app` | **yes** — the control plane's runtime identity (`TM_DATABASE_URL`); formerly `cp_runtime` | exactly the table privileges `cp_runtime` had (carried over by the rename, proven by `TestVerifySchema_PrivilegesCarriedOver`), plus `INSERT` and `UPDATE (is_default)` on `verify.policies` and `USAGE` on the schema. No `CREATE`, owns nothing. |
| `verify_admin` | no — break-glass; formerly `cp_admin` | the same table privileges `cp_admin` had (`ALL` on every table, `EXECUTE` on both partition functions), plus `USAGE` on the schema. Table DML only: it owns nothing, so it cannot run DDL. |
| `verify_owner` | no | owns the schema, every table, partition, index and both functions. DDL (a new partition by hand, `DROP` of an aged partition, `ALTER`) runs as this role: `SET ROLE verify_owner;` first. `0016` grants it to the migrating role when that role is not already a member (a superuser always is). |

- **The runtime password is set out of band**, never in a migration: `ALTER ROLE verify_app PASSWORD '…'`. `0016` only makes the role `LOGIN`.
- **Why `INSERT` + `UPDATE (is_default)` on `policies`:** `EnsurePolicy` runs at startup (`cmd/control-plane/main.go`) and does `INSERT INTO verify.policies … ON CONFLICT DO NOTHING` then `UPDATE verify.policies SET is_default=true …`. Before `0016` the runtime role held `SELECT` only, so a login that held exactly the old grants failed there with SQLSTATE 42501 and the process never served. `UPDATE` is column-level: policy rows stay immutable except for the default flag. Nothing else was widened and nothing unused was pruned (e.g. `DELETE` on `cache` stays; tightening it is a separate decision).
- **Do not re-run `0001`–`0015` on a database that already ran `0016`.** They are unqualified and every `CREATE` is `IF NOT EXISTS`, so they would create empty module-1 tables in `public` again. `0016` then refuses to move anything and stops with SQLSTATE `42P07`, naming the table. Recovery: confirm the `public` copy is empty, drop it, re-run `0016`. (`0016` itself is safe on an empty database and on one already at `0015`.) **The runner handles this for you:** since `0017` it never replays `0001`–`0015` on a database where `verify.verifications` exists (it adopts them instead, see below), and it refuses to adopt a database that also has `public.verifications`. Only a person looping `psql` over the files twice can still cause it, and `0016`'s own guard (unchanged) is what stops that.
- **Roles are cluster-wide, tables are per database.** In a cluster with a single module-1 database (production) `0016` renames the two roles. In a cluster with several (CI, the test suite's scratch databases, a shared dev server) the first database renames them; every later database's `0005` creates `cp_runtime` / `cp_admin` again and grants its own tables to them, so `0016` (section 6b) copies that database's table privileges to `verify_app` / `verify_admin`, revokes them from the old role and drops it when no other database still depends on it. Tests that read or change role state therefore take `testpg`'s migration lock (`pg_advisory_lock`), because migrations in parallel test binaries rename, alter and drop the same roles.
- **Counts:** `0016` has 3 top-level `REVOKE` statements (`PUBLIC` on the schema and on each of the two functions; all three on objects it creates itself) and 5 top-level `GRANT` statements (schema `USAGE`, `EXECUTE` on each of the two functions, and the two `policies` privileges). The `GRANT`/`REVOKE` that section 6b issues through `EXECUTE format(…)` are not counted: they only copy privileges that `0005`–`0014` already granted. All 22 `REVOKE`s of the 16 files (19 before `0016`) are accounted for in "No Down Migrations" below.

---

## Since 0018: `verify.job_rows` and the dedup scope

Two rulings, one migration (details and the API contract: [`../../Docs/bulk-item-identity.md`](../../Docs/bulk-item-identity.md)).

* **The idempotency key is unique per JOB, not globally.** Until `0018`, `work_items.idempotency_key` was `UNIQUE` across all jobs and
  owners, so an address any tenant had ever enqueued produced no work item in a later job (M1-G2). After it, identical addresses
  **within one job** share one work item (the enqueuer points the later rows at the first row's work item), and a different job, of any
  owner, always gets its own. `EnqueueWorkItem` names its arbiter (`ON CONFLICT (job_id, idempotency_key) WHERE job_id IS NOT NULL`,
  or `(idempotency_key) WHERE job_id IS NULL` for a job-less check), so a primary-key collision on `id` is never swallowed as a "duplicate".
* **`verify.job_rows` records every input row** of a bulk job with the caller's own ordinal and optional `item_id`, malformed rows
  included. The results are joined through it (so they come back in ordinal order and one per input row), and the status counts
  (`settled`, `pending`) are computed from it. A row that repeats an earlier address carries `duplicate_of_ordinal` (the first such
  row), which the API serves as `duplicate_of` so the platform can charge the address once.
* **A malformed row has its own LOG row (Door 2).** The control plane appends one `verify.verifications` row per malformed row (the
  `invalid_syntax` row with a NULL hash that the sync path writes, `from_cache` false) and points the job row at it
  (`verification_id`); the result is served from it. The enqueuer writes the job, all its rows **and those LOG rows in ONE
  transaction** (`Store.RecordJob`, in `INSERT`s of at most 1000 job rows or 500 LOG rows each), then the work items. The migration
  only creates the column and the CHECK; `verify_app` already held `INSERT` on `verifications`.
* **Upgrading.** The backfill inserts one row per work item for jobs with no rows yet, in work-item id order (UUIDv7: submission order),
  so jobs submitted before `0018` still serve their results; their `ordinal` is synthetic, they have no `item_id`, and their
  `jobs.total_count` keeps the old meaning (it can exceed their rows). It is a no-op on a replay (the old psql loop may apply the file
  twice; the runner records it once). Stop the control plane while upgrading, as for any migration here: `CREATE UNIQUE INDEX` on
  `work_items` takes a lock that blocks writes while it builds.
* **Privileges.** `verify_app` gets exactly `SELECT` and `INSERT` on `job_rows` (the code appends rows and reads them; nothing updates
  or deletes them). `0018` adds no `REVOKE`, so the counts in "Since 0016" and "No Down Migrations" are unchanged.

## Since 0019: an idempotency key on jobs, and the columns of node self-promotion

* **`verify.jobs`** gains `idem_caller_id`, `idempotency_key` and `request_fingerprint`. A caller of `POST /v1/verify/bulk` may send an
  `Idempotency-Key`; the job it creates carries the authenticated caller, the key and a digest of the canonical request, and the partial unique
  index makes two requests with one key create **one** job (the second `INSERT ... ON CONFLICT DO NOTHING` waits for the first transaction
  and then selects the original). The 202's numbers are reproduced from `verify.job_rows`, which is append-only, so nothing more is stored. A job
  with no key has all three columns NULL and takes no index entry. A **keyed** job is written, work items included, in ONE transaction.
* **`verify.nodes`** gains `registered_at` (the database clock at the boot's `RegisterNode`) and `promoted_by_audit_id`. Only an audit row with
  `node_audits.created_at > nodes.registered_at` can promote the node, and the promotion is a single `UPDATE ... FROM verify.node_audits` that also
  sets `port25_open` from that audit and writes the audit's id. `verify_app` already holds `INSERT, UPDATE` on `nodes` and `SELECT, INSERT` on
  `node_audits`, so no grant changes.
* Nothing is backfilled and nothing is rewritten. Replaying the file is a no-op (the old psql loop may apply it twice).

## Since 0020: cancelling a bulk job

* **`verify.jobs.cancelled_at`** is the job-level fact the queue consults wherever an item could otherwise go back to being work: the claim (`DequeueReady` leases an item only if its status is `ready`/`waiting_retry` **and** its job is not cancelled, in the one statement that leases), a requeue or a lease reclaim (which end the item `cancelled` instead of `waiting_retry`/`ready` when the job is cancelled) and the drainer's gate just before a probe (`ReleaseCancelledWorkItem`). The cancel transaction locks the job row exclusively, sets `cancelled_at` once and moves the job's `ready`/`waiting_retry` items to `cancelled`; requeue and reclaim read `cancelled_at` under a share lock on the same row, so the interleavings of a cancel with each of them are ordered. The protocol is written out at the top of `internal/store/postgres_cancel.go` and raced over many rounds by `TestPGCancel_*`.
* **`work_items.status = 'cancelled'`** is terminal and free: no verdict, no `verifications` row, no cache row, no `external_calls` row, `addr_ciphertext` purged in the cancelling transaction, lease cleared, `settled_at` stamped, `last_reason = 'cancelled_by_caller'`. Nothing transitions out of it (every transition's source status is `in_flight`, `ready` or `waiting_retry`). Job completion (`NOT EXISTS` a non-terminal item) now treats it as final.
* **Privileges.** `verify_app` already holds `SELECT, INSERT, UPDATE` on both tables, which covers the new column and the new status; `SELECT ... FOR UPDATE / FOR SHARE` on `verify.jobs` needs `UPDATE`, which it has. Proved as the real login by `TestRuntimeAsVerifyApp/cancel_job_lifecycle`, which also shows the runtime still cannot `DELETE` a job or a work item.
* **Upgrading.** Nothing is backfilled and nothing is rewritten; the `VALIDATE` scans `work_items` once. Stop the control plane while upgrading, as for any migration here (the `DROP`/`ADD` of the CHECK takes a lock on `work_items`). Replaying the file is a no-op (the old psql loop may apply it twice).
* **Reversing.** There is no down file and no faithful inverse of the data: a `cancelled` item cannot honestly become `dead`/`settled` (that would fabricate work that was never done). To stop using the feature, stop calling the route; the column and the status word are inert without it.

## Since 0021: the operator API's tables

* **`verify.operator_audit` is append-only twice over.** The runtime login and the break-glass login hold `SELECT` and `INSERT` and nothing else on it (the break-glass role holds `ALL PRIVILEGES` on every older table; this one is deliberately narrower), so `UPDATE`, `DELETE` and `TRUNCATE` are `42501`. Two triggers (`operator_audit_no_update_delete`, row level; `operator_audit_no_truncate`, statement level) refuse the same three statements with SQLSTATE `23001` and are `ENABLE ALWAYS`, so they also stop the table's owner, a superuser and a session that set `session_replication_role = replica`. `TestPGOperator_AuditTableIsAppendOnlyByPrivilegeAndByTrigger` proves each wall alone (with a control that switches the trigger off and sees the superuser's `UPDATE` succeed). Dropping a trigger is a separate, visible act of the owner.
* **REVOKE count.** 0021 issues two `REVOKE` statements on top of the ones accounted for in "No Down Migrations": `REVOKE ALL ON FUNCTION verify.operator_audit_append_only() FROM PUBLIC` (the default `PUBLIC` execute, as 0014/0016 do for their functions) and `REVOKE UPDATE, DELETE, TRUNCATE ON verify.operator_audit FROM verify_app, verify_admin` (a no-op by construction: the grants above never gave them; it states the intent and the self-check at the end of the file proves it).
* **Nothing existing moves.** No older table, column, constraint or privilege changes (`TestMigrate_0021AddsThreeTablesAndChangesNothingElse` compares the privileges of every older table and the columns of `nodes` and `node_warmup` before and after). The drain flag is `verify.nodes.enabled`, which exists since 0003 and which `verify_app` could already `UPDATE` (0007).
* **Upgrading and reversing.** Stop the control plane while upgrading, as for any migration here; nothing is backfilled. There is no down file: the tables are inert without the operator API (leave it unconfigured and nothing writes to them), and an audit must not be dropped to "undo" the feature.

## The runner and the tracker (since 0017)

**Owner ruling (verbatim):** *"M1 migration tracker: add one so migrations run exactly once and in order. Running the full chain twice must be a no-op, and a fresh install must end in the same state as an upgraded one. Prove both on the runner. Keep 0016's refusal guard."*

**What exists.** `verify.schema_migrations` (created by `0017`: `version` PK `^[0-9]{4}$`, `checksum` sha256 hex, `how` `applied`|`adopted`, `applied_at`, `applied_by`; owned by `verify_owner`; `verify_app` has **no** privilege on it, `verify_admin` may `SELECT`; nothing at runtime reads it, and a test fails if any Go file outside the runner mentions it) and the runner: package `internal/migrate`, command `cmd/migrate`.

```bash
cd control-plane
export TM_MIGRATE_DATABASE_URL='postgres://postgres:<password>@<host>:5432/<db>'   # the MIGRATING identity, never verify_app
export TM_MIGRATIONS_DIR=migrations                                                  # default; relative to the working directory
go run ./cmd/migrate status     # one line per file:  NNNN applied|adopted|pending <checksum8>
go run ./cmd/migrate up         # apply what is unapplied, then:  migrate: applied N, adopted M, already applied K, total T
```

`TM_MIGRATE_DATABASE_URL` is a superuser on stock Postgres, and `postgres` on Supabase (which `0016` makes a member of `verify_owner`); the runner does not `SET ROLE`. It must be a **direct or session-mode** connection (port 5432 or the session pooler), not a transaction pooler, because the run holds a session-level advisory lock. The DSN is never printed: the driver's own error text can embed it, so the runner suppresses it (`TestRun_NeverPrintsTheCredential`). Exit codes: `0` ok; `1` an error (connection, a migration's SQL, the lock wait); `2` a **refusal** (the runner looked and changed nothing); `64` usage.

**What `up` does.**

1. Reads `NNNN_*.sql`, requires a contiguous `0001..` sequence with no duplicate number, no stray `*.sql` that does not match (it would silently never run) and at least one file; hashes each file (sha256, CRLF normalised to LF).
2. Takes a **session-level `pg_advisory_lock`** (key `6000000001`; the platform owns `7_xxx`, module 3 `8_`, module 2 `9_`) on its own connection for the whole run. A second runner waits (bounded, 10 minutes) and then fails saying so. State is read only after the lock is held.
3. Decides from the database's state:

| The database is | The runner |
|---|---|
| **empty** (no `verify.verifications`, no tracker), or at `0015` or earlier from the old loop | applies every file in order, each in its own transaction; in the same transaction as `0017` it records `0001`–`0017` as `applied` |
| at **`0016`** from the old loop (`verify.verifications` exists, no tracker) | applies `0017` only, and in the same transaction records `0001`–`0016` as `adopted` and `0017` as `applied`. **It never replays `0001`–`0015`.** |
| at **`0017`** from the old loop (tracker table exists, **no rows**) | records `0001`–`0017` as `adopted` and runs nothing |
| **tracked** (rows present) | applies each unrecorded file in order, each in its own transaction together with its tracker row |

   Anything later than `0017` on an old-loop database is applied (the runner cannot know whether the loop ran it), so keep every migration idempotent, which the house rule already requires. After the first runner run, **only the runner** applies migrations to that database (a file applied by hand is not recorded, and the next `up` would apply it again).
4. **Refuses, before running anything and changing nothing,** when: a recorded version has no file (*the database is ahead of this checkout*, e.g. the code was rolled back); a recorded checksum differs from the file on disk (*migration NNNN changed after it was applied: recorded `<8 hex>`, on disk `<8 hex>`*); the recorded versions are not a prefix of the files (*migration NNNN is not applied but a later one is*); or `public.verifications` exists next to `verify.verifications` (`0001`–`0015` re-run after `0016`; the guard `0016` itself has).
5. Stops at the first error. The failing file's transaction rolls back, nothing after it runs, what committed before stays recorded, and a second run reports the same error and re-applies nothing.

**Why replaying `0001`–`0015` on a `0015`-era database is safe (the first row of the table).** Every `CREATE` in them is `IF NOT EXISTS` (tables, partitions, indexes), every `ADD COLUMN` is `IF NOT EXISTS`, each of the four widened `CHECK`s is `DROP … IF EXISTS` then `ADD` (rebuilt once, with its final definition), the two functions are `CREATE OR REPLACE`, roles are created only if missing, and every `GRANT`/`REVOKE`/`COMMENT` is idempotent. The files run in the same order, so grants and revokes land on the same final ACLs, and no earlier file grants a privilege a later one revokes (read from `0005`–`0015`), so a replay does not widen anything even between two files. It is **not** safe once `0016` has run (they are unqualified and would create empty tables in `public`), which is why the other three rows never replay. A crash before `0017` commits leaves an untracked, replay-safe database; a crash after `0016` commits is picked up by the second row on the next run. Stop the control plane while upgrading an old database: the runtime login's grants are rebuilt and the tables move schemas.

**Forward-only is now enforced mechanically.** The runner refuses a database whose recorded checksum no longer matches its file, so editing `0001`–`0016` (or any applied file) breaks every deployed database; `TestLoadFiles_RealDirectory` pins the sha256 of `0001`–`0016` and fails on a changed byte, a rename or a removal. A change is a new file. A reverted file is not a rollback either way: the database keeps the recorded version and the runner refuses ("ahead of this checkout").

**What the tests prove (all run on the GitHub runner against a real Postgres).** Fresh install on an empty database: one row per file, `how='applied'`, the file's checksum (`TestMigrate_FreshInstall`). The whole chain twice is a no-op: nothing applied or adopted, no tracker row rewritten (same `xmin`, same `applied_at`), catalog fingerprint unchanged (`TestMigrate_TwiceIsANoOp`). Upgrade from `0015` (with a data row that survives), from `0016` and from `0017` by the old loop each end with the same catalog fingerprint and the same `(version, checksum)` pairs as a fresh install, and so does the old loop alone (`TestMigrate_UpgradeFrom0015`, `…From0016OldLoop`, `…FromOldLoopThrough0017`, `TestMigrate_FreshEqualsUpgraded`, which also proves the fingerprint can fail: a new table, column, grant or function body each change it and the difference names the object). `0001`–`0016` are never executed on a database that already ran `0016`, shown by replacing them with statements that raise (`TestMigrate_NeverReplaysAfter0016`). Refusals leave the database byte-identical (`…ChangedFileIsRefused`, `…OutOfOrderHistoryIsRefused`, `…DatabaseAheadOfCheckoutIsRefused`, `…AdoptionRefusesWhenTheReRunHazardIsPresent`). Two runners at once are both observed blocked by the server (`pg_locks` ungranted, `wait_event_type = 'Lock'`) and then produce exactly one set of rows (`TestMigrate_TwoRunnersAtOnce`); the wait is bounded (`…LockWaitIsBounded`). A failing file stops the run and a rerun repeats the error (`…FailingMigrationStopsTheRun`, `…FailedFileRollsBackItsOwnWork`).

**The catalog fingerprint** (test helper `fingerprint_test.go`) hashes, for schemas `verify` and `public` (extension members excluded): schema owner and ACL; every relation's kind, owner, partition bound and key; every column's position, name, type, nullability, default, generated/identity flags and column ACL; every constraint and index definition; every relation ACL entry (grantee, privilege, grantable; a `NULL` ACL expands to its default); every function's owner, kind, `SECURITY DEFINER`, volatility, `md5(pg_get_functiondef)` and ACL. A second hash covers the tracker's `(version, checksum)` pairs; `applied_at`, `applied_by` and `how` are left out because they differ by design. It reports how many objects it covered and fails below a floor, so a fingerprint of nothing is red.

**What is not proven.** Row data is not fingerprinted (only the one data row of the `0015` upgrade is checked). The runner has not been exercised against Supabase's own `postgres` role in this repository's CI (`0016`'s grant path for it was measured by the platform's supabase job; the runner adds no privilege requirement beyond it). A database the old loop took *past* `0017` and that holds a later, non-idempotent migration would have it applied twice.

---

## How to Apply

### Local Docker PostgreSQL

```bash
# Start a local Postgres 14+ container
docker run --name truemail-pg -e POSTGRES_PASSWORD=localdev -p 5432:5432 -d postgres:16-alpine

# Apply migrations with the runner (from control-plane/)
TM_MIGRATE_DATABASE_URL='postgres://postgres:localdev@localhost:5432/postgres' go run ./cmd/migrate up
```

The old loop is still valid **on an empty database only** (it is how CI builds its test database; it records nothing):

```bash
for f in $(ls control-plane/migrations/[0-9][0-9][0-9][0-9]_*.sql | sort); do
  psql -h localhost -U postgres -d postgres -v ON_ERROR_STOP=1 -f "$f"
done
```

A database built that way has an empty tracker; the first `up` over it adopts `0001`–`0017` (nothing is replayed) and, because the runner cannot know whether the loop ran anything later, applies `0018` once more: it is idempotent, and a re-run adds no row and changes no object.

### Supabase

Run the runner with `TM_MIGRATE_DATABASE_URL` set to the project's **direct** connection string (Dashboard → Database → Connection string, port 5432, user `postgres`) and `TM_MIGRATIONS_DIR` at `control-plane/migrations`. Do not apply the files through the SQL editor, `supabase db push` or a `psql` loop on a database the runner manages: they record nothing, so the next `up` would apply the file again. On a new project, any of them is fine for the first run if it is followed by `go run ./cmd/migrate up`, which adopts what they applied.

---

## Append-Only Grant Model (Door 2 Enforcement)

`0005_grants.sql` created two roles (`cp_runtime`, `cp_admin`); `0016` renamed them, and the names below are the current ones. A third role, `verify_owner`, owns the objects (see "Since 0016" above):

| Role | Purpose | Verifications Grants | Other Tables |
|---|---|---|---|
| `verify_app` | Brain's operational credential (maps to Supabase `service_role`) | **INSERT, SELECT only** (NO UPDATE, NO DELETE) | Full read/write on `cache`; INSERT+UPDATE on `catchall_domains` (0006); INSERT+SELECT on `node_audits` (append-only, 0007); SELECT+INSERT+UPDATE on `node_warmup` + INSERT+UPDATE on `nodes` (0007); SELECT+INSERT+UPDATE on `rate_budgets` (counter, 0008); read-only on other lists; on `policies` SELECT, INSERT and UPDATE (`is_default`) only (0016) |
| `verify_admin` | grant-admin (break-glass, admin-audited); owns nothing, so DDL needs `verify_owner` | ALL table privileges (DML + TRUNCATE; no DDL) | ALL (incl. the only DELETE on `node_audits`/`node_warmup`/`nodes`/`rate_budgets`) |

**P3 append-only note (0007):** `node_audits` carries the LOG's own posture — `verify_app` gets
INSERT+SELECT, DELETE is revoked, so audit *history* (a green→red→green flap record P4 needs) can
never be destroyed by the runtime. Proven live: as `verify_app`, `INSERT node_audits` succeeds and
`DELETE FROM node_audits` raises `permission denied` (same for `node_warmup`/`nodes` DELETE).

**P4 counter-posture note (0008):** `rate_budgets` mirrors `node_warmup` — `verify_app` gets
SELECT+INSERT+UPDATE (the durable token-bucket spend the limiter increments), DELETE revoked. Proven
live: as `verify_app`, `INSERT`/`UPDATE rate_budgets` succeed and `DELETE FROM rate_budgets` raises
`permission denied`. The `recovering` value is accepted by the widened `nodes.status` CHECK.

**Why:** The LOG (`verifications`) is append-only by **revoked grants**, not convention. The runtime service role *cannot* update or delete historical rows — corrections are new rows. PN-9 hardens this: `verify_admin` is a separate, audited credential (not held by the runtime process), so the runtime cannot silently rewrite history.

**Retention note:** `verification_raw` is RANGE-partitioned by month. Aging out old engine blobs is `DROP PARTITION` (admin action), never `UPDATE`/`DELETE` on rows. This keeps `verifications` truly append-only (§3.2.6).

---

## Schema Key Points (from the spec)

### verifications (THE LOG)
- **Append-only, indefinite retention.** Every result logged before responding.
- `id`: App-generated **UUIDv7** (time-ordered for insert locality).
- `email_hash`: **bytea (32 bytes)**, NULLABLE by design (invalid_syntax/unparseable → NULL, §3.2.7).
- `hash_scheme`: Always set when `email_hash` is set; NULL otherwise (CHECK constraint enforces linkage).
- `domain`: Plain **text**, not `citext` (already normalized by `norm/v1` to lowercase/punycode).
- `mx_provider`: **Promoted typed column** (was jsonb in early draft) — permanent flywheel grouping dimension (review M3).
- `config_fingerprint`: **NOT NULL** — always computable in P1; part of cache key (review M8).
- `from_cache`: Calibration excludes rows with `from_cache=true`.
- `node_id`: **FK-less text** — logged node must survive node deletion from `nodes` table.
- Vocabulary CHECK constraints: `status`, `reason`, `recommendation` are enum-guarded at storage layer (Door 4). Adding a value = additive migration (ALTER CHECK).

### verification_raw (sidecar)
- **1:1 with verifications**, RANGE-partitioned by `created_at` (monthly).
- **The ONLY retention-managed store.** Retention = `DROP PARTITION` after ~90 days (§3.2.6, OQ-10).
- Keeps `verifications` truly append-only (never UPDATEd to null a column).

### cache
- **Composite PK: `(email_hash, config_fingerprint)`** (review B1 correctness fix).
- Cache key includes config so a policy/config change is naturally cache-invalidating.
- `expires_at`: **NOT NULL** — verdicts go stale; TTL value is a dial (~90d).
- Cache hits are still **logged** to `verifications` with `from_cache=true` (§4.2, OQ-9).

### catchall_domains
- `is_catchall`: **Tri-state via NULL** (true/false/unknown). Collapse to boolean in response flag is safe; analytics read this table for the tri-state.

### policies
- **Composite PK: `(key, version)`.** Policies are versioned and immutable (edit = new version row).
- `is_default`: Partial unique index `WHERE is_default = true` — exactly one system-wide default (OQ-23). **Seam:** becomes tier-scoped when tiers arrive (§4.6).

### send_outcomes + verification_outcomes (Phase 7 seam)
- **Empty in Phase 1.** Shape exists so P7 joins cleanly.
- `verification_id` is the **authoritative join** (specific verdict). `email_hash` is rollup convenience only (would fan out to all historical verdicts per address if used as primary join).
- `domain`, `mx_provider`, `hash_scheme` captured at outcome time → flywheel rollups without forcing address join (review M2).
- PN-14 flags: ingestion dedup key `(message_id, event)` locked in P7 §3.4; enforcement site (DB UNIQUE vs app-level guard) is a P7 decision.

---

## Idempotency

All migrations use `CREATE TABLE IF NOT EXISTS` and `CREATE INDEX IF NOT EXISTS`. Re-running a migration is safe (no-op if already applied) **up to `0015`, and only on a database that has not run `0016`**: `0001`–`0015` create their tables unqualified, i.e. in `public`, so re-running them after `0016` re-creates empty module-1 tables there (see "Since 0016"). `0016` itself is safe on an empty database and on one already at `0015`. **Since `0017` the runner owns this** (see "The runner and the tracker"): it records each file in `verify.schema_migrations` and never executes a recorded one again, so a second full run is a no-op and a database already at `0016` is never sent back through `0001`–`0015`. The sentences above describe the files themselves, which stay idempotent (the runner relies on `0001`–`0015` being replay-safe on a `0015`-era database, and on every later file being idempotent for an old-loop database).  No external migration tool is used or needed.

---

## No Down Migrations

**Deliberate omission.** The LOG is append-only and becomes historical data; you **never roll back the LOG** (§3.2.1). If a migration fails, fix forward. Down-migrations are not provided because they would violate the append-only contract.

**The scope of that reason, stated exactly (added 2026-08-07, re-measured 2026-11-15 over 16 migrations).** It
explains the **LOG**, and it does not reach two other things these files carry. (a) **Grants** — 22 `REVOKE`
statements across 11 files (`grep -cE '^\s*REVOKE\b' *.sql`): 17 are least-privilege `REVOKE … FROM cp_runtime`
tightenings (`cp_runtime` is the role `0016` renames to `verify_app`), 2 (in `0014`) remove the default `PUBLIC` execute
on two functions, and 3 (in `0016`) remove the default `PUBLIC` access to the schema `verify` and to the two functions
it creates; the 2026-08-07 line-by-line review
found that every REVOKE then present revoked a privilege its *own* migration granted (the three in `0016` revoke the
default `PUBLIC` access on objects that same file creates), so none silently strips a
privilege an earlier migration relied on. (b) **Constraints** — 4 `DROP CONSTRAINT IF EXISTS` (`0008` `nodes.valid_status`,
`0012` `send_outcomes.send_outcome_calibration_class`, `0015` `verifications.valid_reason` and `cache.valid_reason`), each
recreating a **widened** version; reverting the file leaves the widened constraint live, so the code believes a narrower
invariant than the database enforces. Neither is append-only data, and neither has a reverse path. Also note what
`git revert` does *not* do: it deletes the file and executes nothing, so a database that already ran the migration keeps
the DDL while a fresh one built from the reverted tree does not — measured on `0013` (two columns + an index present in
one, absent in the other), with nothing to distinguish them until `0017` added the tracker (`Docs/future-work.md` FW-3, closed): a database that ran a migration records its version, a checkout without that file is then refused by the runner as "ahead of this checkout", and a fresh database built from the reverted tree is a different, recorded history. The
go-live consequences and the checklist are in [`../../Docs/operator-runbook.md`](../../Docs/operator-runbook.md) §9 (the
original write-up is [`../../Docs/history/go-live-rollback-posture.md`](../../Docs/history/go-live-rollback-posture.md)).

---

## Adding Partitions (verification_raw)

Example partitions (2026-07 through 2026-09) are created in `0001_verifications.sql`. **Production:** the control plane keeps future partitions created itself (ADR-0017: `verify.ensure_verification_raw_partitions(n)`, every `TM_RAW_PARTITION_MAINTAIN_INTERVAL_SECONDS`); the SQL below is the by-hand equivalent. DDL needs the table owner, `verify_owner` (`verify_admin` owns nothing and cannot run it):

```sql
-- Example: add October 2026 partition, by hand
SET ROLE verify_owner;
CREATE TABLE verify.verification_raw_2026_10 PARTITION OF verify.verification_raw
    FOR VALUES FROM ('2026-10-01') TO ('2026-11-01');

GRANT SELECT, INSERT ON verify.verification_raw_2026_10 TO verify_app;
GRANT ALL PRIVILEGES ON verify.verification_raw_2026_10 TO verify_admin;
RESET ROLE;
```

**Retention (after ~90 days):**
```sql
-- Owner action only (verify_owner); verify_app and verify_admin cannot drop a partition
SET ROLE verify_owner;
DROP TABLE verify.verification_raw_2026_07;
RESET ROLE;
```

---

## Phase 7 Note (Outcomes)

The `send_outcomes` and `verification_outcomes` tables are created empty. **No Phase 1 code writes to them.** They exist so the shape is locked now (§4.7 seam). When the sender comes online (Phase 7):
- Bounces link to **`verifications.id`** (specific verdict), not just `email_hash` (address).
- `sent_at` captured for temporal attribution ("which verdict was current at send time").
- Join is many-to-many via `verification_outcomes` (one verdict → multiple later outcomes, no mutation of `verifications`).

---

## Resolved Review Findings (already in the design)

All 25 open questions signed off (Appendix C). Key findings already resolved:
- **B1 (cache correctness):** Composite key `(email_hash, config_fingerprint)`.
- **B2 (join-key type):** `bytea` everywhere (32-byte HMAC).
- **B3 (null-hash):** `email_hash` nullable; `invalid_syntax` → NULL (§3.2.7).
- **M1 (P7 join):** `verifications.id` is authoritative; `email_hash` demoted to rollup.
- **M2 (outcomes missing fields):** `domain`, `mx_provider`, `hash_scheme`, `sent_at` added.
- **M3 (mx_provider buried):** Promoted to typed column from row #1.
- **M4 (append-only vs retention):** `raw` moved to partitioned sidecar; retention = DROP PARTITION.
- **M5 (citext):** Plain `text` + CHECK lowercase (redundant case-folding avoided).
- **M6 (random PK):** Time-ordered UUIDv7 (app-generated).
- **M7 (multi-default):** Partial unique index on `is_default`.
- **M8 (nullable fingerprint):** `config_fingerprint` NOT NULL.

---

## Questions / Ambiguities

**None flagged.** The spec is explicit, and all 25 open questions are signed off (§9, Appendix C). Every constraint, nullability, and enum value is locked. If a genuine ambiguity is found during implementation, surface it (do not silently resolve).

---

## References

- Phase-1 spec: `Docs/history/phase-1-foundations-spec.md`
- Project rules (Doors 1–5): `PROJECT_RULES.md`
- Decision log: `Docs/open-decisions.md`

---

**Ready to apply.** Run `go run ./cmd/migrate up` (see "The runner and the tracker") against your PostgreSQL 14+ / Supabase instance: it applies `0001` → `0021` in order, once, and is a no-op the next time.
