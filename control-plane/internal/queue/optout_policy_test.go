package queue

// THE PER-USER VENDOR OPT-OUT through the queue (ADR-0024). A bulk job is created under a policy KEY; each work item stores (policy_key, policy_version);
// the drainer resolves that pair back to a definition and runs the check under it. These run the whole path with nothing faked between the enqueuer and
// the vendor: the real Enqueuer, the real Drainer, the real orchestrator over a MemStore, the vendor stage wired as permissively as it can be, and a
// counting vendor. A job under cold-email-no-vendor settles its rows and the vendor receives nothing; the same list under the default policy, the control,
// makes one vendor call per address.
//
// Also here: the two policies make two different requests. The work item's idempotency key, and the keyed request's fingerprint, both include the
// policy, so the same list under the two never collides (a retry of one is a replay; the other policy's request with that key is a 409).

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/external"
	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/layers"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// gmailOnly routes gmail.com to Google's MX, so the cheap path settles risky/provider_no_smtp, the residue the vendor stage rents an answer for.
type gmailOnly struct{}

func (gmailOnly) LookupMX(_ context.Context, d string) ([]layers.MXHost, error) {
	if d == "gmail.com" {
		return []layers.MXHost{{Host: "gmail-smtp-in.l.google.com", Pref: 10}}, nil
	}
	return nil, nil
}
func (gmailOnly) LookupIP(context.Context, string) ([]net.IP, error) { return nil, nil }

// bothPolicies resolves the two policies the module serves, by (key, version), the way cmd/control-plane's policyResolver does.
type bothPolicies struct{ defs []*policy.Definition }

func (b bothPolicies) Resolve(_ context.Context, key string, version int) (*policy.Definition, error) {
	for _, d := range b.defs {
		if d.Key == key && d.Version == version {
			return d, nil
		}
	}
	return nil, context.Canceled // any error: an unknown (key, version) is not resolvable
}

type optOutQueue struct {
	enq        *Enqueuer
	mem        *store.MemStore
	drain      func(t *testing.T)
	vendor     *external.MockVendor
	def, twin  *policy.Definition
	policyList bothPolicies
}

