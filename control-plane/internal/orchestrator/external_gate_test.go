package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/external"
	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// THE STAGE HALF of the pin between external.Gate and the stage (owner ruling C3). external.Gate is what GET /v1/describe publishes as
// vendor_fallback.reachable; this test drives the REAL stage (runExternal, over a real orchestrator and a MemStore, with the controllable mock vendor)
// through every switch the stage itself checks at call time and requires: the vendor is called, for SOME residue class, exactly when the Gate built from
// the same inputs says Reachable. The wiring half (the config + environment switches, through the real buildExternal) is
// cmd/control-plane TestVendorGate_*; the describe half is internal/api TestDescribeVendorFallback_*.
//
// Each row differs from the control row (all on) by ONE input, so a switch the stage checks and the Gate does not (or the reverse) is a red row.

func gateStage(t *testing.T, budget external.Budget, globallyDisabled bool) (*Orchestrator, *external.MockVendor) {
	t.Helper()
	hasher, err := hash.NewHasher([]byte("gate-stage-pepper"))
	if err != nil {
		t.Fatalf("hasher: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	mem := store.NewMem(func() time.Time { return now })
	mv := external.NewMockVendor("zerobounce", external.MockOutcome{Result: vocab.StatusValid, StatusRaw: "valid"})
	o := New(Deps{
		Hasher: hasher, Store: mem, Resolver: gmailResolver(), CacheTTL: time.Hour, ConfigFingerprint: "cfg_sha256:gate", Now: func() time.Time { return now },
		External: &ExternalDeps{
			Vendor: mv, Budget: budget, Breaker: external.BreakerParams{Cooldown: 5 * time.Minute}, GloballyDisabled: globallyDisabled,
			Now: func() time.Time { return now },
		},
	})
	return o, mv
}

func TestStage_CallsTheVendorExactlyWhenTheGateIsReachable(t *testing.T) {
	shipped, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	// withExternal returns the shipped policy with its external block replaced by the given one (nil = no block).
	withExternal := func(e *policy.External) *policy.Definition {
		d := *shipped
		d.External = e
		return &d
	}
	allFour := []string{"catch_all", "provider_no_smtp", "retry_exhausted_greylisted", "gave_up_rate_limited"}
	block := func(enabled bool, route []string) *policy.External {
		return &policy.External{Enabled: enabled, RouteWhen: route, Vendor: "zerobounce", ConfidenceCap: 60, OnVendorUnknown: "keep_residue", OnBudgetExhausted: "keep_residue", OnVendorError: "keep_residue"}
	}

	rows := []struct {
		name     string
		def      *policy.Definition
		cap      int
		disabled bool // the global-fallback-kill
		want     bool // whether the stage must call the vendor for SOME residue class: typed here, not derived from the code under test
	}{
		{"control: everything on", withExternal(block(true, allFour)), 25, false, true},
		{"the shipped policy, cap on", shipped, 25, false, true},
		{"one class only (catch_all)", withExternal(block(true, []string{"catch_all"})), 25, false, true},
		{"one class only (gave_up_rate_limited)", withExternal(block(true, []string{"gave_up_rate_limited"})), 25, false, true},
		{"the policy has no external block (the privacy opt-out)", withExternal(nil), 25, false, false},
		{"the block is disabled", withExternal(block(false, allFour)), 25, false, false},
		{"route_when is empty", withExternal(block(true, nil)), 25, false, false},
		{"route_when names only an unknown class", withExternal(block(true, []string{"everything"})), 25, false, false},
		{"the daily spend cap is 0", withExternal(block(true, allFour)), 0, false, false},
		{"the global-fallback-kill is pulled", withExternal(block(true, allFour)), 25, true, false},
		{"cap 0 and kill together", withExternal(block(true, allFour)), 0, true, false},
	}
	classes := external.ResidueClasses()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			o, mv := gateStage(t, external.Budget{VendorDailyCap: row.cap, VendorDailyCapEnforced: true}, row.disabled)
			for _, class := range classes {
				o.runExternal(context.Background(), "someone@gmail.com", residue(class), class, row.def, "", "", []byte("gate-stage-hash-"+string(class)))
			}
			called := mv.Calls() > 0
			if called != row.want {
				t.Errorf("the stage made %d vendor call(s) across the four residue classes; this row must call = %v (an independent expectation, so a predicate that the stage and the Gate share cannot be wrong in both without a red row)", mv.Calls(), row.want)
			}

			// The Gate over the SAME inputs, assembled the way config.VendorGate does for the switches that are the stage's own at call time (the rung from
			// the kill, the cap from the budget, the policy from its own facts); the wiring switches are true here because a stage that exists was wired.
			namesVendor, optsIn := row.def.ExternalGateFacts()
			g := external.Gate{
				FallbackRungOn: !row.disabled, DPAConfirmed: true, PolicyBlock: namesVendor, VendorKey: true, AdapterConfig: true,
				PolicyOptsIn: optsIn, SpendCapPositive: external.SpendCapAllowsCalls(row.cap),
			}
			if g.Reachable() != called {
				t.Errorf("the Gate says reachable=%v (closed: %v) but the stage made %d vendor call(s) across the four residue classes: the field a caller reads and the stage have come apart",
					g.Reachable(), g.Closed(), mv.Calls())
			}
		})
	}

	// The per-class half the Gate deliberately does not ask: with one class routed, the stage calls for THAT class only.
	o, mv := gateStage(t, external.Budget{VendorDailyCap: 25, VendorDailyCapEnforced: true}, false)
	only := withExternal(block(true, []string{"provider_no_smtp"}))
	for _, class := range classes {
		before := mv.Calls()
		o.runExternal(context.Background(), "someone@gmail.com", residue(class), class, only, "", "", []byte("per-class-"+string(class)))
		if got, want := mv.Calls()-before, map[bool]int{true: 1, false: 0}[class == external.ResidueProviderNoSMTP]; got != want {
			t.Errorf("route_when [provider_no_smtp]: class %s made %d call(s), want %d", class, got, want)
		}
	}
}
