package store

// The maintenance loop of the bounded cancel sweep (ADR-0025), with no database: RunCancelSweepMaintenance against a fake sweeper. What it holds:
//
//   - the first pass runs AT ONCE (a process that restarts after a crash finishes the sweeps the crash interrupted within seconds, it does not wait a cadence),
//     and it is handed the configured budget;
//   - a pass that moved rows is followed by the SHORT wait, one that moved none by the LONG wait (so a busy system is swept quickly and an idle one is not
//     polled hard);
//   - a failing pass never ends the loop (a transient database error must not take maintenance down) and is reported, saying what it costs;
//   - cancelling the context ends it, promptly, even in the middle of a wait.
//
// Each has its PAIRED CONTROL in the same test: the same loop without the condition behaves the other way.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSweeper struct {
	mu      sync.Mutex
	budgets []time.Duration
	at      []time.Time
	results []fakeSweep // consumed in order; the last repeats
	first   chan struct{}
	once    sync.Once
}

type fakeSweep struct {
	swept int
	err   error
}

func newFakeSweeper(results ...fakeSweep) *fakeSweeper {
	return &fakeSweeper{results: results, first: make(chan struct{})}
}

func (f *fakeSweeper) SweepCancelledJobs(_ context.Context, budget time.Duration) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.budgets = append(f.budgets, budget)
	f.at = append(f.at, time.Now())
	i := len(f.budgets) - 1
	if i >= len(f.results) {
		i = len(f.results) - 1
	}
	f.once.Do(func() { close(f.first) })
	return f.results[i].swept, f.results[i].err
}

func (f *fakeSweeper) passes() ([]time.Duration, []time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.budgets...), append([]time.Time(nil), f.at...)
}

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logSink) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// run starts the loop and returns a stop function that cancels it and waits for it to return (failing the test if it does not return).
func run(t *testing.T, sw CancelSweeper, budget, busy, idle time.Duration, sink *logSink) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunCancelSweepMaintenance(ctx, sw, budget, busy, idle, sink.logf)
		close(done)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("the maintenance loop did not return after its context was cancelled")
		}
	}
}

func TestRunCancelSweepMaintenance_PassesAtStartWithTheBudget(t *testing.T) {
	// A wait of an hour: only the START pass can satisfy the wait below.
	sw := newFakeSweeper(fakeSweep{})
	stop := run(t, sw, 1234*time.Millisecond, time.Hour, time.Hour, &logSink{})
	defer stop()
	select {
	case <-sw.first:
	case <-time.After(2 * time.Second):
		t.Fatal("no pass within 2s of the start: the loop waits a cadence before its first pass")
	}
	budgets, _ := sw.passes()
	if len(budgets) < 1 || budgets[0] != 1234*time.Millisecond {
		t.Errorf("the first pass got budget %v, want the configured 1.234s", budgets)
	}
	// CONTROL: with an hour's wait there is exactly one pass in this window, so the assertion above is about the start and not about a fast cadence.
	time.Sleep(50 * time.Millisecond)
	if b, _ := sw.passes(); len(b) != 1 {
		t.Errorf("%d passes in 50ms with an hour's wait, want exactly the start pass", len(b))
	}
}

func TestRunCancelSweepMaintenance_BusyAfterWorkIdleAfterNone(t *testing.T) {
	const busy, idle = 10 * time.Millisecond, 400 * time.Millisecond
	// Productive passes: the loop comes back after the short wait, many times.
	productive := newFakeSweeper(fakeSweep{swept: 7})
	stopP := run(t, productive, time.Second, busy, idle, &logSink{})
	time.Sleep(250 * time.Millisecond)
	stopP()
	pb, _ := productive.passes()
	// Idle passes (nothing moved): one pass at the start, and the next only after the long wait.
	quiet := newFakeSweeper(fakeSweep{swept: 0})
	stopQ := run(t, quiet, time.Second, busy, idle, &logSink{})
	time.Sleep(250 * time.Millisecond)
	stopQ()
	qb, _ := quiet.passes()
	if len(pb) < 5 {
		t.Errorf("a productive loop made %d passes in 250ms with a 10ms busy wait, want many", len(pb))
	}
	if len(qb) != 1 {
		t.Errorf("an idle loop made %d passes in 250ms with a 400ms idle wait, want exactly 1", len(qb))
	}
}

