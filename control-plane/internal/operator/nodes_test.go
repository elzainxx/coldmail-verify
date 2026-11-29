package operator

// nodes_test.go — the node actions: each changes the thing it says and ONLY that, each writes exactly one audit row, each repeat or refusal writes nothing. The "only that" half is a
// before/after comparison of everything else about the node and of the other node.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/store"
)

// snapshotWithout is the node object with the members an action is allowed to change removed, so two snapshots compare "everything else".
func snapshotWithout(m map[string]any, drop ...string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	for _, d := range drop {
		delete(out, d)
	}
	return out
}

func TestNodes_ListAndGetShapeAndWhatIsNeverReturned(t *testing.T) {
	f := newFixture(t)
	// A red audit with two failed checks and one unknown key, to see the closed words.
	f.mem.AppendNodeAudit(context.Background(), store.NodeAuditRow{ID: "a1", NodeID: testNode2, AuditedAt: f.now, AuditStatus: "red", Warnings: map[string]any{"dns": "mx.secret-host.example", "ptr": "x", "weird": "y"}, CurrentHostIP: testIP2})
	list := wantStatus(t, f.get("/v1/admin/nodes"), 200)
	items := asSlice(list["items"])
	if len(items) != 2 || list["next_cursor"] != nil {
		t.Fatalf("two nodes, one page: %v", list)
	}
	a, b := asMap(items[0]), asMap(items[1])
	if a["id"] != testNode || b["id"] != testNode2 {
		t.Fatalf("ordered by id: %v %v", a["id"], b["id"])
	}
	if a["state"] != "active" || a["status"] != "active" || a["drained"] != false || a["registered"] != true || a["configured"] != true {
		t.Fatalf("node-a basics: %v", a)
	}
	if q := asMap(a["quarantine"]); q["active"] != false || q["source"] != nil {
		t.Fatalf("quarantine of a healthy node: %v", q)
	}
	if e := asMap(a["eligibility"]); e["eligible"] != true || e["blocked_by"] != nil {
		t.Fatalf("a green fresh node on its own egress IP is eligible: %v", e)
	}
	w := asMap(a["warmup"])
	if w["count"] != float64(12) || w["cap"] != float64(50) || w["current"] != true || w["global_cap"] != float64(50) || w["effective_cap"] != float64(50) || w["ceiling"] != float64(5000) || w["cap_override"] != nil {
		t.Fatalf("warm-up facts of node-a: %v", w)
	}
	// node-b: red audit -> closed words only, and not eligible.
	la := asMap(b["last_audit"])
	if la["green"] != false || !reflect.DeepEqual(la["failed"], []any{"dns", "other", "ptr"}) {
		t.Fatalf("failed checks must be the closed words (dns, ptr, other): %v", la)
	}
	if e := asMap(b["eligibility"]); e["eligible"] != false || e["blocked_by"] != "audit_red" {
		t.Fatalf("a red node: %v", e)
	}
	// NEVER returned: a base URL, an IP, the audit's text, a token, the key.
	all := list["items"]
	raw, _ := json.Marshal(all)
	for _, bad := range []string{"node-a.invalid", "http://", testIP, testIP2, "secret-host", "base_url", f.key} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("the node list contains %q", bad)
		}
	}
	// GET one: the same object.
	one := f.nodeView(testNode)
	if !reflect.DeepEqual(one, a) {
		t.Errorf("GET /nodes/{id} differs from its list entry:\n%v\n%v", one, a)
	}
	// Unknown / malformed ids.
	wantError(t, f.get("/v1/admin/nodes/nope"), 404, codeNotFound, "")
	wantError(t, f.get("/v1/admin/nodes/"+strings.Repeat("a", 65)), 404, codeNotFound, "")
	wantError(t, f.get("/v1/admin/nodes/bad%20id"), 404, codeNotFound, "")
}

