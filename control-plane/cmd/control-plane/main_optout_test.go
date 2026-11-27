package main

// THE PER-USER VENDOR OPT-OUT at the process boundary (ADR-0024).
//
//   - TestPolicyResolver_*: the drainer resolves a work item's policy by the (key, version) it was enqueued under, so the policy the API accepts must be one the
//     resolver knows; and nothing else resolves.
//   - TestLoadOptOutPolicy_*: the second policy's record is seeded beside the default's, never as the default, and a failed seed means it is NOT served (a
//     platform that asks for the opt-out is refused, never handed a job under the vendor-capable policy).
//   - TestVendorGate_TheOptOutPolicyNeverCallsTheRealStandIn: the real-infrastructure pair of the last suite (main_vendor_gate_test.go): the REAL wiring
//     (config.Load, buildExternalWith, the real ZeroBounce adapter) and the real stage against the stand-in (control-plane/test/zbstub), every switch on so
//     that describe would say reachable: true. The stand-in's own per-tag counter is the witness: the default policy makes exactly one request per address,
//     the opt-out policy makes none, on every path an address can take to the vendor. Like the last suite it FAILS in CI when the stand-in is missing.

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/layers"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/vocab"
	"github.com/coldmail-verify/control-plane/internal/zbtest"
)

func TestPolicyResolver_ServesTheTwoPoliciesByKeyAndVersion(t *testing.T) {
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	twin, err := policy.ColdEmailNoVendorDefinition()
	if err != nil {
		t.Fatalf("opt-out policy: %v", err)
	}
	r := policyResolver{defs: []*policy.Definition{def, twin}}
	ctx := context.Background()
	for _, want := range []*policy.Definition{def, twin} {
		got, err := r.Resolve(ctx, want.Key, want.Version)
		if err != nil || got != want {
			t.Errorf("Resolve(%s, %d) = %p, %v; want that policy", want.Key, want.Version, got, err)
		}
	}
	// What is not served does not resolve: another name, another version of a served name, a served version of the other's name, nothing.
	for _, c := range []struct {
		key string
		v   int
	}{
		{"nope", 1}, {def.Key, def.Version + 1}, {twin.Key, twin.Version + 1}, {def.Key, 0}, {"", 1}, {strings.ToUpper(twin.Key), twin.Version},
	} {
		if got, err := r.Resolve(ctx, c.key, c.v); err == nil || got != nil {
			t.Errorf("Resolve(%q, %d) = %v, %v; want not found", c.key, c.v, got, err)
		}
	}
	// CONTROL for the table above: with the twin left out (the module serves one policy) its key stops resolving while the default's does not.
	one := policyResolver{defs: []*policy.Definition{def}}
	if _, err := one.Resolve(ctx, twin.Key, twin.Version); err == nil {
		t.Error("control: a resolver built without the opt-out policy must not resolve it")
	}
	if _, err := one.Resolve(ctx, def.Key, def.Version); err != nil {
		t.Errorf("control: the default must still resolve: %v", err)
	}
	if _, err := (policyResolver{}).Resolve(ctx, def.Key, def.Version); err == nil {
		t.Error("an empty resolver resolves nothing")
	}
}

type fakeEnsurer struct {
	err   error
	calls []ensured
}

type ensured struct {
	key       string
	version   int
	def       []byte
	asDefault bool
}

func (f *fakeEnsurer) EnsurePolicy(_ context.Context, key string, version int, definition []byte, asDefault bool) error {
	f.calls = append(f.calls, ensured{key, version, append([]byte(nil), definition...), asDefault})
	return f.err
}

