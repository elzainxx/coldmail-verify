package store

// postgres_cancel_sweep.go — the cancel call and its sweep (ADR-0025), with the timing a runner needs to see where a slow cancel spends its time.
//
// The protocol these functions keep is the one at the top of postgres_cancel.go (cancelled_at committed first, in a short transaction of its own; then chunk
// statements that take no lock on the job row). What this file adds, on top of the chunked sweep of the first version:
//
//   - THE BUDGET IS A BOUND, NOT A HOPE. The sweep stops starting chunks that are not expected to end inside the budget, and ALSO bounds the two things that
//     stopped it being a bound on a busy stack: waiting for a pooled connection, and a chunk that runs far longer than it should. A wait for a connection, and
//     every chunk after the first, is abandoned at a HARD deadline (the budget plus half of it, at least a second); a chunk abandoned there is rolled back, and the
//     chunks before it are kept. The FIRST chunk of a call is never abandoned (a call always makes progress), only waited for with the same bound.
//   - THE CHUNK ADAPTS. A statement that took more than a second and a half is halved for the next one; one that took less than a quarter of a second doubles it,
//     up to the configured size. So a slow stack runs statements of about a second, whose cut-off loses little, and a fast one runs full chunks.
//   - TWO WORKERS. A call with a time budget sweeps with two goroutines on separate connections. They never touch the same row (every chunk locks what it takes with
//     SKIP LOCKED, so the other skips it), so the rows are shared out without any coordination. A call with NO budget (the tests' "exactly one chunk") is one worker.
//   - THE NUMBERS. A CancelTrace on the context is filled with every duration that matters (cancel_trace.go).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/coldmail-verify/control-plane/internal/vocab"
)

const (
	// cancelSweepWorkers is how many goroutines sweep in parallel in a call that has a time budget.
	cancelSweepWorkers = 2
	// cancelSweepMinChunk is the smallest chunk the adaptive size will shrink to (never above the configured size).
	cancelSweepMinChunk = 250
	// cancelSweepChunkTarget is how long one chunk statement should take; the chunk size follows it.
	cancelSweepChunkTarget = time.Second
	// cancelSweepSlowLog is the duration over which a chunk, or a wait for a connection, is logged on a line of its own.
	cancelSweepSlowLog = time.Second
)

// CancelSweepKick returns the channel a maintenance loop selects on: it receives when a call has left rows behind, so the loop continues the sweep at once
// instead of waiting out its idle cadence. Capacity one; a wake-up is a level, not a count.
func (p *PG) CancelSweepKick() <-chan struct{} { return p.kick }

