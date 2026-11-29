// Package api is the control-plane's HTTP front door (P1 §5.2). Phase 0 serves:
//   - POST /v1/verify  : token-auth + stubbed verdict (honest unknown/plausible)
//   - GET  /healthz    : liveness (no deps)
//   - GET  /readyz     : readiness (reports config summary + secret presence, NOT values)
//
// No feature logic: /v1/verify returns the Door-1 shape with a Phase-0 honest verdict; it
// does NOT run cheap layers, route, or hit a verifier-node (those are P1/P2). It proves the contract
// shape, the auth seam, and the request lifecycle skeleton.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/verdict"
	"github.com/coldmail-verify/control-plane/internal/vocab"
)

// Verifier is the request-lifecycle dependency the front door delegates to (the orchestrator).
// An interface so tests can inject a fake without a DB.
type Verifier interface {
	Verify(ctx context.Context, rawEmail string, def *policy.Definition) (verdict.Response, error)
}

// Pinger is the narrow readiness probe the front door needs: can the database be reached RIGHT NOW
// (fix-plan item 10 / contract §1.9.1, satisfied by *store.PG). One method, so readiness cannot
// accidentally acquire the ability to read or write anything.
//
// WHY IT EXISTS AT ALL. Before item 10, /readyz checked only that the pepper secret had loaded, so
// the control-plane reported `ready` while every POST /v1/verify answered 503 for a missing store —
// the contract calls that "worse than no readiness endpoint, because orchestrators act on it". The
// serving predicate and the readiness predicate had drifted apart; this closes the gap by making
// readiness ping the same dependency the serving path needs.
//
// nil => no DB configured or the open failed (main.go's buildAPI returns early on both), which is
// itself the honest NOT-ready answer. A nil Pinger reports the `db` check false rather than
// omitting it: an absent check would let a monitor read "no news is good news" off a body that is
// actually describing an unserviceable process.
type Pinger interface {
	Ping(ctx context.Context) error
}

// CallerAuth is the narrow per-caller key lookup the front door needs (PN-13, satisfied by
// store.Store). Injected so api tests use a fake without a DB. nil => per-caller auth not wired
// (the legacy static-token path governs; the bulk endpoint is then unavailable).
type CallerAuth interface {
	// ownerUserID is the PLATFORM user the key acts for (api_callers.user_id, 0013 / item 1) — the
	// job-owner value, resolved from the CREDENTIAL so no request body can assert it.
	LookupCaller(ctx context.Context, keySHA256 []byte, now time.Time) (callerID, ownerUserID string, ok bool, err error)
}

// BulkSubmitter enqueues a bulk submission and returns a job handle + counts (§7.1, satisfied by
// *queue.Enqueuer). Each input row carries the caller's optional item_id (A1). callerRef is the opaque
// platform correlation string (§7.6). ownerUserID is the authenticated key's platform user, stamped onto
// the job (0013). Injected so tests use a fake without a real queue/DB.
type BulkSubmitter interface {
	SubmitBulkRows(ctx context.Context, rows []queue.BulkRow, def *policy.Definition, callerRef, ownerUserID string) (queue.BulkResult, error)
	// SubmitBulkRowsKeyed is SubmitBulkRows for a request that carries a valid Idempotency-Key (0019, owner ruling OD-6/OD-8). The key is scoped to
	// idem.CallerID, which the handler takes from the credential. A repeat of the key with the same request returns the ORIGINAL job
	// (BulkResult.Replayed) and creates nothing; the key with another request is queue.ErrIdempotencyKeyReused.
	SubmitBulkRowsKeyed(ctx context.Context, rows []queue.BulkRow, def *policy.Definition, callerRef, ownerUserID string, idem queue.IdemInput) (queue.BulkResult, error)
}

var _ BulkSubmitter = (*queue.Enqueuer)(nil) // the production submitter satisfies the keyed half too

// JobReader reads job progress + paginated results (§7.1, satisfied by store.Store). The results
// are byte-identical /v1/verify verdict objects (Door 1).
//
// EVERY METHOD TAKES ownerUserID (0013 / fix-plan item 1, D1; contract §1.4). Before that the three
// signatures took jobID alone, and the handlers held an authenticated caller they discarded — so any
// key could read any job's status and verdicts. Widening the INTERFACE, not just the SQL, is the
// point: a JobReader implementation (including a test fake) can no longer be written that ignores
// tenancy without visibly dropping a parameter.
type JobReader interface {
	GetJob(ctx context.Context, jobID, ownerUserID string) (store.JobRow, bool, error)
	JobCompletion(ctx context.Context, jobID, ownerUserID string) (complete bool, total, settled int, err error)
	// JobStatusSnapshot is what GET /v1/jobs/{id} reports, read in ONE consistent snapshot (0019): the job, whether it is complete and its totals.
	// The status route is built from it and from nothing else, so the totals can never be assembled from two reads.
	JobStatusSnapshot(ctx context.Context, jobID, ownerUserID string) (store.JobSnapshot, bool, error)
	ListJobResults(ctx context.Context, jobID, ownerUserID, cursor string, limit int) ([]store.WorkItemResult, string, error)
}

var _ JobReader = (store.Store)(nil) // the store satisfies the reader, snapshot included

// JobCanceller cancels a bulk job on behalf of its owner (0020, ADR-0023; POST /v1/jobs/{id}/cancel; satisfied by store.Store). It is a SEPARATE interface
// from JobReader on purpose: a reader cannot change anything, a canceller can, and a server whose job store is read-only (a test fake) must answer the
// cancel route with 503 rather than appear to cancel. WithBulk attaches it when the job store implements it. Like every job method it takes ownerUserID,
// and a job that is not the caller's is known=false, indistinguishable from an absent one.
type JobCanceller interface {
	CancelJob(ctx context.Context, jobID, ownerUserID string) (outcome vocab.CancelOutcome, known bool, err error)
}

var _ JobCanceller = (store.Store)(nil) // the store satisfies the canceller

// callerIDKey is the context key under which an authenticated caller_id is stashed (never PII —
// GAP-36; the platform holds the user↔caller_id map). Distinct type so it can't collide.
type callerIDKey struct{}

// Server holds the wired dependencies. Deps are interfaces/values, so tests inject fakes.
type Server struct {
	cfg          config.Config
	secrets      *secrets.Secrets
	hasher       *hash.Hasher  // may be nil if no pepper loaded (readiness reports it)
	verifier     Verifier      // nil until the store+orchestrator are wired (readiness reports it)
	callerAuth   CallerAuth    // nil => per-caller auth not wired (legacy static token governs)
	bulk         BulkSubmitter // nil => bulk endpoint unavailable (returns 503)
	jobs         JobReader     // nil => job endpoints unavailable
	canceller    JobCanceller  // nil => the cancel route answers 503 (set by WithBulk when the job store can cancel)
	pinger       Pinger        // nil => no DB reachable; /readyz reports db:false (item 10)
	bulkMaxAddrs int           // §7.5 submission cap; 0 => the built-in safe hard cap (dial UNSET)
	defPolicy    *policy.Definition
	// optOutPolicy is the SECOND served policy: the default's twin without the `external` block (ADR-0024; the per-user vendor opt-out). nil => the module
	// serves exactly one policy, and describe publishes no vendor_fallback.opt_out_policy.
	optOutPolicy *policy.Definition
	now          func() time.Time
	// getenv is the environment lookup behind vendor_fallback.reachable (the vendor key is looked up, by PRESENCE only, in the variable the key dial names).
	// os.Getenv in production; WithEnv replaces it so a test can flip the key without touching the process environment.
	getenv func(string) string

	// The queue part of readiness is DECLARED, never defaulted: queueDeclared is false on every server
	// that never called WithQueueStatus, and such a server's /readyz is exactly what it was before this
	// field existed (no `queue` check, no `reasons`). See WithQueueStatus.
	queueDeclared bool
	queueReady    bool
	queueReason   string // why the queue is not ready; only read when queueDeclared && !queueReady

	// live is the ONE accessor of the dials that can change while the process runs (ADR-0026). Every read of the configuration goes through config(); nothing in this package
	// keeps a copy of a dial. nil only on a Server not built by New, which falls back to cfg.
	live *config.Live
	// operator holds the operator API's routes (Docs/operator-api.md) when it is enabled; nil means the subtree does not exist and every /v1/admin/ path is the ordinary 404.
	operator []OperatorRoute
}

