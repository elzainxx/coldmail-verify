package operator

// nodes.go — the node routes: the node object and the actions (drain, undrain, quarantine, unquarantine, reaudit, warm-up cap). The node STATE MACHINE is module 1's own (provisioning,
// active, quarantined, recovering: written only by the health watcher) and is not extended: a drain is the existing operator switch (verify.nodes.enabled), an operator quarantine is a
// hold beside the lifecycle, a re-audit is a request the watcher honours, and the warm-up cap is a per-node override of the existing global dial. The rules of each action are
// store.applyNodeAction, shared by both stores.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coldmail-verify/control-plane/internal/audit"
	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/store"
)

type quarantineView struct {
	Active bool    `json:"active"`
	Source *string `json:"source"`
	Reason *string `json:"reason"`
	At     *string `json:"at"`
	By     *string `json:"by"`
}

type lastAuditView struct {
	At                 *string  `json:"at"`
	Green              *bool    `json:"green"`
	Failed             []string `json:"failed"`
	ReauditPending     bool     `json:"reaudit_pending"`
	ReauditRequestedAt *string  `json:"reaudit_requested_at"`
}

type eligibilityView struct {
	Eligible  bool    `json:"eligible"`
	BlockedBy *string `json:"blocked_by"`
}

type warmupView struct {
	WindowStart  *string `json:"window_start"`
	Count        int     `json:"count"`
	Cap          int     `json:"cap"`
	Current      bool    `json:"current"`
	CapOverride  *int    `json:"cap_override"`
	GlobalCap    int     `json:"global_cap"`
	EffectiveCap int     `json:"effective_cap"`
	Ceiling      int     `json:"ceiling"`
}

