package store

// postgres_cancel.go — cancelling a bulk job on Postgres (migration 0020, ADR-0023; the bounded sweep, ADR-0025): CancelJob, the maintenance sweep of
// cancelled jobs, the drainer's gate ReleaseCancelledWorkItem, and the helper that makes a requeue or a lease reclaim unable to turn a cancelled job's item
// back into work.
//
// THE PROTOCOL, in one place, because the guarantee is a property of several statements and not of any one of them.
//
//	cancel      tx A (short): lock the job row FOR UPDATE                -> read cancelled_at, decide the outcome
//	                          set jobs.cancelled_at (once)                  COMMIT (the lock is released here)
//	            then the SWEEP, in chunks, each chunk ONE statement (its own transaction) that takes no lock on the job row:
//	                          ready | waiting_retry work items of the job  -> cancelled   (a fresh statement per chunk, so a fresh snapshot; SKIP LOCKED)
//	claim       ONE statement: leases an item only if it is ready|waiting_retry AND its job is not cancelled (DequeueReady)
//	gate        ONE statement, just before a probe: an item leased to this worker whose job is cancelled -> cancelled (ReleaseCancelledWorkItem)
//	requeue /   tx: move the item(s) back to the queue (work item rows locked), THEN lock the job row(s) FOR SHARE, THEN, in a fresh
//	reclaim         statement, move to cancelled whichever of them belong to a cancelled job (foldRequeuedIntoCancelled)
//	settle      unchanged: it needs status 'in_flight' and the lease, which a cancelled item no longer has -> ErrLeaseLost, the stale holder's
//	            result is discarded (and an item that was in flight when the cancel committed settles normally: the cancel never touches it)
//
// WHY THE SWEEP IS CHUNKED (ADR-0025). Until Phase 8 the sweep was one UPDATE of every unclaimed row, inside the transaction that also set cancelled_at, inside
// the request. A job of 50,000 or 100,000 rows needed longer than the platform waits (15 s per attempt), the platform's timeout cancelled the request, the
// statement was cancelled, the whole transaction rolled back (cancelled_at included), and the next tick started the same sweep from nothing: for ever. Now
// cancelled_at is committed FIRST (so the request is cheap, and from that moment nothing of the job can be claimed), and the rows are moved in chunks that each
// commit, so a request that is cut off keeps every chunk it finished, and the next call (or the maintenance loop, SweepCancelledJobs) continues from there.
//
// WHY EVERY OVERLAP ENDS RIGHT. The job row is the ONE serialisation point: the cancel holds it exclusively from before it reads cancelled_at until it
// commits (tx A); requeue and reclaim take it SHARED before they read cancelled_at, and read it in a statement that starts after the lock was granted. The
// sweep needs no lock of its own: every chunk starts after A committed, and everything that could put an item back into ready | waiting_retry after that
// folds itself into `cancelled` (below), so the sweep only ever has the items that were already there to take.
//   - cancel first: the requeue/reclaim waits for A's commit, then sees cancelled_at, and ends its items as `cancelled`. The sweep did not see them (they
//     were in_flight in its snapshot), which is why the fold exists.
//   - requeue/reclaim first: A waits for its commit, then the sweep, whose statements start after that, sees the returned item (ready / waiting_retry) and
//     cancels it.
//   - claim: needs no lock. A claim whose statement starts after A's commit finds no item of the job (the CTE predicate checks the job's cancelled_at,
//     and a swept item is no longer ready). A claim whose statement started BEFORE A's commit may lease an item whatever the sweep has done so far: it is
//     then "in flight" (the cancel leaves it alone) and the gate stops it before a probe, because the gate is a statement that starts after the lease.
//   - a chunk and a claim on the same row: both use FOR UPDATE SKIP LOCKED, so each skips what the other holds. A row the chunk skipped is either leased
//     (in flight, not the sweep's) or still ready (the claim failed) and is taken by the next chunk or the next pass; the count of rows still in the queue is
//     what a call reports (JobSnapshot.Unswept), so the caller can see the difference.
//   - between A's commit and the end of the sweep the job is cancelled and still holds ready rows. That state is safe by construction: nothing claims them,
//     the job is not `complete` (they are non-terminal), the listing does not serve them (it serves rows with an outcome), and they hold no lease, so no
//     settle can touch them.
//
// Lock order is work item row, THEN job row, in the requeue, the reclaim and the settle alike; the cancel takes the job row only (tx A, which locks no work
// item) and the chunks lock work items only, so no cycle exists.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coldmail-verify/control-plane/internal/vocab"
)