// New wires the server. A nil hasher/verifier is allowed for a build smoke (no pepper / no
// DB); /readyz reports "not ready" and /v1/verify returns 503 rather than pretending.
func New(cfg config.Config, sec *secrets.Secrets, hasher *hash.Hasher) *Server {
	return &Server{cfg: cfg, live: config.NewLive(cfg), secrets: sec, hasher: hasher, now: time.Now, getenv: os.Getenv}
}

// WithEnv replaces the environment lookup GET /v1/describe uses to see whether the vendor key variable is set (default os.Getenv). A nil lookup is an empty
// environment. Only the PRESENCE of the key is ever read from it; the value is neither stored nor served.
func (s *Server) WithEnv(getenv func(string) string) *Server {
	s.getenv = getenv
	return s
}

// WithVerifier attaches the orchestrator + the default policy (the real /v1/verify path).
func (s *Server) WithVerifier(v Verifier, def *policy.Definition) *Server {
	s.verifier = v
	s.defPolicy = def
	return s
}

// WithOptOutPolicy attaches the second served policy: the default policy's twin WITHOUT the `external` block (policy.ColdEmailNoVendorDefinition,
// ADR-0024), under which a job can never reach the paid vendor. Once attached, a sync verify or a bulk job may name it in `policy`, and GET /v1/describe
// publishes its key as `vendor_fallback.opt_out_policy`. Call it only when the policy is also resolvable by the queue drainer (main.go's policyResolver)
// and its record is in the store: a name the module accepts must be a name it can run. A definition that still carries an escalating `external` block is
// refused (nil is kept): attaching it would publish a policy as an opt-out that is not one.
func (s *Server) WithOptOutPolicy(def *policy.Definition) *Server {
	if def == nil || !def.OptsOutOfVendor() {
		s.optOutPolicy = nil
		return s
	}
	s.optOutPolicy = def
	return s
}

// policyNamed resolves the `policy` field of a verify or bulk request to the definition that governs it. "" is the default policy (an omitted field and the
// default's key are one request); the second served policy's key selects the opt-out twin; any other name is not served (ok=false), exactly as before the
// second policy existed. The version is never named by a caller: it is the one the build serves.
func (s *Server) policyNamed(name string) (def *policy.Definition, ok bool) {
	switch {
	case s.defPolicy != nil && (name == "" || name == s.defPolicy.Key):
		return s.defPolicy, true
	case s.optOutPolicy != nil && name == s.optOutPolicy.Key:
		return s.optOutPolicy, true
	}
	return nil, false
}

// WithPinger attaches the readiness DB probe (fix-plan item 10). Separate from WithVerifier even
// though main.go calls both with the same *store.PG, because the two answer different questions:
// the verifier is what /v1/verify DELEGATES to, the pinger is what /readyz MEASURES. Wiring them
// through one setter would make it impossible to test a server that can serve but whose DB has
// since gone away — which is exactly the state readiness exists to report.
func (s *Server) WithPinger(p Pinger) *Server {
	s.pinger = p
	return s
}

// WithCallerAuth attaches the per-caller key lookup (PN-13). Once wired, a valid per-caller key
// authenticates any endpoint; the bulk surface REQUIRES one (the legacy static token is rejected
// there). The sync /v1/verify additionally accepts the legacy static token during transition.
func (s *Server) WithCallerAuth(c CallerAuth) *Server {
	s.callerAuth = c
	return s
}

// WithBulk attaches the P5 bulk submitter + job reader (§7). The bulk routes are served only when
// both are wired AND per-caller auth is present (PN-13 gates the bulk-PII surface). A nil pair
// leaves the bulk endpoints returning 503 (honest not-ready), never a fabricated handle. maxAddrs
// is the §7.5 submission-backpressure cap; <=0 => use the built-in safe hard cap (the dial is
// owner-OQ/UNSET, so an operator hasn't tuned it — we still bound the surface, never unbounded).
func (s *Server) WithBulk(b BulkSubmitter, j JobReader, maxAddrs int) *Server {
	s.bulk = b
	s.jobs = j
	s.canceller = nil
	if c, ok := j.(JobCanceller); ok { // the production store and the in-memory store both cancel; a read-only fake does not (the route is then 503)
		s.canceller = c
	}
	if maxAddrs > 0 {
		s.bulkMaxAddrs = maxAddrs
	}
	return s
}

// WithQueueStatus DECLARES that this server has a queue subsystem, and whether it is ready. Once
// declared, /readyz carries `checks.queue`, `ready` additionally requires queueReady, and a not-ready
// queue adds `"reasons": ["queue: <reason>"]` so the operator is told WHICH dependency is missing.
//
// WHY THIS EXISTS. buildQueue in main.go has three early returns (no TM_QUEUE_ADDR_KEY, cipher init
// failed, drainer init failed). On each, the bulk/job routes are either unwired (503 `unavailable`
// to an authenticated caller) or enqueue-without-draining, yet /readyz used to answer 200 `ready`,
// because it only checked the pepper and the DB ping. Readiness is the predicate an orchestrator or
// the platform acts on; one that says ready while the job routes cannot work is the same
// readiness-vs-serving drift item 10 closed for the DB (see Pinger).
//
// WHY AN EXPLICIT DECLARATION RATHER THAN INFERRING FROM s.bulk != nil. A server that never had a
// queue (every test that builds one by hand, a build smoke) must keep answering exactly as before;
// "no bulk wired" is not by itself evidence that someone intended a queue. Only main.go's buildQueue
// knows the queue was intended, so it is the one that says so. The status is fixed at boot (the key
// and the drainer are boot-time facts), unlike the DB ping, which is live per request. A second call
// replaces the first (last declaration wins).
//
// reason is operator-facing and is served on an UNAUTHENTICATED endpoint: it must name the missing
// or broken input, never carry a secret value.
func (s *Server) WithQueueStatus(ready bool, reason string) *Server {
	s.queueDeclared = true
	s.queueReady = ready
	s.queueReason = reason
	return s
}

// Route is one served endpoint: the ServeMux pattern and the handler behind it.
//
// WHY A SLICE AND NOT SIX mux.HandleFunc CALLS (fix-plan item 14). The senders gate served-set ==
// documented-set in CI; M1 had no such gate, so a route could be added, removed, or renamed with
// nothing but a human noticing that Docs no longer matched. Go's ServeMux cannot be asked which
// patterns it holds, so the alternative was a check that GREPS this file for `mux.HandleFunc(` —
// and a source-scanning check narrower than the property it guards is a defect shape this project
// has already hit (a config-consumption gate satisfied by a TODO naming the key). Declaring the
// table makes the served set the COMPILER'S view: Routes() is what Handler() serves, by
// construction, because Handler() is a loop over it. The gate reads the same slice the server runs,
// which is the same reason the test-execution gate reads `go test -list` instead of a literal.
//
// WHAT ENFORCES THE ABOVE (routes_contract_test.go, all four run on every `go test`):
//
//   - TestRoutes_ServedSetMatchesTheDocumentedSet — Routes() vs the Docs/api-contract.md table, in
//     BOTH directions. Adding a route here without documenting it fails; documenting one that is not
//     served fails too.
//   - TestRoutes_HandlerServesExactlyTheRouteTable — every pattern dispatches, and unclaimed paths
//     get the envelope's 404.
//   - TestRoutes_WrongVerbIsTheEnvelopeNotServeMuxsPlainText — 30 wrong-verb combinations, derived
//     from this slice, all in the envelope with a correct Allow.
//   - TestRoutes_HandlerIsALoopOverRoutes — the structural half: exactly three mux.HandleFunc
//     registrations in this package. A fourth means a route bypassed this slice, which the three
//     tests above CANNOT see (verified: B83 left them green while this one went red).
type Route struct {
	// Pattern is the Go 1.22+ ServeMux pattern, METHOD first: "GET /v1/jobs/{id}".
	Pattern string
	handler http.HandlerFunc
}