func (p *PG) wake() {
	if p.kick == nil {
		return
	}
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// CancelJob: see Store.CancelJob. Two steps: markCancelled decides the outcome and commits cancelled_at (a short transaction), then sweepJob moves the
// unclaimed rows in bounded chunks. A call that runs out of budget returns normally with rows left; JobStatusSnapshot says how many.
func (p *PG) CancelJob(ctx context.Context, jobID, ownerUserID string) (vocab.CancelOutcome, bool, error) {
	tr := cancelTraceFrom(ctx)
	var mark poolMark
	if tr != nil {
		mark = p.poolMark()
		tr.BudgetMS = p.cancelBudget.Milliseconds()
	}
	began := time.Now()
	outcome, known, err := p.markCancelled(ctx, jobID, ownerUserID, tr)
	if tr != nil {
		tr.MarkMS = msSince(began)
	}
	if err != nil || !known || outcome == vocab.CancelAlreadyComplete {
		if tr != nil {
			p.fillPool(tr, mark)
		}
		return outcome, known, err
	}
	// The sweep runs for a repeat too (outcome already_cancelled): that is what carries a cancel that was cut off, or that ran out of budget, to its end
	// when the caller repeats it; and it converges a straggler (an item added to a cancelled job) even if one ever did slip through.
	began = time.Now()
	_, serr := p.sweepJob(ctx, jobID, p.cancelBudget)
	if tr != nil {
		tr.SweepMS = msSince(began)
		p.fillPool(tr, mark)
	}
	if serr != nil {
		return "", false, fmt.Errorf("store: cancel job sweep: %w", serr)
	}
	return outcome, true, nil
}

// markCancelled is tx A of the protocol: decide the outcome and, for a first cancel of an unfinished job, commit jobs.cancelled_at. It touches no work item.
func (p *PG) markCancelled(ctx context.Context, jobID, ownerUserID string, tr *CancelTrace) (vocab.CancelOutcome, bool, error) {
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
	lockStart := time.Now()
	err = tx.QueryRow(ctx,
		`SELECT cancelled_at IS NOT NULL FROM verify.jobs WHERE id = $1 AND owner_user_id = $2 FOR UPDATE`,
		jobID, nullStr(ownerUserID)).Scan(&cancelled)
	if tr != nil {
		tr.LockMS = msSince(lockStart)
	}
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

// isDeadlineErr reports whether err is what a statement or an acquire that ran into its context deadline returns: the context error itself (pgx wraps it), or the
// server's own "canceling statement" (SQLSTATE 57014) that it answered first.
func isDeadlineErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "57014"
}

// sweepRun is the state of one sweep of one job, shared by its workers.
type sweepRun struct {
	p        *PG
	ctx      context.Context
	jobID    string
	deadline time.Time // no chunk is started that is not expected to end by here
	hard     time.Time // a wait for a connection, and every chunk after the first, is abandoned here
	lo, hi   int       // the smallest and the largest chunk size

	mu         sync.Mutex
	cur        int           // the chunk size now
	rows       int           // rows moved by finished chunks
	chunks     int           // finished chunks
	slowest    time.Duration // the longest chunk
	acquire    time.Duration // time spent waiting for connections
	done       bool          // a chunk took fewer rows than it asked for: nothing more to take right now
	firstTaken bool          // the first chunk of the call (the one that is never abandoned) has been handed out
	err        error
}

// next hands a worker its next chunk: the size, and whether it is the call's first (exempt from the hard deadline).
func (r *sweepRun) next() (size int, exempt, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done || r.err != nil {
		return 0, false, false
	}
	exempt = !r.firstTaken
	r.firstTaken = true
	return r.cur, exempt, true
}

func (r *sweepRun) fail(err error) {
	r.mu.Lock()
	if r.err == nil {
		r.err = err
	}
	r.mu.Unlock()
}

func (r *sweepRun) addWait(d time.Duration) {
	r.mu.Lock()
	r.acquire += d
	r.mu.Unlock()
}

// record books one finished chunk and adapts the chunk size to how long it took.
func (r *sweepRun) record(n, size int, took, waited time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows += n
	r.chunks++
	r.acquire += waited
	if took > r.slowest {
		r.slowest = took
	}
	switch {
	case took > cancelSweepChunkTarget*3/2 && r.cur > r.lo:
		r.cur = max(r.cur/2, r.lo)
	case took < cancelSweepChunkTarget/4 && n >= size && r.cur < r.hi:
		r.cur = min(r.cur*2, r.hi)
	}
	if n < size {
		r.done = true
	}
}

// chunk runs ONE chunk as its own transaction on conn, with the plan guard on (plan_guard.go): begin, the guard, the statement, commit. It returns the rows moved. A
// failure, or a context that ends, rolls the chunk back whole.
func (r *sweepRun) chunk(ctx context.Context, conn *pgxpool.Conn, size int) (int, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		// A no-op after the commit. After a failure or an expired context the connection is usually gone already: a short, separate context keeps the rollback from
		// ever being the thing that waits.
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(rctx)
	}()
	if _, err := tx.Exec(ctx, planGuardSQL); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, cancelSweepChunkSQL, r.jobID, vocab.ReasonCancelledByCaller, size)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// work is one worker's loop.
func (r *sweepRun) work() {
	for {
		size, exempt, ok := r.next()
		if !ok {
			return
		}
		// A connection, waited for no longer than the hard deadline: on a busy stack the wait is where a call can lose tens of seconds.
		actx, cancel := context.WithDeadline(r.ctx, r.hard)
		waitStart := time.Now()
		conn, err := r.p.pool.Acquire(actx)
		cancel()
		waited := time.Since(waitStart)
		if err != nil {
			if r.ctx.Err() == nil && !time.Now().Before(r.hard) && isDeadlineErr(err) {
				r.addWait(waited) // no connection came in time: the budget is spent, nothing was started
				if waited >= cancelSweepSlowLog {
					log.Printf("cancel: slow acquire job=%s ms=%d (gave up)", r.jobID, waited.Milliseconds())
				}
				return
			}
			r.fail(err)
			return
		}
		ectx, ecancel := r.ctx, context.CancelFunc(func() {})
		if !exempt {
			ectx, ecancel = context.WithDeadline(r.ctx, r.hard)
		}
		started := time.Now()
		n, err := r.chunk(ectx, conn, size)
		took := time.Since(started)
		ecancel()
		conn.Release()
		if err != nil {
			if r.ctx.Err() == nil && !exempt && !time.Now().Before(r.hard) && isDeadlineErr(err) {
				// The chunk ran past the hard deadline and was cancelled (rolled back whole); the chunks before it are committed and kept.
				r.addWait(waited)
				log.Printf("cancel: slow chunk job=%s rows=0 chunk_size=%d ms=%d (abandoned at the hard deadline, rolled back)", r.jobID, size, took.Milliseconds())
				return
			}
			r.fail(err)
			return
		}
		r.record(n, size, took, waited)
		if took >= cancelSweepSlowLog {
			log.Printf("cancel: slow chunk job=%s rows=%d chunk_size=%d ms=%d", r.jobID, n, size, took.Milliseconds())
		}
		if waited >= cancelSweepSlowLog {
			log.Printf("cancel: slow acquire job=%s ms=%d", r.jobID, waited.Milliseconds())
		}
		if n < size {
			return // nothing more to take right now (record has marked the run done)
		}
		if time.Until(r.deadline) < took {
			return // the next chunk would not end inside the budget
		}
	}
}

