package orchestrator

// live_tunables_test.go — the orchestrator's consumers of the operator API's reloadable dials (ADR-0026): the SMTP stage's four tunables and the external stage's kill, budget and breaker
// are read through an accessor at the point of use, so a change is seen by the next check and no copy goes stale. Every test is paired with its control (the same fixture with the
// accessor unchanged), and the operator's per-node switches are proved here at the orchestrator, where the router's decision turns into a verdict.

import (
	"context"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/external"
	"github.com/coldmail-verify/control-plane/internal/router"
	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// TestLiveTunables_WarmupCapChangeIsSeenByTheNextCheck: the cap the check meets is the accessor's value AT THAT CHECK. With the cap at 1 the second check is over it; raising the cap
// lets the third through, with no rebuild of anything; the static field the accessor replaces is deliberately set to the opposite so it cannot be what answered.
func TestLiveTunables_WarmupCapChangeIsSeenByTheNextCheck(t *testing.T) {
	ctx := context.Background()
	o, _, def := smtpSetup(t, plausibleBody, nil, time.Hour)
	o.smtp.WarmupCap = 1000 // the static value: if it were still read, no check below would be capped
	cap := 1
	o.smtp.Tunables = func() SMTPTunables {
		return SMTPTunables{MaxAuditAge: o.smtp.MaxAuditAge, WarmupCap: cap, CanaryCap: o.smtp.CanaryCap, CanarySampleN: o.smtp.CanarySampleN}
	}

	first, err := o.Verify(ctx, "a@acmecorp.com", def)
	if err != nil || first.Signals[vocab.SignalSMTPSkippedReason] != nil {
		t.Fatalf("the first check is under the cap and must run SMTP: err=%v skip=%v", err, first.Signals[vocab.SignalSMTPSkippedReason])
	}
	second, _ := o.Verify(ctx, "b@acmecorp.com", def)
	if second.Signals[vocab.SignalSMTPSkippedReason] != vocab.SkipWarmupCap {
		t.Fatalf("the second check is over the live cap of 1 and must be warmup_cap, got %v", second.Signals[vocab.SignalSMTPSkippedReason])
	}
	cap = 50 // the operator raises it: nothing is rebuilt, the next check simply sees it
	third, _ := o.Verify(ctx, "c@acmecorp.com", def)
	if third.Signals[vocab.SignalSMTPSkippedReason] != nil {
		t.Fatalf("after the live cap was raised the next check must run SMTP, got skip=%v", third.Signals[vocab.SignalSMTPSkippedReason])
	}
}

// TestLiveTunables_AuditFreshnessIsRead: the staleness window is the live one too (a window that says the node's audit is too old turns the node away).
func TestLiveTunables_AuditFreshnessIsRead(t *testing.T) {
	ctx := context.Background()
	o, mem, def := smtpSetup(t, plausibleBody, nil, time.Hour)
	// make the node's audit one hour old, then judge it with a live window of one minute and then of two hours
	h, _, _ := mem.GetNodeHealth(ctx, "n1")
	h.LastAuditAt = time.Now().Add(-time.Hour)
	mem.SeedNodeHealth(h)
	window := time.Minute
	o.smtp.MaxAuditAge = 24 * time.Hour // the static value: generous, so only the accessor can turn the node away
	o.smtp.Tunables = func() SMTPTunables { return SMTPTunables{MaxAuditAge: window, WarmupCap: 100} }
	stale, _ := o.Verify(ctx, "a@acmecorp.com", def)
	if stale.Signals[vocab.SignalSMTPSkippedReason] != vocab.SkipAuditRed {
		t.Fatalf("with a live window of one minute the hour-old audit is stale (audit_red), got %v", stale.Signals[vocab.SignalSMTPSkippedReason])
	}
	window = 2 * time.Hour
	fresh, _ := o.Verify(ctx, "b@acmecorp.com", def)
	if fresh.Signals[vocab.SignalSMTPSkippedReason] != nil {
		t.Fatalf("with the window widened live the same audit is fresh and SMTP runs, got %v", fresh.Signals[vocab.SignalSMTPSkippedReason])
	}
}

// TestOperatorSwitches_DrainAndPerNodeCapReachTheVerdict: a drained node gets no check (the verdict says no_eligible_node, an honest cheap answer, never invalid), undraining brings it
// back, and a per-node cap override meters that node alone.
func TestOperatorSwitches_DrainAndPerNodeCapReachTheVerdict(t *testing.T) {
	ctx := context.Background()
	o, mem, def := smtpSetup(t, plausibleBody, nil, time.Hour)
	o.smtp.WarmupCap = 1000

	drain := func(drained bool) {
		h, _, _ := mem.GetNodeHealth(ctx, "n1")
		h.Drained = drained
		mem.SeedNodeHealth(h)
	}
	if r, _ := o.Verify(ctx, "ok@acmecorp.com", def); r.Signals[vocab.SignalSMTPSkippedReason] != nil {
		t.Fatalf("CONTROL: the undrained node must serve, got skip=%v", r.Signals[vocab.SignalSMTPSkippedReason])
	}
	drain(true)
	r, err := o.Verify(ctx, "drained@acmecorp.com", def)
	if err != nil {
		t.Fatal(err)
	}
	if r.Signals[vocab.SignalSMTPSkippedReason] != vocab.SkipNoEligibleNode {
		t.Fatalf("a drained node must be given no check (no_eligible_node), got %v", r.Signals[vocab.SignalSMTPSkippedReason])
	}
	if r.Status == vocab.StatusInvalid {
		t.Fatal("a drain is OUR choice: it must never turn into an invalid verdict about the address")
	}
	drain(false)
	if r, _ := o.Verify(ctx, "back@acmecorp.com", def); r.Signals[vocab.SignalSMTPSkippedReason] != nil {
		t.Fatalf("after the undrain the node serves again, got skip=%v", r.Signals[vocab.SignalSMTPSkippedReason])
	}

	// A per-node cap of 3 (the global cap is 1000). Two checks have run in today's window (ok@ and back@; the drained one reserved nothing), so exactly one more fits.
	h, _, _ := mem.GetNodeHealth(ctx, "n1")
	h.WarmupCapOverride = 3
	mem.SeedNodeHealth(h)
	third, _ := o.Verify(ctx, "x1@acmecorp.com", def)
	over, _ := o.Verify(ctx, "x2@acmecorp.com", def)
	if third.Signals[vocab.SignalSMTPSkippedReason] != nil {
		t.Fatalf("the third check of the window fits the per-node cap of 3 and must run SMTP, got skip=%v", third.Signals[vocab.SignalSMTPSkippedReason])
	}
	if over.Signals[vocab.SignalSMTPSkippedReason] != vocab.SkipWarmupCap {
		t.Fatalf("the fourth check is over the per-node cap of 3 whatever the global cap (1000) says: got skip=%v", over.Signals[vocab.SignalSMTPSkippedReason])
	}
	h.WarmupCapOverride = 0 // clear: the node follows the global cap again
	mem.SeedNodeHealth(h)
	if r, _ := o.Verify(ctx, "free@acmecorp.com", def); r.Signals[vocab.SignalSMTPSkippedReason] != nil {
		t.Fatalf("with the override cleared the node follows the global cap (1000), got skip=%v", r.Signals[vocab.SignalSMTPSkippedReason])
	}
}

// TestReserveWarmup_OverrideRules: the override replaces the global cap for an active node (even when the global dial says "not enforced") and can only lower a canary's cap.
func TestReserveWarmup_OverrideRules(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name                 string
		tun                  SMTPTunables
		canary               bool
		override             int
		wantAllowedPerWindow int
	}{
		{"active, global 5, no override", SMTPTunables{WarmupCap: 5}, false, 0, 5},
		{"active, global 5, override 2", SMTPTunables{WarmupCap: 5}, false, 2, 2},
		{"active, override 7 raises over the global 5", SMTPTunables{WarmupCap: 5}, false, 7, 7},
		{"active, global not enforced, override 3", SMTPTunables{WarmupCap: 0}, false, 3, 3},
		{"canary 4, override 9 may not raise it", SMTPTunables{WarmupCap: 100, CanaryCap: 4}, true, 9, 4},
		{"canary 4, override 2 lowers it", SMTPTunables{WarmupCap: 100, CanaryCap: 4}, true, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, _, _ := smtpSetup(t, plausibleBody, nil, time.Hour)
			node := o.smtp.Registry
			_ = node
			allowed := 0
			for i := 0; i < 20; i++ {
				ok, _ := o.reserveWarmup(ctx, router.Node{ID: "nx"}, tc.canary, tc.tun, tc.override)
				if ok {
					allowed++
				}
			}
			if allowed != tc.wantAllowedPerWindow {
				t.Fatalf("allowed %d reservations in one window, want %d", allowed, tc.wantAllowedPerWindow)
			}
		})
	}
}

