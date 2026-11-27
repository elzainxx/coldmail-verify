package api

// THE PER-USER VENDOR OPT-OUT over HTTP (ADR-0024): the module serves a SECOND policy, cold-email-no-vendor (the default's twin without the `external`
// block), and a platform names it in `policy` on POST /v1/verify or POST /v1/verify/bulk to opt a job out of the paid vendor.
//
//   - TestOptOutPolicy_AnyOtherPolicyNameIsRefusedExactlyAsBefore: the refusal of an unknown name is unchanged (400 validation_failed, details policy /
//     not_found, nothing created), with and without the second policy served; the controls are the names that ARE served.
//   - TestOptOutPolicy_DescribeCarriesTheKey: GET /v1/describe says `vendor_fallback.opt_out_policy` whether or not the vendor is reachable, and says
//     nothing when the module serves no second policy.
//   - TestOptOutPolicy_AJobNamedUnderItNeverReachesTheVendor_OverHTTP: the whole route (HTTP, enqueue, real drainer, real orchestrator, vendor wired and
//     reachable, counting vendor), paired with the same request under the default policy.
//   - TestOptOutPolicy_TheSameListUnderTwoPoliciesIsTwoRequests: the same addresses, the same Idempotency-Key, two policies: never a replay of the other's job.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/external"
	"github.com/coldmail-verify/control-plane/internal/layers"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/verdict"
	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// optOutResolver routes gmail.com to Google's MX: the cheap path settles risky/provider_no_smtp, the residue the vendor stage rents an answer for.
type optOutResolver struct{}

func (optOutResolver) LookupMX(_ context.Context, d string) ([]layers.MXHost, error) {
	if d == "gmail.com" {
		return []layers.MXHost{{Host: "gmail-smtp-in.l.google.com", Pref: 10}}, nil
	}
	return nil, nil
}
func (optOutResolver) LookupIP(context.Context, string) ([]net.IP, error) { return nil, nil }

// optOutPolicies resolves the two served policies by (key, version), as cmd/control-plane's policyResolver does for the drainer.
type optOutPolicies struct{ defs []*policy.Definition }

func (p optOutPolicies) Resolve(_ context.Context, key string, version int) (*policy.Definition, error) {
	for _, d := range p.defs {
		if d.Key == key && d.Version == version {
			return d, nil
		}
	}
	return nil, context.Canceled
}

type optOutAPI struct {
	srv       *Server
	mem       *store.MemStore
	vendor    *external.MockVendor
	def, twin *policy.Definition
	drain     func(t *testing.T)
}

// newOptOutAPI wires a Server over a REAL orchestrator (vendor stage wired with nothing closed on this side, a counting mock vendor) and a REAL queue and
// drainer. env is the process environment the configuration and the describe gate read; withTwin attaches the second policy as cmd/control-plane does.
func newOptOutAPI(t *testing.T, withTwin bool, env map[string]string) optOutAPI {
	t.Helper()
	get := func(k string) string { return env[k] }
	cfg, err := config.Load(get)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	sec, _ := secrets.Load(fakeSource{}, false)
	h := mustHasher(t)
	mem := store.NewMem(func() time.Time { return idsNow })
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	twin, err := policy.ColdEmailNoVendorDefinition()
	if err != nil {
		t.Fatalf("opt-out policy: %v", err)
	}
	vendor := external.NewMockVendor("zerobounce", external.MockOutcome{Result: vocab.StatusValid, StatusRaw: "valid"})
	orch := orchestrator.New(orchestrator.Deps{
		Hasher: h, Store: mem, Resolver: optOutResolver{}, CacheTTL: time.Hour, ConfigFingerprint: "cfg", Now: func() time.Time { return idsNow },
		External: &orchestrator.ExternalDeps{
			Vendor: vendor, Budget: external.Budget{}, Breaker: external.BreakerParams{Cooldown: 5 * time.Minute}, Now: func() time.Time { return idsNow },
		},
	})
	cipher, err := queue.NewAddrCipher(key32(1))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	enq := &queue.Enqueuer{Store: mem, Hasher: h, Cipher: cipher, ConfigFingerprint: "cfg", Now: func() time.Time { return idsNow }}
	srv := New(cfg, sec, h).WithEnv(get).WithCallerAuth(mem).WithVerifier(orch, def)
	if withTwin {
		srv.WithOptOutPolicy(twin)
	}
	srv.WithBulk(enq, mem, 0)
	srv.now = func() time.Time { return idsNow }
	mem.SeedCallerWithUser(sha("bulk-key"), "caller_a", bulkOwner, idsNow.Add(-time.Hour), time.Time{})
	dr, err := queue.NewDrainer(queue.Deps{
		Store: mem, Compute: orch, Policy: optOutPolicies{defs: []*policy.Definition{def, twin}}, Cipher: cipher,
		Backoff:  queue.Backoff{Base: time.Minute, Factor: 2, Cap: time.Hour, RateWait: time.Second},
		Now:      func() time.Time { return idsNow },
		WorkerID: "optout-api", LeaseTTL: time.Minute, MaxSMTPDeadline: 10 * time.Second,
		MaxAttempts: 3, MaxRetryAge: time.Hour, BatchSize: 100, ReclaimEvery: time.Hour,
	})
	if err != nil {
		t.Fatalf("drainer: %v", err)
	}
	return optOutAPI{srv: srv, mem: mem, vendor: vendor, def: def, twin: twin, drain: func(t *testing.T) {
		t.Helper()
		for i := 0; i < 20; i++ {
			if !dr.TickOnce(context.Background()) {
				return
			}
		}
		t.Fatal("the drainer was still finding work after 20 ticks")
	}}
}