func TestLoadOptOutPolicy_SeedsTheTwinBesideTheDefaultAndNeverAsDefault(t *testing.T) {
	f := &fakeEnsurer{}
	def := loadOptOutPolicy(context.Background(), f)
	if def == nil || def.Key != policy.ColdEmailNoVendorKey || def.Version != policy.ColdEmailNoVendorVersion || !def.OptsOutOfVendor() {
		t.Fatalf("loadOptOutPolicy = %+v, want the opt-out twin", def)
	}
	if len(f.calls) != 1 {
		t.Fatalf("want exactly one EnsurePolicy call, got %d", len(f.calls))
	}
	c := f.calls[0]
	if c.key != policy.ColdEmailNoVendorKey || c.version != policy.ColdEmailNoVendorVersion || c.asDefault {
		t.Errorf("EnsurePolicy(%q, %d, asDefault=%v): the record is the twin's and is never made the single default", c.key, c.version, c.asDefault)
	}
	if strings.Contains(string(c.def), `"external":{`) || strings.Contains(string(c.def), `"external": {`) {
		t.Errorf("the stored data of the opt-out policy carries an external block: %s", c.def)
	}
	// Re-seeding is the same call again (EnsurePolicy is idempotent in the store): booting twice is harmless here.
	if again := loadOptOutPolicy(context.Background(), f); again == nil || len(f.calls) != 2 || string(f.calls[1].def) != string(c.def) {
		t.Errorf("a second boot must seed the same bytes: %d call(s)", len(f.calls))
	}
}

func TestLoadOptOutPolicy_AFailedSeedMeansTheTwinIsNotServed(t *testing.T) {
	f := &fakeEnsurer{err: errors.New("permission denied for table policies")}
	if def := loadOptOutPolicy(context.Background(), f); def != nil {
		t.Fatalf("a policy whose record could not be written must not be served, got %+v", def)
	}
	if len(f.calls) != 1 {
		t.Errorf("the seed must have been attempted once, got %d", len(f.calls))
	}
	// CONTROL: with a working store it is served.
	if def := loadOptOutPolicy(context.Background(), &fakeEnsurer{}); def == nil {
		t.Error("control: with a working store the opt-out policy is served")
	}
}

// gmailMX routes gmail.com to Google's MX: the cheap path settles risky/provider_no_smtp, a terminal residue escalatable inline.
type gmailMX struct{}

func (gmailMX) LookupMX(_ context.Context, d string) ([]layers.MXHost, error) {
	if d == "gmail.com" {
		return []layers.MXHost{{Host: "gmail-smtp-in.l.google.com", Pref: 10}}, nil
	}
	return nil, nil
}
func (gmailMX) LookupIP(context.Context, string) ([]net.IP, error) { return nil, nil }

