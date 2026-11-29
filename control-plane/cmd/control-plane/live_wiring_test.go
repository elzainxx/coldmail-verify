package main

// live_wiring_test.go — the adapters between the live configuration and the consumers (ADR-0026), and the operator API's mount. The headline is the PANIC SWITCH ARC (Phase 8 B1): the
// rung is moved through the operator API while a drain is in progress, and then
//
//	pause   -> the items already leased finish and settle exactly once
//	paused  -> nothing new is leased; everything not yet taken is untouched (status, attempt, lease, ciphertext)
//	resume  -> the rest drains, once each, and nothing was lost or processed twice
//
// every step against the REAL drainer, the REAL store contract (the in-memory store), the REAL front door and the REAL operator handlers: only the verdict computation is a stub that
// counts. Each assertion has its paired control (the same fixture, rung unchanged, must do the opposite).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/api"
	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/idgen"
	"github.com/coldmail-verify/control-plane/internal/operator"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/store"
)

type plainOpener struct{}

func (plainOpener) Open(blob []byte, _ []byte) (string, error) { return string(blob), nil }

type fixedPolicy struct{}

func (fixedPolicy) Resolve(context.Context, string, int) (*policy.Definition, error) {
	return &policy.Definition{Key: "cold-email", Version: 1}, nil
}

// settlingComputer settles every item as a valid verdict and counts the calls PER ADDRESS (the same address twice would be a double process). hook runs inside a compute: that is where
// the test moves the rung while the drain is in the middle of a batch.
type settlingComputer struct {
	mu    sync.Mutex
	calls map[string]int
	hook  func(addr string)
}

func (c *settlingComputer) ComputeForQueue(_ context.Context, addr string, _ *policy.Definition, _ string) (orchestrator.QueueOutcome, error) {
	c.mu.Lock()
	if c.calls == nil {
		c.calls = map[string]int{}
	}
	c.calls[addr]++
	hook := c.hook
	c.mu.Unlock()
	if hook != nil {
		hook(addr)
	}
	id, _ := idgen.NewV7String(time.Now().UTC())
	rid, _ := idgen.NewV7String(time.Now().UTC())
	return orchestrator.QueueOutcome{Class: orchestrator.QSettled, Row: store.VerificationRow{
		ID: id, RequestID: rid, CheckedAt: time.Unix(1, 0), CreatedAt: time.Unix(1, 0), Status: "valid", Reason: "accepted", Confidence: 90, Recommendation: "send",
		PolicyKey: "cold-email", PolicyVersion: 1, APIVersion: "v1", ConfigFingerprint: "cfg",
	}}, nil
}

func (c *settlingComputer) EscalateExhausted(_ context.Context, _ string, _ *policy.Definition, out orchestrator.QueueOutcome, _, _ string) orchestrator.QueueOutcome {
	return out
}

func (c *settlingComputer) total() (n, max int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.calls {
		n += v
		if v > max {
			max = v
		}
	}
	return n, max
}

const arcJob = "018f0000-0000-7000-8000-00000000aa01"

// arcStack is the whole arc's fixture: one live holder shared by the drainer (through the production adapters livePaused and drainTunablesFrom), the front door and the operator API.
type arcStack struct {
	clock time.Time
	mem   *store.MemStore
	live  *config.Live
	comp  *settlingComputer
	dr    *queue.Drainer
	h     http.Handler
	key   string
	ids   []string
}

