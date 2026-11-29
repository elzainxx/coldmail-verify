package operator

// auth_test.go — who may call the subtree, and that it does not exist when nobody may. Every refusal is paired with the same request made with the right key, so a stack that
// refused everything cannot pass.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/api"
	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/verdict"
)

func TestAuth_OnlyAnOperatorKeyOpensTheSubtree(t *testing.T) {
	f := newFixture(t)
	// CONTROL: the right key works.
	wantStatus(t, f.get("/v1/admin/nodes"), 200)

	noKey := f.req(http.MethodGet, "/v1/admin/nodes", nil, map[string]string{"Authorization": ""})
	wantError(t, noKey, 401, codeUnauthenticated, "")
	wrong := f.req(http.MethodGet, "/v1/admin/nodes", nil, map[string]string{"Authorization": "Bearer " + runtimeKey(t)})
	wantError(t, wrong, 401, codeUnauthenticated, "")
	// The two refusals are indistinguishable (no hint about which part failed).
	if a, b := strings.Join(strings.Fields(messageOf(t, noKey)), " "), messageOf(t, wrong); a != b {
		t.Errorf("a missing key and a wrong key must answer with the same message: %q vs %q", a, b)
	}
	// A bare token without the scheme is no credential.
	bare := f.req(http.MethodGet, "/v1/admin/nodes", nil, map[string]string{"Authorization": f.key})
	wantError(t, bare, 401, codeUnauthenticated, "")
	// The scheme is case-insensitive (RFC 9110), as on the callers' surface.
	lower := f.req(http.MethodGet, "/v1/admin/nodes", nil, map[string]string{"Authorization": "bearer " + f.key})
	wantStatus(t, lower, 200)
	// The key never appears in an answer.
	if strings.Contains(noKey.Body.String()+wrong.Body.String()+lower.Body.String(), f.key) {
		t.Fatal("an answer carries the operator key")
	}
}

func messageOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return asMap(decode(t, rec)["error"])["message"].(string)
}

// TestAuth_CallerKeysAndTheFrontDoorTokenOpenNothingHere is the "distinct credential" property in both directions, on the real front door with the callers' authentication wired: a
// caller's api_callers key and the legacy front-door token are refused on the subtree, and the operator key is refused on every caller route.
func TestAuth_CallerKeysAndTheFrontDoorTokenOpenNothingHere(t *testing.T) {
	f := newFixture(t)
	callerKey, frontDoor := runtimeKey(t), runtimeKey(t)
	mem := store.NewMem(func() time.Time { return testNow })
	sum := HashKey(callerKey)
	mem.SeedCallerWithUser(sum[:], "caller_x", "00000000-0000-7000-8000-0000000000aa", time.Unix(1, 0), time.Time{})
	sec, err := secrets.Load(mapSource{secrets.EnvFrontDoorKey: frontDoor}, false)
	if err != nil {
		t.Fatal(err)
	}
	def, _ := policy.ColdEmailDefinition()
	routes := make([]api.OperatorRoute, 0)
	for _, r := range f.api.Routes() {
		routes = append(routes, api.OperatorRoute{Pattern: r.Pattern, Handler: r.Handler})
	}
	h := api.New(baseConfig(), sec, nil).WithLive(f.live).WithVerifier(nopVerifier{}, def).WithCallerAuth(mem).WithOperator(routes).Handler()

	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	// CONTROLS: each credential works where it belongs.
	if rec := call(http.MethodGet, "/v1/admin/nodes", f.key, ""); rec.Code != 200 {
		t.Fatalf("control: the operator key on the subtree: %d", rec.Code)
	}
	if rec := call(http.MethodPost, "/v1/verify", callerKey, `{"email":"jane@acmecorp.com"}`); rec.Code == http.StatusUnauthorized {
		t.Fatalf("control: the caller key must authenticate on a caller route, got 401 %s", rec.Body.String())
	}
	if rec := call(http.MethodPost, "/v1/verify", frontDoor, `{"email":"jane@acmecorp.com"}`); rec.Code == http.StatusUnauthorized {
		t.Fatalf("control: the front-door token on the sync route must authenticate, got 401")
	}

	// The refusals.
	for _, key := range []string{callerKey, frontDoor} {
		wantError(t, call(http.MethodGet, "/v1/admin/nodes", key, ""), 401, codeUnauthenticated, "")
		wantError(t, call(http.MethodPost, nodePath(testNode, "drain"), key, `{}`), 401, codeUnauthenticated, "")
		wantError(t, call(http.MethodPut, "/v1/admin/config/queue_drain_batch_size", key, `{}`), 401, codeUnauthenticated, "")
	}
	if f.auditCount() != 0 {
		t.Fatal("a refused credential changed something")
	}
	for _, p := range [][2]string{{http.MethodGet, "/v1/describe"}, {http.MethodGet, "/v1/jobs/00000000-0000-7000-8000-000000000000"}, {http.MethodPost, "/v1/verify/bulk"}, {http.MethodPost, "/v1/verify"}} {
		rec := call(p[0], p[1], f.key, `{"email":"jane@acmecorp.com"}`)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("the operator key on %s %s: status %d, want 401: an operator key opens nothing but the subtree", p[0], p[1], rec.Code)
		}
	}
}