func TestVendorGate_TheOptOutPolicyNeverCallsTheRealStandIn(t *testing.T) {
	base := zbtest.URL(t)
	hasher, err := hash.NewHasher([]byte("optout-wiring-pepper"))
	if err != nil {
		t.Fatalf("hasher: %v", err)
	}
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	twin, err := policy.ColdEmailNoVendorDefinition()
	if err != nil {
		t.Fatalf("opt-out policy: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)

	// The control row of the last suite: every switch on, so the gate says reachable and the stage is built over the real adapter.
	env := gateEnvFor(t, func(m map[string]string) { m["TM_EXTERNAL_ZEROBOUNCE_BASE_URL"] = base })
	cfg, get, named, optsIn := gateForEnv(t, env)
	if g := cfg.VendorGate(get, named, optsIn); !g.Reachable() {
		t.Fatalf("control: with every switch on the gate must say reachable (closed: %v)", g.Closed())
	}
	newOrch := func() *orchestrator.Orchestrator {
		deps := buildExternalWith(cfg, get)
		if deps == nil {
			t.Fatal("control: the stage must be wired in the all-on environment")
		}
		return orchestrator.New(orchestrator.Deps{
			Hasher: hasher, Store: store.NewMem(func() time.Time { return now }), Resolver: gmailMX{}, CacheTTL: time.Hour,
			ConfigFingerprint: "cfg_sha256:optout-wiring", Now: func() time.Time { return now }, External: deps,
		})
	}
	exhaustedRow := func(d *policy.Definition) orchestrator.QueueOutcome {
		return orchestrator.QueueOutcome{Class: orchestrator.QGreylisted, Row: store.VerificationRow{
			ID: "018f0000-0000-7000-8000-" + strings.Repeat("b", 12), EmailHash: []byte("optout-wiring-hash"), Domain: "gmail.com",
			Status: string(vocab.StatusUnknown), Reason: string(vocab.ReasonGreylisted), Confidence: 10, Recommendation: string(vocab.RecReview),
			PolicyKey: d.Key, PolicyVersion: d.Version, APIVersion: "v1", Signals: map[string]any{},
		}}
	}

	paths := []struct {
		name string
		// run takes the policy and a fresh tagged address and returns the reason the verdict ended with.
		run func(o *orchestrator.Orchestrator, d *policy.Definition, addr string) string
		// residue is the reason when no vendor answered.
		residue vocab.Reason
	}{
		{"sync verify on a cache miss (inline escalation)", func(o *orchestrator.Orchestrator, d *policy.Definition, addr string) string {
			resp, err := o.Verify(context.Background(), addr, d)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			return string(resp.Reason)
		}, vocab.ReasonProviderNoSMTP},
		{"queued check (ComputeForQueue)", func(o *orchestrator.Orchestrator, d *policy.Definition, addr string) string {
			out, err := o.ComputeForQueue(context.Background(), addr, d, "018f0000-0000-7000-8000-0000000000e1")
			if err != nil {
				t.Fatalf("ComputeForQueue: %v", err)
			}
			return out.Row.Reason
		}, vocab.ReasonProviderNoSMTP},
		{"the drainer's give-up path (retry-exhausted greylisted)", func(o *orchestrator.Orchestrator, d *policy.Definition, addr string) string {
			return o.EscalateExhausted(context.Background(), addr, d, exhaustedRow(d), "", "").Row.Reason
		}, vocab.ReasonGreylisted},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			// CONTROL: the default policy over the very same real wiring: exactly one request at the stand-in, an external_verified settle.
			ctlTag := zbtest.Tag(t)
			if got := p.run(newOrch(), def, zbtest.Addr("valid", ctlTag, "gmail.com")); got != string(vocab.ReasonExternalVerified) {
				t.Fatalf("control: the default policy settled %s, want external_verified", got)
			}
			if calls := zbtest.Calls(t, ctlTag); calls != 1 {
				t.Fatalf("control: the stand-in saw %d request(s) from the default policy, want 1", calls)
			}

			// THE OPT-OUT: the same wiring and a new tagged address; the only change is the policy. The stand-in must see nothing.
			tag := zbtest.Tag(t)
			got := p.run(newOrch(), twin, zbtest.Addr("valid", tag, "gmail.com"))
			if calls := zbtest.Calls(t, tag); calls != 0 {
				t.Errorf("the opt-out policy sent %d request(s) to the vendor; it must send none (recorded: %v)", calls, zbtest.Requests(t, tag))
			}
			if got != string(p.residue) {
				t.Errorf("with no vendor answer the verdict stands as the residue %s, got %s", p.residue, got)
			}
		})
	}

	// A vendor-derived cache entry may answer an opted-out job: the stand-in sees the first job's one request and none for the second.
	o := newOrch()
	tag := zbtest.Tag(t)
	addr := zbtest.Addr("valid", tag, "gmail.com")
	if first, err := o.Verify(context.Background(), addr, def); err != nil || first.Reason != vocab.ReasonExternalVerified {
		t.Fatalf("control: the default policy must rent and cache the verdict: %v %s", err, first.Reason)
	}
	second, err := o.Verify(context.Background(), addr, twin)
	if err != nil || !second.Meta.FromCache || second.Meta.Policy != twin.Key {
		t.Fatalf("the opted-out job over a cached rented verdict: err=%v from_cache=%v policy=%q", err, second.Meta.FromCache, second.Meta.Policy)
	}
	if calls := zbtest.Calls(t, tag); calls != 1 {
		t.Errorf("the stand-in saw %d request(s) for an address a vendor-policy job rented and an opted-out job then read from the cache; want exactly the 1 of the first", calls)
	}
}