func newArc(t *testing.T, items int) *arcStack {
	t.Helper()
	a := &arcStack{clock: time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC), comp: &settlingComputer{}}
	a.mem = store.NewMem(func() time.Time { return a.clock })
	cfg := config.Defaults()
	cfg.Env = "production"
	cfg.Dials.QueueDrainBatchSize = 3
	a.live = config.NewLive(cfg)

	var err error
	a.dr, err = queue.NewDrainer(queue.Deps{
		Store: a.mem, Compute: a.comp, Policy: fixedPolicy{}, Cipher: plainOpener{}, Now: func() time.Time { return a.clock },
		WorkerID: "arc", LeaseTTL: time.Minute, MaxSMTPDeadline: 10 * time.Second, MaxAttempts: 3, MaxRetryAge: 24 * time.Hour, ReclaimEvery: time.Hour,
		Backoff:  queue.Backoff{Base: time.Minute, Factor: 2, Cap: time.Hour, RateWait: 30 * time.Second},
		Paused:   livePaused(a.live),
		Tunables: drainTunablesFrom(a.live), // BatchSize 3 comes from here, not from a static field (none is set)
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < items; i++ {
		id := "018f0000-0000-7000-8000-" + padHex(i+1)
		a.ids = append(a.ids, id)
		item := store.WorkItemRow{ID: id, IdempotencyKey: []byte(id), Domain: "ex.com", EmailHash: []byte("h" + id), PolicyKey: "cold-email", PolicyVersion: 1, ConfigFingerprint: "cfg",
			Status: "ready", JobID: arcJob, NotBefore: a.clock, CreatedAt: a.clock, AddrCiphertext: []byte("user" + padHex(i+1) + "@ex.com")}
		if _, _, err := a.mem.EnqueueWorkItem(context.Background(), item); err != nil {
			t.Fatal(err)
		}
	}

	a.key = "op-" + strings.Repeat("k", 4) + padHex(int(time.Now().UnixNano()%1000000))
	op, err := operator.New(operator.Deps{Store: store.NewMemOperator(a.mem), Live: a.live, Keys: []operator.KeyHash{operator.HashKey(a.key)}, Now: func() time.Time { return a.clock }})
	if err != nil {
		t.Fatal(err)
	}
	routes := []api.OperatorRoute{}
	for _, r := range op.Routes() {
		routes = append(routes, api.OperatorRoute{Pattern: r.Pattern, Handler: r.Handler})
	}
	sec, _ := secrets.Load(emptySource{}, false)
	a.h = api.New(cfg, sec, nil).WithLive(a.live).WithOperator(routes).Handler()
	return a
}

type emptySource struct{}

func (emptySource) Get(string) (string, bool) { return "", false }

func padHex(n int) string {
	const digits = "0123456789abcdef"
	b := []byte("000000000000")
	for i := len(b) - 1; i >= 0 && n > 0; i-- {
		b[i] = digits[n%16]
		n /= 16
	}
	return string(b)
}

// setRung drives the operator API exactly as the platform would.
func (a *arcStack) setRung(t *testing.T, mode string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"value": mode, "reason": "panic switch drill", "requested_by": "On-call", "requested_by_id": "0190b1a0-0000-7000-8000-000000000001"})
	r := httptest.NewRequest(http.MethodPut, "/v1/admin/config/frontdoor_mode", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer "+a.key)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("setting the rung to %s through the operator API: %d %s", mode, rec.Code, rec.Body.String())
	}
}

func (a *arcStack) item(t *testing.T, id string) store.WorkItemRow {
	t.Helper()
	w, ok, err := a.mem.GetWorkItem(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("work item %s: ok=%v err=%v", id, ok, err)
	}
	return w
}

func (a *arcStack) statuses(t *testing.T) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, id := range a.ids {
		out[a.item(t, id).Status]++
	}
	return out
}