func TestNodes_ConfiguredButUnregisteredIsListedAndCannotBeActedOn(t *testing.T) {
	f := newFixture(t, func(c *config.Config) {
		c.Nodes = append(c.Nodes, config.NodeDescriptor{ID: "node-c", BaseURL: "http://node-c.invalid:8080", Enabled: true, PublicEgressIP: "203.0.113.12"})
	})
	list := asSlice(wantStatus(t, f.get("/v1/admin/nodes"), 200)["items"])
	if len(list) != 3 {
		t.Fatalf("three nodes expected, got %d", len(list))
	}
	c := asMap(list[2])
	if c["id"] != "node-c" || c["state"] != "unregistered" || c["registered"] != false || c["status"] != nil {
		t.Fatalf("the unregistered node: %v", c)
	}
	one := f.nodeView("node-c")
	if one["state"] != "unregistered" {
		t.Fatalf("GET of an unregistered configured node: %v", one)
	}
	before := f.auditCount()
	wantError(t, f.post(nodePath("node-c", "drain"), idBody(nil)), 404, codeNotFound, "id")
	if f.auditCount() != before {
		t.Fatal("a refused action wrote an audit row")
	}
}

func TestNodes_DrainAndUndrain(t *testing.T) {
	f := newFixture(t)
	beforeA, beforeB := f.nodeView(testNode), f.nodeView(testNode2)

	rec := f.post(nodePath(testNode, "drain"), idBody(nil))
	m := wantStatus(t, rec, 200)
	node, op := asMap(m["node"]), asMap(m["operation"])
	if node["drained"] != true || node["state"] != "drained" || node["drained_reason"] != "capacity test" || node["drained_by"] != "A. Operator" || node["drained_at"] == nil {
		t.Fatalf("drained node: %v", node)
	}
	if e := asMap(node["eligibility"]); e["eligible"] != false || e["blocked_by"] != "drained" {
		t.Fatalf("a drained node is not eligible and says why: %v", e)
	}
	if op["action"] != "node.drain" || op["target"] != testNode || op["outcome"] != "applied" || op["replayed"] != false || op["id"] == nil {
		t.Fatalf("operation: %v", op)
	}
	if !reflect.DeepEqual(asMap(op["before"])["drained"], false) || !reflect.DeepEqual(asMap(op["after"])["drained"], true) {
		t.Fatalf("operation before/after: %v", op)
	}

	// The router's input: the flag the routing decision reads.
	if !f.health(testNode).Drained || f.health(testNode2).Drained {
		t.Fatal("exactly node-a must read as drained")
	}
	// ONLY that: everything else about node-a is unchanged, and node-b is untouched.
	drop := []string{"drained", "drained_reason", "drained_at", "drained_by", "state", "eligibility", "updated_at"}
	if !reflect.DeepEqual(snapshotWithout(f.nodeView(testNode), drop...), snapshotWithout(beforeA, drop...)) {
		t.Errorf("a drain changed more than the drain:\n%v\n%v", f.nodeView(testNode), beforeA)
	}
	if !reflect.DeepEqual(f.nodeView(testNode2), beforeB) {
		t.Error("a drain of node-a changed node-b")
	}
	if f.auditCount() != 1 {
		t.Fatalf("one change, one audit row: %d", f.auditCount())
	}

	// A repeat is a 422 on the flag, writes nothing, changes nothing.
	again := f.post(nodePath(testNode, "drain"), idBody(nil))
	wantError(t, again, 422, codeUnprocessable, "drained")
	if f.auditCount() != 1 {
		t.Fatal("the refused repeat wrote an audit row")
	}

	// Undrain: back, with the note cleared.
	m = wantStatus(t, f.post(nodePath(testNode, "undrain"), idBody(map[string]any{"reason": "capacity is back"})), 200)
	node = asMap(m["node"])
	if node["drained"] != false || node["drained_reason"] != nil || node["state"] != "active" {
		t.Fatalf("undrained node: %v", node)
	}
	if f.health(testNode).Drained {
		t.Fatal("the node still reads as drained")
	}
	wantError(t, f.post(nodePath(testNode, "undrain"), idBody(nil)), 422, codeUnprocessable, "drained")
	if f.auditCount() != 2 {
		t.Fatalf("two changes, two rows: %d", f.auditCount())
	}
}

