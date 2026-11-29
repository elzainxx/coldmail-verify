package store

// operator_contract_test.go — ONE suite, run against both OperatorStores (the in-memory one here and on the runner, the Postgres one on the runner only, operator_pg_test.go): what a
// change does, what a refusal leaves behind (nothing), what a replay returns. If the in-memory store the operator API's unit tests run on ever drifted from Postgres, this suite is
// where the runner would show it. NOT in this suite: what only a real database can prove (the transaction's atomicity, the append-only triggers and grants, contention on a key), which
// operator_pg_test.go proves with a superuser read-back that does not trust the store.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type operatorEnv struct {
	st  Store
	ops OperatorStore
	// auditRows counts the rows of the audit table as read by something other than the store under test.
	auditRows func() int
}

func opReq(t *testing.T, action OperatorAction, target string) OperatorRequest {
	t.Helper()
	at := time.Now().UTC()
	return OperatorRequest{
		Action: action, Target: target, RequestedBy: "A. Operator", RequestedByID: mustV7(t, at), Reason: "contract test", RequestID: mustV7(t, at), KeyID: "0a1b2c3d",
	}
}

func opNodeRender(r OperatorNodeRow) (json.RawMessage, error) {
	return json.Marshal(map[string]any{"node": map[string]any{"id": r.ID, "drained": !r.Enabled, "hold": r.Operator.QuarantineHold, "cap": r.Operator.WarmupCapOverride}})
}

func opSeedNode(t *testing.T, env operatorEnv, id string) {
	t.Helper()
	ctx := context.Background()
	if err := env.st.UpsertNodeState(ctx, id, "http://"+id+".invalid:8080", "active", true); err != nil {
		t.Fatalf("seed node %s: %v", id, err)
	}
	if err := env.st.AppendNodeAudit(ctx, NodeAuditRow{ID: mustV7(t, time.Now()), NodeID: id, AuditedAt: time.Now().UTC(), AuditStatus: "green", Warnings: map[string]any{}, CurrentHostIP: "203.0.113.9"}); err != nil {
		t.Fatalf("seed audit %s: %v", id, err)
	}
}

func opHealth(t *testing.T, env operatorEnv, id string) NodeHealth {
	t.Helper()
	h, ok, err := env.st.GetNodeHealth(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("GetNodeHealth(%s): ok=%v err=%v", id, ok, err)
	}
	return h
}

func opPlan(check func(map[string]json.RawMessage) error) ConfigPlan {
	return ConfigPlan{
		Check: check,
		Describe: func(before, after *ConfigOverrideRow) (json.RawMessage, json.RawMessage, json.RawMessage) {
			st := func(r *ConfigOverrideRow) json.RawMessage {
				if r == nil {
					return json.RawMessage(`{"source":"env"}`)
				}
				b, _ := json.Marshal(map[string]any{"source": "override", "value": r.Value, "audit_id": r.AuditID})
				return b
			}
			resp, _ := json.Marshal(map[string]any{"config": json.RawMessage(st(after))})
			return st(before), st(after), resp
		},
	}
}

