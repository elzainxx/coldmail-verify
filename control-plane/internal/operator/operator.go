// Package operator is module 1's operator API (ADR-0026; the contract is Docs/operator-api.md): the routes under /v1/admin/ that drain, quarantine and re-audit a verifier node, set one
// node's warm-up cap and read and change the dials the control plane can reload without a restart. It mirrors the operator APIs of modules 2 and 3 (a bearer operator key whose hash is in
// the environment, the same envelope, the same lists and config entries) so one client drives all three.
//
// FAIL CLOSED. New refuses to build an API without an operator key and a store, and the caller then mounts nothing: every /v1/admin/ path answers the module's ordinary not-found
// envelope, as any unknown path does. There is no open mode.
//
// EVERY WRITE IS AUDITED IN ITS OWN TRANSACTION (store.OperatorStore): the change and its verify.operator_audit row commit together, a refused request writes nothing, and an
// Idempotency-Key makes a retry return the first answer. The dial overrides are applied to the process through config.Live, the one accessor every reloadable dial is read through.
package operator

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/store"
)

// Route is one served route of the subtree: a ServeMux pattern (METHOD first) and its handler. internal/api mounts them beside the callers' routes without ever putting them in the
// callers' route table.
type Route struct {
	Pattern string
	Handler http.HandlerFunc
}

// AuditWaker is what the re-audit action needs of the health watcher.
type AuditWaker interface {
	// Available reports whether a health watcher runs in this process (it does only when SMTP is on and a node is configured).
	Available() bool
	// Wake asks it to audit the pool now. It never blocks.
	Wake()
}

// Deps wires an API.
type Deps struct {
	Store store.OperatorStore
	Live  *config.Live
	Keys  []KeyHash
	Now   func() time.Time
	// Getenv answers whether a credential variable is set (only presence is ever read from it). nil means an empty environment.
	Getenv func(string) string
	// Waker is the health watcher's hook for the re-audit action; nil means no watcher (the action answers 503).
	Waker AuditWaker
}

// ErrDisabled is what New returns when the subtree must not exist.
var ErrDisabled = errors.New("operator: the operator API is disabled (no operator key is configured, or no store is open)")

// API serves the subtree.
type API struct {
	d          Deps
	auth       authenticator
	okBucket   bucket
	failBucket bucket
}

// New builds the API, or ErrDisabled when there is no operator key, no store or no live configuration.
func New(d Deps) (*API, error) {
	if len(d.Keys) == 0 || d.Store == nil || d.Live == nil {
		return nil, ErrDisabled
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Getenv == nil {
		d.Getenv = func(string) string { return "" }
	}
	return &API{d: d, auth: authenticator{hashes: append([]KeyHash(nil), d.Keys...)}}, nil
}

// maxBodyBytes bounds every request body.
const maxBodyBytes = 64 << 10

// Prefix is where the subtree lives.
const Prefix = "/v1/admin/"

// Routes is the served table of the subtree and the single source of what it answers. Docs/operator-api.md lists exactly these (TestOperatorRoutes_ServedSetMatchesTheDocumentedSet).
func (a *API) Routes() []Route {
	return []Route{
		{"GET /v1/admin/nodes", a.guard(a.handleNodeList)},
		{"GET /v1/admin/nodes/{id}", a.guard(a.handleNodeGet)},
		{"POST /v1/admin/nodes/{id}/drain", a.guard(a.nodeAction(store.OpNodeDrain))},
		{"POST /v1/admin/nodes/{id}/undrain", a.guard(a.nodeAction(store.OpNodeUndrain))},
		{"POST /v1/admin/nodes/{id}/quarantine", a.guard(a.nodeAction(store.OpNodeQuarantine))},
		{"POST /v1/admin/nodes/{id}/unquarantine", a.guard(a.nodeAction(store.OpNodeUnquarantine))},
		{"POST /v1/admin/nodes/{id}/reaudit", a.guard(a.nodeAction(store.OpNodeReaudit))},
		{"PUT /v1/admin/nodes/{id}/warmup-cap", a.guard(a.handleWarmupCap)},
		{"GET /v1/admin/config", a.guard(a.handleConfigList)},
		{"GET /v1/admin/config/{key}", a.guard(a.handleConfigGet)},
		{"PUT /v1/admin/config/{key}", a.guard(a.handleConfigSet)},
		{"POST /v1/admin/config/{key}/clear", a.guard(a.handleConfigClear)},
		{"GET /v1/admin/audit", a.guard(a.handleAuditList)},
	}
}

// call is what one request carries through its handler.
type call struct {
	rid   string // the request's UUIDv7: the error envelope's request_id and the audit row's request_id
	keyID string // which operator key authenticated it
}

// guard is the one door of the subtree: the request id, the no-store header, a panic that becomes a clean 500, authentication, then the rate limit. Authentication comes FIRST and
// asks only this subtree's keys; a caller key or the front-door token is simply not one of them.
func (a *API) guard(h func(http.ResponseWriter, *http.Request, *call)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := &call{rid: newRequestID()}
		w.Header().Set("Cache-Control", "no-store")
		defer func() {
			if rec := recover(); rec != nil {
				writeErr(w, c.rid, newErr(codeInternalError, "panic_recovered"))
			}
		}()
		now := a.d.Now()
		keyID, ok := a.auth.match(bearerToken(r.Header.Get("Authorization")))
		if !ok {
			if allowed, retry := a.failBucket.take(now, failedAuthPerMinute); !allowed {
				e := newErr(codeRateLimited, "too many failed authentications")
				e.retry = retry
				writeErr(w, c.rid, e)
				return
			}
			writeErr(w, c.rid, newErr(codeUnauthenticated, "operator key missing or not accepted"))
			return
		}
		c.keyID = keyID
		if allowed, retry := a.okBucket.take(now, a.d.Live.Get().OperatorRate()); !allowed {
			e := newErr(codeRateLimited, "operator rate limit")
			e.retry = retry
			writeErr(w, c.rid, e)
			return
		}
		h(w, r, c)
	}
}

