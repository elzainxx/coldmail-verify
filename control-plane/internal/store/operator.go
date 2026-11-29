package store

// operator.go — what the operator API (internal/operator, Docs/operator-api.md, ADR-0026) asks of the database: the types, the error vocabulary, the ONE statement of the node rules
// (applyNodeAction: shared by the Postgres store and the in-memory one, so the two cannot drift) and the OperatorStore interface.
//
// EVERY WRITE IS ONE TRANSACTION: the change and its verify.operator_audit row commit together or not at all, and a request that is refused (unknown node, a state it cannot move
// from, a value the live configuration rejects) writes nothing. An Idempotency-Key is judged INSIDE that transaction under a lock on the key, so two simultaneous requests with one
// key produce one change, and a replay returns the first response stored with the audit row.

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// OperatorAction is the closed list of changes the API makes; it is the `action` column's CHECK and `operation.action` in the answers.
type OperatorAction string

const (
	OpNodeDrain          OperatorAction = "node.drain"
	OpNodeUndrain        OperatorAction = "node.undrain"
	OpNodeQuarantine     OperatorAction = "node.quarantine"
	OpNodeUnquarantine   OperatorAction = "node.unquarantine"
	OpNodeReaudit        OperatorAction = "node.reaudit"
	OpNodeWarmupCapSet   OperatorAction = "node.warmup_cap.set"
	OpNodeWarmupCapClear OperatorAction = "node.warmup_cap.clear"
	OpConfigSet          OperatorAction = "config.set"
	OpConfigClear        OperatorAction = "config.clear"
)

// OperatorActions lists them (tests and the document compare against it).
func OperatorActions() []OperatorAction {
	return []OperatorAction{OpNodeDrain, OpNodeUndrain, OpNodeQuarantine, OpNodeUnquarantine, OpNodeReaudit, OpNodeWarmupCapSet, OpNodeWarmupCapClear, OpConfigSet, OpConfigClear}
}

// OperatorOutcomeApplied is the only outcome a stored row carries; OperatorOutcomeUnchanged is the answer to a request that changed nothing and so wrote nothing.
const (
	OperatorOutcomeApplied   = "applied"
	OperatorOutcomeUnchanged = "unchanged"
)

// OperatorRequest is one change. The identification fields are what the caller asserted; KeyID is the first 8 hex characters of the operator key hash that authenticated the request.
type OperatorRequest struct {
	Action        OperatorAction
	Target        string // a node id, or a dial key
	RequestedBy   string
	RequestedByID string
	Reason        string
	RequestID     string // the request's UUIDv7
	KeyID         string
	IdemKey       string // "" when the request carried no Idempotency-Key
	Fingerprint   []byte // sha256 of the canonical request; set iff IdemKey is
	WarmupCap     int    // OpNodeWarmupCapSet: the new cap
	ConfigValue   json.RawMessage
}

// OperatorOp is the operation block of an answer.
type OperatorOp struct {
	ID       string // the audit row's id; "" when nothing changed
	Action   OperatorAction
	Target   string
	At       time.Time // zero when nothing changed
	Outcome  string
	Replayed bool
	Before   json.RawMessage
	After    json.RawMessage
}

// OperatorResult is what a write returns. Response is the resource part of the body ({"node": ...} or {"config": ...}); for a replay it is the stored first response.
type OperatorResult struct {
	Op       OperatorOp
	Response json.RawMessage
}

// The errors of a write. A conflict is a state the move cannot start from (422 in the API); nothing was written.
var (
	// ErrOperatorNodeUnknown: the node has no row in verify.nodes (a configured node that was never registered cannot be acted on).
	ErrOperatorNodeUnknown = errors.New("store: operator: unknown node")
	// ErrOperatorKeyReused: the Idempotency-Key already recorded a different request.
	ErrOperatorKeyReused = errors.New("store: operator: idempotency key reused for another request")
)

// OperatorConflict says why a move cannot be made from the current state. Kind is a closed word; the API maps it to the field and the sentence.
type OperatorConflict struct{ Kind ConflictKind }

// ConflictKind is the closed set of operator conflicts.
type ConflictKind string

const (
	ConflictAlreadyDrained     ConflictKind = "already_drained"
	ConflictNotDrained         ConflictKind = "not_drained"
	ConflictAlreadyQuarantined ConflictKind = "already_quarantined"
	ConflictNotQuarantined     ConflictKind = "not_quarantined"
	ConflictHealthQuarantine   ConflictKind = "health_quarantine"
	ConflictNoCapOverride      ConflictKind = "no_cap_override"
	ConflictNoConfigOverride   ConflictKind = "no_config_override"
)

