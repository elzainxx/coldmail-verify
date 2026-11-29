package operator

// config_handlers_test.go — the dial routes: the list is the registry, an override takes effect on the running process before the answer is sent and is gone again when cleared, a
// restart-only dial refuses with a clear code, and a refused request writes nothing. Every refusal sits beside the request that succeeds.

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/store"
)

func cfgPath(key string) string { return "/v1/admin/config/" + key }

func (f *fixture) put(path string, body any, hdr ...map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	var h map[string]string
	if len(hdr) > 0 {
		h = hdr[0]
	}
	return f.req(http.MethodPut, path, body, h)
}

func (f *fixture) entry(key string) map[string]any {
	f.t.Helper()
	return wantStatus(f.t, f.get(cfgPath(key)), 200)
}

func TestConfig_ListIsTheRegistryAndNeverShowsASecret(t *testing.T) {
	f := newFixture(t)
	canaries := map[string]string{
		"TM_PEPPER": "canary-pepper-aaaa1111", "TM_SUPABASE_KEY": "canary-supabase-bbbb2222", "TM_FRONTDOOR_TOKEN": "canary-frontdoor-cccc3333",
		"TM_NODE_TOKENS": "node-a=canary-nodetoken-dddd4444", "TM_QUEUE_ADDR_KEY": "canary-queuekey-eeee5555", "ZEROBOUNCE_API_KEY": "canary-zerobounce-ffff6666",
		"TM_DATABASE_URL": "postgres://u:canary-dsnpw-gggg7777@db.invalid/x",
	}
	for k, v := range canaries {
		f.env[k] = v
	}
	rec := f.get("/v1/admin/config")
	list := wantStatus(t, rec, 200)
	items := asSlice(list["items"])
	specs := config.AllDials()
	if len(items) != len(specs) {
		t.Fatalf("the list has %d entries, the registry %d", len(items), len(specs))
	}
	reloadable, restart := 0, 0
	for i, it := range items {
		e := asMap(it)
		s := specs[i]
		if e["key"] != s.Key || e["env"] != s.Env || e["value_type"] != string(s.Kind) || e["reloadable"] != s.Reloadable || e["secret"] != s.Secret || e["source"] != "env" {
			t.Fatalf("entry %d does not match the registry: %v vs %+v", i, e, s)
		}
		for _, k := range []string{"value", "default_value", "env_value", "env_set", "description", "constraint", "override", "updated_at", "restart_reason"} {
			if _, ok := e[k]; !ok {
				t.Fatalf("%s lacks %q", s.Key, k)
			}
		}
		if s.Reloadable {
			reloadable++
			if e["restart_reason"] != nil {
				t.Errorf("%s is reloadable and gives a restart reason", s.Key)
			}
		} else {
			restart++
			if r, _ := e["restart_reason"].(string); r == "" {
				t.Errorf("%s is restart-only and gives no reason", s.Key)
			}
		}
		if s.Secret && (e["value"] != nil || e["default_value"] != nil || e["env_value"] != nil) {
			t.Errorf("%s is a secret and shows a value: %v", s.Key, e)
		}
	}
	if reloadable != 26 || restart < 30 {
		t.Fatalf("reloadable=%d restart-only=%d: the document says 26 reloadable", reloadable, restart)
	}
	// Presence only: the canaries are set, the response names no value.
	byKey := map[string]map[string]any{}
	for _, it := range items {
		byKey[asMap(it)["key"].(string)] = asMap(it)
	}
	for key, want := range map[string]bool{"pepper": true, "supabase_key": true, "frontdoor_token": true, "node_tokens": true, "queue_addr_key": true, "queue_addr_key_prev": false,
		"external_zerobounce_api_key": true, "database_url": true, "operator_key_hashes": true} {
		if byKey[key]["env_set"] != want {
			t.Errorf("%s env_set = %v, want %v", key, byKey[key]["env_set"], want)
		}
	}
	for env, secret := range canaries {
		if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), secret[len(secret)/2:]) {
			t.Errorf("the dial list carries the value of %s", env)
		}
	}
	// A few known values.
	if byKey["queue_drain_batch_size"]["value"] != float64(10) || byKey["frontdoor_mode"]["value"] != "serving" || byKey["cache_ttl_seconds"]["value"] != nil || byKey["warmup_daily_cap"]["value"] != float64(50) {
		t.Fatalf("known defaults: %v %v %v", byKey["queue_drain_batch_size"], byKey["frontdoor_mode"], byKey["cache_ttl_seconds"])
	}
	// One entry by key, and the unknown.
	if got := f.entry("queue_drain_batch_size"); got["key"] != "queue_drain_batch_size" {
		t.Fatalf("GET one: %v", got)
	}
	wantError(t, f.get(cfgPath("no_such_dial")), 404, codeNotFound, "")
	wantError(t, f.get(cfgPath("Bad-Key")), 404, codeNotFound, "")
}

