package store

// operator_pg.go — the Postgres OperatorStore (ADR-0026). Every write is ONE transaction: the lock on what is being changed, the change, and the verify.operator_audit row. The
// control plane connects as verify_app, which holds exactly: SELECT and INSERT on operator_audit, SELECT/INSERT/UPDATE/DELETE on config_overrides, SELECT/INSERT/UPDATE on
// node_operator_state and (since 0007) INSERT/UPDATE on nodes.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coldmail-verify/control-plane/internal/idgen"
)

var _ OperatorStore = (*PG)(nil)

// The advisory locks of the operator API are two-key locks (a class and a key) so they live in a keyspace of their own and cannot collide with the single-key locks other code takes.
const (
	operatorLockClass  int32 = 0x4d31 // "M1"
	operatorConfigLock int32 = 1      // serialises every config write against every other
)

type scanner interface{ Scan(dest ...any) error }

const operatorNodeSelect = `
SELECT n.id, COALESCE(n.label, ''), n.status, COALESCE(n.enabled, true), COALESCE(n.port25_open, false), n.created_at, n.registered_at,
       (n.promoted_by_audit_id IS NOT NULL), COALESCE(n.audit_status, ''), n.last_audit_at,
       la.recorded, COALESCE(host(la.current_host_ip), ''), la.warnings,
       w.window_start, w.count, w.cap,
       (o.node_id IS NOT NULL),
       o.drained_reason, o.drained_at, o.drained_by, COALESCE(o.quarantine_hold, false), o.quarantine_reason, o.quarantine_at, o.quarantine_by,
       o.warmup_cap_override, o.audit_requested_at, o.updated_at
FROM verify.nodes n
LEFT JOIN LATERAL (SELECT a.created_at AS recorded, a.current_host_ip, a.warnings FROM verify.node_audits a WHERE a.node_id = n.id ORDER BY a.audited_at DESC LIMIT 1) la ON true
LEFT JOIN LATERAL (SELECT x.window_start, x.count, x.cap FROM verify.node_warmup x WHERE x.node_id = n.id ORDER BY x.window_start DESC LIMIT 1) w ON true
LEFT JOIN verify.node_operator_state o ON o.node_id = n.id`

func scanOperatorNode(row scanner) (OperatorNodeRow, error) {
	var r OperatorNodeRow
	var registered, lastAudit, recorded, wStart, dAt, qAt, reqAt, uAt *time.Time
	var wCount, wCap, capOv *int
	var dReason, dBy, qReason, qBy *string
	var warnings []byte
	if err := row.Scan(&r.ID, &r.Label, &r.Status, &r.Enabled, &r.Port25Open, &r.CreatedAt, &registered,
		&r.Promoted, &r.AuditStatus, &lastAudit,
		&recorded, &r.LastAuditHostIP, &warnings,
		&wStart, &wCount, &wCap,
		&r.OperatorKnownRow,
		&dReason, &dAt, &dBy, &r.Operator.QuarantineHold, &qReason, &qAt, &qBy,
		&capOv, &reqAt, &uAt); err != nil {
		return OperatorNodeRow{}, err
	}
	deref := func(t *time.Time) time.Time {
		if t == nil {
			return time.Time{}
		}
		return t.UTC()
	}
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	r.RegisteredAt, r.LastAuditAt, r.LastAuditRecord = deref(registered), deref(lastAudit), deref(recorded)
	r.LastAuditFailed = []string{}
	if len(warnings) > 0 {
		var w map[string]any
		if json.Unmarshal(warnings, &w) == nil {
			r.LastAuditFailed = failedWords(w)
		}
	}
	if wStart != nil && wCount != nil && wCap != nil {
		r.HasWarmup, r.WarmupWindow, r.WarmupCount, r.WarmupCap = true, wStart.UTC(), *wCount, *wCap
	}
	st := &r.Operator
	st.DrainedReason, st.DrainedAt, st.DrainedBy = str(dReason), deref(dAt), str(dBy)
	st.QuarantineReason, st.QuarantineAt, st.QuarantineBy = str(qReason), deref(qAt), str(qBy)
	if capOv != nil {
		st.WarmupCapOverride = *capOv
	}
	st.AuditRequestedAt, st.UpdatedAt = deref(reqAt), deref(uAt)
	return r, nil
}

