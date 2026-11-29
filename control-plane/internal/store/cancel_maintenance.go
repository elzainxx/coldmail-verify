package store

// cancel_maintenance.go — finishing a cancel that nobody repeats (ADR-0025).
//
// POST /v1/jobs/{id}/cancel commits jobs.cancelled_at first and then sweeps the job's unclaimed rows in bounded chunks, and a call answers when its time budget
// is spent, so a big job can still hold unclaimed rows when the answer goes out. The platform repeats the call at every tick until the job is complete, and
// each repeat sweeps more. This loop is the second road to the same end: it finds the cancelled jobs that still hold unclaimed rows and sweeps them, so a job
// converges even when no caller repeats the call (a caller that went away, or a process that restarted between the commit of cancelled_at and the end of the
// sweep). It touches only jobs a caller already cancelled, and nothing it does is visible except that the rows are cancelled sooner.
//
// It deliberately does NOT stop at kill-switch Rung 4: the cancel route is not stopped there either (it takes no work and produces no verdict; it only
// withdraws queued work), and this loop only completes what that route started.

import (
	"context"
	"time"
)

// CancelSweeper is what the maintenance loop needs. *PG and *MemStore implement it.
type CancelSweeper interface {
	// SweepCancelledJobs sweeps the unclaimed rows of cancelled jobs, in bounded chunks, until none is left or the budget is used (at least one chunk
	// always runs when there is any work), and returns how many rows it moved.
	SweepCancelledJobs(ctx context.Context, budget time.Duration) (swept int, err error)
}

var (
	_ CancelSweeper = (*PG)(nil)
	_ CancelSweeper = (*MemStore)(nil)
)

const (
	// CancelSweepBusyEvery is the wait after a pass that moved rows (there may be more).
	CancelSweepBusyEvery = 2 * time.Second
	// CancelSweepIdleEvery is the wait after a pass that moved nothing, or failed. A pass on an idle system is one cheap query, so this is a cadence and not
	// a tuning dial: an unswept row is already unclaimable, and the caller's own repeat is the fast road.
	CancelSweepIdleEvery = 30 * time.Second

	// cancelSweepPassMargin is added to the budget to bound ONE pass's database work: a safety net for a statement that hangs, not an operator dial.
	cancelSweepPassMargin = 30 * time.Second
)

// RunCancelSweepMaintenance runs a pass immediately (so a process that starts after a crash finishes the sweeps the crash interrupted within seconds; it does
// NOT block serving) and then keeps passing until ctx is done: busyEvery after a pass that moved rows, idleEvery after one that moved none or failed. A failed
// pass is logged and the loop continues: a transient database error must never take the control plane down, and the log line says what it costs.
func RunCancelSweepMaintenance(ctx context.Context, sw CancelSweeper, budget, busyEvery, idleEvery time.Duration, logf func(format string, args ...any)) {
	for {
		pctx, cancel := context.WithTimeout(ctx, budget+cancelSweepPassMargin)
		swept, err := sw.SweepCancelledJobs(pctx, budget)
		cancel()
		wait := idleEvery
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			logf("cancel-sweep: maintenance pass FAILED (%v) — rows of cancelled jobs stay unclaimable and are swept by the next pass or by the next repeat of the cancel; retrying in %s", err, idleEvery)
		case swept > 0:
			logf("cancel-sweep: moved %d unclaimed row(s) of cancelled job(s) to cancelled", swept)
			wait = busyEvery
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}
