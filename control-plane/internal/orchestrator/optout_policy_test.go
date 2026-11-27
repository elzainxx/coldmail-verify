package orchestrator

// THE PER-USER VENDOR OPT-OUT (ADR-0024): a job under the second served policy, cold-email-no-vendor (the default's twin without the `external` block),
// never reaches the vendor, whatever the vendor switches say. These drive a REAL orchestrator over a MemStore with the vendor stage wired as permissively as
// it can be (no cap enforced, no kill, a vendor that answers) and a vendor that counts EVERY touch (its name as well as its Verify) and a store that counts
// every read of the durable spend facts, so "the stage was never entered" is a count of zero, not an absence of a verdict. Every zero sits beside a control
// that changes exactly one thing, the policy, and sees the vendor touched.
//
//   - TestOptOutPolicy_TheVendorIsNeverTouched_PairedWithTheVendorPolicy: five paths (sync verify on a cache miss, the queued inline escalation, and the
//     three classes the drainer's give-up path offers), each: vendor policy touches it once and settles external_verified; opt-out policy touches nothing.
//   - TestOptOutPolicy_CacheRule: a vendor-derived entry may answer an opted-out job (no call for it); an opted-out job never leaves an entry that would
//     shadow the vendor policy (and the control shows a settled verdict, and the vendor policy's own residue, ARE cached).
//   - TestOptOutPolicy_VerdictsDifferOnlyByTheAbsentVendorStage: the same addresses under both policies read identically except the residue the vendor
//     stage rents an answer for.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/external"
	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// touchVendor is a vendor that counts every method a caller touches. A stage that merely READ the vendor's name would already be inside the vendor path.
type touchVendor struct {
	mu       sync.Mutex
	names    int
	verifies int
	addrs    []string
}

func (v *touchVendor) Name() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.names++
	return "zerobounce"
}

func (v *touchVendor) Verify(_ context.Context, addr, idem string) (external.VendorResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.verifies++
	v.addrs = append(v.addrs, addr)
	return external.VendorResult{
		Result: vocab.StatusValid, StatusRaw: "valid", CostUnits: 1, RequestID: "touch-" + idem, RawJSON: []byte(`{"status":"valid"}`),
	}, nil
}

func (v *touchVendor) touches() (names, verifies int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.names, v.verifies
}

// spendProbe counts reads of the durable per-vendor spend facts: the first thing the stage does after the policy gate, so a read means the policy let it in.
type spendProbe struct {
	store.Store
	mu    sync.Mutex
	reads int
}

func (s *spendProbe) ExternalSpendSince(ctx context.Context, vendor, jobID string, dayStart, monthStart, errWindowStart, minuteStart, now time.Time) (store.ExternalSpend, error) {
	s.mu.Lock()
	s.reads++
	s.mu.Unlock()
	return s.Store.ExternalSpendSince(ctx, vendor, jobID, dayStart, monthStart, errWindowStart, minuteStart, now)
}

func (s *spendProbe) spendReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

type optOutHarness struct {
	o     *Orchestrator
	mem   *store.MemStore
	probe *spendProbe
	v     *touchVendor
	def   *policy.Definition // the default policy: opts in to the vendor
	twin  *policy.Definition // cold-email-no-vendor: no external block
}