// TestConfig_SetTakesEffectLiveAndClearGivesTheEnvironmentBack is the headline: the next read of the running process sees the new value, with no restart, and the environment value is
// back when the override is cleared. The snapshot is checked BEFORE any further request, so it is not a later request's reload that makes it true.
func TestConfig_SetTakesEffectLiveAndClearGivesTheEnvironmentBack(t *testing.T) {
	f := newFixture(t)
	if f.live.Get().Dials.QueueDrainBatchSize != 10 {
		t.Fatal("premise: the environment value is 10")
	}
	m := wantStatus(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 25})), 200)
	if got := f.live.Get().Dials.QueueDrainBatchSize; got != 25 {
		t.Fatalf("the running process reads %d, want 25 the moment the answer is sent", got)
	}
	c := asMap(m["config"])
	if c["value"] != float64(25) || c["source"] != "override" || c["env_value"] != float64(10) || asMap(c["override"])["set_by"] != "A. Operator" || asMap(c["override"])["reason"] != "capacity test" {
		t.Fatalf("the answer's entry: %v", c)
	}
	if op := asMap(m["operation"]); op["action"] != "config.set" || op["target"] != "queue_drain_batch_size" || asMap(op["before"])["source"] != "env" || asMap(op["after"])["source"] != "override" || asMap(op["after"])["value"] != float64(25) {
		t.Fatalf("operation: %v", op)
	}
	if got := f.entry("queue_drain_batch_size"); got["source"] != "override" || got["value"] != float64(25) || asMap(got["override"])["audit_id"] != asMap(m["operation"])["id"] {
		t.Fatalf("GET after set: %v", got)
	}
	// Only that dial moved: the rest of the snapshot is the environment's.
	want := baseConfig()
	want.Dials.QueueDrainBatchSize = 25
	if f.live.Get().Dials != want.Dials || f.live.Get().KillSwitch != want.KillSwitch {
		t.Fatal("the override changed more than its dial")
	}
	if f.auditCount() != 1 {
		t.Fatalf("one change, one row: %d", f.auditCount())
	}

	// Clear.
	m = wantStatus(t, f.post(cfgPath("queue_drain_batch_size")+"/clear", idBody(map[string]any{"reason": "back to normal"})), 200)
	if got := f.live.Get().Dials.QueueDrainBatchSize; got != 10 {
		t.Fatalf("after the clear the process reads %d, want the environment's 10", got)
	}
	if c := asMap(m["config"]); c["source"] != "env" || c["value"] != float64(10) || c["override"] != nil {
		t.Fatalf("entry after clear: %v", c)
	}
	if op := asMap(m["operation"]); op["action"] != "config.clear" || asMap(op["before"])["source"] != "override" || asMap(op["after"])["source"] != "env" {
		t.Fatalf("operation: %v", op)
	}
	wantError(t, f.post(cfgPath("queue_drain_batch_size")+"/clear", idBody(nil)), 422, codeUnprocessable, "key")
	if f.auditCount() != 2 {
		t.Fatalf("two changes, two rows: %d", f.auditCount())
	}
}