type mapSource map[string]string

func (m mapSource) Get(k string) (string, bool) { v, ok := m[k]; return v, ok }

type nopVerifier struct{}

func (nopVerifier) Verify(context.Context, string, *policy.Definition) (verdict.Response, error) {
	return verdict.Response{}, errors.New("stub verifier")
}

func TestAuth_RotationAcceptsEitherKeyAndNoOther(t *testing.T) {
	oldKey, newKey, other := runtimeKey(t), runtimeKey(t), runtimeKey(t)
	mem := store.NewMem(func() time.Time { return testNow })
	mem.SeedNodeHealth(store.NodeHealth{NodeID: testNode, Status: "active"})
	op, err := New(Deps{Store: store.NewMemOperator(mem), Live: config.NewLive(baseConfig()), Keys: []KeyHash{HashKey(oldKey), HashKey(newKey)}})
	if err != nil {
		t.Fatal(err)
	}
	h := mount(op, baseConfig(), op.d.Live)
	try := func(key string) int {
		r := httptest.NewRequest(http.MethodGet, "/v1/admin/nodes", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if try(oldKey) != 200 || try(newKey) != 200 {
		t.Fatal("during a rotation both listed keys must work")
	}
	if try(other) != 401 {
		t.Fatal("a key that is not listed must not work")
	}
	// The audit names WHICH key called (the first 8 hex of its hash), so a rotation shows who still uses the old one.
	opWrite := func(key string) {
		r := httptest.NewRequest(http.MethodPost, nodePath(testNode, "drain"), strings.NewReader(`{"reason":"rotation check","requested_by":"x","requested_by_id":"`+adminID+`"}`))
		r.Header.Set("Authorization", "Bearer "+key)
		h.ServeHTTP(httptest.NewRecorder(), r)
		r = httptest.NewRequest(http.MethodPost, nodePath(testNode, "undrain"), strings.NewReader(`{"reason":"rotation check","requested_by":"x","requested_by_id":"`+adminID+`"}`))
		r.Header.Set("Authorization", "Bearer "+key)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	opWrite(oldKey)
	opWrite(newKey)
	rows := op.d.Store.(*store.MemOperator).Audit()
	if len(rows) != 4 || rows[0].OperatorKeyID != HashKey(oldKey).keyID() || rows[2].OperatorKeyID != HashKey(newKey).keyID() || rows[0].OperatorKeyID == rows[2].OperatorKeyID {
		t.Fatalf("the audit rows must name the key that called: %+v", rows)
	}
}

func TestParseKeyHashes(t *testing.T) {
	good := HashKey("k1").String()
	good2 := HashKey("k2").String()
	if hs, err := ParseKeyHashes(""); err != nil || len(hs) != 0 {
		t.Fatalf("empty means disabled, not an error: %v %v", hs, err)
	}
	if hs, err := ParseKeyHashes(" , ,"); err != nil || len(hs) != 0 {
		t.Fatalf("only separators means disabled: %v %v", hs, err)
	}
	hs, err := ParseKeyHashes(good + ", " + strings.ToUpper(good2) + "," + good)
	if err != nil || len(hs) != 2 {
		t.Fatalf("two distinct hashes (upper case accepted, a duplicate collapsed): %v %v", hs, err)
	}
	for name, raw := range map[string]string{
		"too short":  good[:62],
		"not hex":    strings.Repeat("zz", 32),
		"one bad":    good + "," + "nothex",
		"too many":   strings.Join([]string{good, good2, HashKey("3").String(), HashKey("4").String(), HashKey("5").String()}, ","),
		"a raw key":  "op-" + good[:20],
		"long extra": good + "00",
	} {
		_, err := ParseKeyHashes(raw)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		// The error names a position or a count, never the text of an entry.
		for _, part := range strings.Split(raw, ",") {
			if p := strings.TrimSpace(part); len(p) > 8 && strings.Contains(err.Error(), p) {
				t.Errorf("%s: the error echoes the entry: %v", name, err)
			}
		}
	}
}

// TestDisabled_NoKeyMeansNoSubtree: with no operator key New refuses (the caller mounts nothing) and every /v1/admin/ path is the module's ordinary 404, byte for byte what an
// unknown path answers, whatever the method and whatever credential is presented.
func TestDisabled_NoKeyMeansNoSubtree(t *testing.T) {
	if _, err := New(Deps{Store: store.NewMemOperator(store.NewMem(nil)), Live: config.NewLive(baseConfig())}); err != ErrDisabled {
		t.Fatalf("no key must be ErrDisabled, got %v", err)
	}
	if _, err := New(Deps{Live: config.NewLive(baseConfig()), Keys: []KeyHash{HashKey("x")}}); err != ErrDisabled {
		t.Fatalf("no store must be ErrDisabled (nothing could be audited), got %v", err)
	}

	f := newFixture(t) // CONTROL: the same request on the enabled stack is 200
	wantStatus(t, f.get("/v1/admin/nodes"), 200)

	bare := api.New(baseConfig(), nil, nil).Handler() // no WithOperator: the disabled state
	unknown := httptest.NewRecorder()
	bare.ServeHTTP(unknown, httptest.NewRequest(http.MethodGet, "/v1/nothing-here", nil))
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/admin/nodes"}, {http.MethodGet, "/v1/admin/nodes/" + testNode}, {http.MethodPost, nodePath(testNode, "drain")},
		{http.MethodPut, "/v1/admin/config/queue_drain_batch_size"}, {http.MethodGet, "/v1/admin/audit"}, {http.MethodGet, "/v1/admin/"}, {http.MethodDelete, "/v1/admin/anything"},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+f.key) // even a perfectly good key opens nothing: there is nothing to open
		rec := httptest.NewRecorder()
		bare.ServeHTTP(rec, r)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want the ordinary 404", c.method, c.path, rec.Code)
		}
		if got, want := normalizeRID(rec.Body.String()), normalizeRID(unknown.Body.String()); got != want {
			t.Errorf("%s %s: the disabled subtree must be indistinguishable from an unknown path:\n got %s\nwant %s", c.method, c.path, got, want)
		}
	}
}

func normalizeRID(s string) string {
	i := strings.Index(s, `"request_id":"`)
	if i < 0 {
		return s
	}
	j := strings.Index(s[i+14:], `"`)
	return s[:i+14] + "X" + s[i+14+j:]
}

// TestMount_OnlyTheOperatorPrefix: the mount point cannot be used to add a route to the callers' surface.
func TestMount_OnlyTheOperatorPrefix(t *testing.T) {
	called := false
	h := api.New(baseConfig(), nil, nil).WithOperator([]api.OperatorRoute{
		{Pattern: "GET /v1/describe2", Handler: func(w http.ResponseWriter, _ *http.Request) { called = true }},
		{Pattern: "GET /v1/admin/ok", Handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }},
	}).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/describe2", nil))
	if called || rec.Code != 404 {
		t.Fatalf("a route outside /v1/admin/ was mounted (called=%v status=%d)", called, rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/admin/ok", nil))
	if rec.Code != 204 {
		t.Fatalf("CONTROL: a route under /v1/admin/ is mounted, got %d", rec.Code)
	}
}