// newOptOutHarness builds the orchestrator with the vendor stage wired as permissively as it can be (wired=true), or with no vendor stage at all.
func newOptOutHarness(t *testing.T, wired bool) optOutHarness {
	t.Helper()
	h, err := hash.NewHasher([]byte("optout-test-pepper"))
	if err != nil {
		t.Fatalf("hasher: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	mem := store.NewMem(func() time.Time { return now })
	mem.SeedDisposable("disposdom.com")
	probe := &spendProbe{Store: mem}
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	twin, err := policy.ColdEmailNoVendorDefinition()
	if err != nil {
		t.Fatalf("opt-out policy: %v", err)
	}
	v := &touchVendor{}
	deps := Deps{
		Hasher: h, Store: probe, Resolver: gmailResolver(), CacheTTL: time.Hour,
		ConfigFingerprint: "cfg_sha256:optout", Now: func() time.Time { return now },
	}
	if wired {
		// Nothing closed: no cap is enforced (Budget zero value), no kill, the breaker has no error-rate trigger. Whatever stops an opted-out address here is
		// the POLICY, because no switch on this side is stopping anything.
		deps.External = &ExternalDeps{
			Vendor: v, Budget: external.Budget{}, Breaker: external.BreakerParams{Cooldown: 5 * time.Minute}, Now: func() time.Time { return now },
		}
	}
	return optOutHarness{o: New(deps), mem: mem, probe: probe, v: v, def: def, twin: twin}
}

// seen is what a path reports about the verdict it produced.
type seen struct {
	status, reason, policyKey string
	policyVersion             int
}

// exhausted offers the drainer's give-up path one residue of `class` under `def`, the way the drainer does.
func (h optOutHarness) exhausted(t *testing.T, def *policy.Definition, class external.ResidueClass) seen {
	t.Helper()
	v := residue(class)
	row := store.VerificationRow{
		ID: "018f0000-0000-7000-8000-00000000d001", EmailHash: []byte("optout-give-up-hash"), Domain: "gmail.com",
		Status: string(v.Status), Reason: string(v.Reason), Confidence: v.Confidence, Recommendation: string(v.Recommendation),
		PolicyKey: def.Key, PolicyVersion: def.Version, APIVersion: "v1", Signals: v.Signals,
	}
	out := h.o.EscalateExhausted(context.Background(), "someone@gmail.com", def, QueueOutcome{Class: QGreylisted, Row: row}, "", "")
	return seen{out.Row.Status, out.Row.Reason, out.Row.PolicyKey, out.Row.PolicyVersion}
}

func TestOptOutPolicy_TheVendorIsNeverTouched_PairedWithTheVendorPolicy(t *testing.T) {
	ctx := context.Background()
	paths := []struct {
		name string
		run  func(t *testing.T, h optOutHarness, def *policy.Definition) seen
		// residueReason is what the verdict stays when no vendor answers: the residue the pool left.
		residueReason vocab.Reason
	}{
		{"sync verify, cache miss (provider_no_smtp, inline)", func(t *testing.T, h optOutHarness, def *policy.Definition) seen {
			resp, err := h.o.Verify(ctx, "someone@gmail.com", def)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			return seen{string(resp.Status), string(resp.Reason), resp.Meta.Policy, resp.Meta.PolicyVersion}
		}, vocab.ReasonProviderNoSMTP},
		{"queued check (the inline escalation of a terminal residue)", func(t *testing.T, h optOutHarness, def *policy.Definition) seen {
			out, err := h.o.ComputeForQueue(ctx, "queued@gmail.com", def, "018f0000-0000-7000-8000-0000000000b1")
			if err != nil {
				t.Fatalf("ComputeForQueue: %v", err)
			}
			return seen{out.Row.Status, out.Row.Reason, out.Row.PolicyKey, out.Row.PolicyVersion}
		}, vocab.ReasonProviderNoSMTP},
		{"give-up path: retry-exhausted greylisted", func(t *testing.T, h optOutHarness, def *policy.Definition) seen {
			return h.exhausted(t, def, external.ResidueRetryExhausted)
		}, vocab.ReasonGreylisted},
		{"give-up path: gave up on a rate limit", func(t *testing.T, h optOutHarness, def *policy.Definition) seen {
			return h.exhausted(t, def, external.ResidueGaveUpRateLimited)
		}, vocab.ReasonPlausible},
		{"give-up path: catch_all", func(t *testing.T, h optOutHarness, def *policy.Definition) seen {
			return h.exhausted(t, def, external.ResidueCatchAll)
		}, vocab.ReasonCatchAll},
		{"give-up path: provider_no_smtp", func(t *testing.T, h optOutHarness, def *policy.Definition) seen {
			return h.exhausted(t, def, external.ResidueProviderNoSMTP)
		}, vocab.ReasonProviderNoSMTP},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			// CONTROL: the policy that opts in, over the very same wiring, touches the vendor once and settles external_verified.
			ctl := newOptOutHarness(t, true)
			got := p.run(t, ctl, ctl.def)
			if _, verifies := ctl.v.touches(); verifies != 1 || got.reason != string(vocab.ReasonExternalVerified) {
				t.Fatalf("control: the vendor policy over this wiring must call the vendor once and settle external_verified; calls=%d verdict=%s/%s",
					verifies, got.status, got.reason)
			}
			if ctl.probe.spendReads() == 0 {
				t.Fatal("control: the vendor policy must read the spend facts (it entered the stage): the probe cannot see the stage, so a zero below would prove nothing")
			}

			// THE OPT-OUT: the same wiring, the same address, only the policy changed.
			h := newOptOutHarness(t, true)
			got = p.run(t, h, h.twin)
			names, verifies := h.v.touches()
			if names != 0 || verifies != 0 {
				t.Errorf("the opted-out job touched the vendor: Name() x%d, Verify() x%d (addresses %v); it must touch nothing", names, verifies, h.v.addrs)
			}
			if reads := h.probe.spendReads(); reads != 0 {
				t.Errorf("the opted-out job entered the vendor stage: %d read(s) of the spend facts", reads)
			}
			if len(h.mem.ExternalCalls) != 0 {
				t.Errorf("the opted-out job left %d external-call record(s)", len(h.mem.ExternalCalls))
			}
			if got.reason != string(p.residueReason) || got.reason == string(vocab.ReasonExternalVerified) {
				t.Errorf("the opted-out verdict must stay the residue the pool left (%s), got %s/%s", p.residueReason, got.status, got.reason)
			}
			if got.policyKey != policy.ColdEmailNoVendorKey || got.policyVersion != policy.ColdEmailNoVendorVersion {
				t.Errorf("the verdict must carry the opt-out policy's key and version, got %q v%d", got.policyKey, got.policyVersion)
			}
		})
	}

	// Every vendor-side switch closed is not what stops the opted-out job in the table above: they are all open there. And the converse, for completeness:
	// with the stage not wired at all the two policies agree (nothing to touch), so the opt-out adds nothing a closed stage did not already give.
	bare := newOptOutHarness(t, false)
	for _, def := range []*policy.Definition{bare.def, bare.twin} {
		resp, err := bare.o.Verify(ctx, "bare@gmail.com", def)
		if err != nil || resp.Reason != vocab.ReasonProviderNoSMTP {
			t.Errorf("with no vendor stage wired, %s must settle the residue as it stands: %v %s/%s", def.Key, err, resp.Status, resp.Reason)
		}
	}
}

