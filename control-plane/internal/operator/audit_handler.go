package operator

// audit_handler.go — GET /v1/admin/audit: the module's own record of what the operator API changed, newest first. It is a read of verify.operator_audit and shows exactly the columns the
// table has for a reader: the response column (the stored first answer) and the request fingerprint are internal and never listed.

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/coldmail-verify/control-plane/internal/store"
)

type auditView struct {
	ID             string          `json:"id"`
	At             string          `json:"at"`
	Action         string          `json:"action"`
	Target         string          `json:"target"`
	RequestedBy    string          `json:"requested_by"`
	RequestedByID  string          `json:"requested_by_id"`
	Reason         string          `json:"reason"`
	RequestID      string          `json:"request_id"`
	IdempotencyKey *string         `json:"idempotency_key"`
	OperatorKeyID  string          `json:"operator_key_id"`
	Outcome        string          `json:"outcome"`
	Before         json.RawMessage `json:"before"`
	After          json.RawMessage `json:"after"`
}

var auditTargetRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`)

func (a *API) handleAuditList(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	f := store.OperatorAuditFilter{Limit: 50}
	var bad []fieldDetail
	if v := q.Get("action"); v != "" {
		known := false
		for _, act := range store.OperatorActions() {
			if string(act) == v {
				known = true
			}
		}
		if !known {
			bad = append(bad, fieldDetail{Field: "action", Issue: issueMalformed})
		}
		f.Action = store.OperatorAction(v)
	}
	if v := q.Get("target"); v != "" {
		if !auditTargetRe.MatchString(v) {
			bad = append(bad, fieldDetail{Field: "target", Issue: issueMalformed})
		}
		f.Target = v
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil:
			bad = append(bad, fieldDetail{Field: "limit", Issue: issueMalformed})
		case n < 1 || n > 200:
			bad = append(bad, fieldDetail{Field: "limit", Issue: issueOutOfRange})
		default:
			f.Limit = n
		}
	}
	f.Cursor = q.Get("cursor")
	if len(bad) > 0 {
		writeErr(w, c.rid, newErr(codeValidationFailed, "audit list query", bad...))
		return
	}
	rows, next, err := a.d.Store.OperatorAuditList(r.Context(), f)
	if err != nil {
		if errors.Is(err, store.ErrBadOperatorCursor) {
			writeErr(w, c.rid, newErr(codeValidationFailed, "cursor not issued by this service", fieldDetail{Field: "cursor", Issue: issueMalformed}))
			return
		}
		writeErr(w, c.rid, newErr(codeInternalError, "audit read failed"))
		return
	}
	items := make([]auditView, 0, len(rows))
	for _, r := range rows {
		v := auditView{
			ID: r.ID, At: r.At.UTC().Format(time.RFC3339Nano), Action: string(r.Action), Target: r.Target, RequestedBy: r.RequestedBy, RequestedByID: r.RequestedByID,
			Reason: r.Reason, RequestID: r.RequestID, IdempotencyKey: strp(r.IdemKey), OperatorKeyID: r.OperatorKeyID, Outcome: r.Outcome, Before: r.Before, After: r.After,
		}
		items = append(items, v)
	}
	var nextCursor any
	if next != "" {
		nextCursor = next
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": nextCursor})
}