// Method returns the verb half of the pattern ("GET"), Path the rest ("/v1/jobs/{id}").
func (r Route) Method() string { m, _, _ := strings.Cut(r.Pattern, " "); return m }

// Path returns the path half of the pattern, wildcards included.
func (r Route) Path() string { _, p, _ := strings.Cut(r.Pattern, " "); return p }

// Routes is the SERVED SURFACE — the single source of truth for what this module answers.
// Handler() serves exactly these and nothing else.
func (s *Server) Routes() []Route {
	return []Route{
		{"POST /v1/verify", s.handleVerify},
		// P5 bulk (§7): the async submission → handle → progress → results lifecycle. These are the
		// bulk-PII surface — auth REQUIRES a per-caller key (PN-13); the legacy static token is rejected.
		{"POST /v1/verify/bulk", s.handleBulkSubmit},
		{"GET /v1/jobs/{id}", s.handleJobStatus},
		{"GET /v1/jobs/{id}/results", s.handleJobResults},
		// 0020 (owner ruling C2, ADR-0023): cancel a bulk job. Authenticated and tenant-scoped exactly like the two reads above; idempotent.
		{"POST /v1/jobs/{id}/cancel", s.handleJobCancel},
		// 0019 (partial Tier 4, owner ruling OD-6/OD-8): the module's self-description, in the shape family of modules 2 and 3 (describe.go).
		{"GET /v1/describe", s.handleDescribe},
		{"GET /healthz", s.handleHealthz},
		{"GET /readyz", s.handleReadyz},
	}
}

// Handler builds the mux. Kept explicit (stdlib) — no framework dependency.
//
// THE 405/404 FALLBACKS ARE THIS MODULE'S, NOT ServeMux's (fix-plan item 14 / module 3's audit D17,
// found here while adopting the senders' route gate). Measured on this tree before the fix:
//
//	GET    /v1/verify -> 405 text/plain "Method Not Allowed\n"   (no code, no request_id)
//	GET    /v1/nope   -> 404 text/plain "404 page not found\n"
//
// Item 18 unified 26 hand-rolled error sites into one coded envelope with a correlatable
// request_id — and could not see these two, because they never reach a handler. So a client doing
// body.error.code on any non-2xx nil-deref'd on every wrong verb and every typo'd path, and there
// was no id to grep. Registering "/" and per-path method fallbacks routes both through the same
// writeErr as everything else.
//
// The fallbacks are derived from Routes(), never hand-listed: the allowed-methods set per path comes
// from the table, so a new route gets a correct Allow header with no second list to keep in step.
// The pattern "/" is ServeMux's least-specific match, so it catches only what no real route claimed.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Which verbs each path serves, from the route table itself.
	byPath := map[string][]string{}
	for _, rt := range s.servedRoutes() {
		mux.HandleFunc(rt.Pattern, rt.handler)
		byPath[rt.Path()] = append(byPath[rt.Path()], rt.Method())
	}

	// A real path with a verb it does not serve: 405 + Allow, in the envelope.
	//
	// Registered as a METHOD-LESS pattern per path, which ServeMux treats as less specific than any
	// method-qualified one, so this is reached only for the verbs the table does not claim. GET also
	// implies HEAD in ServeMux, and Allow reports that, matching what the mux will actually answer.
	for path, methods := range byPath {
		allow := append([]string(nil), methods...)
		for _, m := range methods {
			if m == http.MethodGet {
				allow = append(allow, http.MethodHead)
			}
		}
		sort.Strings(allow)
		allowHdr := strings.Join(allow, ", ")
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			// Allow is set BEFORE writeErr, since writeErr writes the status line.
			w.Header().Set("Allow", allowHdr)
			if strings.HasPrefix(r.URL.Path, operatorPrefix) {
				w.Header().Set("Cache-Control", "no-store") // every answer of the operator subtree, the wrong-verb one included (Docs/operator-api.md)
			}
			writeErr(w, codeMethodNotAllowed,
				"wrong verb "+r.Method+" on "+r.URL.Path+" (served: "+allowHdr+")")
		})
	}

	// Anything else: 404 in the envelope, with the SAME code and message a real-but-absent resource
	// gets. An unknown path and a job owned by someone else must be indistinguishable (D1 tenancy),
	// and that only holds if this fallback does not announce itself as a routing miss.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, codeNotFound, "no route for "+r.Method+" "+r.URL.Path)
	})
	return mux
}