func TestOptOutPolicy_CacheRule(t *testing.T) {
	ctx := context.Background()

	t.Run("a vendor-derived entry may answer an opted-out job, and no vendor call is made for that job", func(t *testing.T) {
		h := newOptOutHarness(t, true)
		first, err := h.o.Verify(ctx, "dup@gmail.com", h.def)
		if err != nil || first.Reason != vocab.ReasonExternalVerified {
			t.Fatalf("control: the vendor policy must mint and cache an external_verified verdict: %v %s/%s", err, first.Status, first.Reason)
		}
		_, before := h.v.touches()
		namesBefore, _ := h.v.touches()
		second, err := h.o.Verify(ctx, "dup@gmail.com", h.twin)
		if err != nil {
			t.Fatalf("opt-out Verify: %v", err)
		}
		if !second.Meta.FromCache || second.Reason != vocab.ReasonExternalVerified {
			t.Errorf("the opted-out job is answered from the shared cache (the user pays the cache price; nothing is sent for THIS job): from_cache=%v reason=%s",
				second.Meta.FromCache, second.Reason)
		}
		names, verifies := h.v.touches()
		if verifies != before || names != namesBefore || len(h.mem.ExternalCalls) != 1 {
			t.Errorf("the cache hit made vendor traffic: Name() x%d (was %d), Verify() x%d (was %d), %d spend record(s) (want the one from the first job)",
				names, namesBefore, verifies, before, len(h.mem.ExternalCalls))
		}
		if second.Meta.Policy != policy.ColdEmailNoVendorKey {
			t.Errorf("the result of the opted-out job must name the opt-out policy, got %q", second.Meta.Policy)
		}
		if len(h.mem.Log) != 2 || h.mem.Log[1].PolicyKey != policy.ColdEmailNoVendorKey || !h.mem.Log[1].FromCache {
			t.Errorf("both jobs are logged (Door 2) and the second under the opt-out policy from cache: %d row(s)", len(h.mem.Log))
		}
	})

	t.Run("an opted-out job never leaves an entry that would shadow the vendor policy", func(t *testing.T) {
		h := newOptOutHarness(t, true)
		a, err := h.o.Verify(ctx, "solo@gmail.com", h.twin)
		if err != nil || a.Meta.FromCache || a.Reason != vocab.ReasonProviderNoSMTP {
			t.Fatalf("opt-out first look: %v from_cache=%v %s/%s", err, a.Meta.FromCache, a.Status, a.Reason)
		}
		b, err := h.o.Verify(ctx, "solo@gmail.com", h.twin)
		if err != nil || b.Meta.FromCache {
			t.Fatalf("an opted-out residue must not have been remembered: second look from_cache=%v (%v)", b.Meta.FromCache, err)
		}
		// The vendor policy then still reaches the vendor for the same address: nothing the opted-out jobs wrote answered it.
		c, err := h.o.Verify(ctx, "solo@gmail.com", h.def)
		if err != nil {
			t.Fatalf("vendor-policy Verify: %v", err)
		}
		if _, verifies := h.v.touches(); c.Meta.FromCache || c.Reason != vocab.ReasonExternalVerified || verifies != 1 {
			t.Errorf("the vendor policy must still escalate the address an opted-out job saw first: from_cache=%v reason=%s vendor calls=%d",
				c.Meta.FromCache, c.Reason, verifies)
		}

		// CONTROL 1: the rule is about the residue only. A settled verdict that is the same under both policies IS cached by the opted-out job. (A disposable
		// domain settles at a cheap gate; a clean corp domain would not do here: with no SMTP node wired it is the provisional smtp_unwired answer, never cached.)
		x, _ := h.o.Verify(ctx, "x@disposdom.com", h.twin)
		y, _ := h.o.Verify(ctx, "x@disposdom.com", h.twin)
		if x.Meta.FromCache || !y.Meta.FromCache || y.Reason != x.Reason {
			t.Errorf("control: a verdict that does not differ by policy must be cached by the opted-out job: first from_cache=%v, second from_cache=%v", x.Meta.FromCache, y.Meta.FromCache)
		}
		// CONTROL 2: the same residue IS cached when a policy that opts in sees it with the vendor not wired, so the opt-out's silence above is the rule and
		// not a cache that never keeps a residue.
		bare := newOptOutHarness(t, false)
		p, _ := bare.o.Verify(ctx, "kept@gmail.com", bare.def)
		q, _ := bare.o.Verify(ctx, "kept@gmail.com", bare.def)
		if p.Meta.FromCache || !q.Meta.FromCache {
			t.Errorf("control: the vendor policy's residue is cached as it always was: first from_cache=%v, second from_cache=%v", p.Meta.FromCache, q.Meta.FromCache)
		}
	})

	t.Run("the queued outcome carries a cache row for a settled verdict and none for an opted-out residue", func(t *testing.T) {
		h := newOptOutHarness(t, true)
		job := "018f0000-0000-7000-8000-0000000000c1"
		residueOut, err := h.o.ComputeForQueue(ctx, "q1@gmail.com", h.twin, job)
		if err != nil {
			t.Fatalf("ComputeForQueue: %v", err)
		}
		if residueOut.Cache != nil {
			t.Errorf("an opted-out residue must carry no cache row (it would shadow the vendor policy), got %+v", residueOut.Cache)
		}
		settledOut, err := h.o.ComputeForQueue(ctx, "q2@disposdom.com", h.twin, job)
		if err != nil || settledOut.Cache == nil {
			t.Errorf("control: a settled verdict is cached by the opted-out job (cache=%v, err=%v)", settledOut.Cache, err)
		}
		vendorOut, err := h.o.ComputeForQueue(ctx, "q3@gmail.com", h.def, job)
		if err != nil || vendorOut.Cache == nil || vendorOut.Row.Reason != string(vocab.ReasonExternalVerified) {
			t.Errorf("control: the vendor policy's rented verdict is cached as it always was (cache=%v reason=%s err=%v)", vendorOut.Cache, vendorOut.Row.Reason, err)
		}
	})
}

