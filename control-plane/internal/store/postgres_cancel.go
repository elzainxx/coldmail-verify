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
	"errors"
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
// = DefaultCancelSweepChunk). main calls it once, from TM_CANCEL_SWEEP_BUDGET_MS, before the store serves; a test calls it before it starts. It is not safe
// to call while the store is in use.
func (p *PG) SetCancelSweep(budget time.Duration, chunk int) {
	if budget < 0 {
		budget = 0
	}
	if chunk <= 0 {
		chunk = DefaultCancelSweepChunk
	}
	p.cancelBudget, p.cancelChunk = budget, chunk
}

// cancelSweepChunkSQL moves up to $3 not-yet-claimed work items of the job to `cancelled`: terminal, free (no verdict, no LOG row), plaintext purged (DR-4,
// exactly as the settlement purges it), lease cleared. ready and waiting_retry are exactly the statuses a claim can lease; in_flight is deliberately not
// matched (an item already leased finishes and settles). The rows are chosen and locked by the CTE (SKIP LOCKED: a row a claim holds is left to it, and the
// sweep never queues behind the drainer), the same shape as the claim itself (dequeueReadySQL); the status predicate is re-checked on the locked row version by
// the UPDATE. One statement is one transaction: a chunk either commits whole or not at all.
//
// THE CTE IS MATERIALIZED, ON PURPOSE. The first version of this statement was `UPDATE ... WHERE id IN (SELECT ... FOR UPDATE SKIP LOCKED LIMIT n)`, and a table
// with no fresh statistics (a bulk load not yet analysed) makes the planner re-run that subquery once per outer row, quadratically, holding every lock it takes.
// A MATERIALIZED CTE is evaluated once whatever the planner does around it (the claim is where this was found: see dequeueReadySQL and ADR-0025).
const cancelSweepChunkSQL = `
WITH picked AS MATERIALIZED (
  SELECT w.id FROM verify.work_items w
  WHERE w.job_id = $1 AND w.status IN ('ready', 'waiting_retry')
  FOR UPDATE OF w SKIP LOCKED
  LIMIT $3
)
UPDATE verify.work_items w
SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = $2
FROM picked
WHERE w.id = picked.id AND w.status IN ('ready', 'waiting_retry')`

// cancelledJobsWithWorkSQL lists the cancelled jobs that still hold unclaimed work items, oldest cancel first. A job whose cancel is complete (every
// unclaimed row swept) is not in it.
const cancelledJobsWithWorkSQL = `
SELECT j.id::text FROM verify.jobs j
WHERE j.cancelled_at IS NOT NULL
  AND EXISTS (SELECT 1 FROM verify.work_items w WHERE w.job_id = j.id AND w.status IN ('ready', 'waiting_retry'))
ORDER BY j.cancelled_at
LIMIT $1`

// CancelJob: see Store.CancelJob. Two steps: markCancelled decides the outcome and commits cancelled_at (a short transaction), then sweepJob moves the
// unclaimed rows in bounded chunks. A call that runs out of budget returns normally with rows left; JobStatusSnapshot says how many.
func (p *PG) CancelJob(ctx context.Context, jobID, ownerUserID string) (vocab.CancelOutcome, bool, error) {
	outcome, known, err := p.markCancelled(ctx, jobID, ownerUserID)
	if err != nil || !known || outcome == vocab.CancelAlreadyComplete {
		return outcome, known, err
	}
	// The sweep runs for a repeat too (outcome already_cancelled): that is what carries a cancel that was cut off, or that ran out of budget, to its end
	// when the caller repeats it; and it converges a straggler (an item added to a cancelled job) even if one ever did slip through.
	if _, err := p.sweepJob(ctx, jobID, p.cancelBudget); err != nil {
		return "", false, fmt.Errorf("store: cancel job sweep: %w", err)
	}
	return outcome, true, nil
}

// markCancelled is tx A of the protocol: decide the outcome and, for a first cancel of an unfinished job, commit jobs.cancelled_at. It touches no work item.
func (p *PG) markCancelled(ctx context.Context, jobID, ownerUserID string) (vocab.CancelOutcome, bool, error) {
	// The owner predicate is IN the query (a job that is not the caller's matches no row, exactly like GetJob: the handler's 404 for both). nullStr maps ""
	// to NULL, and `owner_user_id = NULL` matches nothing.
	//
	// First, without a lock: cancelled_at is written once and never cleared, so a job that already shows it is already cancelled, and a repeat (the platform
	// repeats the call at every tick) neither waits for a lock nor holds one.
	var cancelled bool
	err := p.pool.QueryRow(ctx,
		`SELECT cancelled_at IS NOT NULL FROM verify.jobs WHERE id = $1 AND owner_user_id = $2`,
		jobID, nullStr(ownerUserID)).Scan(&cancelled)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil // no such job, or not yours: indistinguishable by design
	}
	if err != nil {
		return "", false, fmt.Errorf("store: cancel job read: %w", err)
	}
	if cancelled {
		return vocab.CancelAlreadyCancelled, true, nil
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("store: cancel job begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after commit is a no-op; on the no-op outcomes it discards nothing

	// Now with the lock, and read again: another cancel may have won it between the two reads.
	err = tx.QueryRow(ctx,
		`SELECT cancelled_at IS NOT NULL FROM verify.jobs WHERE id = $1 AND owner_user_id = $2 FOR UPDATE`,
		jobID, nullStr(ownerUserID)).Scan(&cancelled)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: cancel job lock: %w", err)
	}
	if cancelled {
		return vocab.CancelAlreadyCancelled, true, nil
	}
	var complete bool
	if err := tx.QueryRow(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM verify.work_items WHERE job_id = $1 AND status NOT IN ('settled', 'dead', 'cancelled'))`,
		jobID).Scan(&complete); err != nil {
		return "", false, fmt.Errorf("store: cancel job completion: %w", err)
	}
	if complete {
		// Every row is already final: nothing to cancel, nothing is written, and the job is NOT marked cancelled.
		return vocab.CancelAlreadyComplete, true, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE verify.jobs SET cancelled_at = now() WHERE id = $1`, jobID); err != nil {
		return "", false, fmt.Errorf("store: cancel job mark: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, fmt.Errorf("store: cancel job commit: %w", err)
	}
	return vocab.CancelCancelled, true, nil
}