type verifyRequest struct {
	Email  string `json:"email"`
	Policy string `json:"policy,omitempty"`
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	// Sync /v1/verify: a per-caller key OR (during transition) the legacy static token authenticates
	// (requirePerCaller=false). The bulk-PII surface (requirePerCaller=true) is handled separately.
	// The owner id is not used here: /v1/verify is synchronous and stores no job, so there is
	// nothing to own. It is discarded EXPLICITLY rather than by an unnamed `_` so that the contrast
	// with the bulk path below is visible — that path's `_ = callerID` was precisely D1.
	callerID, _, ok := s.authenticate(r, false)
	if !ok {
		writeErr(w, codeUnauthenticated, "auth rejected: no valid per-caller key or legacy token")
		return
	}
	if callerID != "" {
		r = r.WithContext(context.WithValue(r.Context(), callerIDKey{}, callerID))
	}
	// Front-door mode (kill-switch Rung 4): BOTH sub-modes stop the sync surface, because there is no
	// deferred form of a synchronous answer. /v1/verify has no job handle to return and no queue row
	// to defer into — its response IS the verdict. At a rung whose definition is "verdict production
	// disabled", the only two things this handler could do are produce a verdict anyway (defeating
	// the rung) or return 200 with something that is not a verdict (a fabricated answer, forbidden
	// by Doors 1 and 2). So it returns the explicit unavailable envelope, and the bulk surface —
	// which DOES have somewhere to defer to — keeps accepting. That asymmetry is the rung working as
	// specified, not an inconsistency: "either a job handle + paused job status (accept-and-defer),
	// or an explicit unavailable response (reject)" (history/kill-switch-ladder.md Rung 4).
	//
	// Before fix-plan item 4 this compared only against FrontDoorReject, so accept_and_defer served
	// verdicts at full capability (D2).
	if s.config().KillSwitch.VerdictProductionPaused() {
		writeErr(w, codePaused, "kill-switch Rung 4 pulled (TM_FRONTDOOR_MODE)")
		return
	}
	var req verifyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.Email == "" {
		writeErr(w, codeValidationFailed, "verify: email missing or body undecodable", fieldDetail{Field: "email", Issue: issueRequired})
		return
	}

	// The real request lifecycle runs in the orchestrator (cache → policy → cheap layers →
	// score → LOG → cache → respond). If it isn't wired (no DB/pepper), we are NOT ready —
	// return 503 rather than a fabricated verdict (Door 2: never a verdict we can't log).
	if s.verifier == nil || s.defPolicy == nil {
		writeErr(w, codeUnavailable, "orchestrator or policy not wired (no DB/pepper)")
		return
	}
	// The module serves the default policy and, since ADR-0024, its twin without the `external` block (the per-user vendor opt-out). A request naming any
	// other policy is not-found, exactly as it always was (the seam for more policies exists in the store/§4.6).
	def, served := s.policyNamed(req.Policy)
	if !served {
		writeErr(w, codeValidationFailed, "request named a policy this build does not serve", fieldDetail{Field: "policy", Issue: issueNotFound})
		return
	}

	resp, err := s.verifier.Verify(r.Context(), req.Email, def)
	if err != nil {
		if errors.Is(err, orchestrator.ErrNotReady) {
			writeErr(w, codeUnavailable, "orchestrator or policy not wired (no DB/pepper)")
			return
		}
		// A processing failure must NOT become a fabricated verdict — surface 500 honestly.
		writeErr(w, codeInternalError, "orchestrator Verify failed")
		return
	}
	if !resp.Valid() {
		// Defensive: never emit an out-of-contract response (Door 1/4). Should be impossible.
		//
		// Its own code, not internal_error (item 18): this is the one 500 that means "a Door-1 shape
		// check failed," and it must never be lost in generic internal noise. It also REUSES the
		// verdict's own request_id rather than minting a fresh one, so the error body, the LOG row
		// the orchestrator already wrote, and this log line all name the same id — the correlation
		// item 18 exists to provide. Meta.RequestID is empty only if the verdict lacked one, and
		// writeErrWithID mints a fallback in that case.
		writeErrWithID(w, resp.Meta.RequestID, codeContractViolation,
			"orchestrator returned a verdict that failed Valid() — Door-1 shape violation")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// bulkRequest is the /v1/verify/bulk body. The work list is given as EXACTLY ONE of `addresses` (the
// original shape: bare addresses, rows with no label) or `items` (each row an {item_id, address}, so the
// caller can map every result back to its own row; A1 — see bulk_rows.go and Docs/bulk-item-identity.md);
// policy names the governing policy (default when empty); caller_ref is an OPAQUE correlation string the
// brain echoes but never interprets (§7.6/GAP-36 — NOT a user id; the platform maps its users↔caller_ref).
// There is deliberately NO CSV, filename, or credits here (the two-job boundary); item_id is the caller's
// own opaque row label, stored and echoed, never interpreted.
type bulkRequest struct {
	Addresses []string          `json:"addresses"`
	Items     []bulkItemRequest `json:"items"`
	Policy    string            `json:"policy,omitempty"`
	CallerRef string            `json:"caller_ref,omitempty"`
}

// maxBulkAddresses is the built-in safe hard cap on one submission (§7.5 backpressure) used when the
// TM_QUEUE_BULK_MAX_ADDRESSES dial is UNSET (owner-OQ). It bounds the surface so an unbounded upload
// can't exhaust the brain/DB even before an operator tunes the dial; a Set dial overrides it via
// s.bulkMaxAddrs. Over-limit → 413 with a clear message, never a silent truncation.
const maxBulkAddresses = 100_000

// bulkAddressCap returns the effective per-submission cap: the configured dial when Set, else the
// built-in hard cap. Never unbounded (the dial being UNSET does not mean "no limit").
func (s *Server) bulkAddressCap() int {
	// The dial is live (ADR-0026: queue_bulk_max_addresses): read per request through the accessor; the value WithBulk was given at start is what applies when the dial is unset.
	if d := s.config().Dials.QueueBulkMaxAddresses; d.Set && d.Value > 0 {
		return d.Value
	}
	if s.bulkMaxAddrs > 0 {
		return s.bulkMaxAddrs
	}
	return maxBulkAddresses
}

// handleBulkSubmit is POST /v1/verify/bulk (§7.1): authenticate with a PER-CALLER key (PN-13 —
// this is the bulk-PII surface; the legacy static token is rejected here), enqueue the work, and
// return 202 + a job handle IMMEDIATELY (no inline verdicts, no SMTP — the drainer runs it later
// through the identical P4 gates). The verdict shape is unchanged (Door 1); this is a NEW sibling
// endpoint, not a change to /v1/verify.
func (s *Server) handleBulkSubmit(w http.ResponseWriter, r *http.Request) {
	// PN-13: the bulk surface REQUIRES a per-caller key (requirePerCaller=true).
	callerID, ownerUserID, ok := s.authenticate(r, true)
	if !ok {
		writeErr(w, codeUnauthenticated, "auth rejected: no valid per-caller key or legacy token")
		return
	}
	// Rung 4 REJECT stops here; Rung 4 ACCEPT-AND-DEFER deliberately does NOT (that is the whole
	// distinction between the two sub-modes — see FrontDoorDeferring). A deferred submission is
	// accepted, sealed, and stored durably in work_items exactly as normal; the only difference is
	// that the drainer will not pick it up until the rung is released. The 202 below carries
	// "processing_paused": true so the caller is TOLD, rather than watching a job sit at zero settled
	// with no explanation.
	if s.config().KillSwitch.FrontDoorRejecting() {
		writeErr(w, codePaused, "kill-switch Rung 4 pulled (TM_FRONTDOOR_MODE)")
		return
	}
	if s.bulk == nil || s.defPolicy == nil {
		writeErr(w, codeUnavailable, "orchestrator or policy not wired (no DB/pepper)")
		return
	}
	// 0019 (owner ruling OD-6/OD-8): an OPTIONAL Idempotency-Key header. Judged before the body is read (a bad header is a bad request whatever the
	// body holds, and it is cheap to say so first). Absent: today's behaviour, byte for byte. Present and not 1..128 characters of [A-Za-z0-9._:-]
	// (or given more than once): 400 with the envelope.
	idemKey, hasIdemKey, idemOK := idempotencyKeyOf(r)
	if !idemOK {
		writeErr(w, codeValidationFailed, "bulk submit: the Idempotency-Key header is not one value of 1..128 characters of [A-Za-z0-9._:-]",
			fieldDetail{Field: idempotencyKeyHeader, Issue: issueMalformed})
		return
	}
	// Bound the body (a 100k-row list; generous cap, still bounded — see maxBulkBodyBytes).
	var req bulkRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBulkBodyBytes)).Decode(&req); err != nil {
		writeErr(w, codeValidationFailed, "bulk submit: body did not decode", fieldDetail{Field: "body", Issue: issueMalformed})
		return
	}
	// Exactly one of `addresses` / `items` (A1). Both or neither is a 400 that names the fields; the
	// original `addresses`-only request is unchanged (and an empty `addresses` is still `required`).
	if details := bulkShapeErrors(req); details != nil {
		writeErr(w, codeValidationFailed, "bulk submit: exactly one of addresses / items must be given and non-empty", details...)
		return
	}
	// THE FIELD THE ROW COUNT BELONGS TO: the cap and its error name whichever shape was submitted.
	rowsField, rowCount := "addresses", len(req.Addresses)
	if req.Items != nil {
		rowsField, rowCount = "items", len(req.Items)
	}
	if cap := s.bulkAddressCap(); rowCount > cap {
		// THE SECOND SHAPE (audit classification 2.7). This was the one route answering in a
		// different envelope entirely — `{error, max, got}` — so a client had to special-case it.
		// The cap and the submitted count are genuinely useful to a caller, so they are not
		// dropped: they move into the internalReason (for the operator's log line) and the caller
		// learns WHICH field was out of range through details[], which is the envelope's own
		// mechanism for exactly this. No free-text channel, no bespoke shape.
		writeErr(w, codePayloadTooLarge,
			fmt.Sprintf("bulk submit: %d %s exceeds the cap of %d", rowCount, rowsField, cap),
			fieldDetail{Field: rowsField, Issue: issueOutOfRange})
		return
	}
	// The governing policy: the default's, or the opt-out twin's (ADR-0024). Any other name is refused as it always was. Everything below that depends on the
	// policy (the job's and the work items' policy key and version, the idempotency identity of every row and the request fingerprint) is taken from `def`.
	def, served := s.policyNamed(req.Policy)
	if !served {
		writeErr(w, codeValidationFailed, "request named a policy this build does not serve", fieldDetail{Field: "policy", Issue: issueNotFound})
		return
	}
	// item_id rules (non-blank, <= 200 bytes, no control characters, unique in the request). A bad
	// item_id is a bad REQUEST (400, naming each offending ordinal); a bad ADDRESS never is — that row
	// is reported as malformed with its ordinal and the rest of the job proceeds.
	if req.Items != nil {
		if details := validateItemIDs(req.Items); details != nil {
			writeErr(w, codeValidationFailed, "bulk submit: item_id rejected on one or more rows", details...)
			return
		}
	}
	// callerID is the authenticated principal, derived from the key. It scopes the Idempotency-Key (below); rate-limiting/attribution by it is a later dial.

	// OWNERSHIP IS STAMPED HERE (0013 / fix-plan item 1, D1). ownerUserID comes from
	// authenticate() → LookupCaller → api_callers.user_id — the CREDENTIAL. req.CallerRef, one
	// argument to its left, comes from the BODY and is untrusted; the two must never be confused
	// (see SubmitBulk's own note). This line is what makes the three read predicates meaningful:
	// without a stamped owner every job would be ownerless and no caller could read anything.
	//
	// Note what is NOT here: any read of an owner/user/tenant field off req. There is no such field
	// on bulkRequest, and adding one would be the regression — decodeStrict-style unknown-field
	// rejection is not in play on this endpoint, so a `user_id` in the body is silently ignored
	// today. That is the correct behaviour for a credential-based module, and the cross-tenant test
	// asserts it stays that way.
	var res queue.BulkResult
	var err error
	if hasIdemKey {
		// KEYED (0019): scoped to the AUTHENTICATED caller (callerID, from the credential), never to anything in the body. A repeat with the same
		// request is the ORIGINAL job (res.Replayed); the same key with another request creates nothing and is a 409.
		res, err = s.bulk.SubmitBulkRowsKeyed(r.Context(), bulkRows(req), def, req.CallerRef, ownerUserID, queue.IdemInput{CallerID: callerID, Key: idemKey})
	} else {
		res, err = s.bulk.SubmitBulkRows(r.Context(), bulkRows(req), def, req.CallerRef, ownerUserID)
	}
	if err != nil {
		if errors.Is(err, queue.ErrIdempotencyKeyReused) {
			writeErr(w, codeIdempotencyKeyReused, "bulk submit: the Idempotency-Key already holds a job of a different request",
				fieldDetail{Field: idempotencyKeyHeader, Issue: issueConflict})
			return
		}
		writeErr(w, codeInternalError, "bulk submit: store write failed")
		return
	}
	if res.Replayed {
		// The answer below is the ORIGINAL answer: this response header is how a caller (and a log) can tell a replay from a first answer.
		w.Header().Set(idempotentReplayedHeader, "true")
	}
	// 202 Accepted + the handle. counts are over INPUT ROWS and add up (A2): total = enqueued +
	// duplicate + malformed, where `duplicate` is a row that shared an earlier row's check IN THIS JOB
	// (never another job's). Malformed inputs are reported, not silently dropped (§7.6 boundary — the
	// platform decides how to present them): counts.malformed is the exact number, malformed_rows names
	// up to 1000 of them by ordinal (and item_id), and malformed_rows_truncated says whether that list
	// was cut. Every malformed row is ALSO a result (invalid / invalid_syntax) in GET .../results, served
	// from its own LOG row, which SubmitBulkRows has already committed (Door 2: logged before returned).
	//
	// processing_paused is the Rung-4 accept-and-defer disclosure (fix-plan item 4): the work is
	// stored, and the drainer is stopped, so this job will report zero progress until the rung is
	// released. It is ADDITIVE (a new key on a P5 envelope; Door 1 governs the verdict object, which
	// is untouched) and DERIVED from live config on every response — never stored on the job row.
	// Deriving it is the load-bearing choice twice over: a stored flag would still read "paused"
	// after the rung was released (a job would lie about the present), and a hardcoded false would be
	// the same class of inert control this item exists to remove.
	malformedRows := make([]malformedRowJSON, len(res.MalformedRows)) // never null: an empty list is []
	for i, m := range res.MalformedRows {
		malformedRows[i] = malformedRowJSON{Ordinal: m.Ordinal, ItemID: m.ItemID}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id": res.JobID,
		"status": "accepted",
		"counts": map[string]int{
			"total": res.Total, "enqueued": res.Enqueued, "duplicate": res.Duplicate, "malformed": res.Malformed,
		},
		"malformed_rows":           malformedRows,
		"malformed_rows_truncated": res.MalformedRowsTruncated,
		"processing_paused":        s.config().KillSwitch.VerdictProductionPaused(),
	})
}