// sweepJob moves the job's unclaimed work items to `cancelled` in chunks, each chunk one statement that commits on its own, until a chunk takes fewer rows than
// it asked for (nothing more to take right now) or the budget cannot fit another chunk. At least one chunk always runs (once a connection is had), so every call
// makes progress, and a context that ends mid-way keeps the chunks already committed. It returns the number of rows moved.
//
// "Fits another chunk" is judged from the last chunk's own duration: the call answers within the budget plus the error of that estimate, and the hard deadline
// (see the header of this file) bounds what the estimate cannot.
func (p *PG) sweepJob(ctx context.Context, jobID string, budget time.Duration) (int, error) {
	hi := p.cancelChunk
	if hi <= 0 {
		hi = DefaultCancelSweepChunk
	}
	lo := min(cancelSweepMinChunk, hi)
	start := int(p.chunkHint.Load())
	if start <= 0 || start > hi {
		start = hi
	}
	start = max(start, lo)

	workers := 1
	if budget > 0 {
		workers = cancelSweepWorkers
	}
	now := time.Now()
	r := &sweepRun{
		p: p, ctx: ctx, jobID: jobID, cur: start, lo: lo, hi: hi,
		deadline: now.Add(budget),
		hard:     now.Add(budget + max(budget/2, time.Second)),
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.work()
		}()
	}
	wg.Wait()

	p.chunkHint.Store(int64(r.cur))
	if tr := cancelTraceFrom(ctx); tr != nil {
		tr.Workers = max(tr.Workers, workers)
		tr.Chunks += r.chunks
		tr.Rows += r.rows
		if ms := r.slowest.Milliseconds(); ms > tr.SlowestChunkMS {
			tr.SlowestChunkMS = ms
		}
		tr.ChunkSize = r.cur
		tr.AcquireWaitMS += r.acquire.Milliseconds()
	}
	if !r.done && r.err == nil {
		p.wake() // rows may remain: the maintenance loop continues at once, between the caller's repeats
	}
	return r.rows, r.err
}

// SweepCancelledJobs is the maintenance form of the sweep (CancelSweeper): for every cancelled job that still holds unclaimed rows (oldest cancel first, at most
// cancelSweepJobsPerPass per pass), sweep in chunks until the budget is used. It exists so a job converges even when nobody repeats the cancel (the platform
// repeats it at every tick, but a platform that stopped, or a process that restarted between the commit of cancelled_at and the end of the sweep, must not leave
// rows behind). It is not caller-scoped: it moves rows only of jobs that a caller already cancelled, and shows nothing of them. Returns the rows moved.
func (p *PG) SweepCancelledJobs(ctx context.Context, budget time.Duration) (int, error) {
	tr := cancelTraceFrom(ctx)
	var mark poolMark
	if tr != nil {
		mark = p.poolMark()
		tr.BudgetMS = budget.Milliseconds()
	}
	listStart := time.Now()
	// The list is a semi join of the cancelled jobs to the work items: guarded, so it probes the work items' job index once per cancelled job whatever the statistics say.
	var ids []string
	if err := p.guarded(ctx, false, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, cancelledJobsWithWorkSQL, cancelSweepJobsPerPass)
		if err != nil {
			return fmt.Errorf("store: cancelled jobs with unclaimed work: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("store: cancelled jobs with unclaimed work scan: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: cancelled jobs with unclaimed work rows: %w", err)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if tr != nil {
		tr.ListMS = msSince(listStart)
	}

	sweepStart := time.Now()
	deadline := sweepStart.Add(budget)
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
		if tr != nil {
			tr.Jobs++
		}
		if err != nil {
			return swept, fmt.Errorf("store: sweep cancelled job: %w", err)
		}
	}
	if tr != nil {
		tr.SweepMS = msSince(sweepStart)
		p.fillPool(tr, mark)
	}
	return swept, nil
}