func TestNodes_QuarantineAndUnquarantine(t *testing.T) {
	f := newFixture(t)
	beforeB := f.nodeView(testNode2)
	m := wantStatus(t, f.post(nodePath(testNode, "quarantine"), idBody(map[string]any{"reason": "suspicious bounce pattern"})), 200)
	node := asMap(m["node"])
	q := asMap(node["quarantine"])
	if node["state"] != "quarantined" || node["status"] != "active" || q["active"] != true || q["source"] != "operator" || q["reason"] != "suspicious bounce pattern" || q["by"] != "A. Operator" || q["at"] == nil {
		t.Fatalf("operator quarantine: %v", node)
	}
	// The lifecycle status is the health watcher's and is untouched; the hold is a separate fact the router reads.
	if h := f.health(testNode); !h.OperatorQuarantined || h.Status != "active" {
		t.Fatalf("hold=%v status=%s: the hold must be set and the lifecycle untouched", h.OperatorQuarantined, h.Status)
	}
	if e := asMap(node["eligibility"]); e["blocked_by"] != "operator_quarantine" {
		t.Fatalf("eligibility: %v", e)
	}
	wantError(t, f.post(nodePath(testNode, "quarantine"), idBody(nil)), 422, codeUnprocessable, "quarantined")
	if !reflect.DeepEqual(f.nodeView(testNode2), beforeB) {
		t.Error("a quarantine of node-a changed node-b")
	}

	m = wantStatus(t, f.post(nodePath(testNode, "unquarantine"), idBody(nil)), 200)
	node = asMap(m["node"])
	if node["state"] != "active" || asMap(node["quarantine"])["active"] != false || f.health(testNode).OperatorQuarantined {
		t.Fatalf("after unquarantine: %v", node)
	}
	wantError(t, f.post(nodePath(testNode, "unquarantine"), idBody(nil)), 422, codeUnprocessable, "quarantined")
	if f.auditCount() != 2 {
		t.Fatalf("two changes, two rows: %d", f.auditCount())
	}
}

// TestNodes_HealthQuarantineIsNotTheOperators: module 1's own quarantine shows as source health with no reason, and an operator cannot "unquarantine" it (the watcher lifts it) — a 422 that
// says so, with no row. An operator hold on top of it is allowed and is lifted without touching the health state.
func TestNodes_HealthQuarantineIsNotTheOperators(t *testing.T) {
	f := newFixture(t)
	if err := f.mem.SetNodeStatus(context.Background(), testNode, "quarantined"); err != nil {
		t.Fatal(err)
	}
	v := f.nodeView(testNode)
	q := asMap(v["quarantine"])
	if v["state"] != "quarantined" || q["active"] != true || q["source"] != "health" || q["reason"] != nil || q["at"] != nil {
		t.Fatalf("a health quarantine: %v", v)
	}
	before := f.auditCount()
	wantError(t, f.post(nodePath(testNode, "unquarantine"), idBody(nil)), 422, codeUnprocessable, "quarantine_source")
	if f.auditCount() != before {
		t.Fatal("the refusal wrote a row")
	}
	wantStatus(t, f.post(nodePath(testNode, "quarantine"), idBody(nil)), 200) // an operator hold on top is fine
	if v := f.nodeView(testNode); asMap(v["quarantine"])["source"] != "operator" {
		t.Fatalf("the operator hold takes precedence in the view: %v", v["quarantine"])
	}
	wantStatus(t, f.post(nodePath(testNode, "unquarantine"), idBody(nil)), 200)
	if h := f.health(testNode); h.Status != "quarantined" || h.OperatorQuarantined {
		t.Fatalf("lifting the hold must leave the health quarantine alone: status=%s hold=%v", h.Status, h.OperatorQuarantined)
	}
}