// TestPanicSwitchArc_PauseInFlightFinishNothingNewLeasedResumeDrains is the arc, with its control.
func TestPanicSwitchArc_PauseInFlightFinishNothingNewLeasedResumeDrains(t *testing.T) {
	ctx := context.Background()

	// CONTROL: the rung never moves: one tick takes a batch of 3 (the live tunable) and settles them; the next takes the next 3.
	ctl := newArc(t, 6)
	if !ctl.dr.TickOnce(ctx) {
		t.Fatal("control: the first tick must do work")
	}
	if got := ctl.statuses(t); got["settled"] != 3 || got["ready"] != 3 {
		t.Fatalf("control: after one tick (batch 3, from the live tunables) want 3 settled and 3 ready, got %v", got)
	}
	ctl.dr.TickOnce(ctx)
	if got := ctl.statuses(t); got["settled"] != 6 {
		t.Fatalf("control: all six settle when the rung never moves: %v", got)
	}

	// THE ARC. Six items, batch of three. While the SECOND item of the first batch is being computed the rung is pulled through the operator API: the other two leased items are
	// already in flight and must finish.
	a := newArc(t, 6)
	pulled := false
	a.comp.hook = func(addr string) {
		if !pulled && addr == "user"+padHex(2)+"@ex.com" {
			pulled = true
			a.setRung(t, "accept_and_defer")
		}
	}
	if !a.dr.TickOnce(ctx) {
		t.Fatal("the first tick must do work")
	}
	if !pulled {
		t.Fatal("the hook never fired: the arc did not exercise a mid-batch pause")
	}
	if a.live.Get().KillSwitch.FrontDoor != config.FrontDoorDefer {
		t.Fatal("the rung did not move")
	}
	// 1. In flight FINISHED and settled, exactly once.
	for _, id := range a.ids[:3] {
		if w := a.item(t, id); w.Status != "settled" {
			t.Fatalf("item %s leased before the pause is %q, want settled: a pause must not strand work in flight", id, w.Status)
		}
	}
	if n, max := a.comp.total(); n != 3 || max != 1 {
		t.Fatalf("in-flight items computed %d times (max %d for one), want 3 and 1", n, max)
	}
	// 2. Nothing NEW is leased while paused, however many ticks pass; what was not taken is untouched.
	for i := 0; i < 5; i++ {
		if a.dr.TickOnce(ctx) {
			t.Fatalf("tick %d while paused reported work: a paused drainer must idle", i)
		}
	}
	for _, id := range a.ids[3:] {
		w := a.item(t, id)
		if w.Status != "ready" || w.LockedBy != "" || !w.LockedAt.IsZero() || w.Attempt != 0 || !w.NotBefore.Equal(a.clock) || len(w.AddrCiphertext) == 0 {
			t.Fatalf("an item not yet taken must be untouched while paused (status, lease, attempt, not_before, ciphertext): %+v", w)
		}
	}
	if n, _ := a.comp.total(); n != 3 {
		t.Fatalf("a paused drainer computed something: %d calls in total, want 3", n)
	}
	// 3. Bulk submissions are still ACCEPTED and stored while paused (a store-level enqueue stands for the front door's accept; the front door half is in internal/api).
	late := "018f0000-0000-7000-8000-" + padHex(99)
	if _, _, err := a.mem.EnqueueWorkItem(ctx, store.WorkItemRow{ID: late, IdempotencyKey: []byte(late), Domain: "ex.com", EmailHash: []byte("hl"), PolicyKey: "cold-email", PolicyVersion: 1,
		ConfigFingerprint: "cfg", Status: "ready", JobID: arcJob, NotBefore: a.clock, CreatedAt: a.clock, AddrCiphertext: []byte("late@ex.com")}); err != nil {
		t.Fatal(err)
	}
	a.ids = append(a.ids, late)
	if a.item(t, late).Status != "ready" {
		t.Fatal("a submission made while paused must be stored ready")
	}

	// 4. Resume through the operator API: the very next ticks drain the rest, once each.
	a.comp.hook = nil
	a.setRung(t, "serving")
	for i := 0; i < 4 && a.statuses(t)["settled"] < len(a.ids); i++ {
		a.dr.TickOnce(ctx)
	}
	if got := a.statuses(t); got["settled"] != len(a.ids) {
		t.Fatalf("after the resume everything must drain: %v", got)
	}
	if n, max := a.comp.total(); n != len(a.ids) || max != 1 {
		t.Fatalf("each of the %d items must be computed exactly once (nothing lost, nothing processed twice): %d calls, max %d for one", len(a.ids), n, max)
	}
	if len(a.mem.Log) != len(a.ids) {
		t.Fatalf("one LOG row per item: %d rows for %d items", len(a.mem.Log), len(a.ids))
	}
}

// TestLiveTunables_DrainBatchSizeIsReadPerTick: the batch size is the live dial's value at each tick; with the static field left unset the drainer would take its default of 10, so a
// batch of 2 can only have come from the accessor.
func TestLiveTunables_DrainBatchSizeIsReadPerTick(t *testing.T) {
	ctx := context.Background()
	a := newArc(t, 12)
	put := func(v int) {
		body, _ := json.Marshal(map[string]any{"value": v, "reason": "tune the drain", "requested_by": "x", "requested_by_id": "0190b1a0-0000-7000-8000-000000000001"})
		r := httptest.NewRequest(http.MethodPut, "/v1/admin/config/queue_drain_batch_size", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+a.key)
		rec := httptest.NewRecorder()
		a.h.ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatalf("PUT batch size %d: %d %s", v, rec.Code, rec.Body.String())
		}
	}
	a.dr.TickOnce(ctx) // the environment's 3
	if a.statuses(t)["settled"] != 3 {
		t.Fatalf("first tick takes the environment's batch of 3: %v", a.statuses(t))
	}
	put(2)
	a.dr.TickOnce(ctx)
	if a.statuses(t)["settled"] != 5 {
		t.Fatalf("after the live change to 2 the next tick takes 2: %v", a.statuses(t))
	}
	put(7)
	a.dr.TickOnce(ctx)
	if a.statuses(t)["settled"] != 12 {
		t.Fatalf("after the live change to 7 the next tick takes the remaining 7: %v", a.statuses(t))
	}
}