// mustBody requires a 202 and returns its body.
func mustBody(t *testing.T, rec *httptest.ResponseRecorder) []byte {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func postVerifyAs(t *testing.T, srv *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/verify", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer bulk-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// vendorOnEnv is the environment in which every switch of the vendor stage is on (describe says reachable: true).
func vendorOnEnv(t *testing.T) map[string]string { return vendorEnv(runtimeKey(t)) }

func TestOptOutPolicy_AnyOtherPolicyNameIsRefusedExactlyAsBefore(t *testing.T) {
	notServed := []string{"nope", "cold-email-v2", "COLD-EMAIL", "Cold-Email-No-Vendor", " cold-email", "cold-email ", "cold-email-no-vendor ", "cold-email-no-vendor-v2", "no-vendor", "external"}
	for _, withTwin := range []bool{false, true} {
		name := map[bool]string{false: "the module serves the default policy only", true: "the module serves the default policy and the opt-out policy"}[withTwin]
		t.Run(name, func(t *testing.T) {
			names := append([]string(nil), notServed...)
			if !withTwin {
				// A module that does not serve the second policy refuses its name too: a platform that asks for the opt-out is told no, never given a job
				// under the vendor-capable policy.
				names = append(names, policy.ColdEmailNoVendorKey)
			}
			a := newOptOutAPI(t, withTwin, vendorOnEnv(t))
			for _, n := range names {
				for _, route := range []string{"verify", "bulk"} {
					var rec *httptest.ResponseRecorder
					if route == "verify" {
						rec = postVerifyAs(t, a.srv, `{"email":"someone@gmail.com","policy":"`+n+`"}`)
					} else {
						rec = postBulkAs(t, a.srv, "bulk-key", `{"addresses":["someone@gmail.com"],"policy":"`+n+`"}`)
					}
					body := requireEnvelope(t, rec, codeValidationFailed, http.StatusBadRequest)
					details, _ := body["details"].([]any)
					if len(details) != 1 {
						t.Fatalf("%s %q: details = %v, want exactly one", route, n, body["details"])
					}
					d, _ := details[0].(map[string]any)
					if d["field"] != "policy" || d["issue"] != issueNotFound {
						t.Errorf("%s %q: details[0] = %v, want field policy / issue not_found", route, n, d)
					}
				}
			}
			// Nothing was created by any refusal: no verdict was logged, no job exists to drain, and the vendor never heard of any of it.
			a.drain(t)
			if len(a.mem.Log) != 0 || a.vendor.Calls() != 0 {
				t.Errorf("a refused policy name must create nothing: %d LOG row(s), %d vendor call(s)", len(a.mem.Log), a.vendor.Calls())
			}
		})
	}

	// CONTROLS: the names that ARE served are accepted, on both routes: an omitted field, the default's key and (only when served) the opt-out key.
	a := newOptOutAPI(t, true, vendorOnEnv(t))
	for _, n := range []string{"", policy.ColdEmailKey, policy.ColdEmailNoVendorKey} {
		field := ""
		if n != "" {
			field = `,"policy":"` + n + `"`
		}
		if rec := postVerifyAs(t, a.srv, `{"email":"someone@acmecorp.com"`+field+`}`); rec.Code != http.StatusOK {
			t.Errorf("control: verify with policy %q must be 200, got %d %s", n, rec.Code, rec.Body.String())
		}
		if rec := postBulkAs(t, a.srv, "bulk-key", `{"addresses":["someone@acmecorp.com"]`+field+`}`); rec.Code != http.StatusAccepted {
			t.Errorf("control: bulk with policy %q must be 202, got %d %s", n, rec.Code, rec.Body.String())
		}
	}
}

func TestOptOutPolicy_DescribeCarriesTheKey(t *testing.T) {
	vf := func(t *testing.T, srv *Server) map[string]any {
		t.Helper()
		rec := getDescribe(t, srv, "bulk-key")
		if rec.Code != http.StatusOK {
			t.Fatalf("describe: %d %s", rec.Code, rec.Body.String())
		}
		o, ok := jsonMap(t, rec.Body.Bytes())["vendor_fallback"].(map[string]any)
		if !ok {
			t.Fatalf("describe has no vendor_fallback object: %s", rec.Body.String())
		}
		return o
	}
	rows := []struct {
		name          string
		env           map[string]string
		wantReachable bool
	}{
		{"the vendor is reachable", vendorOnEnv(t), true},
		{"the vendor was never switched on (the shipped default)", map[string]string{}, false},
		{"the global-fallback-kill is pulled", func() map[string]string { e := vendorOnEnv(t); e["TM_FALLBACK_MODE"] = "off"; return e }(), false},
		{"the daily cap is 0", func() map[string]string { e := vendorOnEnv(t); delete(e, "TM_EXTERNAL_DAILY_SPEND_CAP"); return e }(), false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			got := vf(t, newOptOutAPI(t, true, row.env).srv)
			if got["opt_out_policy"] != policy.ColdEmailNoVendorKey {
				t.Errorf("vendor_fallback.opt_out_policy = %v, want %q whether or not the vendor is reachable", got["opt_out_policy"], policy.ColdEmailNoVendorKey)
			}
			if got["reachable"] != row.wantReachable {
				t.Errorf("vendor_fallback.reachable = %v, want %v (its meaning is unchanged)", got["reachable"], row.wantReachable)
			}
			if len(got) != 2 {
				t.Errorf("vendor_fallback = %v, want exactly {reachable, opt_out_policy}", got)
			}
		})
	}
	// CONTROL: a module that serves no second policy publishes none (never a key it would refuse), and `reachable` is exactly what it was.
	bare := vf(t, newOptOutAPI(t, false, vendorOnEnv(t)).srv)
	if _, has := bare["opt_out_policy"]; has || len(bare) != 1 || bare["reachable"] != true {
		t.Errorf("with no second policy served vendor_fallback = %v, want exactly {reachable: true}", bare)
	}
	// The key it publishes is a key it serves: naming it is accepted (control: the wired server) and it is the key results carry in meta.policy.
	a := newOptOutAPI(t, true, vendorOnEnv(t))
	published, _ := vf(t, a.srv)["opt_out_policy"].(string)
	rec := postVerifyAs(t, a.srv, `{"email":"someone@gmail.com","policy":"`+published+`"}`)
	var resp verdict.Response
	if rec.Code != http.StatusOK {
		t.Fatalf("the published opt-out key must be servable: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Meta.Policy != published {
		t.Errorf("the result's meta.policy = %q, want the published key %q", resp.Meta.Policy, published)
	}
}

// WithOptOutPolicy attaches only a policy that cannot escalate. A definition that still opts in is refused, so describe can never publish an "opt-out"
// that is not one.
func TestOptOutPolicy_ADefinitionThatStillOptsInIsNotAttached(t *testing.T) {
	a := newOptOutAPI(t, false, vendorOnEnv(t))
	a.srv.WithOptOutPolicy(a.def) // the default policy: carries the external block
	if got := a.srv.optOutPolicyKey(); got != "" {
		t.Fatalf("a policy that opts in to the vendor was attached as the opt-out: %q", got)
	}
	if rec := postVerifyAs(t, a.srv, `{"email":"x@gmail.com","policy":"`+a.def.Key+`"}`); rec.Code != http.StatusOK {
		t.Errorf("the default policy is still served as the default: %d", rec.Code)
	}
	a.srv.WithOptOutPolicy(nil)
	a.srv.WithOptOutPolicy(a.twin) // control: the real twin attaches
	if got := a.srv.optOutPolicyKey(); got != policy.ColdEmailNoVendorKey {
		t.Errorf("control: the opt-out twin must attach, got %q", got)
	}
}

func TestOptOutPolicy_AJobNamedUnderItNeverReachesTheVendor_OverHTTP(t *testing.T) {
	list := `["a@gmail.com","b@gmail.com","c@gmail.com"]`
	resultsOf := func(t *testing.T, a optOutAPI, jobID string) []map[string]any {
		t.Helper()
		a.drain(t)
		got := walkResults(t, a.srv, "bulk-key", jobID, 10)
		if len(got) != 3 {
			t.Fatalf("want 3 results, got %d", len(got))
		}
		return got
	}

	// CONTROL: the vendor is reachable (describe says so) and a job under the default policy is rented, one call per address.
	ctl := newOptOutAPI(t, true, vendorOnEnv(t))
	if r, _ := jsonMap(t, getDescribe(t, ctl.srv, "bulk-key").Body.Bytes())["vendor_fallback"].(map[string]any); r["reachable"] != true {
		t.Fatalf("control: the vendor must be reachable in this environment, describe says %v", r)
	}
	job := jsonMap(t, mustBody(t, postBulkAs(t, ctl.srv, "bulk-key", `{"addresses":`+list+`}`)))["job_id"].(string)
	for _, r := range resultsOf(t, ctl, job) {
		m := r["meta"].(map[string]any)
		if r["reason"] != string(vocab.ReasonExternalVerified) || m["policy"] != policy.ColdEmailKey {
			t.Errorf("control: a default-policy row must be external_verified under %q, got %v under %v", policy.ColdEmailKey, r["reason"], m["policy"])
		}
	}
	if ctl.vendor.Calls() != 3 {
		t.Fatalf("control: the default policy must make 3 vendor calls, made %d", ctl.vendor.Calls())
	}

	// THE OPT-OUT: same environment, same addresses, the platform names the opt-out policy.
	a := newOptOutAPI(t, true, vendorOnEnv(t))
	job = jsonMap(t, mustBody(t, postBulkAs(t, a.srv, "bulk-key", `{"addresses":`+list+`,"policy":"`+policy.ColdEmailNoVendorKey+`"}`)))["job_id"].(string)
	for _, r := range resultsOf(t, a, job) {
		m := r["meta"].(map[string]any)
		if m["policy"] != policy.ColdEmailNoVendorKey || m["policy_version"] != float64(policy.ColdEmailNoVendorVersion) {
			t.Errorf("an opted-out result must carry the opt-out policy and its version, got %v v%v", m["policy"], m["policy_version"])
		}
		if r["reason"] != string(vocab.ReasonProviderNoSMTP) || r["status"] != string(vocab.StatusRisky) {
			t.Errorf("an opted-out row must stay the residue (risky/provider_no_smtp), got %v/%v", r["status"], r["reason"])
		}
	}
	if a.vendor.Calls() != 0 || len(a.mem.ExternalCalls) != 0 {
		t.Fatalf("a bulk job named under %s reached the vendor: %d call(s), %d spend record(s)", policy.ColdEmailNoVendorKey, a.vendor.Calls(), len(a.mem.ExternalCalls))
	}

	// The synchronous route, paired the same way.
	s := newOptOutAPI(t, true, vendorOnEnv(t))
	var resp verdict.Response
	_ = json.Unmarshal(postVerifyAs(t, s.srv, `{"email":"sync@gmail.com"}`).Body.Bytes(), &resp)
	if resp.Reason != vocab.ReasonExternalVerified || s.vendor.Calls() != 1 {
		t.Fatalf("control: sync verify under the default policy must rent (calls=%d, reason=%s)", s.vendor.Calls(), resp.Reason)
	}
	s2 := newOptOutAPI(t, true, vendorOnEnv(t))
	_ = json.Unmarshal(postVerifyAs(t, s2.srv, `{"email":"sync@gmail.com","policy":"`+policy.ColdEmailNoVendorKey+`"}`).Body.Bytes(), &resp)
	if resp.Reason != vocab.ReasonProviderNoSMTP || resp.Meta.Policy != policy.ColdEmailNoVendorKey || s2.vendor.Calls() != 0 {
		t.Errorf("sync verify under the opt-out policy: calls=%d reason=%s policy=%q, want 0, provider_no_smtp, %q", s2.vendor.Calls(), resp.Reason, resp.Meta.Policy, policy.ColdEmailNoVendorKey)
	}
}

func TestOptOutPolicy_TheSameListUnderTwoPoliciesIsTwoRequests(t *testing.T) {
	a := newOptOutAPI(t, true, vendorOnEnv(t))
	list := `"addresses":["a@gmail.com","b@gmail.com"]`
	opt := `,"policy":"` + policy.ColdEmailNoVendorKey + `"`

	first := postKeyed(t, a.srv, "bulk-key", "one-key", `{`+list+`}`)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	// The same key, the same list, the other policy: NOT a replay of the first job and NOT a second job; a conflict, and nothing is created.
	clash := postKeyed(t, a.srv, "bulk-key", "one-key", `{`+list+opt+`}`)
	requireEnvelope(t, clash, codeIdempotencyKeyReused, http.StatusConflict)
	if clash.Header().Get("Idempotent-Replayed") != "" || strings.Contains(clash.Body.String(), jsonMap(t, first.Body.Bytes())["job_id"].(string)) {
		t.Errorf("the conflict must not replay or disclose the other job: %v %s", clash.Header(), clash.Body.String())
	}
	// CONTROLS: the same policy again is a replay (byte for byte), and an omitted `policy` and the default's key are ONE request.
	same := postKeyed(t, a.srv, "bulk-key", "one-key", `{`+list+`}`)
	if same.Code != http.StatusAccepted || same.Header().Get("Idempotent-Replayed") != "true" || same.Body.String() != first.Body.String() {
		t.Errorf("control: the same request must replay the first answer: %d %v %s", same.Code, same.Header(), same.Body.String())
	}
	named := postKeyed(t, a.srv, "bulk-key", "one-key", `{`+list+`,"policy":"`+policy.ColdEmailKey+`"}`)
	if named.Code != http.StatusAccepted || named.Header().Get("Idempotent-Replayed") != "true" {
		t.Errorf("control: an omitted policy and the default's key are one request: %d %s", named.Code, named.Body.String())
	}
	// Under the opt-out policy, with its own key, the list is a job of its own; a repeat of THAT is its replay.
	o1 := postKeyed(t, a.srv, "bulk-key", "opt-key", `{`+list+opt+`}`)
	o2 := postKeyed(t, a.srv, "bulk-key", "opt-key", `{`+list+opt+`}`)
	id1, id2 := jsonMap(t, o1.Body.Bytes())["job_id"], jsonMap(t, o2.Body.Bytes())["job_id"]
	if o1.Code != http.StatusAccepted || id1 != id2 || o2.Header().Get("Idempotent-Replayed") != "true" || id1 == jsonMap(t, first.Body.Bytes())["job_id"] {
		t.Errorf("the opt-out request must be its own job and replay as itself: %v %v", o1.Body.String(), o2.Body.String())
	}

	// Without a key the same list under the two policies is two jobs, each checked in full under its own policy: 4 rows, 2 under each key, and the vendor
	// is reached only for the vendor policy's rows.
	b := newOptOutAPI(t, true, vendorOnEnv(t))
	j1 := jsonMap(t, mustBody(t, postBulkAs(t, b.srv, "bulk-key", `{`+list+`}`)))["job_id"]
	j2 := jsonMap(t, mustBody(t, postBulkAs(t, b.srv, "bulk-key", `{`+list+opt+`}`)))["job_id"]
	if j1 == j2 {
		t.Fatalf("two policies over one list must be two jobs, got one id %v", j1)
	}
	b.drain(t)
	perPolicy := map[string]int{}
	for _, r := range b.mem.Log {
		perPolicy[r.PolicyKey]++
	}
	if perPolicy[policy.ColdEmailKey] != 2 || perPolicy[policy.ColdEmailNoVendorKey] != 2 {
		t.Errorf("each job must settle its own 2 rows under its own policy, got %v", perPolicy)
	}
	if b.vendor.Calls() != 2 {
		t.Errorf("only the vendor policy's 2 rows may reach the vendor, got %d call(s)", b.vendor.Calls())
	}
}