func (e *OperatorConflict) Error() string { return "store: operator: conflict: " + string(e.Kind) }

// NodeOperatorState is what verify.node_operator_state holds for one node (zero = nobody acted on it).
type NodeOperatorState struct {
	DrainedReason     string
	DrainedAt         time.Time
	DrainedBy         string
	QuarantineHold    bool
	QuarantineReason  string
	QuarantineAt      time.Time
	QuarantineBy      string
	WarmupCapOverride int // 0 = none
	AuditRequestedAt  time.Time
	UpdatedAt         time.Time
}

// OperatorNodeRow is the database's view of one node for the API: the node row, its latest audit, its newest warm-up window and the operator state. It carries LastAuditHostIP for the
// eligibility judgement; the API never returns it.
type OperatorNodeRow struct {
	ID               string
	Label            string
	Status           string
	Enabled          bool // verify.nodes.enabled: false = drained
	Port25Open       bool
	CreatedAt        time.Time
	RegisteredAt     time.Time // zero = never registered by this code
	Promoted         bool
	AuditStatus      string    // "green" | "red" | "" (never audited)
	LastAuditAt      time.Time // nodes.last_audit_at (the audit's own clock)
	LastAuditRecord  time.Time // the database time the latest audit row was recorded; zero = none
	LastAuditHostIP  string
	LastAuditFailed  []string // closed words: dns, ptr, resolver, probe_guard, other
	HasWarmup        bool
	WarmupWindow     time.Time
	WarmupCount      int
	WarmupCap        int
	Operator         NodeOperatorState
	OperatorKnownRow bool // a node_operator_state row exists
}

// ConfigOverrideRow is one row of verify.config_overrides.
type ConfigOverrideRow struct {
	Key     string
	Value   json.RawMessage // canonical JSON
	SetBy   string
	SetByID string
	SetAt   time.Time
	Reason  string
	AuditID string
}

// OperatorAuditRow is one row of verify.operator_audit as the list shows it.
type OperatorAuditRow struct {
	ID             string
	At             time.Time
	Action         OperatorAction
	Target         string
	RequestedBy    string
	RequestedByID  string
	Reason         string
	RequestID      string
	IdemKey        string
	OperatorKeyID  string
	Outcome        string
	Before, After  json.RawMessage
	response       json.RawMessage
	fingerprint    []byte
	hasFingerprint bool
}

// OperatorAuditFilter selects a page of the audit list (newest first).
type OperatorAuditFilter struct {
	Action OperatorAction // "" = any
	Target string         // "" = any
	Limit  int            // 1..200; 0 = 50
	Cursor string         // opaque; "" = the newest
}

// ErrBadOperatorCursor: the cursor is not one this store issued.
var ErrBadOperatorCursor = errors.New("store: operator: bad cursor")

// ConfigPlan carries what the store cannot know about a dial change. Both functions are pure (no I/O) and are called INSIDE the transaction, under the lock that serialises config writes.
type ConfigPlan struct {
	// Check judges the set of overrides that would be in force after the change (the current rows plus the new one, or minus the cleared one). It returns the API's refusal as-is.
	Check func(next map[string]json.RawMessage) error
	// Describe builds the audit before / after and the response body from the override before and after the change (nil = no override).
	Describe func(before, after *ConfigOverrideRow) (bef, aft, response json.RawMessage)
}

// OperatorStore is what the operator API needs. *PG and *MemOperator satisfy it; the same contract suite runs against both (operator_contract_test.go).
type OperatorStore interface {
	// Reads. They never write and need no request.
	OperatorNodes(ctx context.Context) ([]OperatorNodeRow, error)
	OperatorNode(ctx context.Context, id string) (OperatorNodeRow, bool, error)
	ConfigOverrides(ctx context.Context) ([]ConfigOverrideRow, error)
	OperatorAuditList(ctx context.Context, f OperatorAuditFilter) (rows []OperatorAuditRow, nextCursor string, err error)

	// ApplyNodeOperation makes one node change (drain, undrain, quarantine, unquarantine, reaudit, warm-up cap set / clear) and writes its audit row in the same transaction. render
	// builds the response body from the node as it stands after the change; it is called inside the transaction. A replay of the request's IdemKey returns the stored response.
	ApplyNodeOperation(ctx context.Context, req OperatorRequest, render func(OperatorNodeRow) (json.RawMessage, error)) (OperatorResult, error)

	// ApplyConfigOperation sets or clears one override (OpConfigSet / OpConfigClear) under the config lock, after plan.Check accepted the result, with its audit row.
	ApplyConfigOperation(ctx context.Context, req OperatorRequest, plan ConfigPlan) (OperatorResult, error)
}

