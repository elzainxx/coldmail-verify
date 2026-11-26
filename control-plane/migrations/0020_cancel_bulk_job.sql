-- Migration 0020: cancelling a bulk job (POST /v1/jobs/{id}/cancel; owner ruling C2; ADR-0023).
-- ADDITIVE: one nullable column and one CHECK widened by one value. No existing row, column, constraint value, grant or index changes meaning, and a row
-- that sets nothing new reads and behaves exactly as before.
--
-- 1. verify.jobs.cancelled_at (timestamptz, NULL = the job was never cancelled).
--    Set ONCE, by the cancel transaction, in the same transaction that moves the job's not-yet-claimed work items to `cancelled`. It is the job-level fact
--    the queue consults wherever an item could otherwise go back to being work: the claim (DequeueReady excludes an item whose job is cancelled in the same
--    statement that leases), a requeue or a lease reclaim (which fold the item into `cancelled` instead of `waiting_retry` / `ready`) and the drainer's gate
--    just before a probe starts. Every job that exists today, and every job never cancelled, has it NULL.
--
-- 2. verify.work_items.status: `cancelled` joins ready | in_flight | waiting_retry | settled | dead.
--    `cancelled` is TERMINAL and FREE: the item was never probed, holds no verdict (no verifications row, no cache row, no external_calls row) and its
--    plaintext (addr_ciphertext, DR-4) is purged in the transaction that cancels it. Nothing transitions OUT of it: every transition's source status is
--    in_flight, ready or waiting_retry, so a lease expiry, a requeue or a settle by a holder of a stale lease matches no row.
--    The constraint is replaced by the old list plus the new value (NOT VALID + VALIDATE, as 0015 did: the new rule is enforced for new rows at once,
--    then the existing rows are checked). Run as the migration owner, like every DDL here.
--
-- WHAT THIS DOES NOT TOUCH. `verifications.status` / `.reason` and `cache.status` / `.reason` keep their CHECKs: a verdict is never `cancelled`, and the
-- database must keep refusing a LOG row that says so (the vocabulary of a non-verdict outcome is internal/vocab/cancel.go). `jobs.status`
-- (valid_job_status) keeps its four words: whether a job is cancelled is the boolean `cancel_requested` on the status route, derived from this column,
-- never a fifth persisted status (the same reasoning as `processing_paused`).
--
-- NO DOWN FILE, DELIBERATELY. This module's migrations are forward-only (migrations/README.md "No Down Migrations"; the runner refuses a database ahead of the
-- checkout): the LOG is append-only and a down file would be a second, untested way to lose history. The file is IDEMPOTENT instead (IF NOT EXISTS,
-- DROP IF EXISTS then ADD), because the runner re-applies a file an old psql loop may already have run. There is no faithful inverse to offer for the data
-- either: turning a `cancelled` item into `dead` would fabricate a settled result for work that was never done.
--
-- OWNERSHIP follows 0018/0019: the migrating role alters tables that verify_owner owns (the role is a member of it). No new privilege: verify_app already
-- holds SELECT, INSERT, UPDATE on verify.jobs and verify.work_items (0009), which covers the new column and the new status value. Adds no REVOKE.

DO $$
BEGIN
    IF to_regclass('verify.jobs') IS NULL OR to_regclass('verify.work_items') IS NULL OR to_regclass('verify.job_rows') IS NULL THEN
        RAISE EXCEPTION '0020: verify.jobs, verify.work_items and verify.job_rows do not exist; migrations 0009, 0016 and 0018 must run first'
            USING ERRCODE = '55000';
    END IF;
END
$$;

-- 1. jobs --------------------------------------------------------------------------------------------------------------------------------
ALTER TABLE verify.jobs ADD COLUMN IF NOT EXISTS cancelled_at timestamptz;

COMMENT ON COLUMN verify.jobs.cancelled_at IS
    'When the caller cancelled the job (0020; POST /v1/jobs/{id}/cancel), set once with the transaction that moved its unclaimed work items to cancelled; NULL = never cancelled. Consulted by the claim (DequeueReady), by requeue and lease reclaim (which end an item as cancelled instead of returning it to the queue) and by the drainer just before a probe starts, so nothing of a cancelled job is claimed or probed after the commit. Surfaces as the boolean cancel_requested on the status route; never a job status word.';

-- 2. work_items --------------------------------------------------------------------------------------------------------------------------
ALTER TABLE verify.work_items DROP CONSTRAINT IF EXISTS valid_work_item_status;
ALTER TABLE verify.work_items ADD CONSTRAINT valid_work_item_status
    CHECK (status IN ('ready', 'in_flight', 'waiting_retry', 'settled', 'dead', 'cancelled')) NOT VALID;
ALTER TABLE verify.work_items VALIDATE CONSTRAINT valid_work_item_status;

COMMENT ON COLUMN verify.work_items.status IS
    'ready -> in_flight -> {settled | waiting_retry -> ready | dead}, or cancelled (0020): terminal and free, never probed, no verdict, plaintext purged; only a not-yet-claimed item (ready, waiting_retry) is cancelled by the caller, an in_flight one finishes and settles, and a requeue or reclaim of an item whose job was cancelled ends as cancelled. Nothing leaves cancelled.';

-- 3. Self-check --------------------------------------------------------------------------------------------------------------------------
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_attribute a
        WHERE a.attrelid = 'verify.jobs'::regclass AND a.attname = 'cancelled_at' AND NOT a.attisdropped) THEN
        RAISE EXCEPTION '0020: verify.jobs.cancelled_at is missing after the migration' USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint c
        WHERE c.conrelid = 'verify.work_items'::regclass AND c.conname = 'valid_work_item_status' AND c.convalidated
          AND pg_get_constraintdef(c.oid) LIKE '%cancelled%') THEN
        RAISE EXCEPTION '0020: valid_work_item_status does not accept cancelled (or is not validated) after the migration' USING ERRCODE = '55000';
    END IF;
END
$$;