// handleJobStatus is GET /v1/jobs/{id} (§7.1): coarse brain-side progress (counts + status),
// NOT a live per-row feed (that's the platform's job, §7.6). Completion is judged AUTHORITATIVELY
// (NOT EXISTS a non-terminal item, GAP-38), never the denormalized counter.
func (s *Server) handleJobStatus(w http.ResponseWriter, r *http.Request) {
	// 0013 / item 1: the authenticated key's platform user is now USED, not discarded. Every read
	// below is scoped to it.
	_, ownerUserID, ok := s.authenticate(r, true)
	if !ok {
		writeErr(w, codeUnauthenticated, "auth rejected: no valid per-caller key or legacy token")
		return
	}
	// A job id that is not a UUID is a bad request, answered here and never handed to the database (0019, A3: it used to reach Postgres, whose
	// `invalid input syntax for type uuid` surfaced as a 500). A well-formed id that names no job (or one that is not the caller's) is still the
	// 404 below. Judged after authentication, so a stranger learns the shape rule only with a valid key.
	jobID := r.PathValue("id")
	if !isUUID(jobID) {
		writeErr(w, codeValidationFailed, "job status: the job id in the path is not a UUID", fieldDetail{Field: "id", Issue: issueMalformed})
		return
	}
	if s.jobs == nil {
		writeErr(w, codeUnavailable, "orchestrator or policy not wired (no DB/pepper)")
		return
	}
	// ONE consistent read (0019): the job, whether it is complete, and the totals all come from a single snapshot, so `complete`, `counts` and
	// `totals` can never disagree with each other the way separate reads could while the drainer settles items.
	snap, known, err := s.jobs.JobStatusSnapshot(r.Context(), jobID, ownerUserID)
	if err != nil {
		writeErr(w, codeInternalError, "job status: snapshot read failed")
		return
	}
	if !known {
		// 404 FOR BOTH "no such job" AND "not your job" — the same status, the same body, byte for
		// byte (fix-plan item 1: "Return 404, not 403"). A 403 here would confirm the id exists,
		// turning a job id into something worth guessing at; identical 404s mean a cross-tenant
		// probe learns exactly nothing. This mirrors the senders' no-existence-disclosure posture.
		writeErr(w, codeNotFound, "job absent, or owned by a different caller (tenancy scoping, D1)")
		return
	}
	body, err := s.jobStatusBody(jobID, snap)
	if err != nil {
		// The store handed back numbers that contradict each other. Say so (500) rather than serve a total a caller would act on.
		writeErr(w, codeContractViolation, "job status: the totals are inconsistent: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// jobStatusBody builds the answer of GET /v1/jobs/{id} from ONE snapshot, and is also the body of the cancel route's answer (which adds `cancel_outcome`), so
// the two can never describe a job differently. It refuses (error) a snapshot whose totals break their identities (checkTotals).
func (s *Server) jobStatusBody(jobID string, snap store.JobSnapshot) (map[string]any, error) {
	job, complete, totals := snap.Job, snap.Complete, snap.Totals
	if err := checkTotals(totals); err != nil {
		return nil, err
	}
	total, settled := job.TotalCount, totals.Settled
	status := job.Status
	if complete && status != string(vocab.JobComplete) && status != string(vocab.JobCompleteWithUnknowns) {
		status = string(vocab.JobComplete) // authoritative completion overrides a stale stored 'running'
	}
	// Rung 4 promises "a job handle + 'processing paused' job status" (history/kill-switch-ladder.md). It is
	// reported as an ADDITIVE BOOLEAN, deliberately NOT as a new `status` value: the job-status
	// vocabulary is a closed set with a DB CHECK constraint (0009: submitted|running|complete|
	// complete_with_unknowns), and minting a fifth value would change a persisted vocabulary — a
	// one-way door — to express a transient operational state. A pause is not a state the job is IN;
	// it is a statement about the system the job is waiting on, which is why the same key with the
	// same derivation also appears on the 202 submit envelope.
	//
	// counts are over INPUT ROWS (0018, A2): total = every row of the submission (malformed and duplicate
	// rows included), settled = the rows that have a verdict (their work item is settled or dead, or they are
	// malformed), cancelled = the rows whose check never began because the job was cancelled (0020: no
	// verdict, free; 0 for every job never cancelled), pending = total - settled - cancelled. Duplicates inside
	// one job share a work item, so they settle with it and pending reaches 0 exactly when the job is complete
	// (it used to stay above 0 for ever on a job with duplicates). A job submitted before 0018 keeps its old
	// total, which can exceed its rows.
	return map[string]any{
		"job_id":     jobID,
		"status":     status,
		"complete":   complete,
		"caller_ref": job.CallerRef, // echoed opaque (§7.6)
		"counts":     map[string]int{"total": total, "settled": settled, "pending": total - settled - totals.Cancelled, "cancelled": totals.Cancelled},
		// ADDITIVE (0019, owner ruling OD-6/OD-8): the job's totals over its input rows, from the same snapshot as everything above. Defined
		// exactly in Docs/api-contract.md; the identities submitted = settled + cancelled + pending and settled = sum(by_status) hold in every
		// response (cancelled is 0 until a job is cancelled, so every pre-0020 reading of them is unchanged).
		"totals": totalsJSON(totals),
		// Same live derivation as the submit envelope: never stored, so releasing the rung
		// immediately stops every job from claiming to be paused.
		"processing_paused": s.config().KillSwitch.VerdictProductionPaused(),
		// ADDITIVE (0020, ADR-0023): true once the caller cancelled the job (jobs.cancelled_at). A boolean and not a job `status` word, for the reason
		// processing_paused is one: the job statuses are a closed persisted set, and "cancel requested" is a statement about what happened to the job.
		// Rows already in flight may still be finishing while it is true; `complete` says when everything is final.
		"cancel_requested": !job.CancelledAt.IsZero(),
	}, nil
}

// handleJobCancel is POST /v1/jobs/{id}/cancel (0020, owner ruling C2, ADR-0023): cancel a bulk job. Authenticated with a PER-CALLER key and scoped to the key's
// owner exactly like the two job reads (a job that is another caller's is the SAME 404 as a job that does not exist), IDEMPOTENT (a repeat is a 200 that
// changes nothing; a job that had already finished is a 200 that says so), and it never takes a body.
//
// WHAT IT DOES: every row of the job whose check has not been claimed (not leased to the drainer, not being probed) becomes a `cancelled` row: terminal,
// free, no verdict. Rows already leased or in flight finish and settle normally. The job is `complete` when every row is final, cancelled included, and
// `totals.submitted = totals.settled + totals.cancelled` then. The answer is the job's status (the same body as GET /v1/jobs/{id}, from one consistent read
// taken after the cancel) plus `cancel_outcome` (vocab.CancelOutcomes): cancelled | already_cancelled | already_complete, and `remaining` (ADR-0025): the rows
// of the job the sweep has not reached yet. The sweep is BOUNDED per call (the store takes the rows in chunks until a time budget is used), so a job of 100,000
// rows may answer `cancelled` with `remaining` > 0: the rows are already unclaimable, the platform's repeat of the call (and the store's maintenance loop) sweeps
// the rest, and the call itself always answers well inside the caller's timeout.
//
// It is NOT stopped by kill-switch Rung 4: cancelling takes no work and produces no verdict; it only withdraws queued work, which is what an operator who
// paused the drainer would want a caller to be able to do.
func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	_, ownerUserID, ok := s.authenticate(r, true)
	if !ok {
		writeErr(w, codeUnauthenticated, "auth rejected: no valid per-caller key or legacy token")
		return
	}
	jobID := r.PathValue("id")
	if !isUUID(jobID) {
		writeErr(w, codeValidationFailed, "job cancel: the job id in the path is not a UUID", fieldDetail{Field: "id", Issue: issueMalformed})
		return
	}
	if s.jobs == nil || s.canceller == nil {
		writeErr(w, codeUnavailable, "orchestrator or policy not wired (no DB/pepper)")
		return
	}
	// ONE line per call says where its time went (ADR-0025, "the numbers"): the store fills the trace, the handler adds the authentication and the answer's read.
	tctx, trace := store.WithCancelTrace(r.Context())
	cl := &cancelCallLog{job: jobID, began: began, authMS: time.Since(began).Milliseconds(), trace: trace, outcome: "error", remaining: -1}
	defer cl.emit()
	outcome, known, err := s.canceller.CancelJob(tctx, jobID, ownerUserID)
	if err != nil {
		writeErr(w, codeInternalError, "job cancel: store write failed")
		return
	}
	if !known {
		// The same 404, byte for byte, as the status and results routes give for "absent" and for "not yours" (D1: never a 403, which would confirm the id).
		cl.outcome = "not_found"
		writeErr(w, codeNotFound, "job absent, or owned by a different caller (tenancy scoping, D1)")
		return
	}
	cl.outcome = string(outcome)
	// The answer's own read asks for the number of rows still unswept (store.WithUnswept): nothing else does, because counting them is not free.
	snapStart := time.Now()
	snap, known, err := s.jobs.JobStatusSnapshot(store.WithUnswept(r.Context()), jobID, ownerUserID)
	cl.snapshotMS = time.Since(snapStart).Milliseconds()
	if err != nil {
		writeErr(w, codeInternalError, "job cancel: snapshot read failed")
		return
	}
	cl.remaining = snap.Unswept
	if !known {
		writeErr(w, codeNotFound, "job absent, or owned by a different caller (tenancy scoping, D1)")
		return
	}
	body, err := s.jobStatusBody(jobID, snap)
	if err != nil {
		writeErr(w, codeContractViolation, "job cancel: the totals are inconsistent: "+err.Error())
		return
	}
	body["cancel_outcome"] = string(outcome)
	// ADDITIVE (ADR-0025): how many of the job's rows are still waiting to be swept. The sweep is bounded per call, so a very large job can still hold
	// unclaimed rows when this answer goes out; they cannot be claimed (the job is cancelled), they are swept by the next repeat of this call and by the
	// store's maintenance loop, and the job is `complete` once they and the rows in flight are final. 0 when the sweep is done (and always 0 for
	// already_complete). Read in the same snapshot as everything else in the body.
	body["remaining"] = snap.Unswept
	writeJSON(w, http.StatusOK, body)
}

// handleJobResults is GET /v1/jobs/{id}/results?cursor=…&limit=… (§7.1): the settled verdicts,
// cursor-paginated, each the BYTE-IDENTICAL /v1/verify verdict object (Door 1 — a consumer that
// parses a sync verdict parses a bulk result unchanged, §7.4).
func (s *Server) handleJobResults(w http.ResponseWriter, r *http.Request) {
	// 0013 / item 1: this is the route that returned another tenant's verdicts under D1.
	_, ownerUserID, ok := s.authenticate(r, true)
	if !ok {
		writeErr(w, codeUnauthenticated, "auth rejected: no valid per-caller key or legacy token")
		return
	}
	// As on the status route (0019, A3): a job id that is not a UUID is a 400 with the envelope, answered before the database is touched.
	jobID := r.PathValue("id")
	if !isUUID(jobID) {
		writeErr(w, codeValidationFailed, "job results: the job id in the path is not a UUID", fieldDetail{Field: "id", Issue: issueMalformed})
		return
	}
	if s.jobs == nil {
		writeErr(w, codeUnavailable, "orchestrator or policy not wired (no DB/pepper)")
		return
	}
	_, known, err := s.jobs.GetJob(r.Context(), jobID, ownerUserID)
	if err != nil {
		writeErr(w, codeInternalError, "job read: store query failed")
		return
	}
	if !known {
		// Same 404 for absent and not-yours (see handleJobStatus). ListJobResults below ALSO carries
		// the owner predicate, so a non-owner is stopped twice: once on the shape of the response,
		// once in the query. Belt and braces, on the one route whose payload is the PII.
		writeErr(w, codeNotFound, "job absent, or owned by a different caller (tenancy scoping, D1)")
		return
	}
	// The cursor is OPAQUE to callers and issued only by this service (today: the ordinal of the last row
	// of the previous page). Anything else — including a work-item uuid from a pre-0018 listing — is a
	// 400, not a guess at a position. Checked AFTER the tenancy 404, so a stranger learns nothing from it.
	cursor := r.URL.Query().Get("cursor")
	if _, cerr := store.ParseResultsCursor(cursor); cerr != nil {
		writeErr(w, codeValidationFailed, "job results: the cursor is not one this service issued", fieldDetail{Field: "cursor", Issue: issueMalformed})
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	rows, next, err := s.jobs.ListJobResults(r.Context(), jobID, ownerUserID, cursor, limit)
	if err != nil {
		if errors.Is(err, store.ErrBadCursor) {
			writeErr(w, codeValidationFailed, "job results: the cursor is not one this service issued", fieldDetail{Field: "cursor", Issue: issueMalformed})
			return
		}
		writeErr(w, codeInternalError, "job results: page query failed")
		return
	}
	// Rebuild each result as the Door-1 verdict object. The stored VerificationRow → verdict.Response
	// mapping is the same shape /v1/verify returns (status/reason/confidence/recommendation/flags/
	// signals). We do NOT expose work-item internals (lease, attempt, plaintext) — §7.4/§7.6.
	//
	// FIX-PLAN ITEM 14, M1's OWN GAP. §7.4 says a bulk result is BYTE-IDENTICAL to a sync verdict, and
	// the sync path at line ~328 refuses to emit one that fails Valid(). This path did not check at
	// all: verdictFromRow coerced a missing api_version to "v1" and shipped whatever else the row held.
	// So the two halves of the same promise had different enforcement, and the weaker half was the one
	// serving PII-bearing stored rows. Now BOTH refuse. The check is here rather than inside
	// verdictFromRow because that function returns a value, not an error, and the useful thing to do on
	// a bad row is fail the PAGE with a coded 500 — a caller must not receive a page that silently
	// omitted the rows that were off-contract, which is what per-row skipping would do.
	//
	// A1/A2 (0018): every element is ONE INPUT ROW, in ordinal order, and carries the row's `ordinal`, (when
	// it had one) `item_id` and (when it repeats an earlier row's address) `duplicate_of` as ADDITIVE keys
	// beside the unchanged verdict object. EVERY element is served from a LOG row, none is made up: a work
	// item's verdict for an addressable row, and for a MALFORMED row its own invalid / invalid_syntax LOG
	// row written at submit (Door 2). A row whose LOG row is missing has an empty verdict, fails Valid()
	// below, and fails the page rather than being papered over. `email` stays blank for every row (Door 3).
	results := make([]bulkResultElement, 0, len(rows))
	for _, row := range rows {
		if row.Cancelled {
			// 0020 (ADR-0023): a row whose check never began because the job was cancelled has NO verdict and no LOG row, so there is nothing to refuse
			// on contract: it is served in the Door-1 shape with status "cancelled" / reason "cancelled_by_caller" (cancelledResponse), which Valid()
			// deliberately rejects because a VERDICT is never cancelled. Every other element is checked exactly as before.
			results = append(results, bulkResultElement{Response: cancelledResponse(row), ItemID: row.ItemID, Ordinal: row.Ordinal, DuplicateOf: row.DuplicateOf})
			continue
		}
		v := verdictFromRow(row.Verdict)
		if !v.Valid() {
			// Same code as the sync path's Door-1 refusal, for the same reason: this is not generic
			// internal noise, it means a STORED row cannot be served on contract. Unlike the sync case
			// this one is genuinely reachable — api_version is `text NOT NULL` with no CHECK
			// (0001_verifications.sql:41), and vocabulary/confidence are equally unconstrained at the
			// column level, so a row written by an older build or a future /v2 is a real input here.
			// The internal detail names the job, never the row's contents (two-vocabulary rule).
			writeErr(w, codeContractViolation,
				"a stored verification row failed Valid() — it cannot be served as an on-contract verdict")
			return
		}
		results = append(results, bulkResultElement{Response: v, ItemID: row.ItemID, Ordinal: row.Ordinal, DuplicateOf: row.DuplicateOf})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"job_id":      jobID,
		"results":     results,
		"next_cursor": next,
	})
}

// handleHealthz is liveness: the process is up. `at` is additive (fix-plan item 10 / contract
// §1.9) and is what lets a dashboard tell "this module answered just now" from "I am looking at a
// cached or proxied reply" — the senders already carried it, this surface did not.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"at":     s.now().UTC().Format(time.RFC3339),
	})
}

