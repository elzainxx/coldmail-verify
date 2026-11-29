package health

// wake_test.go — the operator API's re-audit (ADR-0026) is a Wake of the running loop: one more pass, now, instead of one cadence later. It is paired with its control (no Wake, no extra
// pass) and with the state in which a request must not be accepted (no loop is running).

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/node"
	"github.com/coldmail-verify/control-plane/internal/store"
)

func auditCount(mem *store.MemStore) int { return len(mem.NodeAudits) }

func TestWatcher_WakeRunsAnExtraPassNowAndOnlyWhenAsked(t *testing.T) {
	w, mem, pool, simAudit, _ := promoFixture(t)
	simAudit.Set(promoBase, node.SimGreen(promoIP, wt))

	if w.Looping() {
		t.Fatal("a watcher that has not started is not looping")
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); w.Run(ctx, pool, time.Hour) }() // a cadence so long that only a Wake can cause a second pass

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for: %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("the immediate first pass and the loop to be running", func() bool { return auditCount(mem) >= 1 && w.Looping() })
	first := auditCount(mem)

	// CONTROL: with no Wake nothing happens (the cadence is an hour).
	time.Sleep(150 * time.Millisecond)
	if got := auditCount(mem); got != first {
		t.Fatalf("a pass ran without a Wake: %d -> %d audit rows", first, got)
	}

	w.Wake()
	waitFor("the pass that a Wake asks for", func() bool { return auditCount(mem) > first })

	// Wake never blocks and never queues more than one pass: many calls before the pass starts are not many passes.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			w.Wake()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wake blocked")
	}

	cancel()
	wg.Wait()
	if w.Looping() {
		t.Fatal("after Run returned the watcher must not claim to be looping: a request would never be honoured")
	}
}

func TestWatcher_WithoutALoopNothingHonoursAWake(t *testing.T) {
	w, mem, pool, simAudit, _ := promoFixture(t)
	simAudit.Set(promoBase, node.SimGreen(promoIP, wt))
	w.Run(context.Background(), pool, 0) // cadence 0: one pass at start and no loop
	if w.Looping() {
		t.Fatal("cadence 0 means one pass and no loop")
	}
	n := auditCount(mem)
	w.Wake()
	time.Sleep(100 * time.Millisecond)
	if auditCount(mem) != n {
		t.Fatal("a Wake with no loop running ran a pass")
	}
}

// TestWatcher_CanaryCapIsReadLiveAtRecovery: the cap a recovered node re-warms from is the accessor's value at the moment of the recovery, not the one the watcher was built with.
func TestWatcher_CanaryCapIsReadLiveAtRecovery(t *testing.T) {
	w := NewWatcher(Deps{CanaryCap: func() int { return 33 }}, Params{}, time.Minute, 9)
	if got := w.currentCanaryCap(); got != 33 {
		t.Fatalf("live cap = %d, want 33", got)
	}
	static := NewWatcher(Deps{}, Params{}, time.Minute, 9)
	if got := static.currentCanaryCap(); got != 9 {
		t.Fatalf("static cap = %d, want 9 (the control: with no accessor the built value is used)", got)
	}
	zero := NewWatcher(Deps{CanaryCap: func() int { return 0 }}, Params{}, time.Minute, 9)
	if got := zero.currentCanaryCap(); got != 9 {
		t.Fatalf("an accessor that says 0 must fall back to the built value (a canary is always metered), got %d", got)
	}
}