func TestNodes_Reaudit(t *testing.T) {
	f := newFixture(t)
	m := wantStatus(t, f.post(nodePath(testNode, "reaudit"), idBody(nil)), 200)
	la := asMap(asMap(m["node"])["last_audit"])
	if la["reaudit_pending"] != true || la["reaudit_requested_at"] == nil {
		t.Fatalf("a re-audit request is pending until an audit is recorded: %v", la)
	}
	if f.waker.wakes.Load() != 1 {
		t.Fatalf("the watcher must be woken once, got %d", f.waker.wakes.Load())
	}
	if !f.health(testNode).AuditRequestedAt.Equal(f.now) {
		t.Fatalf("the request time is recorded: %v", f.health(testNode).AuditRequestedAt)
	}
	// An audit recorded after the request settles it.
	f.now = f.now.Add(time.Minute)
	f.mem.AppendNodeAudit(context.Background(), store.NodeAuditRow{ID: "a2", NodeID: testNode, AuditedAt: f.now, AuditStatus: "green", CurrentHostIP: testIP})
	if v := f.nodeView(testNode); asMap(v["last_audit"])["reaudit_pending"] != false {
		t.Fatalf("an audit after the request clears the pending flag: %v", v["last_audit"])
	}
	// Repeatable (no state to conflict with): a second request is a second row and a second wake.
	wantStatus(t, f.post(nodePath(testNode, "reaudit"), idBody(nil)), 200)
	if f.auditCount() != 2 || f.waker.wakes.Load() != 2 {
		t.Fatalf("rows=%d wakes=%d, want 2 and 2", f.auditCount(), f.waker.wakes.Load())
	}
	// No watcher running: 503, nothing written, nothing woken.
	f.waker.available = false
	rows, wakes := f.auditCount(), f.waker.wakes.Load()
	wantError(t, f.post(nodePath(testNode, "reaudit"), idBody(nil)), 503, codeUnavailable, "")
	if f.auditCount() != rows || f.waker.wakes.Load() != wakes {
		t.Fatal("an unavailable re-audit wrote a row or woke the watcher")
	}
}

func TestNodes_WarmupCap(t *testing.T) {
	f := newFixture(t)
	capPath := "/v1/admin/nodes/" + testNode + "/warmup-cap"
	put := func(body map[string]any) *httptest.ResponseRecorder { return f.req(http.MethodPut, capPath, body, nil) }

	m := wantStatus(t, put(idBody(map[string]any{"cap": 120})), 200)
	w := asMap(asMap(m["node"])["warmup"])
	if w["cap_override"] != float64(120) || w["effective_cap"] != float64(120) || w["global_cap"] != float64(50) {
		t.Fatalf("after set: %v", w)
	}
	if f.health(testNode).WarmupCapOverride != 120 || f.health(testNode2).WarmupCapOverride != 0 {
		t.Fatal("only node-a carries the override")
	}
	if asMap(m["operation"])["action"] != "node.warmup_cap.set" {
		t.Fatalf("operation: %v", m["operation"])
	}
	// The same value again: nothing changed, no row, 200 `unchanged`.
	rows := f.auditCount()
	m = wantStatus(t, put(idBody(map[string]any{"cap": 120})), 200)
	if op := asMap(m["operation"]); op["outcome"] != "unchanged" || op["id"] != nil || op["at"] != nil {
		t.Fatalf("an unchanged request: %v", op)
	}
	if f.auditCount() != rows {
		t.Fatal("an unchanged request wrote a row")
	}
	// A different value is a change.
	wantStatus(t, put(idBody(map[string]any{"cap": 121})), 200)
	// Refusals, each writing nothing and changing nothing: above the ceiling, the ceiling + 1, zero, negative, a fraction, a string, missing.
	rows = f.auditCount()
	for _, body := range map[string]map[string]any{
		"ceiling+1": idBody(map[string]any{"cap": 5001}), "above": idBody(map[string]any{"cap": 1000000}), "zero": idBody(map[string]any{"cap": 0}),
		"negative": idBody(map[string]any{"cap": -1}), "fraction": idBody(map[string]any{"cap": 1.5}), "string": idBody(map[string]any{"cap": "100"}), "missing": idBody(nil),
	} {
		wantError(t, put(body), 400, codeValidationFailed, "cap")
	}
	if f.auditCount() != rows || f.health(testNode).WarmupCapOverride != 121 {
		t.Fatalf("a refused cap wrote or changed something: rows %d->%d override=%d", rows, f.auditCount(), f.health(testNode).WarmupCapOverride)
	}
	// CONTROL: exactly the ceiling is accepted.
	wantStatus(t, put(idBody(map[string]any{"cap": 5000})), 200)
	// Clear with null; a second clear is a 422.
	m = wantStatus(t, put(idBody(map[string]any{"cap": nil})), 200)
	if w := asMap(asMap(m["node"])["warmup"]); w["cap_override"] != nil || w["effective_cap"] != float64(50) {
		t.Fatalf("after clear: %v", w)
	}
	wantError(t, put(idBody(map[string]any{"cap": nil})), 422, codeUnprocessable, "warmup_cap_override")
	if f.health(testNode).WarmupCapOverride != 0 {
		t.Fatal("the override is still there")
	}
}

