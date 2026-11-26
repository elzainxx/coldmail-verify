package store

// postgres_cancel.go — cancelling a bulk job on Postgres (migration 0020, ADR-0023): CancelJob, the drainer's gate ReleaseCancelledWorkItem, and the
// helper that makes a requeue or a lease reclaim unable to turn a cancelled job's item back into work.
//
// THE PROTOCOL, in one place, because the guarantee is a property of several statements and not of any one of them.
//
//	cancel      tx: lock the job row FOR UPDATE                          -> read cancelled_at, decide the outcome
//	                set jobs.cancelled_at (once)
//	                sweep: ready | waiting_retry work items of the job  -> cancelled   (a fresh statement, so a fresh snapshot)
//	claim       ONE statement: leases an item only if it is ready|waiting_retry AND its job is not cancelled (DequeueReady)
//	gate        ONE statement, just before a probe: an item leased to this worker whose job is cancelled -> cancelled (ReleaseCancelledWorkItem)
//	requeue /   tx: move the item(s) back to the queue (work item rows locked), THEN lock the job row(s) FOR SHARE, THEN, in a fresh
//	reclaim         statement, move to cancelled whichever of them belong to a cancelled job (foldRequeuedIntoCancelled)
//	settle      unchanged: it needs status 'in_flight' and the lease, which a cancelled item no longer has -> ErrLeaseLost, the stale holder's
//	            result is discarded (and an item that was in flight when the cancel committed settles normally: the cancel never touches it)
//
// WHY EVERY OVERLAP ENDS RIGHT. The job row is the ONE serialisation point: the cancel holds it exclusively from before it reads cancelled_at until it
// commits; requeue and reclaim take it SHARED before they read cancelled_at, and read it in a statement that starts after the lock was granted.
//   - cancel first: the requeue/reclaim waits for the commit, then sees cancelled_at, and ends its items as `cancelled`. The cancel's own sweep did not
//     see them (they were in_flight in its snapshot), which is why the fold exists.
//   - requeue/reclaim first: the cancel waits for its commit, then sweeps in a statement that starts after the lock was granted, so it sees the
//     returned item (ready / waiting_retry) and cancels it.
//   - claim: needs no lock. Its statement either leases the item before the cancel commits (then it is "in flight": the cancel leaves it alone and
//     the gate stops it before a probe if the cancel has committed by then), or finds the row `cancelled` (the inner predicate is re-checked on the
//     locked row version once the cancel's row lock is released), or skips the row while the cancel holds it (SKIP LOCKED).
// Lock order is work item row, THEN job row, in the requeue, the reclaim and the settle alike; the cancel takes the job row first but then only locks
// work items that are ready or waiting_retry, which none of the others holds (they hold in_flight rows), so no cycle exists.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// cancelSweepSQL moves every not-yet-claimed work item of the job to `cancelled`: terminal, free (no verdict, no LOG row), plaintext purged (DR-4,
// exactly as the settlement purges it), lease cleared. ready and waiting_retry are exactly the statuses a claim can lease; in_flight is deliberately
// not matched (an item already leased finishes and settles).
const cancelSweepSQL = `
UPDATE verify.work_items
SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = $2
WHERE job_id = $1 AND status IN ('ready', 'waiting_retry')`

// CancelJob: see Store.CancelJob.
func (p *PG) CancelJob(ctx context.Context, jobID, ownerUserID string) (vocab.CancelOutcome, bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("store: cancel job begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after commit is a no-op; on the no-op outcomes it discards nothing

	// The owner predicate is IN the query (a job that is not the caller's matches no row, exactly like GetJob: the handler's 404 for both), and the row
	// is locked for the whole transaction. nullStr maps "" to NULL, and `owner_user_id = NULL` matches nothing.
	var alreadyCancelled bool
	err = tx.QueryRow(ctx,
		`SELECT cancelled_at IS NOT NULL FROM verify.jobs WHERE id = $1 AND owner_user_id = $2 FOR UPDATE`,
		jobID, nullStr(ownerUserID)).Scan(&alreadyCancelled)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil // no such job, or not yours: indistinguishable by design
	}
	if err != nil {
		return "", false, fmt.Errorf("store: cancel job lock: %w", err)
	}

	outcome := vocab.CancelAlreadyCancelled
	if !alreadyCancelled {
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
		outcome = vocab.CancelCancelled
	}
	// The sweep runs for a repeat too: it matches nothing in every reachable state (a requeue or reclaim that returned an item to the queue folds it into
	// `cancelled` itself), and is what makes a repeated cancel converge a job even if one ever did slip through.
	if _, err := tx.Exec(ctx, cancelSweepSQL, jobID, vocab.ReasonCancelledByCaller); err != nil {
		return "", false, fmt.Errorf("store: cancel job sweep: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, fmt.Errorf("store: cancel job commit: %w", err)
	}
	return outcome, true, nil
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