// handleReadyz reports readiness WITHOUT leaking secret values (presence only) and shows
// the kill-switch rung — so an operator can see the system is at cheap-layers-only.
//
// FIX-PLAN ITEM 10 (contract §1.9.1-2), two changes, both required together:
//
//  1. IT NOW PINGS THE DATABASE. Before this, `ready` was `secrets.HasPepper()` alone, so a
//     control-plane with a pepper and no reachable store answered `200 ready:true` while every
//     POST /v1/verify answered 503. The readiness predicate and the serving predicate disagreed,
//     and readiness is the one an orchestrator acts on. Both dependencies are now required, because
//     either one missing means the same thing to a caller: no verdict can be produced. The ping is
//     LIVE per request (not a cached boot-time result) — a DB that has gone away since startup is
//     the case a cached answer would miss, and it is the common one.
//
//  2. IT CARRIES THE CONTRACT'S `status`/`checks{}`/`at` ENVELOPE. The three modules previously
//     shared not one readiness field name (this one returned {ready, config, pepper, supabaseKey},
//     the senders {status, db, singleton_lock, at}), so one dashboard needed three parsers. The
//     uniform part is the envelope; the per-module dependency NAMES live inside checks{}, which is
//     what makes one shape possible without pretending the modules have the same dependencies.
//
// EVERY PRE-EXISTING FIELD IS STILL HERE, unchanged, at the top level. That is PROJECT_RULES'
// additive-only discipline applied to an operator surface: `config` in particular is grepped by a
// documented runbook step (operator-runbook.md's `grep -o 'frontdoor=[^ "]*'`) and by
// TestFrontDoorDefer_SummaryNamesTheRung, so removing or nesting it would break a procedure an
// operator runs during an incident. `ready` stays as the boolean it always was, and `status` is its
// word form — a monitor reading either gets the same answer, which is the property the test pins.
//
// THE QUEUE (additive, only on a server that DECLARED it — see WithQueueStatus). A declared queue adds
// `checks.queue` and joins the AND that decides `ready`; when it is not ready the body also gains a
// top-level `"reasons": ["queue: <why>"]` (a JSON array of strings, OMITTED entirely when empty, so it
// never appears on a ready body). A server that never declared a queue emits neither `checks.queue`
// nor `reasons`, and its `ready` is unchanged. The checks stay independent: a missing pepper
// is reported as pepper:false whether or not the queue is fine, and vice versa.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	pepperOK := s.secrets != nil && s.secrets.HasPepper()

	// A bounded ping: readiness must answer even when the DB is wedged rather than merely down.
	// Without the timeout an unresponsive-but-connected Postgres would hang /readyz itself, and a
	// readiness endpoint that hangs reads as "unknown" to some orchestrators and "healthy" to
	// others. 3s matches the senders' handleReadyz so the three modules degrade alike.
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	dbOK := s.pinger != nil && s.pinger.Ping(ctx) == nil

	checks := map[string]bool{
		"pepper": pepperOK,
		"db":     dbOK,
	}
	ready := pepperOK && dbOK

	// The queue joins only if it was declared. Not declared => no key, no effect on `ready`.
	var reasons []string
	if s.queueDeclared {
		checks["queue"] = s.queueReady
		ready = ready && s.queueReady
		if !s.queueReady {
			why := s.queueReason
			if why == "" {
				why = "not ready" // never emit a bare "queue: ": the operator must be told something
			}
			reasons = append(reasons, "queue: "+why)
		}
	}

	code := http.StatusOK
	if !ready {
		// No pepper => cannot hash; no DB => cannot log a verdict, and Door 2 forbids a verdict we
		// cannot log; a declared queue that is not ready => the bulk/job routes cannot work. In each
		// case this process cannot do its job, so it must not be sent traffic.
		code = http.StatusServiceUnavailable
	}
	body := map[string]any{
		// The contract envelope (item 10).
		"status": readyWord(ready),
		"checks": checks,
		"at":     s.now().UTC().Format(time.RFC3339),
		// Pre-existing fields, retained verbatim — see the additive-only note above.
		"ready":       ready,
		"config":      s.config().Summary(),
		"pepper":      boolPresent(pepperOK),
		"supabaseKey": boolPresent(s.secrets != nil && s.secrets.HasSupabaseKey()),
	}
	if len(reasons) > 0 {
		body["reasons"] = reasons // additive; omitted when empty
	}
	writeJSON(w, code, body)
}

