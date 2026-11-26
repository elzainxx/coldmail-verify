package main

// THE WIRING HALF of the pin between external.Gate (what GET /v1/describe publishes as vendor_fallback.reachable) and the stage (owner ruling C3).
// buildExternalWith is the stage's constructor; these drive it through config.Load, the way a process meets it, over every switch the CONFIGURATION and the
// ENVIRONMENT hold, and require: the stage is built exactly when the Gate says Wirable, and (against the ZeroBounce stand-in, with the real adapter and the
// real stage) a vendor request is made exactly when the Gate says Reachable. The call-time half over the policy and the budget, with the mock vendor, is
// internal/orchestrator TestStage_CallsTheVendorExactlyWhenTheGateIsReachable.
//
// The "key" in them is a throwaway string, and the stand-in records only its LENGTH.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/vocab"
	"github.com/coldmail-verify/control-plane/internal/zbtest"
)

// gateRows is the switch table: each row is the all-on environment with ONE change. `reachable` and `wirable` are what the row must be (typed here, not
// derived from the code under test).
var gateRows = []struct {
	name      string
	mutate    func(map[string]string)
	wirable   bool
	reachable bool
}{
	{"control: everything on", func(map[string]string) {}, true, true},
	{"the rung is off (global-fallback-kill)", func(m map[string]string) { m["TM_FALLBACK_MODE"] = "off" }, false, false},
	{"the rung was never turned on", func(m map[string]string) { delete(m, "TM_FALLBACK_MODE") }, false, false},
	{"the DPA is not confirmed", func(m map[string]string) { delete(m, "TM_EXTERNAL_DPA_CONFIRMED") }, false, false},
	{"the DPA flag is not exactly \"true\"", func(m map[string]string) { m["TM_EXTERNAL_DPA_CONFIRMED"] = "yes" }, false, false},
	{"the key variable is unset", func(m map[string]string) { delete(m, "ZEROBOUNCE_API_KEY") }, false, false},
	{"the key variable is blank", func(m map[string]string) { m["ZEROBOUNCE_API_KEY"] = "   " }, false, false},
	{"the dial names another variable, and it is unset", func(m map[string]string) { m["TM_EXTERNAL_ZEROBOUNCE_KEY_ENV"] = "ELSEWHERE_ZB_KEY" }, false, false},
	// The cap is wired but closed: the stage EXISTS and refuses every call (Decide), so wirable and not reachable.
	{"the daily spend cap is 0 (the default)", func(m map[string]string) { delete(m, "TM_EXTERNAL_DAILY_SPEND_CAP") }, true, false},
	{"the daily spend cap is set to 0", func(m map[string]string) { m["TM_EXTERNAL_DAILY_SPEND_CAP"] = "0" }, true, false},
}

func gateEnvFor(t *testing.T, mutate func(map[string]string)) map[string]string {
	t.Helper()
	env := enabledEnv()
	mutate(env)
	return env
}

func gateForEnv(t *testing.T, env map[string]string) (config.Config, func(string) string, bool, bool) {
	t.Helper()
	get := func(k string) string { return env[k] }
	cfg, err := config.Load(get)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	named, optsIn := def.ExternalGateFacts()
	return cfg, get, named, optsIn
}