const (
	// DefaultCancelSweepBudget is how long one CancelJob call keeps sweeping before it answers with whatever is left (TM_CANCEL_SWEEP_BUDGET_MS). It is below
	// the platform's per-attempt timeout (15 s) on purpose: the answer must arrive while the platform is still listening.
	DefaultCancelSweepBudget = 8 * time.Second
	// DefaultCancelSweepChunk is how many rows one sweep statement takes. Not an operator dial: it bounds one statement's lock footprint and run time, a
	// safety bound like rawPartitionTickTimeout. 5,000 rows keep a statement to about a second on a slow disk (three index entries and one WAL record per row).
	DefaultCancelSweepChunk = 5000

	// cancelSweepJobsPerPass bounds how many cancelled jobs one maintenance pass looks at (oldest cancel first); the rest wait for the next pass.
	cancelSweepJobsPerPass = 20
)

// SetCancelSweep sets the cancel sweep's budget (how long one call keeps taking chunks; 0 = exactly one chunk per call) and chunk (rows per statement; <= 0
// = DefaultCancelSweepChunk; the sweep adapts the size it actually uses between cancelSweepMinChunk and this). main calls it once, from TM_CANCEL_SWEEP_BUDGET_MS, before the store serves; a test calls it before it starts. It is not safe
// to call while the store is in use.
func (p *PG) SetCancelSweep(budget time.Duration, chunk int) {
	if budget < 0 {
		budget = 0
	}
	if chunk <= 0 {
		chunk = DefaultCancelSweepChunk
	}
	p.cancelBudget, p.cancelChunk = budget, chunk
	p.chunkHint.Store(0) // the chunk size the sweeps had learned belonged to the old maximum
}

// cancelSweepChunkSQL moves up to $3 not-yet-claimed work items of the job to `cancelled`: terminal, free (no verdict, no LOG row), plaintext purged (DR-4,
// exactly as the settlement purges it), lease cleared. ready and waiting_retry are exactly the statuses a claim can lease; in_flight is deliberately not
// matched (an item already leased finishes and settles). The rows are chosen and locked by the ARRAY subselect (SKIP LOCKED: a row a claim holds is left to it, and the
// sweep never queues behind the drainer), the same shape as the claim itself (dequeueReadySQL); the status predicate is re-checked on the locked row version by
// the UPDATE. Each chunk is its own transaction (it runs in `guarded`, with the plan guard on): a chunk either commits whole or not at all.
//
// THE SHAPE HAS HAD THREE FORMS, each found by a runner (ADR-0025 and plan_guard.go):
//
//   - `WHERE id IN (SELECT ... FOR UPDATE SKIP LOCKED LIMIT n)`: re-run once per outer row on a table with no fresh statistics (found with the claim, round 2);
//   - `WITH picked AS MATERIALIZED (...) UPDATE ... FROM picked WHERE w.id = picked.id`: the rows are chosen once, but HOW picked is joined to the table is the planner's, and
//     with stale statistics (a table analysed while nearly empty, then bulk-loaded) it chose a nested loop with a sequential scan of the 100,000-row table PER PICKED ROW:
//     one chunk of 5,000 ran for more than 45 s on one CPU, the same statement 144 ms a few seconds after autoanalyze (round 4);
//   - this one: the picked ids are an ARRAY(subselect), evaluated once, and the table is reached through `id = ANY(array)`: no join for the planner to get wrong, a
//     primary-key probe per id, linear in the chunk whatever the statistics say.
const cancelSweepChunkSQL = `
UPDATE verify.work_items
SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = $2
WHERE id = ANY(ARRAY(
  SELECT w.id FROM verify.work_items w
  WHERE w.job_id = $1 AND w.status IN ('ready', 'waiting_retry')
  FOR UPDATE OF w SKIP LOCKED
  LIMIT $3))
  AND status IN ('ready', 'waiting_retry')`