// TestConfig_EveryReloadableDialCanBeSetAndCleared walks all of them: the same live check for each, then every override cleared at once returns the snapshot to the environment's.
func TestConfig_EveryReloadableDialCanBeSetAndCleared(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.KillSwitch.Fallback = config.FallbackEnabled })
	boot := f.live.Boot()
	n := 0
	for _, spec := range config.AllDials() {
		if !spec.Reloadable {
			continue
		}
		n++
		var v any = 7
		switch spec.Key {
		case "frontdoor_mode":
			v = "reject"
		case "fallback_mode":
			v = "off"
		case "warmup_daily_cap":
			v = 321
		case "canary_warmup_cap":
			v = 77
		case "queue_backoff_cap_seconds":
			v = 5000
		}
		f.now = f.now.Add(2 * time.Minute) // the walk sets operator_rate_per_minute too: keep the bucket full
		m := wantStatus(t, f.put(cfgPath(spec.Key), idBody(map[string]any{"value": v})), 200)
		if asMap(m["config"])["source"] != "override" {
			t.Fatalf("%s: %v", spec.Key, m)
		}
		if got := spec.ValueOf(f.live.Get()); got == spec.ValueOf(boot) {
			t.Fatalf("%s: the running process still reads the environment's value %v", spec.Key, got)
		}
	}
	if n != 26 {
		t.Fatalf("expected 26 reloadable dials, got %d", n)
	}
	if len(f.live.Overrides()) != 26 {
		t.Fatalf("overrides in force: %d", len(f.live.Overrides()))
	}
	for _, spec := range config.AllDials() {
		if spec.Reloadable {
			f.now = f.now.Add(2 * time.Minute)
			wantStatus(t, f.post(cfgPath(spec.Key)+"/clear", idBody(nil)), 200)
		}
	}
	if got := f.live.Get(); got.Dials != boot.Dials || got.KillSwitch != boot.KillSwitch || len(f.live.Overrides()) != 0 {
		t.Fatal("after clearing every override the snapshot is not the environment's")
	}
	if f.auditCount() != 52 {
		t.Fatalf("52 changes, 52 rows: %d", f.auditCount())
	}
}

// TestConfig_RestartOnlyDialsRefuseWithAClearCode: every dial that is not reloadable is refused with restart_required, whatever the value, and the refusal writes nothing and changes
// nothing; a reloadable dial in the same test is accepted (so the refusal is about the dial, not about the request).
func TestConfig_RestartOnlyDialsRefuseWithAClearCode(t *testing.T) {
	f := newFixture(t)
	restart := 0
	for _, spec := range config.AllDials() {
		if spec.Reloadable {
			continue
		}
		restart++
		f.now = f.now.Add(time.Minute) // three requests a dial: keep the default bucket from running dry in a frozen clock
		rec := f.put(cfgPath(spec.Key), idBody(map[string]any{"value": 5}))
		wantError(t, rec, 422, codeRestartRequired, "key")
		if msg := messageOf(t, rec); !strings.Contains(msg, "restart") {
			t.Fatalf("%s: the message must say a restart is needed: %q", spec.Key, msg)
		}
		// also with a value of the wrong type: the restart answer comes first (the dial can never be set)
		wantError(t, f.put(cfgPath(spec.Key), idBody(map[string]any{"value": "x"})), 422, codeRestartRequired, "key")
		wantError(t, f.post(cfgPath(spec.Key)+"/clear", idBody(nil)), 422, codeUnprocessable, "key") // never an override to clear
	}
	if restart < 30 {
		t.Fatalf("only %d restart-only dials seen", restart)
	}
	if f.auditCount() != 0 || len(f.live.Overrides()) != 0 {
		t.Fatalf("a refusal wrote a row or an override: rows=%d overrides=%d", f.auditCount(), len(f.live.Overrides()))
	}
	// A secret is the same: refused, and nothing about it appears.
	wantError(t, f.put(cfgPath("pepper"), idBody(map[string]any{"value": "x"})), 422, codeRestartRequired, "key")
	// CONTROL
	wantStatus(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 12})), 200)
}