// readyWord is the contract's §1.9 status word. Deliberately not named statusWord (the senders'
// name) — this file already has boolPresent returning "set"/"unset" for the same kind of job, and
// two similarly-named string mappers in one package invite the wrong one being called.
func readyWord(ok bool) string {
	if ok {
		return "ready"
	}
	return "not_ready"
}

// authenticate is the front-door auth (PN-13). It resolves the presented bearer to a caller in
// this precedence:
//  1. PER-CALLER KEY: if caller-auth is wired, sha256(key) → LookupCaller (constant-time compare +
//     validity window). A hit authenticates ANY endpoint and yields the caller_id.
//  2. LEGACY STATIC TOKEN: accepted ONLY when requirePerCaller is false (the sync /v1/verify during
//     transition, PN-13 backward-compat). The bulk-PII surface (requirePerCaller=true) REJECTS it —
//     that is the F-20 gate: the bulk surface demands a per-caller key from day one.
//  3. DEV OPEN: only when NO auth is configured at all AND env=development (build smoke) — never in
//     production, never when a static token or caller-auth is configured.
//
// It returns (callerID, ownerUserID, ok). callerID is "" for the legacy/dev paths (no per-caller
// principal).
//
// ownerUserID (0013 / fix-plan item 1, D1) is the PLATFORM user the authenticated key acts for —
// the value stamped onto a new job and predicated on by every job read. It comes ONLY from
// api_callers.user_id via LookupCaller, i.e. from the credential. There is deliberately no path by
// which a request body, query string, or header other than the bearer can influence it: that is
// contract §1.4 clause 6's credential-based model, the stronger of the two coherent options, and
// the one M1 must use because M1 authenticates the CALLER (unlike the senders, where the platform
// token authorises the platform and the caller supplies user_id).
//
// It is "" on the legacy-static-token and dev-open paths, which have no platform user. Those
// callers can still submit; their jobs get a NULL owner and are then readable by nobody over the
// API (see GetJob). That is the fail-safe direction — "" must never be read as "match anything".
func (s *Server) authenticate(r *http.Request, requirePerCaller bool) (callerID, ownerUserID string, ok bool) {
	// bearerToken returns "" unless the scheme is present (fix-plan item 15b, canonical contract §1
	// clause 1). A scheme-less credential therefore lands on the SAME path as no credential at all:
	// presented == "" skips branch (1) and fails branch (2)'s non-empty guard, so it is 401 on every
	// authenticated route rather than being compared against a secret.
	presented := bearerToken(r.Header.Get("Authorization"))

	// (1) Per-caller key (PN-13). A presented bearer that matches an active key wins on any endpoint.
	if s.callerAuth != nil && presented != "" {
		sum := sha256.Sum256([]byte(presented))
		if id, owner, hit, err := s.callerAuth.LookupCaller(r.Context(), sum[:], s.now()); err == nil && hit {
			return id, owner, true
		}
		// A miss falls through: it MIGHT still be the legacy static token on a sync call.
	}

	// (2) Legacy static token — sync endpoints only (never the bulk-PII surface, F-20).
	if !requirePerCaller {
		if want, configured := s.frontDoorToken(); configured {
			// Constant-time compare so a wrong token gives no timing oracle.
			if presented != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(want)) == 1 {
				return "", "", true // legacy caller — no per-caller principal, no platform user
			}
			return "", "", false // a static token IS configured but didn't match → reject
		}
	}

	// (3) No auth configured at all → open only in development (build smoke), never production, and
	// never on the per-caller-required (bulk) surface.
	if !requirePerCaller && s.callerAuth == nil {
		if _, configured := s.frontDoorToken(); !configured {
			return "", "", s.config().Env == "development"
		}
	}
	return "", "", false
}