// The stage is BUILT exactly when the Gate says Wirable, and never "reachable" without being built. No network: it asks only whether buildExternalWith
// returned a stage.
func TestVendorGate_WiringFollowsTheGate(t *testing.T) {
	for _, row := range gateRows {
		t.Run(row.name, func(t *testing.T) {
			env := gateEnvFor(t, row.mutate)
			cfg, get, named, optsIn := gateForEnv(t, env)
			g := cfg.VendorGate(get, named, optsIn)
			d := buildExternalWith(cfg, get)
			if (d != nil) != g.Wirable() {
				t.Errorf("buildExternal built the stage = %v but the gate says Wirable = %v (closed: %v)", d != nil, g.Wirable(), g.Closed())
			}
			if g.Wirable() != row.wirable || g.Reachable() != row.reachable {
				t.Errorf("the gate says wirable=%v reachable=%v (closed: %v); this row must be wirable=%v reachable=%v", g.Wirable(), g.Reachable(), g.Closed(), row.wirable, row.reachable)
			}
			if d != nil {
				// A wired stage is never globally disabled (that is the rung being off, which does not wire), and carries the cap the gate read.
				if d.GloballyDisabled {
					t.Error("a wired stage must not be globally disabled")
				}
				if !d.Budget.VendorDailyCapEnforced || d.Budget.VendorDailyCap != cfg.Dials.ExternalDailySpendCap {
					t.Errorf("the budget carries cap %d (enforced=%v), the dial says %d", d.Budget.VendorDailyCap, d.Budget.VendorDailyCapEnforced, cfg.Dials.ExternalDailySpendCap)
				}
			}
		})
	}
}

// The wired stage, run for real against the stand-in: one vendor REQUEST for a residue exactly when the Gate says Reachable, none otherwise. The count is
// the stand-in's, for this test's own tag (a request the stand-in never saw is a count of zero, which is what "no egress" means).
func TestVendorGate_ReachableMeansTheRealStageCallsTheVendor(t *testing.T) {
	base := zbtest.URL(t)
	hasher, err := hash.NewHasher([]byte("vendor-gate-pepper"))
	if err != nil {
		t.Fatalf("hasher: %v", err)
	}
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	for _, row := range gateRows {
		t.Run(row.name, func(t *testing.T) {
			env := gateEnvFor(t, func(m map[string]string) {
				m["TM_EXTERNAL_ZEROBOUNCE_BASE_URL"] = base // the fixture host, over http, which TM_ENV=development (the default) accepts
				row.mutate(m)
			})
			cfg, get, named, optsIn := gateForEnv(t, env)
			g := cfg.VendorGate(get, named, optsIn)
			deps := buildExternalWith(cfg, get) // nil when not wired: the stage then never calls
			o := orchestrator.New(orchestrator.Deps{
				Hasher: hasher, Store: store.NewMem(func() time.Time { return now }), CacheTTL: time.Hour, ConfigFingerprint: "cfg_sha256:gate",
				Now: func() time.Time { return now }, External: deps,
			})
			tag := zbtest.Tag(t)
			addr := zbtest.Addr("valid", tag, "example.com")
			// A retry-exhausted greylisted residue, offered to the stage the way the drainer's give-up path offers it.
			out := orchestrator.QueueOutcome{Class: orchestrator.QGreylisted, Row: store.VerificationRow{
				ID: "018f0000-0000-7000-8000-" + strings.Repeat("a", 12), EmailHash: []byte("vendor-gate-hash"), Domain: "example.com",
				Status: string(vocab.StatusUnknown), Reason: string(vocab.ReasonGreylisted), Confidence: 10, Recommendation: string(vocab.RecReview),
				PolicyKey: def.Key, PolicyVersion: def.Version, APIVersion: "v1", Signals: map[string]any{},
			}}
			res := o.EscalateExhausted(context.Background(), addr, def, out, "", "")
			calls := zbtest.Calls(t, tag)
			if g.Reachable() != (calls > 0) {
				t.Errorf("the gate says reachable=%v (closed: %v) but the stand-in saw %d request(s) for this residue", g.Reachable(), g.Closed(), calls)
			}
			if g.Reachable() && (calls != 1 || res.Row.Reason != string(vocab.ReasonExternalVerified)) {
				t.Errorf("a reachable stage must make exactly one call and settle external_verified; calls=%d reason=%s", calls, res.Row.Reason)
			}
			if !g.Reachable() && res.Row.Reason != string(vocab.ReasonGreylisted) {
				t.Errorf("an unreachable stage must leave the residue verdict standing; the reason became %s", res.Row.Reason)
			}
		})
	}
}