type fourFields struct {
	status, reason string
	confidence     int
	recommendation string
}

// The twin is the default minus the vendor stage and nothing else: over addresses that reach every kind of verdict the cheap path produces, both policies
// answer identically with no vendor stage wired, and still identically with it wired, except for the one residue the stage rents an answer for.
func TestOptOutPolicy_VerdictsDifferOnlyByTheAbsentVendorStage(t *testing.T) {
	ctx := context.Background()
	addrs := []struct {
		addr       string
		rentedWhen bool // the vendor policy rents an answer for this one when the stage is wired
	}{
		{"jane@acmecorp.com", false}, // risky/plausible (a clean corp domain)
		{"x@disposdom.com", false},   // risky/disposable (a cheap gate)
		{"a@nomx.example", false},    // invalid/no_mx
		{"not-an-email", false},      // invalid/invalid_syntax (the un-addressable reject)
		{"someone@gmail.com", true},  // risky/provider_no_smtp: the residue
	}
	read := func(h optOutHarness, def *policy.Definition, addr string) fourFields {
		resp, err := h.o.Verify(ctx, addr, def)
		if err != nil {
			t.Fatalf("Verify(%s, %s): %v", def.Key, addr, err)
		}
		return fourFields{string(resp.Status), string(resp.Reason), resp.Confidence, string(resp.Recommendation)}
	}
	for _, wired := range []bool{false, true} {
		for _, a := range addrs {
			d := read(newOptOutHarness(t, wired), newOptOutHarness(t, wired).def, a.addr)
			hh := newOptOutHarness(t, wired)
			n := read(hh, hh.twin, a.addr)
			differs := d != n
			want := wired && a.rentedWhen
			if differs != want {
				t.Errorf("wired=%v %s: vendor policy %+v, opt-out policy %+v: differ=%v, want %v (they may differ only where the vendor stage rents an answer)",
					wired, a.addr, d, n, differs, want)
			}
			if want && (d.reason != string(vocab.ReasonExternalVerified) || n.reason != string(vocab.ReasonProviderNoSMTP)) {
				t.Errorf("%s: the vendor policy must rent (external_verified) and the opt-out must keep the residue (provider_no_smtp): %+v vs %+v", a.addr, d, n)
			}
		}
	}
}
