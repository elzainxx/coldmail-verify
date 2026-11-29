package operator

// errors.go — the operator subtree's error envelope. It is the module's envelope (internal/api/errors.go: `{"error": {"code", "message", "details", "request_id"}}`, a fixed message per
// code, the real cause logged against the request id and never serialized) with the codes this subtree needs. The codes the callers' surface already has keep their spelling and
// status; the others (conflict-like refusals, rate_limited) are spelled as modules 2 and 3 spell them.

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/coldmail-verify/control-plane/internal/idgen"
)

// The code enum. ADDITIVE-ONLY, like every enum of this module.
const (
	codeValidationFailed     = "validation_failed"         // 400
	codeConfigOrderingBreak  = "config_ordering_violation" // 400
	codeUnauthenticated      = "unauthenticated"           // 401
	codeNotFound             = "not_found"                 // 404
	codeMethodNotAllowed     = "method_not_allowed"        // 405
	codeIdempotencyKeyReused = "idempotency_key_reused"    // 409
	codePayloadTooLarge      = "payload_too_large"         // 413
	codeUnprocessable        = "unprocessable"             // 422
	codeRestartRequired      = "restart_required"          // 422
	codeRateLimited          = "rate_limited"              // 429
	codeInternalError        = "internal_error"            // 500
	codeUnavailable          = "unavailable"               // 503
)

// Codes lists the closed set (the document's error table is compared with it).
func Codes() []string {
	return []string{codeValidationFailed, codeConfigOrderingBreak, codeUnauthenticated, codeNotFound, codeMethodNotAllowed, codeIdempotencyKeyReused,
		codePayloadTooLarge, codeUnprocessable, codeRestartRequired, codeRateLimited, codeInternalError, codeUnavailable}
}

// The field-level issue vocabulary: fixed slugs, never free text.
const (
	issueRequired       = "required"
	issueMalformed      = "malformed"
	issueOutOfRange     = "out_of_range"
	issueNotFound       = "not_found"
	issueConflict       = "conflict"
	issueForbiddenValue = "forbidden_value"
	issueOrdering       = "ordering"
)

var fixedMessages = map[string]string{
	codeValidationFailed:     "One or more fields are invalid.",
	codeConfigOrderingBreak:  "This value would break a required ordering relationship with another dial.",
	codeUnauthenticated:      "Missing or invalid credentials.",
	codeNotFound:             "The requested resource was not found.",
	codeMethodNotAllowed:     "This method is not allowed on this path.",
	codeIdempotencyKeyReused: "This Idempotency-Key was already used for a different request.",
	codePayloadTooLarge:      "The request is larger than this endpoint accepts.",
	codeUnprocessable:        "The request is well-formed but cannot be processed.",
	codeRestartRequired:      "This setting can only be changed by restarting the service.",
	codeRateLimited:          "Too many requests.",
	codeInternalError:        "An unexpected error occurred.",
	codeUnavailable:          "The service is not ready to serve this request.",
}

var codeStatus = map[string]int{
	codeValidationFailed:     http.StatusBadRequest,
	codeConfigOrderingBreak:  http.StatusBadRequest,
	codeUnauthenticated:      http.StatusUnauthorized,
	codeNotFound:             http.StatusNotFound,
	codeMethodNotAllowed:     http.StatusMethodNotAllowed,
	codeIdempotencyKeyReused: http.StatusConflict,
	codePayloadTooLarge:      http.StatusRequestEntityTooLarge,
	codeUnprocessable:        http.StatusUnprocessableEntity,
	codeRestartRequired:      http.StatusUnprocessableEntity,
	codeRateLimited:          http.StatusTooManyRequests,
	codeInternalError:        http.StatusInternalServerError,
	codeUnavailable:          http.StatusServiceUnavailable,
}

// fieldDetail is one structured field-level problem. Field names are OUR identifiers (a body member, a header, a path parameter), never echoed input.
type fieldDetail struct {
	Field string `json:"field"`
	Issue string `json:"issue"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code      string        `json:"code"`
	Message   string        `json:"message"`
	Details   []fieldDetail `json:"details,omitempty"`
	RequestID string        `json:"request_id"`
}

// apiErr is a handler's refusal: a code, optionally a curated message that replaces the code's fixed one (a constant, never built from input), details, and the internal reason
// that is logged and never sent.
type apiErr struct {
	code    string
	message string
	details []fieldDetail
	reason  string
	retry   time.Duration // Retry-After for rate_limited
}

func newErr(code, reason string, details ...fieldDetail) *apiErr {
	return &apiErr{code: code, reason: reason, details: details}
}

func (e *apiErr) withMessage(m string) *apiErr { e.message = m; return e }

// newRequestID mints the correlation id: a bare UUIDv7, the module's own format (it is also the audit row's request_id column, a uuid).
func newRequestID() string {
	id, err := idgen.NewV7String(time.Now().UTC())
	if err != nil {
		return "00000000-0000-7000-8000-000000000000"
	}
	return id
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr writes the envelope. The reason is a fixed label chosen by the code (a SQLSTATE, a constraint name, a closed word): it must never carry a credential, a key, a request
// body or a reason text an operator typed.
func writeErr(w http.ResponseWriter, rid string, e *apiErr) {
	status, ok := codeStatus[e.code]
	if !ok {
		log.Printf("operator: BUG — unregistered code %q (request_id=%s); answering internal_error", e.code, rid)
		e.code, status = codeInternalError, http.StatusInternalServerError
	}
	msg := e.message
	if msg == "" {
		msg = fixedMessages[e.code]
	}
	log.Printf("operator error: code=%s status=%d request_id=%s reason=%q", e.code, status, rid, e.reason)
	if e.code == codeRateLimited && e.retry > 0 {
		secs := int((e.retry + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	writeJSON(w, status, errorEnvelope{Error: errorBody{Code: e.code, Message: msg, Details: e.details, RequestID: rid}})
}