func runOperatorContract(t *testing.T, mk func(t *testing.T) operatorEnv) {
	ctx := context.Background()

	t.Run("a node action changes what it says and one audit row is written", func(t *testing.T) {
		env := mk(t)
		opSeedNode(t, env, "n1")
		opSeedNode(t, env, "n2")
		before := opHealth(t, env, "n1")

		res, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeDrain, "n1"), opNodeRender)
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
		if res.Op.Outcome != OperatorOutcomeApplied || res.Op.Replayed || res.Op.ID == "" || res.Op.At.IsZero() || res.Op.Action != OpNodeDrain {
			t.Fatalf("operation: %+v", res.Op)
		}
		var resp map[string]map[string]any
		if err := json.Unmarshal(res.Response, &resp); err != nil || resp["node"]["drained"] != true {
			t.Fatalf("the response is rendered from the node AFTER the change: %s (%v)", res.Response, err)
		}
		h := opHealth(t, env, "n1")
		if !h.Drained || opHealth(t, env, "n2").Drained {
			t.Fatalf("exactly n1 is drained: %+v", h)
		}
		// ONLY that: everything else the router reads is as it was.
		h.Drained = false
		if !opSameHealth(h, before) {
			t.Fatalf("a drain changed more than the drain:\n%+v\n%+v", h, before)
		}
		if env.auditRows() != 1 {
			t.Fatalf("one change, one row: %d", env.auditRows())
		}
		rows, _, err := env.ops.OperatorAuditList(ctx, OperatorAuditFilter{})
		if err != nil || len(rows) != 1 || rows[0].ID != res.Op.ID || rows[0].Action != OpNodeDrain || rows[0].Target != "n1" || rows[0].Reason != "contract test" || rows[0].OperatorKeyID != "0a1b2c3d" {
			t.Fatalf("audit list: %+v err=%v", rows, err)
		}
		if opJSONField(t, rows[0].Before, "drained") != false || opJSONField(t, rows[0].After, "drained") != true {
			t.Fatalf("before/after: %s %s", rows[0].Before, rows[0].After)
		}

		// quarantine / cap / reaudit each move their own flag and nothing else
		for _, c := range []struct {
			act   OperatorAction
			setup func(*OperatorRequest)
			check func(NodeHealth) bool
		}{
			{OpNodeQuarantine, nil, func(h NodeHealth) bool { return h.OperatorQuarantined }},
			{OpNodeWarmupCapSet, func(r *OperatorRequest) { r.WarmupCap = 77 }, func(h NodeHealth) bool { return h.WarmupCapOverride == 77 }},
			{OpNodeReaudit, nil, func(h NodeHealth) bool { return !h.AuditRequestedAt.IsZero() }},
		} {
			r := opReq(t, c.act, "n2")
			if c.setup != nil {
				c.setup(&r)
			}
			if _, err := env.ops.ApplyNodeOperation(ctx, r, opNodeRender); err != nil {
				t.Fatalf("%s: %v", c.act, err)
			}
			if !c.check(opHealth(t, env, "n2")) {
				t.Fatalf("%s did not take effect: %+v", c.act, opHealth(t, env, "n2"))
			}
		}
		if h := opHealth(t, env, "n2"); h.Drained {
			t.Fatal("an action moved a flag it does not own")
		}
		if env.auditRows() != 4 {
			t.Fatalf("four changes, four rows: %d", env.auditRows())
		}
		// the node view carries the same facts
		row, ok, err := env.ops.OperatorNode(ctx, "n2")
		if err != nil || !ok || !row.Operator.QuarantineHold || row.Operator.WarmupCapOverride != 77 || row.Operator.QuarantineBy != "A. Operator" || row.Operator.QuarantineReason != "contract test" {
			t.Fatalf("OperatorNode: %+v ok=%v err=%v", row.Operator, ok, err)
		}
		all, err := env.ops.OperatorNodes(ctx)
		if err != nil || len(all) != 2 || all[0].ID != "n1" || all[1].ID != "n2" {
			t.Fatalf("OperatorNodes: %v %v", all, err)
		}
	})

	t.Run("a refusal writes nothing and changes nothing", func(t *testing.T) {
		env := mk(t)
		opSeedNode(t, env, "n1")
		if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeDrain, "n1"), opNodeRender); err != nil {
			t.Fatal(err)
		}
		base := env.auditRows()
		var conflict *OperatorConflict
		for _, c := range []struct {
			act  OperatorAction
			want ConflictKind
		}{
			{OpNodeDrain, ConflictAlreadyDrained}, {OpNodeQuarantine, ""}, // (the second is a control below)
		} {
			if c.want == "" {
				continue
			}
			_, err := env.ops.ApplyNodeOperation(ctx, opReq(t, c.act, "n1"), opNodeRender)
			if !errors.As(err, &conflict) || conflict.Kind != c.want {
				t.Fatalf("%s: err = %v, want conflict %s", c.act, err, c.want)
			}
		}
		for act, want := range map[OperatorAction]ConflictKind{OpNodeUnquarantine: ConflictNotQuarantined, OpNodeWarmupCapClear: ConflictNoCapOverride} {
			_, err := env.ops.ApplyNodeOperation(ctx, opReq(t, act, "n1"), opNodeRender)
			if !errors.As(err, &conflict) || conflict.Kind != want {
				t.Fatalf("%s: err = %v, want conflict %s", act, err, want)
			}
		}
		if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeUndrain, "n1"), opNodeRender); err != nil { // CONTROL: undrain is legal from drained
			t.Fatalf("control: %v", err)
		}
		if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeUndrain, "n1"), opNodeRender); !errors.As(err, &conflict) || conflict.Kind != ConflictNotDrained {
			t.Fatalf("a second undrain: %v", err)
		}
		if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeDrain, "ghost"), opNodeRender); !errors.Is(err, ErrOperatorNodeUnknown) {
			t.Fatalf("an unknown node: %v", err)
		}
		if env.auditRows() != base+1 {
			t.Fatalf("only the control's undrain may have added a row: %d -> %d", base, env.auditRows())
		}
		// A health quarantine is not the operator's: unquarantine says so.
		if err := env.st.SetNodeStatus(ctx, "n1", "quarantined"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeUnquarantine, "n1"), opNodeRender); !errors.As(err, &conflict) || conflict.Kind != ConflictHealthQuarantine {
			t.Fatalf("unquarantine of a health quarantine: %v", err)
		}
		// A render that fails leaves nothing behind (the response is built inside the unit of work).
		boom := errors.New("render failed")
		rows := env.auditRows()
		if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeDrain, "n1"), func(OperatorNodeRow) (json.RawMessage, error) { return nil, boom }); !errors.Is(err, boom) {
			t.Fatalf("render error: %v", err)
		}
		if opHealth(t, env, "n1").Drained || env.auditRows() != rows {
			t.Fatal("a failed render left the drain or a row behind")
		}
	})

	t.Run("a warm-up cap set twice is unchanged and writes nothing", func(t *testing.T) {
		env := mk(t)
		opSeedNode(t, env, "n1")
		r := opReq(t, OpNodeWarmupCapSet, "n1")
		r.WarmupCap = 40
		if _, err := env.ops.ApplyNodeOperation(ctx, r, opNodeRender); err != nil {
			t.Fatal(err)
		}
		rows := env.auditRows()
		res, err := env.ops.ApplyNodeOperation(ctx, r, opNodeRender)
		if err != nil || res.Op.Outcome != OperatorOutcomeUnchanged || res.Op.ID != "" || len(res.Response) == 0 {
			t.Fatalf("same cap again: %+v err=%v", res.Op, err)
		}
		if env.auditRows() != rows {
			t.Fatal("an unchanged request wrote a row")
		}
		r.WarmupCap = 41
		if _, err := env.ops.ApplyNodeOperation(ctx, r, opNodeRender); err != nil || opHealth(t, env, "n1").WarmupCapOverride != 41 {
			t.Fatalf("another cap is a change: %v %+v", err, opHealth(t, env, "n1"))
		}
	})

	t.Run("an idempotency key replays the first answer and reuse is refused", func(t *testing.T) {
		env := mk(t)
		opSeedNode(t, env, "n1")
		opSeedNode(t, env, "n2")
		first := opReq(t, OpNodeDrain, "n1")
		first.IdemKey, first.Fingerprint = "key-1", []byte(strings.Repeat("f", 32))
		a, err := env.ops.ApplyNodeOperation(ctx, first, opNodeRender)
		if err != nil {
			t.Fatal(err)
		}
		// the state moves on, then the same key and request come again
		if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeUndrain, "n1"), opNodeRender); err != nil {
			t.Fatal(err)
		}
		rows := env.auditRows()
		again := first
		again.RequestID = mustV7(t, time.Now()) // a retry is another HTTP request
		b, err := env.ops.ApplyNodeOperation(ctx, again, opNodeRender)
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
		if !b.Op.Replayed || b.Op.ID != a.Op.ID || !b.Op.At.Equal(a.Op.At) || b.Op.Action != a.Op.Action || b.Op.Target != a.Op.Target || b.Op.Outcome != OperatorOutcomeApplied {
			t.Fatalf("a replay returns the first operation:\n%+v\n%+v", a.Op, b.Op)
		}
		if !operatorJSONEqual(a.Response, b.Response) || !operatorJSONEqual(a.Op.Before, b.Op.Before) || !operatorJSONEqual(a.Op.After, b.Op.After) {
			t.Fatalf("a replay returns the first response and states:\n%s\n%s", a.Response, b.Response)
		}
		if env.auditRows() != rows || opHealth(t, env, "n1").Drained {
			t.Fatal("a replay wrote a row or re-applied the drain")
		}
		// the same key for another request: refused, nothing changes
		for name, mut := range map[string]func(*OperatorRequest){
			"another node":        func(r *OperatorRequest) { r.Target = "n2" },
			"another action":      func(r *OperatorRequest) { r.Action = OpNodeQuarantine },
			"another fingerprint": func(r *OperatorRequest) { r.Fingerprint = []byte(strings.Repeat("g", 32)) },
		} {
			r := first
			mut(&r)
			if _, err := env.ops.ApplyNodeOperation(ctx, r, opNodeRender); !errors.Is(err, ErrOperatorKeyReused) {
				t.Fatalf("%s: err = %v, want ErrOperatorKeyReused", name, err)
			}
		}
		if env.auditRows() != rows || opHealth(t, env, "n2").Drained || opHealth(t, env, "n2").OperatorQuarantined {
			t.Fatal("a reused key changed something")
		}
	})

	t.Run("simultaneous requests with one key make one change", func(t *testing.T) {
		env := mk(t)
		opSeedNode(t, env, "n1")
		r := opReq(t, OpNodeDrain, "n1")
		r.IdemKey, r.Fingerprint = "race-key", []byte(strings.Repeat("r", 32))
		var wg sync.WaitGroup
		var mu sync.Mutex
		applied, replayed := 0, 0
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := env.ops.ApplyNodeOperation(ctx, r, opNodeRender)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err != nil:
					t.Errorf("concurrent request: %v", err)
				case res.Op.Replayed:
					replayed++
				default:
					applied++
				}
			}()
		}
		wg.Wait()
		if applied != 1 || replayed != 7 || env.auditRows() != 1 {
			t.Fatalf("applied=%d replayed=%d rows=%d, want 1, 7 and 1", applied, replayed, env.auditRows())
		}
	})

	t.Run("a dial override is set, replaced, unchanged and cleared with its audit rows", func(t *testing.T) {
		env := mk(t)
		set := func(key, val string) OperatorRequest {
			r := opReq(t, OpConfigSet, key)
			r.ConfigValue = json.RawMessage(val)
			return r
		}
		allow := opPlan(func(map[string]json.RawMessage) error { return nil })

		res, err := env.ops.ApplyConfigOperation(ctx, set("queue_drain_batch_size", "25"), allow)
		if err != nil || res.Op.Outcome != OperatorOutcomeApplied || res.Op.ID == "" {
			t.Fatalf("set: %+v %v", res.Op, err)
		}
		rows, err := env.ops.ConfigOverrides(ctx)
		if err != nil || len(rows) != 1 || rows[0].Key != "queue_drain_batch_size" || string(rows[0].Value) != "25" || rows[0].SetBy != "A. Operator" || rows[0].AuditID != res.Op.ID || rows[0].Reason != "contract test" {
			t.Fatalf("the override row: %+v err=%v", rows, err)
		}
		if !strings.Contains(string(res.Response), res.Op.ID) {
			t.Fatalf("the stored response must carry the audit id of the override it made: %s", res.Response)
		}
		// the same value: unchanged, no row
		n := env.auditRows()
		same, err := env.ops.ApplyConfigOperation(ctx, set("queue_drain_batch_size", "25"), allow)
		if err != nil || same.Op.Outcome != OperatorOutcomeUnchanged || same.Op.ID != "" || env.auditRows() != n {
			t.Fatalf("unchanged: %+v rows %d->%d err=%v", same.Op, n, env.auditRows(), err)
		}
		// another value replaces it (still one override row)
		if _, err := env.ops.ApplyConfigOperation(ctx, set("queue_drain_batch_size", "30"), allow); err != nil {
			t.Fatal(err)
		}
		if rows, _ := env.ops.ConfigOverrides(ctx); len(rows) != 1 || string(rows[0].Value) != "30" {
			t.Fatalf("replace: %+v", rows)
		}
		// a string and a boolean-shaped dial
		if _, err := env.ops.ApplyConfigOperation(ctx, set("frontdoor_mode", `"accept_and_defer"`), allow); err != nil {
			t.Fatal(err)
		}
		if rows, _ := env.ops.ConfigOverrides(ctx); len(rows) != 2 || rows[0].Key != "frontdoor_mode" || string(rows[0].Value) != `"accept_and_defer"` {
			t.Fatalf("two overrides ordered by key: %+v", rows)
		}
		// clear, then clear again
		clr := opReq(t, OpConfigClear, "queue_drain_batch_size")
		cres, err := env.ops.ApplyConfigOperation(ctx, clr, allow)
		if err != nil || cres.Op.Outcome != OperatorOutcomeApplied {
			t.Fatalf("clear: %+v %v", cres.Op, err)
		}
		var conflict *OperatorConflict
		if _, err := env.ops.ApplyConfigOperation(ctx, opReq(t, OpConfigClear, "queue_drain_batch_size"), allow); !errors.As(err, &conflict) || conflict.Kind != ConflictNoConfigOverride {
			t.Fatalf("a second clear: %v", err)
		}
		if rows, _ := env.ops.ConfigOverrides(ctx); len(rows) != 1 || rows[0].Key != "frontdoor_mode" {
			t.Fatalf("after the clear: %+v", rows)
		}
		if env.auditRows() != 4 { // set 25, set 30, set frontdoor, clear
			t.Fatalf("four changes, four rows: %d", env.auditRows())
		}
	})

	t.Run("a refused check writes no override and no row, and sees the overrides as they will be", func(t *testing.T) {
		env := mk(t)
		allow := opPlan(func(map[string]json.RawMessage) error { return nil })
		r := opReq(t, OpConfigSet, "queue_drain_batch_size")
		r.ConfigValue = json.RawMessage("25")
		if _, err := env.ops.ApplyConfigOperation(ctx, r, allow); err != nil {
			t.Fatal(err)
		}
		refuse := errors.New("the live configuration refuses this")
		var seen map[string]json.RawMessage
		spy := opPlan(func(next map[string]json.RawMessage) error { seen = next; return refuse })
		r2 := opReq(t, OpConfigSet, "queue_max_attempts")
		r2.ConfigValue = json.RawMessage("9")
		rows := env.auditRows()
		if _, err := env.ops.ApplyConfigOperation(ctx, r2, spy); !errors.Is(err, refuse) {
			t.Fatalf("the check's refusal must come back as it is: %v", err)
		}
		if string(seen["queue_drain_batch_size"]) != "25" || string(seen["queue_max_attempts"]) != "9" || len(seen) != 2 {
			t.Fatalf("Check must see the current overrides plus the new one: %v", seen)
		}
		if env.auditRows() != rows {
			t.Fatal("a refused check wrote a row")
		}
		if got, _ := env.ops.ConfigOverrides(ctx); len(got) != 1 {
			t.Fatalf("a refused check left an override: %+v", got)
		}
		// a clear is checked against the set WITHOUT the key
		var seenClear map[string]json.RawMessage
		if _, err := env.ops.ApplyConfigOperation(ctx, opReq(t, OpConfigClear, "queue_drain_batch_size"), opPlan(func(n map[string]json.RawMessage) error { seenClear = n; return nil })); err != nil {
			t.Fatal(err)
		}
		if len(seenClear) != 0 {
			t.Fatalf("a clear must be checked against the overrides without the cleared key: %v", seenClear)
		}
	})

	t.Run("a config replay returns the first answer", func(t *testing.T) {
		env := mk(t)
		allow := opPlan(func(map[string]json.RawMessage) error { return nil })
		r := opReq(t, OpConfigSet, "queue_drain_batch_size")
		r.ConfigValue, r.IdemKey, r.Fingerprint = json.RawMessage("25"), "cfg-key", []byte(strings.Repeat("c", 32))
		a, err := env.ops.ApplyConfigOperation(ctx, r, allow)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.ops.ApplyConfigOperation(ctx, opReq(t, OpConfigClear, "queue_drain_batch_size"), allow); err != nil {
			t.Fatal(err)
		}
		rows := env.auditRows()
		b, err := env.ops.ApplyConfigOperation(ctx, r, allow)
		if err != nil || !b.Op.Replayed || b.Op.ID != a.Op.ID || !operatorJSONEqual(a.Response, b.Response) {
			t.Fatalf("replay: %+v err=%v", b.Op, err)
		}
		if got, _ := env.ops.ConfigOverrides(ctx); len(got) != 0 || env.auditRows() != rows {
			t.Fatal("a replay re-applied the override or wrote a row")
		}
		other := r
		other.ConfigValue, other.Fingerprint = json.RawMessage("26"), []byte(strings.Repeat("d", 32))
		if _, err := env.ops.ApplyConfigOperation(ctx, other, allow); !errors.Is(err, ErrOperatorKeyReused) {
			t.Fatalf("the key for another value: %v", err)
		}
	})

	t.Run("the audit list is newest first with filters and a cursor", func(t *testing.T) {
		env := mk(t)
		opSeedNode(t, env, "n1")
		opSeedNode(t, env, "n2")
		for _, c := range []struct {
			act    OperatorAction
			target string
		}{{OpNodeDrain, "n1"}, {OpNodeQuarantine, "n2"}, {OpNodeUndrain, "n1"}, {OpNodeReaudit, "n2"}, {OpNodeDrain, "n2"}} {
			if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, c.act, c.target), opNodeRender); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
		}
		all, next, err := env.ops.OperatorAuditList(ctx, OperatorAuditFilter{})
		if err != nil || len(all) != 5 || next != "" || all[0].Action != OpNodeDrain || all[0].Target != "n2" || all[4].Action != OpNodeDrain || all[4].Target != "n1" {
			t.Fatalf("newest first: %+v next=%q err=%v", opActionsOf(all), next, err)
		}
		byTarget, _, _ := env.ops.OperatorAuditList(ctx, OperatorAuditFilter{Target: "n1"})
		byAction, _, _ := env.ops.OperatorAuditList(ctx, OperatorAuditFilter{Action: OpNodeDrain})
		if len(byTarget) != 2 || len(byAction) != 2 {
			t.Fatalf("filters: %d %d", len(byTarget), len(byAction))
		}
		var got []string
		cursor := ""
		for pages := 0; pages < 10; pages++ {
			page, nxt, err := env.ops.OperatorAuditList(ctx, OperatorAuditFilter{Limit: 2, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range page {
				got = append(got, r.ID)
			}
			if nxt == "" {
				break
			}
			cursor = nxt
		}
		if len(got) != 5 {
			t.Fatalf("paging by 2 must walk all 5 rows once: %v", got)
		}
		seen := map[string]bool{}
		for i, id := range got {
			if seen[id] || id != all[i].ID {
				t.Fatalf("paging must reproduce the order without a repeat: %v vs %v", got, opIDs(all))
			}
			seen[id] = true
		}
		if _, _, err := env.ops.OperatorAuditList(ctx, OperatorAuditFilter{Cursor: "garbage"}); !errors.Is(err, ErrBadOperatorCursor) {
			t.Fatalf("a bad cursor: %v", err)
		}
	})
}

