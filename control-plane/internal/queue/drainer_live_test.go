package queue

// drainer_live_test.go — the drainer's tunables (ADR-0026) are read at the point of use: the retry wait, the retry ceiling and the floors a live value is held to. Each test is paired with
// the same fixture on the static values, so the live accessor is what changed the outcome and nothing else.

import (
	"context"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/store"
)

func liveDrainer(t *testing.T, mem *store.MemStore, clock time.Time, comp Computer, tun func() Tunables) *Drainer {
	t.Helper()
	dr, err := NewDrainer(Deps{
		Store: mem, Compute: comp, Policy: fakePolicy{}, Cipher: plainCipher{}, Backoff: testBackoff(), Now: func() time.Time { return clock },
		WorkerID: "w-live", LeaseTTL: time.Minute, MaxSMTPDeadline: 10 * time.Second, MaxAttempts: 4, MaxRetryAge: 24 * time.Hour, BatchSize: 5, ReclaimEvery: time.Hour,
		Tunables: tun,
	})
	if err != nil {
		t.Fatalf("NewDrainer: %v", err)
	}
	return dr
}

// TestDrainer_RetryWaitAndCeilingAreReadAtEachDecision: the greylist retry wait is the accessor's Base at THAT decision, and the retry ceiling is its MaxAttempts at that decision.
func TestDrainer_RetryWaitAndCeilingAreReadAtEachDecision(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	mem := store.NewMem(func() time.Time { return clock })
	comp := &byAttemptComputer{sequence: []orchestrator.QueueClass{orchestrator.QGreylisted}} // every attempt greylists

	base, maxAttempts := 5*time.Minute, 4
	dr := liveDrainer(t, mem, clock, comp, func() Tunables {
		return Tunables{Backoff: Backoff{Base: base, Factor: 2, Cap: 24 * time.Hour, RateWait: 30 * time.Second}, MaxAttempts: maxAttempts, MaxRetryAge: 24 * time.Hour, BatchSize: 5, IdlePoll: time.Second, ErrorMaxAttempts: 5}
	})
	const a, b, c = "018f0000-0000-7000-8000-0000000007a1", "018f0000-0000-7000-8000-0000000007a2", "018f0000-0000-7000-8000-0000000007a3"

	enqueue(t, mem, a, "la", "ex.com", "a@ex.com", "job-live", clock)
	dr.TickOnce(ctx)
	wa, _, _ := mem.GetWorkItem(ctx, a)
	if wa.Status != "waiting_retry" || !wa.NotBefore.Equal(clock.Add(5*time.Minute)) {
		t.Fatalf("with a live base of 5m the first retry is due in 5m: status=%s not_before=%v", wa.Status, wa.NotBefore)
	}

	base = 7 * time.Minute // the operator lengthens the wait: the NEXT decision uses it, the first item is not rewritten
	enqueue(t, mem, b, "lb", "ex.com", "b@ex.com", "job-live", clock)
	dr.TickOnce(ctx)
	wb, _, _ := mem.GetWorkItem(ctx, b)
	if wb.Status != "waiting_retry" || !wb.NotBefore.Equal(clock.Add(7*time.Minute)) {
		t.Fatalf("after the live change the next retry is due in 7m: status=%s not_before=%v", wb.Status, wb.NotBefore)
	}
	if wa2, _, _ := mem.GetWorkItem(ctx, a); !wa2.NotBefore.Equal(wa.NotBefore) {
		t.Fatalf("a change of the wait must not rewrite an item that already waits: %v -> %v", wa.NotBefore, wa2.NotBefore)
	}

	// The ceiling: with MaxAttempts 1 the very next greylist exhausts the item (settles it unknown, dead); the first two items, decided under 4, were requeued.
	maxAttempts = 1
	enqueue(t, mem, c, "lc", "ex.com", "c@ex.com", "job-live", clock)
	dr.TickOnce(ctx)
	if wc, _, _ := mem.GetWorkItem(ctx, c); wc.Status != "dead" {
		t.Fatalf("with a live ceiling of 1 the first greylist exhausts the item, got status %s", wc.Status)
	}
}

// TestDrainer_TunablesAreHeldToTheFloorsNewDrainerApplies: a live value that would make the loop spin, lease nothing for ever or retry without a ceiling is replaced by the floor the constructor
// applies, and with no accessor the static fields are the values.
func TestDrainer_TunablesAreHeldToTheFloorsNewDrainerApplies(t *testing.T) {
	mem := store.NewMem(nil)
	clock := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

	zero := liveDrainer(t, mem, clock, &countingComputer{}, func() Tunables { return Tunables{} })
	got := zero.tun()
	if got.BatchSize != 10 || got.IdlePoll != 2*time.Second || got.ErrorMaxAttempts != DefaultErrorMaxAttempts {
		t.Fatalf("a zero live value must be floored: %+v", got)
	}
	if got.MaxAttempts != 4 || got.MaxRetryAge != 24*time.Hour {
		t.Fatalf("both retry ceilings 0 must fall back to the static ceilings (an item always has one): %+v", got)
	}

	live := liveDrainer(t, mem, clock, &countingComputer{}, func() Tunables {
		return Tunables{BatchSize: 3, IdlePoll: 9 * time.Second, MaxAttempts: 2, ErrorMaxAttempts: 7, Backoff: Backoff{Base: time.Hour}}
	})
	if got := live.tun(); got.BatchSize != 3 || got.IdlePoll != 9*time.Second || got.MaxAttempts != 2 || got.ErrorMaxAttempts != 7 || got.Backoff.Base != time.Hour {
		t.Fatalf("a valid live value is used as it is: %+v", got)
	}

	// CONTROL: no accessor, the static fields (what every drainer built before ADR-0026 uses).
	static, err := NewDrainer(Deps{Store: mem, Compute: &countingComputer{}, Policy: fakePolicy{}, Cipher: plainCipher{}, Backoff: testBackoff(), WorkerID: "w", LeaseTTL: time.Minute,
		MaxSMTPDeadline: 10 * time.Second, MaxAttempts: 3, MaxRetryAge: time.Hour, BatchSize: 6, IdlePoll: 4 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if got := static.tun(); got.BatchSize != 6 || got.IdlePoll != 4*time.Second || got.MaxAttempts != 3 || got.Backoff.Base != testBackoff().Base || got.Backoff.RateWait != testBackoff().RateWait {
		t.Fatalf("with no accessor the static fields are the values: %+v", got)
	}
}
