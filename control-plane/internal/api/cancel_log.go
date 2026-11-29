package api

// cancel_log.go — the one line a cancel call writes about where its time went (ADR-0025, "the numbers").
//
// The platform's 100,000-row proof saw ONE cancel call last 45 s and had nothing to say which step it was: the wait for a pooled connection, the lock on the job row,
// a slow chunk of the sweep, or the read that builds the answer. Each call now logs one line with every one of them, so the next run names it. The line carries counts,
// durations and the job id only: no address, no key, no message, no caller.
//
//	cancel: job=<id> outcome=<o> mark_ms=<> sweep_ms=<> chunks=<n> rows=<n> slowest_chunk_ms=<> snapshot_ms=<> total_ms=<> remaining=<n> budget_ms=<> auth_ms=<>
//	        lock_ms=<> workers=<n> chunk_size=<n> acquire_wait_ms=<> pool=<in use>/<size> pool_waits=<n> pool_wait_ms=<>
//
// outcome is one of the three cancel outcomes, or not_found (a job that is absent or not the caller's) or error (the call failed). remaining is -1 when the call
// ended before the answer's read. pool_waits and pool_wait_ms are the pool's own counters over the call, so they include other requests' waits: they say whether the
// pool was short of connections while this call ran. (A chunk over a second, and a wait for a connection over a second, are logged on a line of their own by the store.)

import (
	"log"
	"time"

	"github.com/coldmail-verify/control-plane/internal/store"
)

// cancelLogf is where the line goes (log.Printf; a test replaces it to read the line).
var cancelLogf = log.Printf

type cancelCallLog struct {
	job        string
	began      time.Time
	authMS     int64
	snapshotMS int64
	remaining  int
	outcome    string
	trace      *store.CancelTrace
}

func (c *cancelCallLog) emit() {
	t := c.trace
	cancelLogf("cancel: job=%s outcome=%s mark_ms=%d sweep_ms=%d chunks=%d rows=%d slowest_chunk_ms=%d snapshot_ms=%d total_ms=%d remaining=%d budget_ms=%d auth_ms=%d lock_ms=%d workers=%d chunk_size=%d acquire_wait_ms=%d pool=%d/%d pool_waits=%d pool_wait_ms=%d",
		c.job, c.outcome, t.MarkMS, t.SweepMS, t.Chunks, t.Rows, t.SlowestChunkMS, c.snapshotMS, time.Since(c.began).Milliseconds(), c.remaining,
		t.BudgetMS, c.authMS, t.LockMS, t.Workers, t.ChunkSize, t.AcquireWaitMS, t.PoolAcquired, t.PoolMax, t.PoolWaits, t.PoolWaitMS)
}