type nodeView struct {
	ID                string          `json:"id"`
	Label             *string         `json:"label"`
	State             string          `json:"state"`
	Status            *string         `json:"status"`
	Configured        bool            `json:"configured"`
	Registered        bool            `json:"registered"`
	ConfiguredEnabled *bool           `json:"configured_enabled"`
	Drained           bool            `json:"drained"`
	DrainedReason     *string         `json:"drained_reason"`
	DrainedAt         *string         `json:"drained_at"`
	DrainedBy         *string         `json:"drained_by"`
	Quarantine        quarantineView  `json:"quarantine"`
	Port25Open        bool            `json:"port25_open"`
	RegisteredAt      *string         `json:"registered_at"`
	Promoted          bool            `json:"promoted"`
	LastAudit         lastAuditView   `json:"last_audit"`
	Eligibility       eligibilityView `json:"eligibility"`
	Warmup            warmupView      `json:"warmup"`
	UpdatedAt         *string         `json:"updated_at"`
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// The closed words of eligibility.blocked_by.
const (
	blockedConfigDisabled = "config_disabled"
	blockedDrained        = "drained"
	blockedOperatorHold   = "operator_quarantine"
)

func skipWord(r audit.SkipReason) string {
	switch r {
	case audit.SkipNotActive:
		return "not_active"
	case audit.SkipNeverAudited:
		return "never_audited"
	case audit.SkipAuditRed:
		return "audit_red"
	case audit.SkipPort25Closed:
		return "port25_closed"
	case audit.SkipEgressMismatch:
		return "egress_ip_mismatch"
	case audit.SkipAuditStale:
		return "audit_stale"
	}
	return "not_active"
}

// descriptor finds a node's configured descriptor (the node list of the environment).
func descriptor(cfg config.Config, id string) (config.NodeDescriptor, bool) {
	for _, n := range cfg.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return config.NodeDescriptor{}, false
}

// viewNode builds the node object. row is nil for a node that is configured but has no row yet (unregistered). It never returns a base URL, a token, the audit's raw warnings or the IP an
// audit detected.
func viewNode(row *store.OperatorNodeRow, id string, cfg config.Config, now time.Time) nodeView {
	desc, configured := descriptor(cfg, id)
	v := nodeView{ID: id, Configured: configured, Registered: row != nil, LastAudit: lastAuditView{Failed: []string{}}}
	if configured {
		en := desc.Enabled
		v.ConfiguredEnabled = &en
	}
	global := cfg.Dials.WarmupDailyCap
	v.Warmup = warmupView{GlobalCap: global, EffectiveCap: global, Ceiling: cfg.WarmupCeiling()}
	if row == nil {
		v.State = "unregistered"
		v.Eligibility = eligibilityView{BlockedBy: strp("not_active")}
		return v
	}

	v.Label, v.Status = strp(row.Label), strp(row.Status)
	v.Port25Open, v.Promoted, v.RegisteredAt = row.Port25Open, row.Promoted, stamp(row.RegisteredAt)
	op := row.Operator
	v.Drained = !row.Enabled
	if v.Drained {
		v.DrainedReason, v.DrainedAt, v.DrainedBy = strp(op.DrainedReason), stamp(op.DrainedAt), strp(op.DrainedBy)
	}
	switch {
	case op.QuarantineHold:
		src := "operator"
		v.Quarantine = quarantineView{Active: true, Source: &src, Reason: strp(op.QuarantineReason), At: stamp(op.QuarantineAt), By: strp(op.QuarantineBy)}
	case row.Status == "quarantined" || row.Status == "recovering":
		src := "health"
		v.Quarantine = quarantineView{Active: true, Source: &src}
	}
	switch {
	case op.QuarantineHold || row.Status == "quarantined":
		v.State = "quarantined"
	case row.Status == "recovering":
		v.State = "recovering"
	case v.Drained:
		v.State = "drained"
	default:
		v.State = row.Status
	}

	la := lastAuditView{Failed: row.LastAuditFailed}
	if la.Failed == nil {
		la.Failed = []string{}
	}
	la.At = stamp(row.LastAuditAt)
	switch row.AuditStatus {
	case "green":
		t := true
		la.Green = &t
	case "red":
		f := false
		la.Green = &f
	}
	la.ReauditRequestedAt = stamp(op.AuditRequestedAt)
	la.ReauditPending = !op.AuditRequestedAt.IsZero() && (row.LastAuditRecord.IsZero() || op.AuditRequestedAt.After(row.LastAuditRecord))
	v.LastAudit = la

	// Eligibility: the operator's switches and the configuration first, then the module's own rule (audit.Eligibility), exactly as the router judges it.
	switch {
	case configured && !desc.Enabled:
		v.Eligibility = eligibilityView{BlockedBy: strp(blockedConfigDisabled)}
	case v.Drained:
		v.Eligibility = eligibilityView{BlockedBy: strp(blockedDrained)}
	case op.QuarantineHold:
		v.Eligibility = eligibilityView{BlockedBy: strp(blockedOperatorHold)}
	default:
		reason := audit.Eligibility(audit.EligibilityInput{
			Status: audit.Lifecycle(row.Status), AuditStatus: audit.Status(row.AuditStatus), Port25Open: row.Port25Open, LastAuditAt: row.LastAuditAt,
			LastAuditHostIP: row.LastAuditHostIP, ExpectedEgressIP: desc.PublicEgressIP, Now: now, MaxAuditAge: cfg.AuditMaxAge(), AllowRecovering: true,
		})
		if reason == audit.SkipNone {
			v.Eligibility = eligibilityView{Eligible: true}
		} else {
			v.Eligibility = eligibilityView{BlockedBy: strp(skipWord(reason))}
		}
	}

	w := warmupView{GlobalCap: global, EffectiveCap: global, Ceiling: cfg.WarmupCeiling()}
	if row.HasWarmup {
		w.WindowStart = stamp(row.WarmupWindow)
		w.Count, w.Cap = row.WarmupCount, row.WarmupCap
		n := now.UTC()
		w.Current = row.WarmupWindow.Equal(time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC))
	}
	if op.WarmupCapOverride > 0 {
		o := op.WarmupCapOverride
		w.CapOverride, w.EffectiveCap = &o, o
	}
	v.Warmup = w
	v.UpdatedAt = stamp(op.UpdatedAt)
	return v
}

var nodeIDRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

func pathNodeID(r *http.Request) (string, bool) {
	id := r.PathValue("id")
	return id, nodeIDRe.MatchString(id)
}

// ---- reads --------------------------------------------------------------------------------------------------------------------------------------------------------------