func newOptOutQueue(t *testing.T) optOutQueue {
	t.Helper()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	hasher, err := hash.NewHasher([]byte("queue-optout-pepper"))
	if err != nil {
		t.Fatalf("hasher: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 3)
	}
	cipher, err := NewAddrCipher(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("default policy: %v", err)
	}
	twin, err := policy.ColdEmailNoVendorDefinition()
	if err != nil {
		t.Fatalf("opt-out policy: %v", err)
	}
	mem := store.NewMem(func() time.Time { return now })
	vendor := external.NewMockVendor("zerobounce", external.MockOutcome{Result: vocab.StatusValid, StatusRaw: "valid"})
	orch := orchestrator.New(orchestrator.Deps{
		Hasher: hasher, Store: mem, Resolver: gmailOnly{}, CacheTTL: time.Hour, ConfigFingerprint: "cfg_sha256:optout-queue",
		Now: func() time.Time { return now },
		External: &orchestrator.ExternalDeps{
			Vendor: vendor, Budget: external.Budget{}, Breaker: external.BreakerParams{Cooldown: 5 * time.Minute}, Now: func() time.Time { return now },
		},
	})
	pols := bothPolicies{defs: []*policy.Definition{def, twin}}
	dr, err := NewDrainer(Deps{
		Store: mem, Compute: orch, Policy: pols, Cipher: cipher,
		Backoff:  Backoff{Base: time.Minute, Factor: 2, Cap: time.Hour, RateWait: time.Second},
		Now:      func() time.Time { return now },
		WorkerID: "optout-drainer", LeaseTTL: time.Minute, MaxSMTPDeadline: 10 * time.Second,
		MaxAttempts: 3, MaxRetryAge: time.Hour, BatchSize: 100, ReclaimEvery: time.Hour,
	})
	if err != nil {
		t.Fatalf("drainer: %v", err)
	}
	return optOutQueue{
		enq: &Enqueuer{Store: mem, Hasher: hasher, Cipher: cipher, ConfigFingerprint: "cfg_sha256:optout-queue", Now: func() time.Time { return now }},
		mem: mem, vendor: vendor, def: def, twin: twin, policyList: pols,
		drain: func(t *testing.T) {
			t.Helper()
			for i := 0; i < 20; i++ {
				if !dr.TickOnce(context.Background()) {
					return
				}
			}
			t.Fatal("the drainer was still finding work after 20 ticks")
		},
	}
}

var optOutList = []string{"a@gmail.com", "b@gmail.com", "c@gmail.com"}

func TestOptOutPolicy_ABulkJobUnderItNeverReachesTheVendor_PairedWithTheDefaultPolicy(t *testing.T) {
	// CONTROL: the default policy, the same list, the same wiring: one vendor call per address, every row rented.
	ctl := newOptOutQueue(t)
	if _, err := ctl.enq.SubmitBulk(context.Background(), optOutList, ctl.def, "ref", "owner-1"); err != nil {
		t.Fatalf("submit (default): %v", err)
	}
	ctl.drain(t)
	if got := ctl.vendor.Calls(); got != len(optOutList) {
		t.Fatalf("control: the default policy must make one vendor call per address (%d), made %d", len(optOutList), got)
	}
	if len(ctl.mem.Log) != len(optOutList) {
		t.Fatalf("control: want %d settled rows, got %d", len(optOutList), len(ctl.mem.Log))
	}
	for _, r := range ctl.mem.Log {
		if r.Reason != string(vocab.ReasonExternalVerified) || r.PolicyKey != policy.ColdEmailKey {
			t.Errorf("control: row %s/%s under %s, want external_verified under the default policy", r.Status, r.Reason, r.PolicyKey)
		}
	}

	// THE OPT-OUT: the same list through the same code, named under the other key.
	q := newOptOutQueue(t)
	res, err := q.enq.SubmitBulk(context.Background(), optOutList, q.twin, "ref", "owner-1")
	if err != nil || res.Enqueued != len(optOutList) {
		t.Fatalf("submit (opt-out): %+v %v", res, err)
	}
	q.drain(t)
	if got := q.vendor.Calls(); got != 0 {
		t.Fatalf("a job under %s made %d vendor call(s); it must make none (addresses seen: %v)", q.twin.Key, got, q.vendor.AddrsSeen)
	}
	if len(q.mem.ExternalCalls) != 0 {
		t.Errorf("a job under %s left %d external-call record(s)", q.twin.Key, len(q.mem.ExternalCalls))
	}
	if len(q.mem.Log) != len(optOutList) {
		t.Fatalf("every row of the opted-out job must still be checked and logged: %d of %d", len(q.mem.Log), len(optOutList))
	}
	for _, r := range q.mem.Log {
		if r.Reason != string(vocab.ReasonProviderNoSMTP) {
			t.Errorf("opted-out row settled %s/%s, want the residue as it stands (provider_no_smtp)", r.Status, r.Reason)
		}
		if r.PolicyKey != policy.ColdEmailNoVendorKey || r.PolicyVersion != policy.ColdEmailNoVendorVersion {
			t.Errorf("the LOG row must carry the opt-out policy's key and version, got %q v%d", r.PolicyKey, r.PolicyVersion)
		}
	}

	// And the opted-out job did not poison the next one: a vendor-policy job over the same addresses, in the same store, still rents every answer.
	if _, err := q.enq.SubmitBulk(context.Background(), optOutList, q.def, "ref", "owner-1"); err != nil {
		t.Fatalf("submit (default, after): %v", err)
	}
	q.drain(t)
	if got := q.vendor.Calls(); got != len(optOutList) {
		t.Errorf("after an opted-out job over the same addresses, the vendor policy must still escalate each one: %d call(s), want %d", got, len(optOutList))
	}
}

// The same address list under the two policies is two different requests, at every place an identity is made.
func TestOptOutPolicy_TheSameListUnderTwoPoliciesNeverCollides(t *testing.T) {
	ctx := context.Background()
	hasher, _ := hash.NewHasher([]byte("queue-optout-pepper"))
	h := hasher.EmailHash("a@gmail.com")
	def, _ := policy.ColdEmailDefinition()
	twin, _ := policy.ColdEmailNoVendorDefinition()

	// 1. The work item's dedup / settle-once key: different per policy, equal for the same policy (the control that the key is not just random).
	k1 := DeriveIdempotencyKey(h, def.Key, def.Version, "cfg")
	k2 := DeriveIdempotencyKey(h, twin.Key, twin.Version, "cfg")
	if bytes.Equal(k1, k2) {
		t.Fatal("the work item's idempotency key is the same under the two policies: the same address would collide across them")
	}
	if !bytes.Equal(k1, DeriveIdempotencyKey(h, def.Key, def.Version, "cfg")) {
		t.Fatal("control: the key must be stable for one policy")
	}

	// 2. Two jobs over one list in one store both get their own work items and their own results.
	q := newOptOutQueue(t)
	a, err := q.enq.SubmitBulk(ctx, optOutList, q.def, "ref", "owner-1")
	if err != nil || a.Enqueued != len(optOutList) {
		t.Fatalf("default job: %+v %v", a, err)
	}
	b, err := q.enq.SubmitBulk(ctx, optOutList, q.twin, "ref", "owner-1")
	if err != nil || b.Enqueued != len(optOutList) || b.JobID == a.JobID {
		t.Fatalf("opt-out job over the same list must be its own job with its own work items: %+v %v", b, err)
	}
	q.drain(t)
	if len(q.mem.Log) != 2*len(optOutList) {
		t.Fatalf("two jobs over %d addresses must settle %d rows, got %d", len(optOutList), 2*len(optOutList), len(q.mem.Log))
	}
	byPolicy := map[string]int{}
	for _, r := range q.mem.Log {
		byPolicy[r.PolicyKey]++
	}
	if byPolicy[policy.ColdEmailKey] != len(optOutList) || byPolicy[policy.ColdEmailNoVendorKey] != len(optOutList) {
		t.Errorf("each policy must hold its own %d rows, got %v", len(optOutList), byPolicy)
	}

	// 3. A keyed request: the same Idempotency-Key and list is a REPLAY under the same policy and a CONFLICT under the other. (The fingerprint holds the
	// effective policy key, so a platform that flips the opt-out between two attempts of one key is told so, never handed the other job.)
	idem := IdemInput{CallerID: "caller-1", Key: "retry-1"}
	rows := make([]BulkRow, len(optOutList))
	for i, addr := range optOutList {
		rows[i] = BulkRow{Address: addr}
	}
	k := newOptOutQueue(t)
	first, err := k.enq.SubmitBulkRowsKeyed(ctx, rows, k.def, "ref", "owner-1", idem)
	if err != nil || first.Replayed {
		t.Fatalf("first keyed submit: %+v %v", first, err)
	}
	again, err := k.enq.SubmitBulkRowsKeyed(ctx, rows, k.def, "ref", "owner-1", idem)
	if err != nil || !again.Replayed || again.JobID != first.JobID {
		t.Fatalf("control: the same request again must replay the original job: %+v %v", again, err)
	}
	if _, err := k.enq.SubmitBulkRowsKeyed(ctx, rows, k.twin, "ref", "owner-1", idem); err != ErrIdempotencyKeyReused {
		t.Fatalf("the same key and list under the other policy must be ErrIdempotencyKeyReused, got %v", err)
	}
	// ...and a different key with the opt-out policy is simply another job.
	other, err := k.enq.SubmitBulkRowsKeyed(ctx, rows, k.twin, "ref", "owner-1", IdemInput{CallerID: "caller-1", Key: "retry-2"})
	if err != nil || other.Replayed || other.JobID == first.JobID {
		t.Fatalf("control: another key under the opt-out policy must make another job: %+v %v", other, err)
	}
}