func TestRunCancelSweepMaintenance_AFailedPassIsReportedAndTheLoopGoesOn(t *testing.T) {
	sink := &logSink{}
	boom := errors.New("connection refused")
	sw := newFakeSweeper(fakeSweep{err: boom}, fakeSweep{swept: 3}, fakeSweep{swept: 0})
	stop := run(t, sw, time.Second, 5*time.Millisecond, 5*time.Millisecond, sink)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := sw.passes(); len(b) >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	if b, _ := sw.passes(); len(b) < 3 {
		t.Fatalf("the loop made %d pass(es): a failed pass ended it", len(b))
	}
	out := sink.all()
	if !strings.Contains(out, "FAILED") || !strings.Contains(out, "connection refused") || !strings.Contains(out, "unclaimable") {
		t.Errorf("a failed pass must be reported with its cause and what it costs, got:\n%s", out)
	}
	if !strings.Contains(out, "moved 3 unclaimed row(s)") {
		t.Errorf("a productive pass must be logged with its count, got:\n%s", out)
	}
	// CONTROL: a loop whose passes all succeed never says FAILED.
	clean := &logSink{}
	ok := newFakeSweeper(fakeSweep{swept: 1})
	stopOK := run(t, ok, time.Second, 5*time.Millisecond, 5*time.Millisecond, clean)
	time.Sleep(60 * time.Millisecond)
	stopOK()
	if strings.Contains(clean.all(), "FAILED") {
		t.Errorf("control: a loop with no failing pass reported a failure:\n%s", clean.all())
	}
}

func TestRunCancelSweepMaintenance_StopsPromptlyEvenInAWait(t *testing.T) {
	sw := newFakeSweeper(fakeSweep{})
	stop := run(t, sw, time.Second, time.Hour, time.Hour, &logSink{}) // an hour's wait: only a cancel can end it inside the test
	<-sw.first
	start := time.Now()
	stop() // fails the test itself if the loop does not return within 2s
	if d := time.Since(start); d > time.Second {
		t.Errorf("the loop took %s to stop", d)
	}
}

// A kick ends the wait at once: the store sends one when a cancel call has left rows behind, so the sweep goes on between the caller's repeats. PAIRED CONTROL: the
// same loop, with an hour's wait and no kick, makes exactly one pass.
func TestRunCancelSweepMaintenanceKicked_AKickEndsTheWait(t *testing.T) {
	kicked, quiet := newFakeSweeper(fakeSweep{}), newFakeSweeper(fakeSweep{})
	kick := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	go func() {
		RunCancelSweepMaintenanceKicked(ctx, kicked, kick, time.Second, time.Hour, time.Hour, (&logSink{}).logf)
		done <- struct{}{}
	}()
	go func() {
		RunCancelSweepMaintenanceKicked(ctx, quiet, nil, time.Second, time.Hour, time.Hour, (&logSink{}).logf)
		done <- struct{}{}
	}()
	<-kicked.first
	<-quiet.first
	kick <- struct{}{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := kicked.passes(); len(b) >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	<-done
	if b, _ := kicked.passes(); len(b) != 2 {
		t.Errorf("a kicked loop made %d pass(es), want 2 (the start pass and the kicked one)", len(b))
	}
	if b, _ := quiet.passes(); len(b) != 1 {
		t.Errorf("control: an unkicked loop with an hour's wait made %d pass(es), want exactly the start pass", len(b))
	}
}

// The pass line carries the numbers of the pass and no more: counts and durations (ADR-0025, "the numbers").
func TestRunCancelSweepMaintenance_ThePassLineCarriesTheNumbers(t *testing.T) {
	sink := &logSink{}
	sw := newFakeSweeper(fakeSweep{swept: 12})
	stop := run(t, sw, time.Second, time.Hour, time.Hour, sink)
	<-sw.first
	time.Sleep(50 * time.Millisecond)
	stop()
	out := sink.all()
	for _, f := range []string{"moved 12 unclaimed row(s)", "jobs=", "rows=", "chunks=", "slowest_chunk_ms=", "list_ms=", "sweep_ms=", "total_ms=", "budget_ms=", "pool="} {
		if !strings.Contains(out, f) {
			t.Errorf("the pass line lacks %q: %s", f, out)
		}
	}
}