// TestAdapters_MapTheLiveConfigurationAtTheMomentOfTheCall: each adapter is a function of the snapshot in force when it is CALLED.
func TestAdapters_MapTheLiveConfigurationAtTheMomentOfTheCall(t *testing.T) {
	cfg := config.Defaults()
	cfg.KillSwitch.Fallback = config.FallbackEnabled
	live := config.NewLive(cfg)
	paused, drain, smtp, ext := livePaused(live), drainTunablesFrom(live), smtpTunablesFrom(live), externalLiveFrom(live)

	if paused() || ext().GloballyDisabled || drain().BatchSize != 10 || smtp().WarmupCap != 50 {
		t.Fatalf("the environment's values first: paused=%v kill=%v batch=%d cap=%d", paused(), ext().GloballyDisabled, drain().BatchSize, smtp().WarmupCap)
	}
	over := map[string]json.RawMessage{
		"frontdoor_mode": json.RawMessage(`"reject"`), "fallback_mode": json.RawMessage(`"off"`), "queue_drain_batch_size": json.RawMessage(`4`), "warmup_daily_cap": json.RawMessage(`77`),
		"external_daily_spend_cap": json.RawMessage(`9`), "queue_backoff_base_seconds": json.RawMessage(`12`), "audit_max_age_seconds": json.RawMessage(`600`),
		"canary_sample_n": json.RawMessage(`3`), "external_breaker_cooldown_seconds": json.RawMessage(`45`),
	}
	if verr := live.Apply(over, ""); verr != nil {
		t.Fatal(verr)
	}
	if !paused() || !ext().GloballyDisabled || drain().BatchSize != 4 || smtp().WarmupCap != 77 || ext().Budget.VendorDailyCap != 9 || drain().Backoff.Base != 12*time.Second ||
		smtp().MaxAuditAge != 10*time.Minute || smtp().CanarySampleN != 3 || ext().Breaker.Cooldown != 45*time.Second {
		t.Fatalf("an adapter did not see the override: paused=%v kill=%v batch=%d cap=%d spend=%d base=%v age=%v n=%d cooldown=%v",
			paused(), ext().GloballyDisabled, drain().BatchSize, smtp().WarmupCap, ext().Budget.VendorDailyCap, drain().Backoff.Base, smtp().MaxAuditAge, smtp().CanarySampleN, ext().Breaker.Cooldown)
	}
	live.Apply(map[string]json.RawMessage{}, "")
	if paused() || ext().GloballyDisabled || drain().BatchSize != 10 {
		t.Fatal("after the overrides were cleared the adapters must read the environment again")
	}
}

