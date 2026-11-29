package operator

// fixture_test.go — the shared fixture of this package's tests: the REAL handlers, mounted through the REAL front door (internal/api) over an in-memory node store. Nothing here fakes the
// parts under test (authentication, validation, the rules of the actions, the idempotency, the audit): only the database is replaced by store.MemOperator, which the contract suite in
// internal/store holds to the same behaviour as Postgres. The operator key is built at run time (no key-shaped string is committed).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/api"
	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/store"
)

const (
	testNode  = "node-a"
	testNode2 = "node-b"
	testIP    = "203.0.113.10"
	testIP2   = "203.0.113.11"
	adminID   = "0190b1a0-0000-7000-8000-000000000001"
)

var testNow = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

type fakeWaker struct {
	available bool
	wakes     atomic.Int32
}

func (w *fakeWaker) Available() bool { return w.available }
func (w *fakeWaker) Wake()           { w.wakes.Add(1) }

type fixture struct {
	t     *testing.T
	key   string
	now   time.Time
	mem   *store.MemStore
	ops   *store.MemOperator
	live  *config.Live
	api   *API
	h     http.Handler
	waker *fakeWaker
	env   map[string]string
}

func runtimeKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "op-" + hex.EncodeToString(b)
}

func baseConfig() config.Config {
	cfg := config.Defaults()
	cfg.Env = "production"
	cfg.Nodes = []config.NodeDescriptor{
		{ID: testNode, BaseURL: "http://node-a.invalid:8080", Enabled: true, PublicEgressIP: testIP},
		{ID: testNode2, BaseURL: "http://node-b.invalid:8080", Enabled: true, PublicEgressIP: testIP2},
	}
	return cfg
}

// newFixture builds the stack: two registered, active, green nodes (node-a also has a warm-up window for today), one operator key and a watcher that is available.
func newFixture(t *testing.T, mutate ...func(*config.Config)) *fixture {
	t.Helper()
	f := &fixture{t: t, key: runtimeKey(t), now: testNow, waker: &fakeWaker{available: true}, env: map[string]string{}}
	cfg := baseConfig()
	for _, m := range mutate {
		m(&cfg)
	}
	f.mem = store.NewMem(func() time.Time { return f.now })
	for _, n := range []struct{ id, ip string }{{testNode, testIP}, {testNode2, testIP2}} {
		f.mem.SeedNodeHealth(store.NodeHealth{NodeID: n.id, Status: "active", AuditStatus: "green", Port25Open: true, LastAuditAt: f.now.Add(-time.Minute), LastAuditHostIP: n.ip, PromotedByAuditID: "audit-1"})
	}
	f.mem.SeedWarmup(testNode, time.Date(f.now.Year(), f.now.Month(), f.now.Day(), 0, 0, 0, 0, time.UTC), 12, 50)
	f.ops = store.NewMemOperator(f.mem)
	f.live = config.NewLive(cfg)
	op, err := New(Deps{Store: f.ops, Live: f.live, Keys: []KeyHash{HashKey(f.key)}, Now: func() time.Time { return f.now }, Getenv: func(k string) string { return f.env[k] }, Waker: f.waker})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.api = op
	f.h = mount(op, cfg, f.live)
	return f
}

// mount puts the operator routes on the real front door, exactly as main.go does.
func mount(op *API, cfg config.Config, live *config.Live) http.Handler {
	routes := make([]api.OperatorRoute, 0, len(op.Routes()))
	for _, r := range op.Routes() {
		routes = append(routes, api.OperatorRoute{Pattern: r.Pattern, Handler: r.Handler})
	}
	return api.New(cfg, nil, nil).WithLive(live).WithOperator(routes).Handler()
}

// idBody is a complete identification block.
func idBody(extra map[string]any) map[string]any {
	m := map[string]any{"reason": "capacity test", "requested_by": "A. Operator", "requested_by_id": adminID}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func (f *fixture) req(method, path string, body any, hdr map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			f.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	r := httptest.NewRequest(method, path, rd)
	r.Header.Set("Authorization", "Bearer "+f.key)
	for k, v := range hdr {
		if v == "" {
			r.Header.Del(k)
		} else {
			r.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

func (f *fixture) post(path string, body any, hdr ...map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	var h map[string]string
	if len(hdr) > 0 {
		h = hdr[0]
	}
	return f.req(http.MethodPost, path, body, h)
}

func (f *fixture) get(path string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.req(http.MethodGet, path, nil, nil)
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body is not a JSON object: %v\n%s", err, rec.Body.String())
	}
	return m
}

// wantStatus fails with the body when the status is not the one expected.
func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d; body %s", rec.Code, status, rec.Body.String())
	}
	return decode(t, rec)
}

// wantError checks the envelope: status, code, a fixed non-empty message, a UUID request id, and that the details name the field.
func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string, field string) {
	t.Helper()
	m := wantStatus(t, rec, status)
	e, _ := m["error"].(map[string]any)
	if e == nil {
		t.Fatalf("no error envelope: %s", rec.Body.String())
	}
	if e["code"] != code {
		t.Fatalf("error code %v, want %s; body %s", e["code"], code, rec.Body.String())
	}
	if msg, _ := e["message"].(string); msg == "" {
		t.Fatalf("error without a message: %s", rec.Body.String())
	}
	if rid, _ := e["request_id"].(string); !uuidRe.MatchString(rid) {
		t.Fatalf("request_id %q is not a UUID", rid)
	}
	if field != "" {
		found := false
		for _, d := range asSlice(e["details"]) {
			if dm, _ := d.(map[string]any); dm != nil && dm["field"] == field {
				found = true
			}
		}
		if !found {
			t.Fatalf("details %v do not name the field %q", e["details"], field)
		}
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store on every answer of the subtree", cc)
	}
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func (f *fixture) health(id string) store.NodeHealth {
	f.t.Helper()
	h, ok, err := f.mem.GetNodeHealth(context.Background(), id)
	if err != nil || !ok {
		f.t.Fatalf("GetNodeHealth(%s): ok=%v err=%v", id, ok, err)
	}
	return h
}

func (f *fixture) auditCount() int { return len(f.ops.Audit()) }

func (f *fixture) nodeView(id string) map[string]any {
	f.t.Helper()
	return wantStatus(f.t, f.get("/v1/admin/nodes/"+id), 200)
}

func nodePath(id, action string) string { return "/v1/admin/nodes/" + id + "/" + action }