// TestNodes_ValidationNeverWrites: every malformed request is refused with the field named, and not one of them changes a node or writes a row. The same request, fixed, succeeds.
func TestNodes_ValidationNeverWrites(t *testing.T) {
	f := newFixture(t)
	long := strings.Repeat("x", 501)
	bad := map[string]map[string]any{
		"no reason":           {"requested_by": "x", "requested_by_id": adminID},
		"short reason":        idBody(map[string]any{"reason": "ab"}),
		"long reason":         idBody(map[string]any{"reason": long}),
		"blank reason":        idBody(map[string]any{"reason": "    "}),
		"control in reason":   idBody(map[string]any{"reason": "bad\x07reason"}),
		"no requested_by":     {"reason": "fine reason", "requested_by_id": adminID},
		"long requested_by":   idBody(map[string]any{"requested_by": strings.Repeat("n", 101)}),
		"no requested_by_id":  {"reason": "fine reason", "requested_by": "x"},
		"bad requested_by_id": idBody(map[string]any{"requested_by_id": "not-a-uuid"}),
		"upper-case uuid":     idBody(map[string]any{"requested_by_id": strings.ToUpper(adminID)}),
		"unknown member":      idBody(map[string]any{"user_id": "x"}),
		"wrong type":          idBody(map[string]any{"reason": 12345}),
	}
	for name, body := range bad {
		rec := f.post(nodePath(testNode, "drain"), body)
		if rec.Code != 400 {
			t.Errorf("%s: status %d, want 400: %s", name, rec.Code, rec.Body.String())
			continue
		}
		wantError(t, rec, 400, codeValidationFailed, "")
	}
	for name, body := range map[string]string{"empty body": "", "not json": "drain please", "two objects": `{"a":1}{"b":2}`, "an array": `[1]`, "null": `null`} {
		if rec := f.post(nodePath(testNode, "drain"), body); rec.Code != 400 {
			t.Errorf("%s: status %d, want 400", name, rec.Code)
		}
	}
	// Details name the fields, all at once.
	rec := f.post(nodePath(testNode, "drain"), map[string]any{})
	e := asMap(wantStatus(t, rec, 400)["error"])
	fields := map[string]bool{}
	for _, d := range asSlice(e["details"]) {
		fields[asMap(d)["field"].(string)] = true
	}
	if !fields["reason"] || !fields["requested_by"] || !fields["requested_by_id"] {
		t.Errorf("all three missing fields must be named: %v", e["details"])
	}
	// A body over the limit.
	huge := `{"reason":"` + strings.Repeat("a", 70<<10) + `"}`
	wantError(t, f.post(nodePath(testNode, "drain"), huge), 413, codePayloadTooLarge, "")
	// A malformed idempotency key.
	wantError(t, f.post(nodePath(testNode, "drain"), idBody(nil), map[string]string{"Idempotency-Key": "has space"}), 400, codeValidationFailed, "Idempotency-Key")

	if f.auditCount() != 0 || f.health(testNode).Drained {
		t.Fatalf("a refused request changed something: rows=%d drained=%v", f.auditCount(), f.health(testNode).Drained)
	}
	// CONTROL: the same route with a good body does change it.
	wantStatus(t, f.post(nodePath(testNode, "drain"), idBody(nil)), 200)
	if f.auditCount() != 1 || !f.health(testNode).Drained {
		t.Fatal("control failed: the good request did not take effect")
	}
}

func TestNodes_WrongVerbIsTheEnvelope(t *testing.T) {
	f := newFixture(t)
	rec := f.req(http.MethodDelete, "/v1/admin/nodes/"+testNode, nil, nil)
	wantError(t, rec, 405, codeMethodNotAllowed, "")
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") {
		t.Errorf("Allow = %q", allow)
	}
	wantError(t, f.get(nodePath(testNode, "drain")), 405, codeMethodNotAllowed, "")
	wantError(t, f.req(http.MethodPost, "/v1/admin/audit", idBody(nil), nil), 405, codeMethodNotAllowed, "")
}