func TestConfig_ValidationNeverWrites(t *testing.T) {
	f := newFixture(t)
	type c struct {
		name   string
		key    string
		body   map[string]any
		status int
		code   string
		field  string
	}
	cases := []c{
		{"unknown dial", "no_such_dial", idBody(map[string]any{"value": 1}), 404, codeNotFound, "key"},
		{"a string for an integer", "queue_drain_batch_size", idBody(map[string]any{"value": "ten"}), 400, codeValidationFailed, "value"},
		{"a fraction", "queue_drain_batch_size", idBody(map[string]any{"value": 2.5}), 400, codeValidationFailed, "value"},
		{"a boolean", "queue_drain_batch_size", idBody(map[string]any{"value": true}), 400, codeValidationFailed, "value"},
		{"null", "queue_drain_batch_size", idBody(map[string]any{"value": nil}), 400, codeValidationFailed, "value"},
		{"missing value", "queue_drain_batch_size", idBody(nil), 400, codeValidationFailed, "value"},
		{"zero where the parser says > 0", "queue_drain_batch_size", idBody(map[string]any{"value": 0}), 400, codeValidationFailed, "value"},
		{"negative", "queue_backoff_jitter_pct", idBody(map[string]any{"value": -1}), 400, codeValidationFailed, "value"},
		{"an unset-able cap at zero", "external_daily_cap", idBody(map[string]any{"value": 0}), 400, codeValidationFailed, "value"},
		{"an integer for an enum", "frontdoor_mode", idBody(map[string]any{"value": 1}), 400, codeValidationFailed, "value"},
		{"an unknown mode", "frontdoor_mode", idBody(map[string]any{"value": "paused"}), 400, codeValidationFailed, "value"},
		{"error attempts above 50", "queue_error_max_attempts", idBody(map[string]any{"value": 51}), 400, codeValidationFailed, "value"},
		{"rate above the ceiling", "operator_rate_per_minute", idBody(map[string]any{"value": 6001}), 400, codeValidationFailed, "value"},
		{"warm-up 0 (a restart decision)", "warmup_daily_cap", idBody(map[string]any{"value": 0}), 400, codeValidationFailed, "value"},
		{"warm-up above the ceiling", "warmup_daily_cap", idBody(map[string]any{"value": 5001}), 400, codeValidationFailed, "value"},
		{"canary cap below the samples it needs", "canary_warmup_cap", idBody(map[string]any{"value": 5}), 400, codeConfigOrderingBreak, "canary_warmup_cap"},
		{"raising the vendor rung past the start", "fallback_mode", idBody(map[string]any{"value": "enabled"}), 422, codeRestartRequired, "key"},
		{"no reason", "queue_drain_batch_size", map[string]any{"value": 5, "requested_by": "x", "requested_by_id": adminID}, 400, codeValidationFailed, "reason"},
		{"an unknown member", "queue_drain_batch_size", idBody(map[string]any{"value": 5, "force": true}), 400, codeValidationFailed, "body"},
	}
	for _, tc := range cases {
		rec := f.put(cfgPath(tc.key), tc.body)
		wantError(t, rec, tc.status, tc.code, tc.field)
	}
	if f.auditCount() != 0 || len(f.live.Overrides()) != 0 {
		t.Fatalf("a refused request wrote something: rows=%d overrides=%v", f.auditCount(), f.live.Overrides())
	}
	if got := f.live.Get(); got.Dials != f.live.Boot().Dials || got.KillSwitch != f.live.Boot().KillSwitch {
		t.Fatal("a refused request changed the running configuration")
	}
	// CONTROLS: the same dials, fixed, succeed.
	for key, v := range map[string]any{"queue_drain_batch_size": 5, "frontdoor_mode": "accept_and_defer", "warmup_daily_cap": 5000, "canary_warmup_cap": 10, "queue_error_max_attempts": 50} {
		wantStatus(t, f.put(cfgPath(key), idBody(map[string]any{"value": v})), 200)
	}
	if f.auditCount() != 5 {
		t.Fatalf("five controls, five rows: %d", f.auditCount())
	}
}