// verdictFromRow rebuilds the Door-1 verdict object from a stored LOG row for a bulk result (§7.4).
// It is the SAME shape /v1/verify returns. TWO deliberate differences, both Door-honoring:
//   - Email is EMPTY: the sync path echoes the RAW input (OQ-4), but a bulk result is served AFTER
//     the plaintext was purged on settle (§5.3/DR-4 — Door 3). We cannot (and must not) echo it.
//     The caller correlates via domain + the envelope's email_hash (a hash, not PII), or its own
//     submission bookkeeping — the full input↔result correlation is a platform seam (§7.6).
//   - Meta is minimal (policy/version + from_cache): the per-request provenance (request_id,
//     latency, node) belongs to each attempt, not the job-level result envelope.
//
// Flags/Signals/Status/Reason/Confidence/Recommendation are the settled verdict verbatim.
//
// api_version is passed through VERBATIM, and that is a fix-plan item 14 change, not an oversight.
// It previously read `firstNonEmpty(row.APIVersion, "v1")`, which INVENTED a version for any row that
// did not carry one — the exact failure item 14 exists to remove, stated as "refuse rather than emit a
// version you cannot vouch for". The coercion was worse than a missing check because it was
// self-concealing: it guaranteed the field always looked right, so the caller's Valid() could never
// see the one thing it needed to see. A row with an empty api_version now fails Valid() at the call
// site and the page returns a coded 500 instead of a verdict wearing a version nobody stored.
func verdictFromRow(row store.VerificationRow) verdict.Response {
	flags := row.Flags
	if flags == nil {
		flags = map[string]bool{}
	}
	signals := row.Signals
	if signals == nil {
		signals = map[string]any{}
	}
	policy := row.PolicyKey
	return verdict.Response{
		APIVersion:     row.APIVersion,
		Status:         vocab.Status(row.Status),
		Reason:         vocab.Reason(row.Reason),
		Confidence:     row.Confidence,
		Recommendation: vocab.Recommendation(row.Recommendation),
		Email:          "", // purged on settle (Door 3) — a bulk result never echoes the raw address
		Domain:         row.Domain,
		Flags:          flags,
		Signals:        signals,
		Meta:           verdict.Meta{Policy: policy, PolicyVersion: row.PolicyVersion, FromCache: row.FromCache},
		Raw:            nil,
	}
}

// firstNonEmpty was DELETED with the api_version coercion above, deliberately rather than left in
// place. It had exactly one caller, and a helper whose only purpose was to invent a default is a
// standing invitation to re-introduce the defect at the next field that looks empty. (internal/smtp
// has its own unrelated copy, still used, for an SMTP transcript field where a fallback IS correct.)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func boolPresent(b bool) string {
	if b {
		return "set"
	}
	return "unset"
}