// ---- the request body ---------------------------------------------------------------------------------------------------------------------------------------------------

// ident is the identification block every write carries (the three fields module 3's break-glass takes).
type ident struct {
	Reason        *string `json:"reason"`
	RequestedBy   *string `json:"requested_by"`
	RequestedByID *string `json:"requested_by_id"`
}

type identity struct{ reason, by, byID string }

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// text validates one trimmed text field: required, no control character, length in runes within [min, max].
func text(field string, p *string, min, max int) (string, *fieldDetail) {
	if p == nil {
		return "", &fieldDetail{Field: field, Issue: issueRequired}
	}
	s := strings.TrimSpace(*p)
	if s == "" {
		return "", &fieldDetail{Field: field, Issue: issueRequired}
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", &fieldDetail{Field: field, Issue: issueMalformed}
		}
	}
	if n := utf8.RuneCountInString(s); n < min || n > max {
		return "", &fieldDetail{Field: field, Issue: issueOutOfRange}
	}
	return s, nil
}

// validate checks the three fields and returns every problem at once (a client fixes them in one round).
func (i ident) validate() (identity, []fieldDetail) {
	var out identity
	var bad []fieldDetail
	var d *fieldDetail
	if out.reason, d = text("reason", i.Reason, 3, 500); d != nil {
		bad = append(bad, *d)
	}
	if out.by, d = text("requested_by", i.RequestedBy, 1, 100); d != nil {
		bad = append(bad, *d)
	}
	switch {
	case i.RequestedByID == nil || strings.TrimSpace(*i.RequestedByID) == "":
		bad = append(bad, fieldDetail{Field: "requested_by_id", Issue: issueRequired})
	case !uuidRe.MatchString(*i.RequestedByID):
		bad = append(bad, fieldDetail{Field: "requested_by_id", Issue: issueMalformed})
	default:
		out.byID = *i.RequestedByID
	}
	return out, bad
}

// decodeBody reads one JSON object of the route's own members, at most maxBodyBytes: an unknown member, a second value, an empty or an over-long body is refused, and nothing of the
// input is echoed.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) *apiErr {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			return newErr(codePayloadTooLarge, "body over the limit")
		case errors.Is(err, io.EOF):
			return newErr(codeValidationFailed, "empty body", fieldDetail{Field: "body", Issue: issueRequired})
		}
		return newErr(codeValidationFailed, "body did not decode", fieldDetail{Field: "body", Issue: issueMalformed})
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return newErr(codePayloadTooLarge, "body over the limit")
		}
		return newErr(codeValidationFailed, "more than one JSON value", fieldDetail{Field: "body", Issue: issueMalformed})
	}
	return nil
}

const (
	idempotencyKeyHeader     = "Idempotency-Key"
	idempotentReplayedHeader = "Idempotent-Replayed"
)

var idemKeyRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// idempotencyKey reads the optional header: absent is fine, present must be exactly one well-formed value.
func idempotencyKey(r *http.Request) (key string, bad *apiErr) {
	vals := r.Header.Values(idempotencyKeyHeader)
	switch len(vals) {
	case 0:
		return "", nil
	case 1:
		if idemKeyRe.MatchString(vals[0]) {
			return vals[0], nil
		}
	}
	return "", newErr(codeValidationFailed, "idempotency key malformed", fieldDetail{Field: idempotencyKeyHeader, Issue: issueMalformed})
}

// fingerprint is the SHA-256 of the canonical request: length-prefixed parts, so no two requests collide by concatenation. A retry of the same request has the same fingerprint; the
// same key with anything different is a reuse.
func fingerprint(parts ...string) []byte {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return h.Sum(nil)
}

// ---- the answer ---------------------------------------------------------------------------------------------------------------------------------------------------------

type operationView struct {
	ID       *string         `json:"id"`
	Action   string          `json:"action"`
	Target   string          `json:"target"`
	At       *string         `json:"at"`
	Outcome  string          `json:"outcome"`
	Replayed bool            `json:"replayed"`
	Before   json.RawMessage `json:"before"`
	After    json.RawMessage `json:"after"`
}

func operationOf(op store.OperatorOp) operationView {
	v := operationView{Action: string(op.Action), Target: op.Target, Outcome: op.Outcome, Replayed: op.Replayed, Before: op.Before, After: op.After}
	if op.ID != "" {
		id := op.ID
		v.ID = &id
	}
	if !op.At.IsZero() {
		at := op.At.UTC().Format(time.RFC3339Nano)
		v.At = &at
	}
	if len(v.Before) == 0 {
		v.Before = json.RawMessage("null")
	}
	if len(v.After) == 0 {
		v.After = json.RawMessage("null")
	}
	return v
}

// writeResult sends `{<resource>, "operation": {...}}`: the resource part is what the store kept (a replay returns the stored first response), the operation block is built here.
func writeResult(w http.ResponseWriter, c *call, res store.OperatorResult) {
	body := map[string]json.RawMessage{}
	if err := json.Unmarshal(res.Response, &body); err != nil || body == nil {
		writeErr(w, c.rid, newErr(codeInternalError, "stored response unreadable"))
		return
	}
	opb, _ := json.Marshal(operationOf(res.Op))
	body["operation"] = opb
	if res.Op.Replayed {
		w.Header().Set(idempotentReplayedHeader, "true")
	}
	writeJSON(w, http.StatusOK, body)
}

// stamp renders a time for the API (RFC 3339, UTC); the zero time is null.
func stamp(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
