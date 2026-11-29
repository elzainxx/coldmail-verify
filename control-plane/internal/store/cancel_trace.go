package store

// cancel_trace.go — where the time of a cancel goes (ADR-0025, "the numbers").
//
// A cancel call, and a maintenance pass, are made of steps that can each be slow for a different reason on a different stack: waiting for a pooled connection,
// waiting for the job row's lock, one chunk of the sweep, the status read that answers the call. The platform's 100,000-row proof saw ONE call last 45 s and could
// not say which step it was. So the store can be handed a CancelTrace through the context (WithCancelTrace): CancelJob and SweepCancelledJobs fill it in, and the
// caller (the handler, the maintenance loop) prints ONE line with all of it. Nothing in it is an address, a key or a message: counts, durations and a job id.
// A context without a trace costs nothing and behaves as before.

import (
	"context"
	"time"
)

// CancelTrace is filled by PG.CancelJob and PG.SweepCancelledJobs when the context carries one. Durations are milliseconds.
type CancelTrace struct {
	BudgetMS       int64 // the sweep's time budget this call ran with
	ListMS         int64 // maintenance: finding the cancelled jobs that still hold unclaimed rows
	LockMS         int64 // the SELECT ... FOR UPDATE of the job row (waiting for it included); 0 when the call was a repeat that took no lock
	MarkMS         int64 // markCancelled as a whole: the lock-free read, the lock, the completeness check, the commit of cancelled_at
	SweepMS        int64 // the whole sweep, every chunk and every wait for a connection included
	Jobs           int   // maintenance: how many jobs the pass swept
	Workers        int   // sweep workers run in parallel
	Chunks         int   // chunk statements that finished
	Rows           int   // rows those chunks moved to cancelled
	SlowestChunkMS int64 // the longest chunk statement
	ChunkSize      int   // the chunk size the sweep ended at (it adapts to how long a chunk takes)
	AcquireWaitMS  int64 // time the sweep workers spent waiting for a pooled connection
	PoolAcquired   int32 // connections in use when the call ended
	PoolMax        int32 // the pool's size
	PoolWaits      int64 // acquires, by anyone, that had to wait for a connection during the call
	PoolWaitMS     int64 // time, by anyone, spent waiting for a connection during the call
}

type cancelTraceKey struct{}

// WithCancelTrace returns a context that carries a fresh CancelTrace, and the trace.
func WithCancelTrace(ctx context.Context) (context.Context, *CancelTrace) {
	tr := &CancelTrace{}
	return context.WithValue(ctx, cancelTraceKey{}, tr), tr
}

func cancelTraceFrom(ctx context.Context) *CancelTrace {
	tr, _ := ctx.Value(cancelTraceKey{}).(*CancelTrace)
	return tr
}

type withUnsweptKey struct{}

// WithUnswept asks JobStatusSnapshot to fill JobSnapshot.Unswept. Only the cancel's answer carries that number, and counting a cancelled job's unclaimed rows
// walks the status index, which holds an entry for every row the sweep has just moved until autovacuum removes them; a status poll that does not show the number
// must not pay for it, so it is computed only for a caller that asks. (The in-memory store always computes it: it is free there.)
func WithUnswept(ctx context.Context) context.Context {
	return context.WithValue(ctx, withUnsweptKey{}, true)
}

func wantsUnswept(ctx context.Context) bool {
	v, _ := ctx.Value(withUnsweptKey{}).(bool)
	return v
}

func msSince(t time.Time) int64 { return time.Since(t).Milliseconds() }

// poolMark is the pool's cumulative wait counters at one moment, to be subtracted from a later one.
type poolMark struct {
	waits    int64
	waitTime time.Duration
}

func (p *PG) poolMark() poolMark {
	s := p.pool.Stat()
	return poolMark{waits: s.EmptyAcquireCount(), waitTime: s.EmptyAcquireWaitTime()}
}

// fillPool records the pool's state and what it spent waiting since `from` into the trace.
func (p *PG) fillPool(tr *CancelTrace, from poolMark) {
	s := p.pool.Stat()
	tr.PoolAcquired, tr.PoolMax = s.AcquiredConns(), s.MaxConns()
	tr.PoolWaits = s.EmptyAcquireCount() - from.waits
	tr.PoolWaitMS = (s.EmptyAcquireWaitTime() - from.waitTime).Milliseconds()
}