// ---- the node rules, in one place ---------------------------------------------------------------------------------------------------------------------------------------

// nodeFacts is what the rules need of a node before the change.
type nodeFacts struct {
	Enabled bool
	Status  string
	State   NodeOperatorState
}

// nodeChange is the outcome of the rules: the new switch and state, whether anything changed, or the conflict that stops the move.
type nodeChange struct {
	Enabled   bool
	State     NodeOperatorState
	Unchanged bool
	Conflict  *OperatorConflict
}

// applyNodeAction decides one node action. It is pure: the stores call it with what they read and write what it returns.
func applyNodeAction(f nodeFacts, req OperatorRequest, now time.Time) nodeChange {
	out := nodeChange{Enabled: f.Enabled, State: f.State}
	conflict := func(k ConflictKind) nodeChange { out.Conflict = &OperatorConflict{Kind: k}; return out }
	st := &out.State
	switch req.Action {
	case OpNodeDrain:
		if !f.Enabled {
			return conflict(ConflictAlreadyDrained)
		}
		out.Enabled = false
		st.DrainedReason, st.DrainedAt, st.DrainedBy = req.Reason, now, req.RequestedBy
	case OpNodeUndrain:
		if f.Enabled {
			return conflict(ConflictNotDrained)
		}
		out.Enabled = true
		st.DrainedReason, st.DrainedAt, st.DrainedBy = "", time.Time{}, ""
	case OpNodeQuarantine:
		if st.QuarantineHold {
			return conflict(ConflictAlreadyQuarantined)
		}
		st.QuarantineHold = true
		st.QuarantineReason, st.QuarantineAt, st.QuarantineBy = req.Reason, now, req.RequestedBy
	case OpNodeUnquarantine:
		if !st.QuarantineHold {
			if f.Status == "quarantined" || f.Status == "recovering" {
				return conflict(ConflictHealthQuarantine)
			}
			return conflict(ConflictNotQuarantined)
		}
		st.QuarantineHold = false
		st.QuarantineReason, st.QuarantineAt, st.QuarantineBy = "", time.Time{}, ""
	case OpNodeReaudit:
		st.AuditRequestedAt = now
	case OpNodeWarmupCapSet:
		if st.WarmupCapOverride == req.WarmupCap {
			out.Unchanged = true
			return out
		}
		st.WarmupCapOverride = req.WarmupCap
	case OpNodeWarmupCapClear:
		if st.WarmupCapOverride == 0 {
			return conflict(ConflictNoCapOverride)
		}
		st.WarmupCapOverride = 0
	default:
		out.Conflict = &OperatorConflict{Kind: "unknown_action"}
		return out
	}
	st.UpdatedAt = now
	return out
}

// nodeSnapshot is the governed state written to the audit's before / after: only what an operator action can change.
func nodeSnapshot(enabled bool, st NodeOperatorState) json.RawMessage {
	type snap struct {
		Drained           bool       `json:"drained"`
		QuarantineHold    bool       `json:"quarantine_hold"`
		WarmupCapOverride *int       `json:"warmup_cap_override"`
		AuditRequestedAt  *time.Time `json:"audit_requested_at"`
	}
	s := snap{Drained: !enabled, QuarantineHold: st.QuarantineHold}
	if st.WarmupCapOverride > 0 {
		v := st.WarmupCapOverride
		s.WarmupCapOverride = &v
	}
	if !st.AuditRequestedAt.IsZero() {
		t := st.AuditRequestedAt.UTC()
		s.AuditRequestedAt = &t
	}
	b, _ := json.Marshal(s)
	return b
}

// failedWords maps an audit's warnings object to the closed set of words the API shows (never the audit's own text).
func failedWords(warnings map[string]any) []string {
	out := []string{}
	seen := map[string]bool{}
	for k := range warnings {
		w := "other"
		switch k {
		case "dns", "ptr", "resolver", "probe_guard":
			w = k
		}
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	// a stable order
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}
