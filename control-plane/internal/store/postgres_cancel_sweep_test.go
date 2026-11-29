package store

// The parts of the cancel sweep that need no database (ADR-0025, round 3): how the chunk size follows the time a chunk takes, which chunk is the one that is never
// abandoned, when a run is finished, and what counts as "the statement ran into its deadline". The sweep over real Postgres, with the time it takes, is in
// internal/api (cancel_bulk_pg_test.go, cancel_realshape_pg_test.go) and in claim_shape_pg_test.go.
//
// Each property has its PAIRED CONTROL in the same test: the same state with the opposite input behaves the opposite way.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func newRun(cur, lo, hi int) *sweepRun { return &sweepRun{cur: cur, lo: lo, hi: hi} }

func TestSweepRun_AChunkThatTakesTooLongHalvesTheNextOne_AndItStopsAtTheFloor(t *testing.T) {
	r := newRun(5000, 250, 5000)
	sizes := []int{r.cur}
	for i := 0; i < 8; i++ {
		r.record(r.cur, r.cur, 2*time.Second, 0) // a full chunk that took 2 s: over the 1.5 s line
		sizes = append(sizes, r.cur)
	}
	want := []int{5000, 2500, 1250, 625, 312, 250, 250, 250, 250}
	for i := range want {
		if sizes[i] != want[i] {
			t.Fatalf("sizes after slow chunks = %v, want %v", sizes, want)
		}
	}
	// CONTROL: a chunk that took 1.2 s (under the line) leaves the size alone, whatever its size.
	c := newRun(5000, 250, 5000)
	c.record(5000, 5000, 1200*time.Millisecond, 0)
	if c.cur != 5000 {
		t.Errorf("a chunk of 1.2 s changed the size to %d", c.cur)
	}
}

func TestSweepRun_AQuickFullChunkDoublesTheNextOne_UpToTheMaximum_ButAShortOneDoesNot(t *testing.T) {
	r := newRun(500, 250, 3000)
	var sizes []int
	for i := 0; i < 5; i++ {
		r.record(r.cur, r.cur, 50*time.Millisecond, 0)
		sizes = append(sizes, r.cur)
	}
	want := []int{1000, 2000, 3000, 3000, 3000}
	for i := range want {
		if sizes[i] != want[i] {
			t.Fatalf("sizes after quick chunks = %v, want %v", sizes, want)
		}
	}
	// CONTROL: a quick chunk that took FEWER rows than asked for says nothing about the size (and ends the run).
	c := newRun(500, 250, 3000)
	c.record(120, 500, 10*time.Millisecond, 0)
	if c.cur != 500 {
		t.Errorf("a short chunk changed the size to %d", c.cur)
	}
	if _, _, ok := c.next(); ok {
		t.Error("a run whose chunk took fewer rows than it asked for is finished: next() must say so")
	}
}

func TestSweepRun_TheFirstChunkOfACallIsTheOnlyOneNeverAbandoned(t *testing.T) {
	r := newRun(1000, 250, 1000)
	var exempt []bool
	for i := 0; i < 4; i++ {
		_, ex, ok := r.next()
		if !ok {
			t.Fatalf("next() refused chunk %d of a run that is not finished", i)
		}
		exempt = append(exempt, ex)
	}
	if fmt.Sprint(exempt) != "[true false false false]" {
		t.Errorf("exempt flags = %v, want only the first chunk exempt (it is how a call always makes progress)", exempt)
	}
	// CONTROL: a failed run hands out nothing more.
	r.fail(errors.New("boom"))
	if _, _, ok := r.next(); ok {
		t.Error("a run that failed handed out another chunk")
	}
	r.fail(errors.New("second")) // the first error is the one kept
	if r.err == nil || r.err.Error() != "boom" {
		t.Errorf("run error = %v, want the first one", r.err)
	}
}

func TestRecord_BooksRowsChunksSlowestAndWaits(t *testing.T) {
	r := newRun(1000, 250, 1000)
	r.record(1000, 1000, 300*time.Millisecond, 20*time.Millisecond)
	r.record(1000, 1000, 900*time.Millisecond, 5*time.Millisecond)
	r.record(40, 1000, 40*time.Millisecond, 0)
	if r.rows != 2040 || r.chunks != 3 || r.slowest != 900*time.Millisecond || r.acquire != 25*time.Millisecond || !r.done {
		t.Errorf("run = rows %d chunks %d slowest %s acquire %s done %v, want 2040 / 3 / 900ms / 25ms / done", r.rows, r.chunks, r.slowest, r.acquire, r.done)
	}
}

func TestIsDeadlineErr(t *testing.T) {
	for name, err := range map[string]error{
		"the context deadline":            context.DeadlineExceeded,
		"a wrapped context deadline":      fmt.Errorf("pgx: %w", context.DeadlineExceeded),
		"a cancelled context":             context.Canceled,
		"the server's own cancel (57014)": &pgconn.PgError{Code: "57014"},
	} {
		if !isDeadlineErr(err) {
			t.Errorf("%s must count as a deadline", name)
		}
	}
	// CONTROL: a real database error is NOT swallowed as "the budget ran out".
	for name, err := range map[string]error{
		"a check violation":  &pgconn.PgError{Code: "23514"},
		"a permission error": &pgconn.PgError{Code: "42501"},
		"a plain error":      errors.New("connection refused"),
	} {
		if isDeadlineErr(err) {
			t.Errorf("%s must NOT count as a deadline: it is a failure the caller has to see", name)
		}
	}
}