func opActionsOf(rows []OperatorAuditRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, string(r.Action)+"@"+r.Target)
	}
	return out
}

func opIDs(rows []OperatorAuditRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// ---- the in-memory store runs the suite here ----------------------------------------------------------------------------------------------------------------------------

func TestMemOperator_Contract(t *testing.T) {
	runOperatorContract(t, func(t *testing.T) operatorEnv {
		mem := NewMem(nil)
		ops := NewMemOperator(mem)
		return operatorEnv{st: mem, ops: ops, auditRows: func() int { return len(ops.Audit()) }}
	})
}

// TestApplyNodeAction_Rules pins the pure rules both stores share, one case per action, so a change to them is a visible edit of this table.
func TestApplyNodeAction_Rules(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	req := func(a OperatorAction) OperatorRequest {
		return OperatorRequest{Action: a, Reason: "r", RequestedBy: "who", WarmupCap: 10}
	}
	enabled := nodeFacts{Enabled: true, Status: "active"}
	drained := nodeFacts{Enabled: false, Status: "active", State: NodeOperatorState{DrainedReason: "x", DrainedBy: "y", DrainedAt: now}}
	held := nodeFacts{Enabled: true, Status: "active", State: NodeOperatorState{QuarantineHold: true, QuarantineReason: "x", QuarantineBy: "y", QuarantineAt: now}}
	capped := nodeFacts{Enabled: true, Status: "active", State: NodeOperatorState{WarmupCapOverride: 10}}
	for _, c := range []struct {
		name  string
		facts nodeFacts
		act   OperatorAction
		check func(nodeChange) bool
		kind  ConflictKind
	}{
		{"drain", enabled, OpNodeDrain, func(c nodeChange) bool {
			return !c.Enabled && c.State.DrainedReason == "r" && c.State.DrainedBy == "who"
		}, ""},
		{"drain twice", drained, OpNodeDrain, nil, ConflictAlreadyDrained},
		{"undrain", drained, OpNodeUndrain, func(c nodeChange) bool { return c.Enabled && c.State.DrainedReason == "" && c.State.DrainedAt.IsZero() }, ""},
		{"undrain of a node not drained", enabled, OpNodeUndrain, nil, ConflictNotDrained},
		{"quarantine", enabled, OpNodeQuarantine, func(c nodeChange) bool { return c.State.QuarantineHold && c.State.QuarantineReason == "r" && c.Enabled }, ""},
		{"quarantine twice", held, OpNodeQuarantine, nil, ConflictAlreadyQuarantined},
		{"unquarantine", held, OpNodeUnquarantine, func(c nodeChange) bool { return !c.State.QuarantineHold && c.State.QuarantineReason == "" }, ""},
		{"unquarantine with no hold", enabled, OpNodeUnquarantine, nil, ConflictNotQuarantined},
		{"unquarantine of a health quarantine", nodeFacts{Enabled: true, Status: "quarantined"}, OpNodeUnquarantine, nil, ConflictHealthQuarantine},
		{"unquarantine of a recovering node", nodeFacts{Enabled: true, Status: "recovering"}, OpNodeUnquarantine, nil, ConflictHealthQuarantine},
		{"reaudit", enabled, OpNodeReaudit, func(c nodeChange) bool { return c.State.AuditRequestedAt.Equal(now) }, ""},
		{"cap set", enabled, OpNodeWarmupCapSet, func(c nodeChange) bool { return c.State.WarmupCapOverride == 10 }, ""},
		{"cap set to the same value", capped, OpNodeWarmupCapSet, func(c nodeChange) bool { return c.Unchanged }, ""},
		{"cap clear", capped, OpNodeWarmupCapClear, func(c nodeChange) bool { return c.State.WarmupCapOverride == 0 }, ""},
		{"cap clear with none", enabled, OpNodeWarmupCapClear, nil, ConflictNoCapOverride},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := applyNodeAction(c.facts, req(c.act), now)
			if c.kind != "" {
				if got.Conflict == nil || got.Conflict.Kind != c.kind {
					t.Fatalf("want conflict %s, got %+v", c.kind, got.Conflict)
				}
				return
			}
			if got.Conflict != nil || !c.check(got) {
				t.Fatalf("rule result: %+v", got)
			}
		})
	}
}

// jsonField reads one member of a JSON object (a jsonb column's text is normalised by Postgres, so a test compares decoded values, never text).
func opJSONField(t *testing.T, raw json.RawMessage, key string) any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not a JSON object: %s (%v)", raw, err)
	}
	return m[key]
}

// sameHealth compares two NodeHealth values field by field, times with Equal (a time.Time read from two queries is the same instant, not necessarily the same struct).
func opSameHealth(a, b NodeHealth) bool {
	return a.NodeID == b.NodeID && a.Status == b.Status && a.AuditStatus == b.AuditStatus && a.LastAuditAt.Equal(b.LastAuditAt) && a.Port25Open == b.Port25Open &&
		a.LastAuditHostIP == b.LastAuditHostIP && a.PromotedByAuditID == b.PromotedByAuditID && a.Drained == b.Drained && a.OperatorQuarantined == b.OperatorQuarantined &&
		a.WarmupCapOverride == b.WarmupCapOverride && a.AuditRequestedAt.Equal(b.AuditRequestedAt)
}