// OperatorNodes: see OperatorStore. One row per node, ordered by id bytewise, at most 500.
func (p *PG) OperatorNodes(ctx context.Context) ([]OperatorNodeRow, error) {
	rows, err := p.pool.Query(ctx, operatorNodeSelect+` ORDER BY n.id COLLATE "C" LIMIT 500`)
	if err != nil {
		return nil, fmt.Errorf("store: operator nodes: %w", err)
	}
	defer rows.Close()
	var out []OperatorNodeRow
	for rows.Next() {
		r, err := scanOperatorNode(rows)
		if err != nil {
			return nil, fmt.Errorf("store: operator nodes scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: operator nodes: %w", err)
	}
	return out, nil
}

// OperatorNode: see OperatorStore.
func (p *PG) OperatorNode(ctx context.Context, id string) (OperatorNodeRow, bool, error) {
	r, err := scanOperatorNode(p.pool.QueryRow(ctx, operatorNodeSelect+` WHERE n.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return OperatorNodeRow{}, false, nil
	}
	if err != nil {
		return OperatorNodeRow{}, false, fmt.Errorf("store: operator node: %w", err)
	}
	return r, true, nil
}

// ConfigOverrides: see OperatorStore.
func (p *PG) ConfigOverrides(ctx context.Context) ([]ConfigOverrideRow, error) {
	return readConfigOverrides(ctx, p.pool)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func readConfigOverrides(ctx context.Context, q querier) ([]ConfigOverrideRow, error) {
	rows, err := q.Query(ctx, `SELECT key, value, set_by, set_by_id::text, set_at, reason, audit_id::text FROM verify.config_overrides ORDER BY key COLLATE "C"`)
	if err != nil {
		return nil, fmt.Errorf("store: config overrides: %w", err)
	}
	defer rows.Close()
	var out []ConfigOverrideRow
	for rows.Next() {
		var r ConfigOverrideRow
		var v []byte
		if err := rows.Scan(&r.Key, &v, &r.SetBy, &r.SetByID, &r.SetAt, &r.Reason, &r.AuditID); err != nil {
			return nil, fmt.Errorf("store: config overrides scan: %w", err)
		}
		r.Value, r.SetAt = json.RawMessage(v), r.SetAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: config overrides: %w", err)
	}
	return out, nil
}

// idemLookup takes the transaction-scoped lock of one Idempotency-Key and reports the row it already recorded, if any, judged against the request: a replay (found), a reuse of the key for
// another request (ErrOperatorKeyReused), or nothing yet.
func idemLookup(ctx context.Context, tx pgx.Tx, req OperatorRequest) (OperatorResult, bool, error) {
	if req.IdemKey == "" {
		return OperatorResult{}, false, nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int, hashtext($2))`, operatorLockClass, "idem:"+req.IdemKey); err != nil {
		return OperatorResult{}, false, fmt.Errorf("store: operator idempotency lock: %w", err)
	}
	var (
		id, action, target, outcome string
		at                          time.Time
		before, after, response     []byte
		fp                          []byte
	)
	err := tx.QueryRow(ctx, `SELECT id::text, at, action, target, outcome, "before", "after", response, request_fingerprint FROM verify.operator_audit WHERE idempotency_key = $1`, req.IdemKey).
		Scan(&id, &at, &action, &target, &outcome, &before, &after, &response, &fp)
	if errors.Is(err, pgx.ErrNoRows) {
		return OperatorResult{}, false, nil
	}
	if err != nil {
		return OperatorResult{}, false, fmt.Errorf("store: operator idempotency read: %w", err)
	}
	if string(fp) != string(req.Fingerprint) || OperatorAction(action) != req.Action || target != req.Target { // the key names ONE request: its digest, its action and its target
		return OperatorResult{}, false, ErrOperatorKeyReused
	}
	return OperatorResult{
		Op:       OperatorOp{ID: id, Action: OperatorAction(action), Target: target, At: at.UTC(), Outcome: outcome, Replayed: true, Before: before, After: after},
		Response: response,
	}, true, nil
}

func insertOperatorAudit(ctx context.Context, tx pgx.Tx, id string, req OperatorRequest, before, after, response json.RawMessage) (time.Time, error) {
	var fp any
	if len(req.Fingerprint) > 0 {
		fp = req.Fingerprint
	}
	var at time.Time
	err := tx.QueryRow(ctx, `
INSERT INTO verify.operator_audit (id, action, target, requested_by, requested_by_id, reason, request_id, idempotency_key, request_fingerprint, operator_key_id, "before", "after", response, outcome)
VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6, $7::uuid, $8, $9, $10, $11::jsonb, $12::jsonb, $13::jsonb, $14)
RETURNING at`,
		id, string(req.Action), req.Target, req.RequestedBy, req.RequestedByID, req.Reason, req.RequestID, nullStr(req.IdemKey), fp, req.KeyID,
		[]byte(before), []byte(after), []byte(response), OperatorOutcomeApplied).Scan(&at)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: operator audit insert: %w", err)
	}
	return at.UTC(), nil
}

// ApplyNodeOperation: see OperatorStore.
func (p *PG) ApplyNodeOperation(ctx context.Context, req OperatorRequest, render func(OperatorNodeRow) (json.RawMessage, error)) (OperatorResult, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after a successful commit is a no-op

	if res, found, err := idemLookup(ctx, tx, req); err != nil || found {
		return res, err
	}
	// Lock the node row (the health watcher's writes wait for us, ours for theirs), then make sure the operator row exists and lock it too.
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM verify.nodes WHERE id = $1 FOR UPDATE`, req.Target).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		return OperatorResult{}, ErrOperatorNodeUnknown
	} else if err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator node lock: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO verify.node_operator_state (node_id) VALUES ($1) ON CONFLICT (node_id) DO NOTHING`, req.Target); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator state ensure: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM verify.node_operator_state WHERE node_id = $1 FOR UPDATE`, req.Target); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator state lock: %w", err)
	}
	row, err := scanOperatorNode(tx.QueryRow(ctx, operatorNodeSelect+` WHERE n.id = $1`, req.Target))
	if err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator node read: %w", err)
	}
	// The database's clock, so "recorded after the request" never compares two machines' clocks (the transaction's start time, constant inside it).
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator clock: %w", err)
	}
	now = now.UTC()

	ch := applyNodeAction(nodeFacts{Enabled: row.Enabled, Status: row.Status, State: row.Operator}, req, now)
	if ch.Conflict != nil {
		return OperatorResult{}, ch.Conflict
	}
	if ch.Unchanged {
		resp, err := render(row)
		if err != nil {
			return OperatorResult{}, err
		}
		snap := nodeSnapshot(row.Enabled, row.Operator)
		return OperatorResult{Op: OperatorOp{Action: req.Action, Target: req.Target, Outcome: OperatorOutcomeUnchanged, Before: snap, After: snap}, Response: resp}, nil
	}
	before, after := nodeSnapshot(row.Enabled, row.Operator), nodeSnapshot(ch.Enabled, ch.State)

	if ch.Enabled != row.Enabled {
		if _, err := tx.Exec(ctx, `UPDATE verify.nodes SET enabled = $2 WHERE id = $1`, req.Target, ch.Enabled); err != nil {
			return OperatorResult{}, fmt.Errorf("store: operator node update: %w", err)
		}
	}
	st := ch.State
	var capOv any
	if st.WarmupCapOverride > 0 {
		capOv = st.WarmupCapOverride
	}
	if _, err := tx.Exec(ctx, `
UPDATE verify.node_operator_state SET drained_reason = $2, drained_at = $3, drained_by = $4, quarantine_hold = $5, quarantine_reason = $6, quarantine_at = $7, quarantine_by = $8,
  warmup_cap_override = $9, audit_requested_at = $10, updated_at = $11
WHERE node_id = $1`,
		req.Target, nullStr(st.DrainedReason), nullTime(st.DrainedAt), nullStr(st.DrainedBy), st.QuarantineHold, nullStr(st.QuarantineReason), nullTime(st.QuarantineAt), nullStr(st.QuarantineBy),
		capOv, nullTime(st.AuditRequestedAt), now); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator state update: %w", err)
	}
	next, err := scanOperatorNode(tx.QueryRow(ctx, operatorNodeSelect+` WHERE n.id = $1`, req.Target))
	if err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator node reread: %w", err)
	}
	resp, err := render(next)
	if err != nil {
		return OperatorResult{}, err
	}
	id, err := idgen.NewV7String(now)
	if err != nil {
		return OperatorResult{}, err
	}
	at, err := insertOperatorAudit(ctx, tx, id, req, before, after, resp)
	if err != nil {
		return OperatorResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator commit: %w", err)
	}
	return OperatorResult{Op: OperatorOp{ID: id, Action: req.Action, Target: req.Target, At: at, Outcome: OperatorOutcomeApplied, Before: before, After: after}, Response: resp}, nil
}

// ApplyConfigOperation: see OperatorStore.
func (p *PG) ApplyConfigOperation(ctx context.Context, req OperatorRequest, plan ConfigPlan) (OperatorResult, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after a successful commit is a no-op

	if res, found, err := idemLookup(ctx, tx, req); err != nil || found {
		return res, err
	}
	// Every config write waits for the one before it, so the check below judges the overrides as they will be (two simultaneous sets of two related dials cannot both pass).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int, $2::int)`, operatorLockClass, operatorConfigLock); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator config lock: %w", err)
	}
	rows, err := readConfigOverrides(ctx, tx)
	if err != nil {
		return OperatorResult{}, err
	}
	var before *ConfigOverrideRow
	cur := make(map[string]json.RawMessage, len(rows))
	for i := range rows {
		cur[rows[i].Key] = rows[i].Value
		if rows[i].Key == req.Target {
			r := rows[i]
			before = &r
		}
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator clock: %w", err)
	}
	now = now.UTC()

	var after *ConfigOverrideRow
	switch req.Action {
	case OpConfigSet:
		if before != nil && operatorJSONEqual(before.Value, req.ConfigValue) {
			bef, aft, resp := plan.Describe(before, before)
			return OperatorResult{Op: OperatorOp{Action: req.Action, Target: req.Target, Outcome: OperatorOutcomeUnchanged, Before: bef, After: aft}, Response: resp}, nil
		}
		after = &ConfigOverrideRow{Key: req.Target, Value: req.ConfigValue, SetBy: req.RequestedBy, SetByID: req.RequestedByID, SetAt: now, Reason: req.Reason}
	case OpConfigClear:
		if before == nil {
			return OperatorResult{}, &OperatorConflict{Kind: ConflictNoConfigOverride}
		}
	default:
		return OperatorResult{}, &OperatorConflict{Kind: "unknown_action"}
	}
	next := make(map[string]json.RawMessage, len(cur)+1)
	for k, v := range cur {
		next[k] = v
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
	id, err := idgen.NewV7String(now)
	if err != nil {
		return OperatorResult{}, err
	}
	if after != nil {
		after.AuditID = id
	}
	bef, aft, resp := plan.Describe(before, after)
	at, err := insertOperatorAudit(ctx, tx, id, req, bef, aft, resp)
	if err != nil {
		return OperatorResult{}, err
	}
	if after != nil {
		if _, err := tx.Exec(ctx, `
INSERT INTO verify.config_overrides (key, value, set_by, set_by_id, set_at, reason, audit_id) VALUES ($1, $2::jsonb, $3, $4::uuid, $5, $6, $7::uuid)
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, set_by = EXCLUDED.set_by, set_by_id = EXCLUDED.set_by_id, set_at = EXCLUDED.set_at, reason = EXCLUDED.reason, audit_id = EXCLUDED.audit_id`,
			after.Key, []byte(after.Value), after.SetBy, after.SetByID, after.SetAt, after.Reason, after.AuditID); err != nil {
			return OperatorResult{}, fmt.Errorf("store: operator override write: %w", err)
		}
	} else if _, err := tx.Exec(ctx, `DELETE FROM verify.config_overrides WHERE key = $1`, req.Target); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator override delete: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return OperatorResult{}, fmt.Errorf("store: operator commit: %w", err)
	}
	return OperatorResult{Op: OperatorOp{ID: id, Action: req.Action, Target: req.Target, At: at, Outcome: OperatorOutcomeApplied, Before: bef, After: aft}, Response: resp}, nil
}