// TestLiveExternal_KillAndSpendCapAreReadPerDecision: the global fallback kill and the daily spend cap are the accessor's values at each decision; the static fields are set to the
// opposite so they cannot be what answered, and the control proves the vendor is called when the accessor allows it.
func TestLiveExternal_KillAndSpendCapAreReadPerDecision(t *testing.T) {
	o, _, def, mv := extSetup(t, external.MockOutcome{Result: vocab.StatusValid, StatusRaw: "ok", ConfidenceRaw: 99})
	o.external.GloballyDisabled = false // static: on
	live := ExternalLive{Budget: external.Budget{}, Breaker: external.BreakerParams{Cooldown: time.Minute}, GloballyDisabled: true}
	o.external.Live = func() ExternalLive { return live }

	if _, err := o.Verify(context.Background(), "a@gmail.com", def); err != nil {
		t.Fatal(err)
	}
	if mv.Calls() != 0 {
		t.Fatalf("the live kill is on: no vendor call may happen, got %d", mv.Calls())
	}
	live.GloballyDisabled = false // the operator lifts the kill (the process started with the rung enabled)
	if _, err := o.Verify(context.Background(), "b@gmail.com", def); err != nil {
		t.Fatal(err)
	}
	if mv.Calls() != 1 {
		t.Fatalf("with the live kill off the vendor is called once, got %d", mv.Calls())
	}
	// Pull it again mid-run: the very next decision obeys.
	live.GloballyDisabled = true
	if _, err := o.Verify(context.Background(), "c@gmail.com", def); err != nil {
		t.Fatal(err)
	}
	if mv.Calls() != 1 {
		t.Fatalf("after the live kill was pulled again no further call may happen, got %d calls", mv.Calls())
	}
	// The hard daily cap, live: cap 1 credit was spent by the one call above (cost 1) so a cap of 1 refuses the next, a cap of 100 allows it.
	live.GloballyDisabled = false
	live.Budget = external.Budget{VendorDailyCap: 1, VendorDailyCapEnforced: true}
	if _, err := o.Verify(context.Background(), "d@gmail.com", def); err != nil {
		t.Fatal(err)
	}
	if mv.Calls() != 1 {
		t.Fatalf("the live daily cap of 1 credit (spent) must refuse the next call, got %d calls", mv.Calls())
	}
	live.Budget = external.Budget{VendorDailyCap: 100, VendorDailyCapEnforced: true}
	if _, err := o.Verify(context.Background(), "e@gmail.com", def); err != nil {
		t.Fatal(err)
	}
	if mv.Calls() != 2 {
		t.Fatalf("with the live cap raised the next decision calls the vendor, got %d calls", mv.Calls())
	}
}