func (a *API) handleNodeList(w http.ResponseWriter, r *http.Request, c *call) {
	rows, err := a.d.Store.OperatorNodes(r.Context())
	if err != nil {
		writeErr(w, c.rid, newErr(codeInternalError, "node list read failed"))
		return
	}
	cfg, now := a.d.Live.Get(), a.d.Now()
	items := make([]nodeView, 0, len(rows))
	seen := map[string]bool{}
	for i := range rows {
		seen[rows[i].ID] = true
		items = append(items, viewNode(&rows[i], rows[i].ID, cfg, now))
	}
	for _, n := range cfg.Nodes { // a configured node with no row yet is listed too, as unregistered
		if !seen[n.ID] {
			items = append(items, viewNode(nil, n.ID, cfg, now))
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": nil})
}

func (a *API) handleNodeGet(w http.ResponseWriter, r *http.Request, c *call) {
	id, ok := pathNodeID(r)
	if !ok {
		writeErr(w, c.rid, newErr(codeNotFound, "node id malformed"))
		return
	}
	row, found, err := a.d.Store.OperatorNode(r.Context(), id)
	if err != nil {
		writeErr(w, c.rid, newErr(codeInternalError, "node read failed"))
		return
	}
	cfg, now := a.d.Live.Get(), a.d.Now()
	if !found {
		if _, configured := descriptor(cfg, id); configured {
			writeJSON(w, http.StatusOK, viewNode(nil, id, cfg, now))
			return
		}
		writeErr(w, c.rid, newErr(codeNotFound, "no such node"))
		return
	}
	writeJSON(w, http.StatusOK, viewNode(&row, id, cfg, now))
}

// ---- writes -------------------------------------------------------------------------------------------------------------------------------------------------------------

// nodeAction is the handler of the five actions that take only the identification fields.
func (a *API) nodeAction(action store.OperatorAction) func(http.ResponseWriter, *http.Request, *call) {
	return func(w http.ResponseWriter, r *http.Request, c *call) {
		id, ok := pathNodeID(r)
		if !ok {
			writeErr(w, c.rid, newErr(codeNotFound, "node id malformed"))
			return
		}
		var body ident
		if e := decodeBody(w, r, &body); e != nil {
			writeErr(w, c.rid, e)
			return
		}
		who, bad := body.validate()
		if len(bad) > 0 {
			writeErr(w, c.rid, newErr(codeValidationFailed, "identification fields", bad...))
			return
		}
		a.applyNode(w, r, c, action, id, who, 0)
	}
}

type capBody struct {
	ident
	Cap json.RawMessage `json:"cap"`
}

// handleWarmupCap sets (cap: N, 1..ceiling) or removes (cap: null) the node's own warm-up cap.
func (a *API) handleWarmupCap(w http.ResponseWriter, r *http.Request, c *call) {
	id, ok := pathNodeID(r)
	if !ok {
		writeErr(w, c.rid, newErr(codeNotFound, "node id malformed"))
		return
	}
	var body capBody
	if e := decodeBody(w, r, &body); e != nil {
		writeErr(w, c.rid, e)
		return
	}
	who, bad := body.ident.validate()
	action, capValue := store.OpNodeWarmupCapSet, 0
	raw := strings.TrimSpace(string(body.Cap))
	switch {
	case raw == "":
		bad = append(bad, fieldDetail{Field: "cap", Issue: issueRequired})
	case raw == "null":
		action = store.OpNodeWarmupCapClear
	default:
		n, err := strconv.ParseInt(raw, 10, 32)
		switch {
		case err != nil:
			bad = append(bad, fieldDetail{Field: "cap", Issue: issueMalformed})
		case n < 1 || int(n) > a.d.Live.Get().WarmupCeiling():
			bad = append(bad, fieldDetail{Field: "cap", Issue: issueOutOfRange})
		default:
			capValue = int(n)
		}
	}
	if len(bad) > 0 {
		writeErr(w, c.rid, newErr(codeValidationFailed, "warm-up cap request", bad...))
		return
	}
	a.applyNode(w, r, c, action, id, who, capValue)
}

// applyNode is the one path of every node write: build the request (with its fingerprint when a key is present), let the store make the change and its audit row in one transaction,
// answer. Only after the commit is the watcher woken, and only for a fresh change.
func (a *API) applyNode(w http.ResponseWriter, r *http.Request, c *call, action store.OperatorAction, id string, who identity, capValue int) {
	idem, bad := idempotencyKey(r)
	if bad != nil {
		writeErr(w, c.rid, bad)
		return
	}
	if action == store.OpNodeReaudit && (a.d.Waker == nil || !a.d.Waker.Available()) {
		writeErr(w, c.rid, newErr(codeUnavailable, "no health watcher is running"))
		return
	}
	req := store.OperatorRequest{
		Action: action, Target: id, RequestedBy: who.by, RequestedByID: who.byID, Reason: who.reason, RequestID: c.rid, KeyID: c.keyID, IdemKey: idem, WarmupCap: capValue,
	}
	if idem != "" {
		req.Fingerprint = fingerprint(string(action), id, strconv.Itoa(capValue), who.reason, who.by, who.byID)
	}
	cfg, now := a.d.Live.Get(), a.d.Now()
	res, err := a.d.Store.ApplyNodeOperation(r.Context(), req, func(row store.OperatorNodeRow) (json.RawMessage, error) {
		return json.Marshal(map[string]any{"node": viewNode(&row, row.ID, cfg, now)})
	})
	if err != nil {
		a.failStore(w, c, err)
		return
	}
	if action == store.OpNodeReaudit && res.Op.Outcome == store.OperatorOutcomeApplied && !res.Op.Replayed {
		a.d.Waker.Wake()
	}
	writeResult(w, c, res)
}

// conflictAnswer maps a refused move to the field it names and the curated sentence (constants: nothing of the request is in them).
func conflictAnswer(k store.ConflictKind) (field, message string) {
	switch k {
	case store.ConflictAlreadyDrained:
		return "drained", "This node is already drained."
	case store.ConflictNotDrained:
		return "drained", "This node is not drained."
	case store.ConflictAlreadyQuarantined:
		return "quarantined", "This node is already held in quarantine by an operator."
	case store.ConflictNotQuarantined:
		return "quarantined", "This node has no operator quarantine."
	case store.ConflictHealthQuarantine:
		return "quarantine_source", "This node is quarantined by module 1's own health checks and has no operator quarantine: module 1 lifts its own quarantine after clean audits and canary checks."
	case store.ConflictNoCapOverride:
		return "warmup_cap_override", "This node has no warm-up cap override."
	case store.ConflictNoConfigOverride:
		return "key", "This dial has no override."
	}
	return "state", "The request cannot be processed in the current state."
}

// failStore maps what the store refused to the API's answer. Anything it does not know is a 500 whose reason is a fixed label (the driver's text can carry a value).
func (a *API) failStore(w http.ResponseWriter, c *call, err error) {
	var conflict *store.OperatorConflict
	var verr *config.ValueError
	switch {
	case errors.Is(err, store.ErrOperatorNodeUnknown):
		writeErr(w, c.rid, newErr(codeNotFound, "no such node", fieldDetail{Field: "id", Issue: issueNotFound}))
	case errors.Is(err, store.ErrOperatorKeyReused):
		writeErr(w, c.rid, newErr(codeIdempotencyKeyReused, "idempotency key reused"))
	case errors.As(err, &conflict):
		field, msg := conflictAnswer(conflict.Kind)
		writeErr(w, c.rid, newErr(codeUnprocessable, "state conflict: "+string(conflict.Kind), fieldDetail{Field: field, Issue: issueConflict}).withMessage(msg))
	case errors.As(err, &verr):
		writeErr(w, c.rid, valueErrAnswer(verr))
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeErr(w, c.rid, newErr(codeUnavailable, "request ended before the store answered"))
	default:
		writeErr(w, c.rid, newErr(codeInternalError, "store write failed"))
	}
}

// valueErrAnswer maps a refused dial value (config.ValueError) to the API's answer.
func valueErrAnswer(e *config.ValueError) *apiErr {
	switch {
	case e.Restart:
		return newErr(codeRestartRequired, "restart-only", fieldDetail{Field: "key", Issue: issueForbiddenValue})
	case e.Issue == issueOrdering:
		return newErr(codeConfigOrderingBreak, "dial ordering", fieldDetail{Field: e.Key, Issue: issueOrdering})
	case e.Issue == issueNotFound:
		return newErr(codeNotFound, "no such dial", fieldDetail{Field: "key", Issue: issueNotFound})
	case e.Issue == issueMalformed:
		return newErr(codeValidationFailed, "value malformed", fieldDetail{Field: "value", Issue: issueMalformed})
	}
	return newErr(codeValidationFailed, "value out of range", fieldDetail{Field: "value", Issue: issueOutOfRange})
}
