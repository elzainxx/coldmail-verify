package store

// mem_operator.go — the in-memory OperatorStore: the same contract as the Postgres one (operator_pg.go), over a MemStore's nodes. It exists so the operator API's handlers, the router
// and the orchestrator are tested without a database; the contract suite (operator_contract_test.go) runs against both, and the real database's own behaviour (the transaction, the
// triggers, the grants) is proved by the Postgres tests that run on the runner. It is NOT a Postgres emulator.

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"time"

	"github.com/coldmail-verify/control-plane/internal/idgen"
)

// MemOperator is a race-safe in-memory OperatorStore. It shares its MemStore's lock: one mutex orders the node reads of the router and the writes of the operator.
type MemOperator struct {
	m         *MemStore
	states    map[string]NodeOperatorState
	overrides map[string]ConfigOverrideRow
	audit     []OperatorAuditRow
}

// NewMemOperator builds the operator store over m's nodes.
func NewMemOperator(m *MemStore) *MemOperator {
	return &MemOperator{m: m, states: map[string]NodeOperatorState{}, overrides: map[string]ConfigOverrideRow{}}
}

var _ OperatorStore = (*MemOperator)(nil)

// Audit returns a copy of the audit rows in order (tests read it: append-only means it only ever grows, and no method here edits a row).
func (o *MemOperator) Audit() []OperatorAuditRow {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	out := make([]OperatorAuditRow, len(o.audit))
	copy(out, o.audit)
	return out
}

func (o *MemOperator) now() time.Time { return o.m.now().UTC() }

// nodeRowLocked builds the API's view of a node. Caller holds the lock.
func (o *MemOperator) nodeRowLocked(id string) (OperatorNodeRow, bool) {
	if _, ok := o.m.registered[id]; !ok {
		return OperatorNodeRow{}, false
	}
	h := o.m.health[id]
	st := o.states[id]
	r := OperatorNodeRow{
		ID: id, Status: h.Status, Enabled: !h.Drained, Port25Open: h.Port25Open, Promoted: h.PromotedByAuditID != "",
		AuditStatus: h.AuditStatus, LastAuditAt: h.LastAuditAt, LastAuditHostIP: h.LastAuditHostIP,
		Operator: st, OperatorKnownRow: o.hasState(id),
	}
	r.LastAuditFailed = []string{}
	for i := len(o.m.NodeAudits) - 1; i >= 0; i-- {
		if a := o.m.NodeAudits[i]; a.NodeID == id {
			r.LastAuditRecord = a.AuditedAt
			r.LastAuditFailed = failedWords(a.Warnings)
			break
		}
	}
	var newest time.Time
	for key, w := range o.m.warmup {
		if len(key) > len(id) && key[:len(id)] == id && key[len(id)] == 0 && w.windowStart.After(newest) {
			newest = w.windowStart
			r.HasWarmup, r.WarmupWindow, r.WarmupCount, r.WarmupCap = true, w.windowStart, w.count, w.cap
		}
	}
	return r, true
}

func (o *MemOperator) hasState(id string) bool { _, ok := o.states[id]; return ok }

// syncHealthLocked copies the four fields the router reads into the node's health row (what Postgres does by the router's join).
func (o *MemOperator) syncHealthLocked(id string, enabled bool, st NodeOperatorState) {
	h := o.m.health[id]
	h.NodeID = id
	h.Drained = !enabled
	h.OperatorQuarantined = st.QuarantineHold
	h.WarmupCapOverride = st.WarmupCapOverride
	h.AuditRequestedAt = st.AuditRequestedAt
	o.m.health[id] = h
}

// OperatorNodes: see OperatorStore.
func (o *MemOperator) OperatorNodes(context.Context) ([]OperatorNodeRow, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	ids := make([]string, 0, len(o.m.registered))
	for id := range o.m.registered {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]OperatorNodeRow, 0, len(ids))
	for _, id := range ids {
		r, _ := o.nodeRowLocked(id)
		out = append(out, r)
	}
	return out, nil
}

// OperatorNode: see OperatorStore.
func (o *MemOperator) OperatorNode(_ context.Context, id string) (OperatorNodeRow, bool, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	r, ok := o.nodeRowLocked(id)
	return r, ok, nil
}