// auditCursor / parseAuditCursor: the opaque position of the last row of a page (newest first), keyed on (at, id).
func auditCursor(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func parseAuditCursor(c string) (time.Time, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", ErrBadOperatorCursor
	}
	ts, id, ok := strings.Cut(string(b), "|")
	if !ok || len(id) != 36 {
		return time.Time{}, "", ErrBadOperatorCursor
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, "", ErrBadOperatorCursor
	}
	return at, id, nil
}

// OperatorAuditList: see OperatorStore.
func (p *PG) OperatorAuditList(ctx context.Context, f OperatorAuditFilter) ([]OperatorAuditRow, string, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	var curAt any
	curID := "00000000-0000-0000-0000-000000000000"
	if f.Cursor != "" {
		at, id, err := parseAuditCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		curAt, curID = at, id
	}
	rows, err := p.pool.Query(ctx, `
SELECT id::text, at, action, target, requested_by, requested_by_id::text, reason, request_id::text, COALESCE(idempotency_key, ''), operator_key_id, outcome, "before", "after"
FROM verify.operator_audit
WHERE ($1::text = '' OR action = $1::text) AND ($2::text = '' OR target = $2::text) AND ($3::timestamptz IS NULL OR (at, id) < ($3::timestamptz, $4::uuid))
ORDER BY at DESC, id DESC
LIMIT $5`, string(f.Action), f.Target, curAt, curID, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("store: operator audit list: %w", err)
	}
	defer rows.Close()
	var out []OperatorAuditRow
	for rows.Next() {
		var r OperatorAuditRow
		var action string
		var before, after []byte
		if err := rows.Scan(&r.ID, &r.At, &action, &r.Target, &r.RequestedBy, &r.RequestedByID, &r.Reason, &r.RequestID, &r.IdemKey, &r.OperatorKeyID, &r.Outcome, &before, &after); err != nil {
			return nil, "", fmt.Errorf("store: operator audit scan: %w", err)
		}
		r.Action, r.At, r.Before, r.After = OperatorAction(action), r.At.UTC(), before, after
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("store: operator audit list: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = auditCursor(last.At, last.ID)
	}
	return out, next, nil
}