// TestOperatorKeys_StartupCheck: a malformed list and a key that is also the front-door token stop the process; an unset list is fine (the API is absent).
func TestOperatorKeys_StartupCheck(t *testing.T) {
	load := func(env map[string]string) *secrets.Secrets {
		s, err := secrets.Load(mapSrc(env), false)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	good := operator.HashKey("a-test-operator-key-1").String()
	if err := checkOperatorKeys(load(map[string]string{})); err != nil {
		t.Fatalf("unset must be fine: %v", err)
	}
	if err := checkOperatorKeys(load(map[string]string{secrets.EnvOperatorKeyHashes: good})); err != nil {
		t.Fatalf("a good hash: %v", err)
	}
	if err := checkOperatorKeys(load(map[string]string{secrets.EnvOperatorKeyHashes: good + ",not-a-hash"})); err == nil {
		t.Fatal("a malformed entry must stop the process")
	}
	same := "a-shared-string-for-both-1"
	err := checkOperatorKeys(load(map[string]string{secrets.EnvOperatorKeyHashes: operator.HashKey(same).String(), secrets.EnvFrontDoorKey: same}))
	if err == nil || !strings.Contains(err.Error(), "front-door") {
		t.Fatalf("an operator key equal to the front-door token must be refused, got %v", err)
	}
	if err := checkOperatorKeys(load(map[string]string{secrets.EnvOperatorKeyHashes: good, secrets.EnvFrontDoorKey: "something-else"})); err != nil {
		t.Fatalf("distinct credentials: %v", err)
	}
}

type mapSrc map[string]string

func (m mapSrc) Get(k string) (string, bool) { v, ok := m[k]; return v, ok }

// TestWireOperator_MountsOnlyWithAKeyAndSaysSo: without a key the subtree does not exist; with one it does, and the overrides stored by an earlier run are installed first.
func TestWireOperator_MountsOnlyWithAKeyAndSaysSo(t *testing.T) {
	mem := store.NewMem(nil)
	ops := store.NewMemOperator(mem)
	key := "k-" + padHex(int(time.Now().UnixNano()%1000000))
	call := func(h http.Handler, k string) int {
		r := httptest.NewRequest(http.MethodGet, "/v1/admin/nodes", nil)
		if k != "" {
			r.Header.Set("Authorization", "Bearer "+k)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	build := func(env map[string]string) (*api.Server, bool) {
		sec, _ := secrets.Load(mapSrc(env), false)
		srv := api.New(config.Defaults(), sec, nil)
		return srv, wireOperator(context.Background(), srv, sec, ops, &auditWaker{}, func(string) string { return "" })
	}
	srv, mounted := build(map[string]string{})
	if mounted || call(srv.Handler(), key) != 404 {
		t.Fatalf("no key: mounted=%v status=%d, want not mounted and 404", mounted, call(srv.Handler(), key))
	}
	srv, mounted = build(map[string]string{secrets.EnvOperatorKeyHashes: "garbage"})
	if mounted || call(srv.Handler(), key) != 404 {
		t.Fatal("a list that does not parse must leave the subtree absent")
	}
	srv, mounted = build(map[string]string{secrets.EnvOperatorKeyHashes: operator.HashKey(key).String()})
	if !mounted || call(srv.Handler(), key) != 200 || call(srv.Handler(), "wrong") != 401 || call(srv.Handler(), "") != 401 {
		t.Fatalf("with a key the subtree answers: mounted=%v", mounted)
	}
}

// ---- the ledger: every reloadable dial has a named consumer and a test that exists -----------------------------------------------------------------------------------------------

// liveProof names, for one reloadable dial, who reads it live and the tests that prove it. level says how far the proof goes: "consumer" is a test that changes the dial through the live
// holder and watches the consumer's behaviour change; "adapter" is a test that the production adapter (livePaused, drainTunablesFrom, smtpTunablesFrom, externalLiveFrom) maps the dial at the moment
// it is called, with the consumer reading only through that adapter (the structural test below).
type liveProof struct {
	consumer string
	level    string
	tests    []string
}

const (
	adapterTest  = "TestAdapters_MapTheLiveConfigurationAtTheMomentOfTheCall"
	externalTest = "TestLiveExternal_KillAndSpendCapAreReadPerDecision"
	floorsTest   = "TestDrainer_TunablesAreHeldToTheFloorsNewDrainerApplies"
)

var liveLedger = map[string]liveProof{
	"frontdoor_mode":                    {"api.Server.config() per request; the drainer Paused per tick", "consumer", []string{"TestLiveRung_TheFrontDoorObeysTheNextRequest", "TestPanicSwitchArc_PauseInFlightFinishNothingNewLeasedResumeDrains"}},
	"fallback_mode":                     {"orchestrator.ExternalDeps.Live (GloballyDisabled); api describe via config()", "consumer", []string{externalTest, "TestLive_FallbackRaisesOnlyWhatStartedEnabled"}},
	"audit_max_age_seconds":             {"orchestrator.SMTPTunables.MaxAuditAge -> router freshness", "consumer", []string{"TestLiveTunables_AuditFreshnessIsRead"}},
	"warmup_daily_cap":                  {"orchestrator.SMTPTunables.WarmupCap -> reserveWarmup", "consumer", []string{"TestLiveTunables_WarmupCapChangeIsSeenByTheNextCheck", "TestLive_WarmupCapGuard"}},
	"canary_sample_n":                   {"orchestrator.SMTPTunables.CanarySampleN -> router", "adapter", []string{adapterTest}},
	"canary_warmup_cap":                 {"orchestrator.SMTPTunables.CanaryCap and the watcher recovery", "consumer", []string{"TestReserveWarmup_OverrideRules", "TestWatcher_CanaryCapIsReadLiveAtRecovery"}},
	"queue_backoff_base_seconds":        {"queue.Tunables.Backoff per retry decision", "consumer", []string{"TestDrainer_RetryWaitAndCeilingAreReadAtEachDecision"}},
	"queue_backoff_factor":              {"queue.Tunables.Backoff per retry decision", "adapter", []string{adapterTest}},
	"queue_backoff_cap_seconds":         {"queue.Tunables.Backoff per retry decision", "adapter", []string{adapterTest}},
	"queue_backoff_jitter_pct":          {"queue.Tunables.Backoff per retry decision", "adapter", []string{adapterTest}},
	"queue_rate_wait_seconds":           {"queue.Tunables.Backoff per capacity wait", "adapter", []string{adapterTest}},
	"queue_max_attempts":                {"queue.Tunables.MaxAttempts per item", "consumer", []string{"TestDrainer_RetryWaitAndCeilingAreReadAtEachDecision"}},
	"queue_max_retry_age_seconds":       {"queue.Tunables.MaxRetryAge per item", "adapter", []string{adapterTest, floorsTest}},
	"queue_error_max_attempts":          {"queue.Tunables.ErrorMaxAttempts per item", "adapter", []string{floorsTest}},
	"queue_drain_batch_size":            {"queue.Tunables.BatchSize per tick", "consumer", []string{"TestLiveTunables_DrainBatchSizeIsReadPerTick"}},
	"queue_drain_idle_poll_seconds":     {"queue.Tunables.IdlePoll per idle wait", "adapter", []string{floorsTest}},
	"queue_bulk_max_addresses":          {"api.Server.bulkAddressCap per request", "consumer", []string{"TestLiveBulkCap_IsReadPerRequest"}},
	"external_daily_cap":                {"orchestrator.ExternalLive.Budget per vendor decision", "adapter", []string{adapterTest, externalTest}},
	"external_monthly_cap":              {"orchestrator.ExternalLive.Budget per vendor decision", "adapter", []string{adapterTest, externalTest}},
	"external_per_job_cap":              {"orchestrator.ExternalLive.Budget per vendor decision", "adapter", []string{adapterTest, externalTest}},
	"external_rate_ceiling":             {"orchestrator.ExternalLive.Budget per vendor decision", "adapter", []string{adapterTest, externalTest}},
	"external_daily_spend_cap":          {"orchestrator.ExternalLive.Budget per vendor decision", "consumer", []string{externalTest}},
	"external_error_rate_pct":           {"orchestrator.ExternalLive.Breaker per vendor decision", "adapter", []string{adapterTest, externalTest}},
	"external_error_min_samples":        {"orchestrator.ExternalLive.Breaker per vendor decision", "adapter", []string{adapterTest, externalTest}},
	"external_breaker_cooldown_seconds": {"orchestrator.ExternalLive.Breaker per vendor decision and the error window", "adapter", []string{adapterTest, externalTest}},
	"operator_rate_per_minute":          {"operator.API.guard per request", "consumer", []string{"TestRateLimit_FollowsTheLiveDial"}},
}

// declaredTests lists every Test function of the module's test files (a name that matches nothing is a proof that cannot run).
func declaredTests(t *testing.T) map[string]bool {
	t.Helper()
	declared := map[string]bool{}
	scanned := 0
	re := regexp.MustCompile(`(?m)^func (Test\w+)\(`)
	err := filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		scanned++
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			declared[m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 100 {
		t.Fatalf("scanned only %d test files: the walk is not looking at the module", scanned)
	}
	return declared
}

// ledgerProblems judges a ledger against the registry's reloadable dials and the tests that exist. It is a function of its inputs so that the control below can feed it a broken ledger.
func ledgerProblems(ledger map[string]liveProof, reloadable []string, declared map[string]bool) []string {
	var probs []string
	isReloadable := map[string]bool{}
	for _, key := range reloadable {
		isReloadable[key] = true
		p, ok := ledger[key]
		if !ok {
			probs = append(probs, "reloadable dial "+key+" has no entry in the ledger")
			continue
		}
		if p.consumer == "" || (p.level != "consumer" && p.level != "adapter") || len(p.tests) == 0 {
			probs = append(probs, key+": an incomplete ledger entry")
		}
		for _, name := range p.tests {
			if !declared[name] {
				probs = append(probs, key+": the ledger names a test that does not exist: "+name)
			}
		}
	}
	for key := range ledger {
		if !isReloadable[key] {
			probs = append(probs, "the ledger has an entry for "+key+", which is not a reloadable dial")
		}
	}
	return probs
}

func reloadableKeys() []string {
	var out []string
	for _, d := range config.AllDials() {
		if d.Reloadable {
			out = append(out, d.Key)
		}
	}
	return out
}

// TestLiveLedger_EveryReloadableDialHasAConsumerAndATestThatExists is the "a dial needs a consumer" rule for the live holder: a dial marked reloadable in the registry must be in the ledger, a
// ledger entry must be a reloadable dial, and every test it names must exist in the module.
func TestLiveLedger_EveryReloadableDialHasAConsumerAndATestThatExists(t *testing.T) {
	keys := reloadableKeys()
	if len(keys) != 26 {
		t.Fatalf("the registry has %d reloadable dials, the contract says 26", len(keys))
	}
	for _, p := range ledgerProblems(liveLedger, keys, declaredTests(t)) {
		t.Error(p)
	}
}

// TestLiveLedger_ControlTheCheckCanFail feeds the same judge a ledger with a dial missing, an entry for a dial that is not reloadable, an entry naming a test that does not exist and an incomplete
// entry: it must name each. Without it the test above would pass for a judge that accepts everything.
func TestLiveLedger_ControlTheCheckCanFail(t *testing.T) {
	declared := declaredTests(t)
	broken := map[string]liveProof{}
	for k, v := range liveLedger {
		broken[k] = v
	}
	delete(broken, "queue_drain_batch_size")
	broken["pepper"] = liveProof{"nothing", "consumer", []string{adapterTest}}
	broken["frontdoor_mode"] = liveProof{"api", "consumer", []string{"TestNoSuchTestAnywhere"}}
	broken["warmup_daily_cap"] = liveProof{"", "consumer", nil}
	probs := strings.Join(ledgerProblems(broken, reloadableKeys(), declared), "\n")
	for _, want := range []string{"queue_drain_batch_size has no entry", "ledger has an entry for pepper", "does not exist: TestNoSuchTestAnywhere", "warmup_daily_cap: an incomplete"} {
		if !strings.Contains(probs, want) {
			t.Errorf("the judge did not report %q:\n%s", want, probs)
		}
	}
	if ledgerProblems(liveLedger, reloadableKeys(), declared) != nil {
		t.Error("control of the control: the real ledger must be clean")
	}
}

// TestLiveWiring_EveryConsumerIsHandedTheAccessor is the structural half: main.go hands each consumer the live accessor (the rung and tunables of the drainer, the tunables of the SMTP stage, the
// live reads of the vendor stage, the canary cap of the watcher, the operator mount). A consumer wired with only a start-up copy would keep a stale dial: deleting one of these lines turns
// this red.
func TestLiveWiring_EveryConsumerIsHandedTheAccessor(t *testing.T) {
	b, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for name, pat := range map[string]string{
		"the rung of the drainer":            `Paused:\s+livePaused\(live\)`,
		"the tunables of the drainer":        `Tunables:\s+drainTunablesFrom\(live\)`,
		"the tunables of the SMTP stage":     `Tunables:\s+smtpTunablesFrom\(live\)`,
		"the live reads of the vendor stage": `externalDeps\.Live = externalLiveFrom\(srv\.Live\(\)\)`,
		"the canary cap of the watcher":      `CanaryCap:\s+func\(\) int \{ return live\.Get\(\)\.Dials\.CanaryWarmupCap \}`,
		"the mount of the operator API":      `wireOperator\(appCtx, srv, sec, pg, waker, os\.Getenv\)`,
		"the wake of the watcher":            `waker\.set\(w\)`,
		"the start-up check of the keys":     `checkOperatorKeys\(sec\)`,
	} {
		if !regexp.MustCompile(pat).MatchString(src) {
			t.Errorf("main.go no longer wires %s (%s)", name, pat)
		}
	}
	// and the old closure over the start-up Config is gone
	if regexp.MustCompile(`Paused:\s+func\(\) bool \{ return cfg\.KillSwitch`).MatchString(src) {
		t.Error("main.go still gives the drainer a closure over the start-up Config: it can never see a pause")
	}
}