// ConfigOverrides: see OperatorStore.
func (o *MemOperator) ConfigOverrides(context.Context) ([]ConfigOverrideRow, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	out := make([]ConfigOverrideRow, 0, len(o.overrides))
	for _, r := range o.overrides {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// replayLocked finds the audit row of an idempotency key and judges the request against it.
func (o *MemOperator) replayLocked(req OperatorRequest) (OperatorResult, bool, error) {
	if req.IdemKey == "" {
		return OperatorResult{}, false, nil
	}
	for _, a := range o.audit {
		if a.IdemKey != req.IdemKey {
			continue
		}
		if !bytes.Equal(a.fingerprint, req.Fingerprint) || a.Action != req.Action || a.Target != req.Target { // the key names ONE request: its digest, its action and its target
			return OperatorResult{}, false, ErrOperatorKeyReused
		}
		return OperatorResult{
			Op:       OperatorOp{ID: a.ID, Action: a.Action, Target: a.Target, At: a.At, Outcome: a.Outcome, Replayed: true, Before: a.Before, After: a.After},
			Response: a.response,
		}, true, nil
	}
	return OperatorResult{}, false, nil
}

func (o *MemOperator) appendAuditLocked(req OperatorRequest, id string, before, after, response json.RawMessage) OperatorOp {
	now := o.now()
	row := OperatorAuditRow{
		ID: id, At: now, Action: req.Action, Target: req.Target, RequestedBy: req.RequestedBy, RequestedByID: req.RequestedByID, Reason: req.Reason,
		RequestID: req.RequestID, IdemKey: req.IdemKey, OperatorKeyID: req.KeyID, Outcome: OperatorOutcomeApplied, Before: before, After: after,
		response: response, fingerprint: req.Fingerprint, hasFingerprint: req.IdemKey != "",
	}
	o.audit = append(o.audit, row)
	return OperatorOp{ID: id, Action: req.Action, Target: req.Target, At: now, Outcome: OperatorOutcomeApplied, Before: before, After: after}
}

// ApplyNodeOperation: see OperatorStore.
func (o *MemOperator) ApplyNodeOperation(_ context.Context, req OperatorRequest, render func(OperatorNodeRow) (json.RawMessage, error)) (OperatorResult, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	if res, found, err := o.replayLocked(req); err != nil || found {
		return res, err
	}
	row, ok := o.nodeRowLocked(req.Target)
	if !ok {
		return OperatorResult{}, ErrOperatorNodeUnknown
	}
	now := o.now()
	ch := applyNodeAction(nodeFacts{Enabled: row.Enabled, Status: row.Status, State: row.Operator}, req, now)
	if ch.Conflict != nil {
		return OperatorResult{}, ch.Conflict
	}
	if ch.Unchanged {
		resp, err := render(row)
		if err != nil {
			return OperatorResult{}, err
		}
		return OperatorResult{Op: OperatorOp{Action: req.Action, Target: req.Target, Outcome: OperatorOutcomeUnchanged,
			Before: nodeSnapshot(row.Enabled, row.Operator), After: nodeSnapshot(row.Enabled, row.Operator)}, Response: resp}, nil
	}
	before, after := nodeSnapshot(row.Enabled, row.Operator), nodeSnapshot(ch.Enabled, ch.State)
	// Build everything that can fail BEFORE the state is touched, so a failure leaves nothing half done (Postgres rolls back; here we order the steps).
	next := row
	next.Enabled, next.Operator, next.OperatorKnownRow = ch.Enabled, ch.State, true
	resp, err := render(next)
	if err != nil {
		return OperatorResult{}, err
	}
	id, err := idgen.NewV7String(now)
	if err != nil {
		return OperatorResult{}, err
	}
	op := o.appendAuditLocked(req, id, before, after, resp)
	o.states[req.Target] = ch.State
	o.syncHealthLocked(req.Target, ch.Enabled, ch.State)
	return OperatorResult{Op: op, Response: resp}, nil
}

// ApplyConfigOperation: see OperatorStore.
func (o *MemOperator) ApplyConfigOperation(_ context.Context, req OperatorRequest, plan ConfigPlan) (OperatorResult, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	if res, found, err := o.replayLocked(req); err != nil || found {
		return res, err
	}
	cur, had := o.overrides[req.Target]
	var before *ConfigOverrideRow
	if had {
		c := cur
		before = &c
	}
	var after *ConfigOverrideRow
	switch req.Action {
	case OpConfigSet:
		if had && operatorJSONEqual(cur.Value, req.ConfigValue) {
			bef, aft, resp := plan.Describe(before, before)
			return OperatorResult{Op: OperatorOp{Action: req.Action, Target: req.Target, Outcome: OperatorOutcomeUnchanged, Before: bef, After: aft}, Response: resp}, nil
		}
		after = &ConfigOverrideRow{Key: req.Target, Value: req.ConfigValue, SetBy: req.RequestedBy, SetByID: req.RequestedByID, SetAt: o.now(), Reason: req.Reason}
	case OpConfigClear:
		if !had {
			return OperatorResult{}, &OperatorConflict{Kind: ConflictNoConfigOverride}
		}
	default:
		return OperatorResult{}, &OperatorConflict{Kind: "unknown_action"}
	}
	next := make(map[string]json.RawMessage, len(o.overrides)+1)
	for k, v := range o.overrides {
		next[k] = v.Value
	}
	if after != nil {
		next[req.Target] = after.Value
	} else {
		delete(next, req.Target)
	}
	if plan.Check != nil {
		if err := plan.Check(next); err != nil {
			return OperatorResult{}, err
		}
	}
	id, err := idgen.NewV7String(o.now())
	if err != nil {
		return OperatorResult{}, err
	}
	if after != nil {
		after.AuditID = id // the stored response names the audit row that made the override
	}
	bef, aft, resp := plan.Describe(before, after)
	op := o.appendAuditLocked(req, id, bef, aft, resp)
	if after != nil {

		o.overrides[req.Target] = *after
	} else {
		delete(o.overrides, req.Target)
	}
	return OperatorResult{Op: op, Response: resp}, nil
}

// OperatorAuditList: see OperatorStore. Newest first; the cursor is the position of the last row returned.
func (o *MemOperator) OperatorAuditList(_ context.Context, f OperatorAuditFilter) ([]OperatorAuditRow, string, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	start := len(o.audit)
	if f.Cursor != "" {
		at, id, err := parseAuditCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		start = -1
		for i, a := range o.audit {
			if a.ID == id && a.At.Equal(at) {
				start = i
			}
		}
		if start < 0 {
			return nil, "", ErrBadOperatorCursor
		}
	}
	var out []OperatorAuditRow
	next := ""
	for i := start - 1; i >= 0; i-- {
		a := o.audit[i]
		if (f.Action != "" && a.Action != f.Action) || (f.Target != "" && a.Target != f.Target) {
			continue
		}
		if len(out) == limit {
			last := out[len(out)-1]
			next = auditCursor(last.At, last.ID)
			break
		}
		out = append(out, a)
	}
	return out, next, nil
}

func operatorJSONEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}