// TestAudit_OneRowPerChangeAndItsShape: the audit row of a change carries who, why, which request and which key, the governed before/after, and is listed newest first with the
// filters and a cursor; refusals leave no trace.
func TestAudit_OneRowPerChangeAndItsShape(t *testing.T) {
	f := newFixture(t)
	wantStatus(t, f.post(nodePath(testNode, "drain"), idBody(map[string]any{"reason": "first"})), 200)
	f.now = f.now.Add(time.Second)
	wantStatus(t, f.post(nodePath(testNode2, "quarantine"), idBody(map[string]any{"reason": "second", "requested_by": "B. Operator"}), map[string]string{"Idempotency-Key": "audit-shape-1"}), 200)
	f.now = f.now.Add(time.Second)
	wantStatus(t, f.post(nodePath(testNode, "undrain"), idBody(map[string]any{"reason": "third"})), 200)
	wantError(t, f.post(nodePath(testNode, "undrain"), idBody(nil)), 422, codeUnprocessable, "drained") // writes nothing

	rows := f.ops.Audit()
	if len(rows) != 3 {
		t.Fatalf("three changes, three rows: %d", len(rows))
	}
	r := rows[1]
	if r.Action != store.OpNodeQuarantine || r.Target != testNode2 || r.Reason != "second" || r.RequestedBy != "B. Operator" || r.RequestedByID != adminID ||
		r.IdemKey != "audit-shape-1" || r.OperatorKeyID != HashKey(f.key).keyID() || r.Outcome != "applied" || !uuidRe.MatchString(r.RequestID) || !uuidRe.MatchString(r.ID) {
		t.Fatalf("audit row: %+v", r)
	}
	if string(r.Before) == string(r.After) {
		t.Fatal("before and after must differ for a change")
	}

	list := wantStatus(t, f.get("/v1/admin/audit"), 200)
	items := asSlice(list["items"])
	if len(items) != 3 || asMap(items[0])["reason"] != "third" || asMap(items[2])["reason"] != "first" || list["next_cursor"] != nil {
		t.Fatalf("newest first: %v", list)
	}
	it := asMap(items[1])
	for _, k := range []string{"id", "at", "action", "target", "requested_by", "requested_by_id", "reason", "request_id", "idempotency_key", "operator_key_id", "outcome", "before", "after"} {
		if _, ok := it[k]; !ok {
			t.Errorf("audit entry lacks %q: %v", k, it)
		}
	}
	for _, k := range []string{"response", "request_fingerprint"} {
		if _, ok := it[k]; ok {
			t.Errorf("audit entry must not list %q", k)
		}
	}
	// Filters and a cursor.
	byTarget := asSlice(wantStatus(t, f.get("/v1/admin/audit?target="+testNode), 200)["items"])
	byAction := asSlice(wantStatus(t, f.get("/v1/admin/audit?action=node.quarantine"), 200)["items"])
	if len(byTarget) != 2 || len(byAction) != 1 {
		t.Fatalf("filters: target=%d action=%d", len(byTarget), len(byAction))
	}
	page := wantStatus(t, f.get("/v1/admin/audit?limit=2"), 200)
	if len(asSlice(page["items"])) != 2 || page["next_cursor"] == nil {
		t.Fatalf("first page: %v", page)
	}
	rest := wantStatus(t, f.get("/v1/admin/audit?limit=2&cursor="+page["next_cursor"].(string)), 200)
	if len(asSlice(rest["items"])) != 1 || rest["next_cursor"] != nil || asMap(asSlice(rest["items"])[0])["reason"] != "first" {
		t.Fatalf("second page: %v", rest)
	}
	for _, q := range []string{"action=node.nonsense", "limit=0", "limit=201", "limit=x", "cursor=not-a-cursor", "target=bad%20target"} {
		wantError(t, f.get("/v1/admin/audit?"+q), 400, codeValidationFailed, "")
	}
	// The returned slice is a copy: editing it cannot edit the store's record.
	rows[0].Reason = "tampered"
	if f.ops.Audit()[0].Reason != "first" {
		t.Fatal("the audit record changed through a copy")
	}
}