// sweepJob moves the job's unclaimed work items to `cancelled` in chunks of p.cancelChunk rows, each chunk one statement that commits on its own, until a chunk
// takes fewer rows than it asked for (nothing more to take right now) or the budget cannot fit another chunk. At least one chunk always runs, so every call
// makes progress, and a context that ends mid-way keeps the chunks already committed. It returns the number of rows moved.
//
// "Fits another chunk" is judged from the last chunk's own duration: the call answers within the budget plus the error of that estimate, not budget plus a
// whole chunk on a stack whose chunks are slow.
func (p *PG) sweepJob(ctx context.Context, jobID string, budget time.Duration) (int, error) {
	chunk := p.cancelChunk
	if chunk <= 0 {
		chunk = DefaultCancelSweepChunk
	}
	deadline := time.Now().Add(budget)
	swept := 0
	for {
		started := time.Now()
		tag, err := p.pool.Exec(ctx, cancelSweepChunkSQL, jobID, vocab.ReasonCancelledByCaller, chunk)
		if err != nil {
			return swept, err
		}
		n := int(tag.RowsAffected())
		swept += n
		if n < chunk {
			return swept, nil
		}
		if time.Until(deadline) < time.Since(started) {
			return swept, nil
		}
	}
}

// SweepCancelledJobs is the maintenance form of the sweep (CancelSweeper): for every cancelled job that still holds unclaimed rows (oldest cancel first, at most
// cancelSweepJobsPerPass per pass), sweep in chunks until the budget is used. It exists so a job converges even when nobody repeats the cancel (the platform
// repeats it at every tick, but a platform that stopped, or a process that restarted between the commit of cancelled_at and the end of the sweep, must not leave
// rows behind). It is not caller-scoped: it moves rows only of jobs that a caller already cancelled, and shows nothing of them. Returns the rows moved.
func (p *PG) SweepCancelledJobs(ctx context.Context, budget time.Duration) (int, error) {
	rows, err := p.pool.Query(ctx, cancelledJobsWithWorkSQL, cancelSweepJobsPerPass)
	if err != nil {
		return 0, fmt.Errorf("store: cancelled jobs with unclaimed work: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: cancelled jobs with unclaimed work scan: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("store: cancelled jobs with unclaimed work rows: %w", err)
	}

	deadline := time.Now().Add(budget)
	swept := 0
	for i, id := range ids {
		left := time.Until(deadline)
		if left < 0 {
			left = 0
		}
		if i > 0 && left == 0 {
			break // the first job always gets a chunk; the others only if the pass has time left
		}
		n, err := p.sweepJob(ctx, id, left)
		swept += n
		if err != nil {
			return swept, fmt.Errorf("store: sweep cancelled job: %w", err)
		}
	}
	return swept, nil
}

// ReleaseCancelledWorkItem: see Store.ReleaseCancelledWorkItem. One statement; it joins the job so the decision and the transition cannot be
// separated by another statement.
func (p *PG) ReleaseCancelledWorkItem(ctx context.Context, itemID, workerID string) (bool, error) {
	const q = `
UPDATE verify.work_items w
SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = $3
FROM verify.jobs j
WHERE w.id = $1 AND w.locked_by = $2 AND w.status = 'in_flight' AND j.id = w.job_id AND j.cancelled_at IS NOT NULL`
	tag, err := p.pool.Exec(ctx, q, itemID, workerID, vocab.ReasonCancelledByCaller)
	if err != nil {
		return false, fmt.Errorf("store: release cancelled work item: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// foldRequeuedIntoCancelled is the second half of every transition that returns a work item to the queue (RequeueWorkItem, ReclaimExpiredLeases),
// run in the SAME transaction after the item was moved: it takes a share lock on the job rows the items belong to (in id order), and then, in a
// fresh statement, moves the items whose job is cancelled to `cancelled`. See the protocol at the top of this file. ids that have no job (a singular
// queued check) are untouched. It is a no-op for an empty ids.
func foldRequeuedIntoCancelled(ctx context.Context, tx pgx.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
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