// TestConfig_ReplayAndUnchanged: a retry with the same key returns the first answer even after the dial has moved on, and does not re-apply it; a PUT of the value already in force
// changes nothing and writes nothing.
func TestConfig_ReplayAndUnchanged(t *testing.T) {
	f := newFixture(t)
	hdr := map[string]string{"Idempotency-Key": "cfg-set-1"}
	first := wantStatus(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 30}), hdr), 200)
	wantStatus(t, f.post(cfgPath("queue_drain_batch_size")+"/clear", idBody(nil)), 200)
	rows := f.auditCount()
	rec := f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 30}), hdr)
	again := wantStatus(t, rec, 200)
	if asMap(again["operation"])["replayed"] != true || asMap(again["operation"])["id"] != asMap(first["operation"])["id"] || rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a replay returns the first operation: %v", again["operation"])
	}
	if f.live.Get().Dials.QueueDrainBatchSize != 10 || f.auditCount() != rows {
		t.Fatalf("a replay re-applied the override or wrote a row: batch=%d rows=%d", f.live.Get().Dials.QueueDrainBatchSize, f.auditCount())
	}
	wantError(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 31}), hdr), 409, codeIdempotencyKeyReused, "")
	wantError(t, f.put(cfgPath("queue_max_attempts"), idBody(map[string]any{"value": 30}), hdr), 409, codeIdempotencyKeyReused, "")

	// Unchanged.
	wantStatus(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 40})), 200)
	rows = f.auditCount()
	m := wantStatus(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 40})), 200)
	if op := asMap(m["operation"]); op["outcome"] != "unchanged" || op["id"] != nil {
		t.Fatalf("the same value again: %v", op)
	}
	if f.auditCount() != rows {
		t.Fatal("an unchanged PUT wrote a row")
	}
}