// cancelledJobsWithWorkSQL lists the cancelled jobs that still hold unclaimed work items, oldest cancel first. A job whose cancel is complete (every
// unclaimed row swept) is not in it.
const cancelledJobsWithWorkSQL = `
SELECT j.id::text FROM verify.jobs j
WHERE j.cancelled_at IS NOT NULL
  AND EXISTS (SELECT 1 FROM verify.work_items w WHERE w.job_id = j.id AND w.status IN ('ready', 'waiting_retry'))
ORDER BY j.cancelled_at
LIMIT $1`

// ReleaseCancelledWorkItem: see Store.ReleaseCancelledWorkItem. One statement; it joins the job so the decision and the transition cannot be
// separated by another statement.
func (p *PG) ReleaseCancelledWorkItem(ctx context.Context, itemID, workerID string) (bool, error) {
	const q = `
UPDATE verify.work_items w
SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = $3
FROM verify.jobs j
WHERE w.id = $1 AND w.locked_by = $2 AND w.status = 'in_flight' AND j.id = w.job_id AND j.cancelled_at IS NOT NULL`
	// One row by primary key joined to its job by primary key: guarded (plan_guard.go) so that stays true whatever the statistics of the table say.
	var released bool
	err := p.guarded(ctx, true, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, q, itemID, workerID, vocab.ReasonCancelledByCaller)
		if err != nil {
			return err
		}
		released = tag.RowsAffected() == 1
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("store: release cancelled work item: %w", err)
	}
	return released, nil
}

// foldRequeuedIntoCancelled is the second half of every transition that returns a work item to the queue (RequeueWorkItem, ReclaimExpiredLeases),
// run in the SAME transaction after the item was moved: it takes a share lock on the job rows the items belong to (in id order), and then, in a
// fresh statement, moves the items whose job is cancelled to `cancelled`. See the protocol at the top of this file. ids that have no job (a singular
// queued check) are untouched. It is a no-op for an empty ids.
func foldRequeuedIntoCancelled(ctx context.Context, tx pgx.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Both statements below join the listed items to jobs: for the rest of this transaction the planner probes indexes and builds and scans nothing (plan_guard.go), so a
	// requeue or a reclaim costs the size of its list, however stale the statistics of the 100,000-row table it touches.
	if _, err := tx.Exec(ctx, planGuardSQL); err != nil {
		return fmt.Errorf("store: requeue: plan guard: %w", err)
	}
	// Lock the jobs. A statement of its own, so that the statement below starts after the lock was granted and therefore sees a cancel that committed
	// while we waited (read committed gives each statement its own snapshot).
	rows, err := tx.Query(ctx, `
SELECT j.id FROM verify.jobs j
WHERE j.id IN (SELECT w.job_id FROM verify.work_items w WHERE w.id = ANY($1::text[]::uuid[]) AND w.job_id IS NOT NULL)
ORDER BY j.id
FOR SHARE OF j`, ids)
	if err != nil {
		return fmt.Errorf("store: requeue: lock jobs: %w", err)
	}
	for rows.Next() { // read every row: the locks are taken as the rows are produced, and the connection must be free for the next statement
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: requeue: lock jobs: %w", err)
	}
	if _, err := tx.Exec(ctx, `
UPDATE verify.work_items w
SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = $2
FROM verify.jobs j
WHERE w.id = ANY($1::text[]::uuid[]) AND w.status IN ('ready', 'waiting_retry') AND j.id = w.job_id AND j.cancelled_at IS NOT NULL`,
		ids, vocab.ReasonCancelledByCaller); err != nil {
		return fmt.Errorf("store: requeue: fold into cancelled: %w", err)
	}
	return nil
}