// TestIdempotency_ReplayReturnsTheFirstAnswerAndWritesNothing: the same key and request again gives the same operation back, replayed, even when the state has moved on since, with no new
// row and no new effect; the same key for another request is a 409 that changes nothing.
func TestIdempotency_ReplayReturnsTheFirstAnswerAndWritesNothing(t *testing.T) {
	f := newFixture(t)
	hdr := map[string]string{"Idempotency-Key": "drain-node-a-1"}
	first := wantStatus(t, f.post(nodePath(testNode, "drain"), idBody(nil), hdr), 200)
	opFirst := asMap(first["operation"])
	if opFirst["replayed"] != false {
		t.Fatal("the first answer is not a replay")
	}
	// The state moves on without the key: undrain.
	wantStatus(t, f.post(nodePath(testNode, "undrain"), idBody(nil)), 200)
	rows := f.auditCount()

	rec := f.post(nodePath(testNode, "drain"), idBody(nil), hdr)
	again := wantStatus(t, rec, 200)
	opAgain := asMap(again["operation"])
	if opAgain["replayed"] != true || opAgain["id"] != opFirst["id"] || opAgain["at"] != opFirst["at"] || opAgain["action"] != opFirst["action"] {
		t.Fatalf("a replay returns the FIRST operation:\n first %v\n again %v", opFirst, opAgain)
	}
	if rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal("a replay says so in a header")
	}
	if !reflect.DeepEqual(asMap(again["node"]), asMap(first["node"])) {
		t.Fatalf("a replay returns the first response, not the current state:\n%v\n%v", again["node"], first["node"])
	}
	if f.auditCount() != rows {
		t.Fatal("a replay wrote an audit row")
	}
	if f.health(testNode).Drained {
		t.Fatal("a replay re-applied the drain (the node is drained again)")
	}
	// The key for another request: 409 and nothing changes (another action, another target, another reason).
	for name, c := range map[string]struct {
		path string
		body map[string]any
	}{
		"another action": {nodePath(testNode, "quarantine"), idBody(nil)},
		"another node":   {nodePath(testNode2, "drain"), idBody(nil)},
		"another reason": {nodePath(testNode, "drain"), idBody(map[string]any{"reason": "a different reason"})},
		"another admin":  {nodePath(testNode, "drain"), idBody(map[string]any{"requested_by_id": "0190b1a0-0000-7000-8000-000000000002"})},
	} {
		wantError(t, f.post(c.path, c.body, hdr), 409, codeIdempotencyKeyReused, "")
		if f.auditCount() != rows {
			t.Fatalf("%s: a reused key wrote a row", name)
		}
	}
	if f.health(testNode).Drained || f.health(testNode2).Drained || f.health(testNode).OperatorQuarantined {
		t.Fatal("a reused key changed a node")
	}
}

// TestIdempotency_SimultaneousRequestsWithOneKeyMakeOneChange: eight requests at once with one key produce exactly one change and seven replays.
func TestIdempotency_SimultaneousRequestsWithOneKeyMakeOneChange(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	applied, replayed := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := f.post(nodePath(testNode, "drain"), idBody(nil), map[string]string{"Idempotency-Key": "race-key"})
			m := decode(t, rec)
			op := asMap(m["operation"])
			mu.Lock()
			defer mu.Unlock()
			if rec.Code != 200 {
				t.Errorf("status %d: %s", rec.Code, rec.Body.String())
				return
			}
			if op["replayed"] == true {
				replayed++
			} else {
				applied++
			}
		}()
	}
	wg.Wait()
	if applied != 1 || replayed != 7 || f.auditCount() != 1 {
		t.Fatalf("applied=%d replayed=%d rows=%d, want 1, 7 and 1", applied, replayed, f.auditCount())
	}
}

func TestPanicBecomesACleanEnvelope(t *testing.T) {
	f := newFixture(t)
	op, err := New(Deps{Store: panicStore{f.ops}, Live: f.live, Keys: []KeyHash{HashKey(f.key)}})
	if err != nil {
		t.Fatal(err)
	}
	h := mount(op, baseConfig(), f.live)
	r := httptest.NewRequest(http.MethodGet, "/v1/admin/nodes", nil)
	r.Header.Set("Authorization", "Bearer "+f.key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantError(t, w, 500, codeInternalError, "")
	if strings.Contains(w.Body.String(), "boom") {
		t.Fatal("the panic value reached the answer")
	}
}

type panicStore struct{ *store.MemOperator }

func (panicStore) OperatorNodes(context.Context) ([]store.OperatorNodeRow, error) { panic("boom") }