// TestConfig_StoredOverridesSurviveARestart: a new process over the same database installs what is stored (an override survives a restart); one that no longer validates is skipped and
// never stops the start.
func TestConfig_StoredOverridesSurviveARestart(t *testing.T) {
	f := newFixture(t)
	wantStatus(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 33})), 200)
	wantStatus(t, f.put(cfgPath("frontdoor_mode"), idBody(map[string]any{"value": "accept_and_defer"})), 200)
	// A row a newer build would no longer accept (a dial that is restart-only now), written straight to the store.
	_, err := f.ops.ApplyConfigOperation(context.Background(), store.OperatorRequest{
		Action: store.OpConfigSet, Target: "queue_lease_margin_seconds", ConfigValue: json.RawMessage("30"), RequestedBy: "old build", RequestedByID: adminID, Reason: "a stale row", RequestID: newRequestID(), KeyID: "00000000",
	}, store.ConfigPlan{Describe: func(b, a *store.ConfigOverrideRow) (json.RawMessage, json.RawMessage, json.RawMessage) {
		return json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{"config":{}}`)
	}})
	if err != nil {
		t.Fatal(err)
	}

	fresh := config.NewLive(baseConfig()) // a new process: the environment only
	op, err := New(Deps{Store: f.ops, Live: fresh, Keys: []KeyHash{HashKey(f.key)}})
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Get().Dials.QueueDrainBatchSize != 10 {
		t.Fatal("premise: a new process starts from the environment")
	}
	if err := op.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	g := fresh.Get()
	if g.Dials.QueueDrainBatchSize != 33 || g.KillSwitch.FrontDoor != config.FrontDoorDefer {
		t.Fatalf("the stored overrides were not installed: %d %s", g.Dials.QueueDrainBatchSize, g.KillSwitch.FrontDoor)
	}
	if g.Dials.QueueLeaseMarginSeconds != 120 {
		t.Fatalf("a stale restart-only override was applied: %d", g.Dials.QueueLeaseMarginSeconds)
	}
}

// TestConfig_FrontDoorModeReachesTheFrontDoor: setting the rung through the operator API shows on the front door's own readiness line, which the runbook reads, at once.
func TestConfig_FrontDoorModeReachesTheFrontDoor(t *testing.T) {
	f := newFixture(t)
	ready := func() string {
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return asMap(decode(t, rec))["config"].(string)
	}
	if !strings.Contains(ready(), "frontdoor=serving") {
		t.Fatalf("premise: %s", ready())
	}
	wantStatus(t, f.put(cfgPath("frontdoor_mode"), idBody(map[string]any{"value": "accept_and_defer"})), 200)
	if got := ready(); !strings.Contains(got, "frontdoor=accept_and_defer") || !strings.Contains(got, "Rung4") {
		t.Fatalf("the readiness line must show the live rung: %s", got)
	}
	wantStatus(t, f.post(cfgPath("frontdoor_mode")+"/clear", idBody(nil)), 200)
	if !strings.Contains(ready(), "frontdoor=serving") {
		t.Fatalf("after the clear the line shows the environment's rung: %s", ready())
	}
}

// ---- limits -------------------------------------------------------------------------------------------------------------------------------------------------------------

func TestRateLimit_FollowsTheLiveDial(t *testing.T) {
	f := newFixture(t)
	// CONTROL: at the default rate a burst is fine.
	for i := 0; i < 10; i++ {
		wantStatus(t, f.get("/v1/admin/nodes"), 200)
	}
	if verr := f.live.Apply(map[string]json.RawMessage{"operator_rate_per_minute": json.RawMessage("2")}, "operator_rate_per_minute"); verr != nil {
		t.Fatal(verr)
	}
	f.now = f.now.Add(10 * time.Minute) // a full, fresh bucket at the new rate
	wantStatus(t, f.get("/v1/admin/nodes"), 200)
	wantStatus(t, f.get("/v1/admin/nodes"), 200)
	rec := f.get("/v1/admin/nodes")
	wantError(t, rec, 429, codeRateLimited, "")
	if ra := rec.Header().Get("Retry-After"); ra != "30" {
		t.Fatalf("Retry-After = %q, want 30 seconds (one token at 2 a minute)", ra)
	}
	f.now = f.now.Add(31 * time.Second)
	wantStatus(t, f.get("/v1/admin/nodes"), 200)
}

func TestRateLimit_WrongKeysHaveTheirOwnBucket(t *testing.T) {
	f := newFixture(t)
	bad := map[string]string{"Authorization": "Bearer " + runtimeKey(t)}
	limited := 0
	for i := 0; i < failedAuthPerMinute+5; i++ {
		rec := f.req(http.MethodGet, "/v1/admin/nodes", nil, bad)
		switch rec.Code {
		case 401:
		case 429:
			limited++
		default:
			t.Fatalf("status %d", rec.Code)
		}
	}
	if limited != 5 {
		t.Fatalf("%d of the wrong-key requests were rate limited, want 5 (the bucket holds %d)", limited, failedAuthPerMinute)
	}
	// The real operator is not affected by the flood.
	wantStatus(t, f.get("/v1/admin/nodes"), 200)
}

func TestLogsNeverCarryTheKeyOrWhatTheOperatorTyped(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	f := newFixture(t)
	secretReason := "reason-text-that-must-stay-out-of-logs"
	wrong := runtimeKey(t)
	f.req(http.MethodGet, "/v1/admin/nodes", nil, map[string]string{"Authorization": "Bearer " + wrong})
	wantStatus(t, f.post(nodePath(testNode, "drain"), idBody(map[string]any{"reason": secretReason})), 200)
	wantError(t, f.post(nodePath(testNode, "drain"), idBody(map[string]any{"reason": secretReason})), 422, codeUnprocessable, "drained")
	wantError(t, f.put(cfgPath("pepper"), idBody(map[string]any{"value": "x"})), 422, codeRestartRequired, "key")
	wantStatus(t, f.put(cfgPath("queue_drain_batch_size"), idBody(map[string]any{"value": 12})), 200)
	logged := buf.String()
	if logged == "" {
		t.Fatal("nothing was logged: this check would pass for any log")
	}
	for name, s := range map[string]string{"the operator key": f.key, "its hash": HashKey(f.key).String(), "a wrong key": wrong, "the reason": secretReason, "the requester": "A. Operator"} {
		if strings.Contains(logged, s) {
			t.Errorf("the log contains %s", name)
		}
	}
}
