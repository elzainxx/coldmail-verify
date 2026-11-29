// Command control-plane is the control-plane entrypoint. Phase 0: load config + secrets, wire
// the hasher and the HTTP front door, and serve. It builds and runs empty — no real
// verification. It proves: config loads (manifest flags readable), the secrets scaffold
// works, the kill-switch defaults to cheap-layers-only, and the Door-1 endpoint responds.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/coldmail-verify/control-plane/internal/api"
	"github.com/coldmail-verify/control-plane/internal/audit"
	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/external"
	"github.com/coldmail-verify/control-plane/internal/flywheel"
	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/health"
	"github.com/coldmail-verify/control-plane/internal/node"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/provrouting"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/ratelimit"
	"github.com/coldmail-verify/control-plane/internal/router"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/store"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)

	cfg, err := config.LoadFromOS()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	log.Printf("control-plane starting: %s", cfg.Summary())

	// Secrets: at Phase 0 we do NOT require core secrets so `control-plane` can boot for a build
	// smoke without a real pepper. A real (feature-serving) deployment sets requireCore=true.
	requireCore := cfg.Env == "production"
	sec, err := secrets.Load(secrets.EnvSource{}, requireCore)
	if err != nil {
		log.Fatalf("secrets: %v", err)
	}
	log.Printf("secrets: %s", sec.String()) // redacted — presence only
	// ADR-0026: the operator key hashes must parse and must not be the front-door token's; the process does not start otherwise.
	if err := checkOperatorKeys(sec); err != nil {
		log.Fatalf("secrets: %v", err)
	}

	// Hasher (Door 3) is wired only if a pepper is present; otherwise readiness reports not-ready.
	var hasher *hash.Hasher
	if sec.HasPepper() {
		p, _ := sec.Pepper()
		if hasher, err = hash.NewHasher(p); err != nil {
			log.Fatalf("hash: %v", err)
		}
	} else {
		log.Printf("hash: no pepper loaded — /readyz will report not-ready (a build smoke is fine)")
	}

	// appCtx lives for the whole process (cancelled on shutdown). The P3 re-audit ticker rides it so
	// it stops cleanly on exit; setup DB ops use their own short timeout.
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           buildAPI(appCtx, cfg, sec, hasher).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Graceful shutdown on SIGINT/SIGTERM.
	go func() {
		log.Printf("listening on %s", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	log.Printf("stopped")
}

// buildAPI wires the front door. If a database is configured AND a pepper is present, it
// attaches the real orchestrator (the cheap-layers verify lifecycle). Otherwise it returns a
// front door with NO verifier — /v1/verify honestly reports 503 (not ready) rather than
// fabricating a verdict. Cheap layers only; no port 25 (Phase 1).
func buildAPI(appCtx context.Context, cfg config.Config, sec *secrets.Secrets, hasher *hash.Hasher) *api.Server {
	srv := api.New(cfg, sec, hasher)
	if hasher == nil || cfg.DatabaseURL == "" {
		log.Printf("verify: no %s configured or no pepper — /v1/verify will report not-ready (503)",
			"TM_DATABASE_URL")
		return srv
	}
	// Setup DB ops use a short timeout; the long-lived appCtx is passed to buildSMTP for the ticker.
	ctx, cancel := context.WithTimeout(appCtx, 10*time.Second)
	defer cancel()
	pg, err := store.OpenPG(ctx, cfg.DatabaseURL)
	if err != nil {
		// A configured-but-unreachable DB is a real error, but the control-plane can still SERVE
		// health and readiness — and since item 10, readiness ANSWERS not_ready here (the pinger is
		// never attached on this path, so /readyz reports db:false → 503). Verify stays 503 too.
		// Health stays 200: the process is alive, which is the only thing liveness claims.
		log.Printf("verify: store unavailable (%v) — /v1/verify will report not-ready (503)", err)
		return srv
	}
	// ADR-0017: keep verification_raw's future partitions created. Started HERE — as soon as the pool is
	// up and before any of the early returns below — because the partition cliff is a property of the
	// DATABASE, not of whether this process wired /v1/verify: a control-plane that came up half-wired
	// must still heal the table. Rides appCtx, so it lives for the process and stops on shutdown.
	startRawPartitionMaintenance(appCtx, cfg, pg)
	// ADR-0026: the operator API (Docs/operator-api.md) is mounted only if an operator key is configured, and only now that the store is open; the overrides an earlier run stored
	// are installed before anything else is built, so every consumer below starts from the configuration in force. waker is the API's handle on the health watcher built later.
	waker := &auditWaker{}
	wireOperator(appCtx, srv, sec, pg, waker, os.Getenv)
	// ADR-0025: the cancel sweep's time budget (TM_CANCEL_SWEEP_BUDGET_MS) is handed to the store BEFORE it serves a request, and the maintenance loop that
	// finishes the cancels nobody repeats starts beside the partition loop for the same reason: it is a property of the database, not of whether this
	// process went on to wire the queue.
	pg.SetCancelSweep(cfg.CancelSweepBudget(), 0)
	startCancelSweepMaintenance(appCtx, cfg, pg)
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		log.Printf("verify: policy load failed (%v) — /v1/verify not wired", err)
		return srv
	}
	// Seed the code-owned default policy into the store if absent (idempotent, §4.6).
	if err := pg.EnsurePolicy(ctx, policy.ColdEmailKey, policy.ColdEmailVersion,
		[]byte(policy.ColdEmailDefinitionJSON), true); err != nil {
		log.Printf("verify: could not ensure default policy (%v) — /v1/verify not wired", err)
		return srv
	}
	// The SECOND served policy (ADR-0024, the per-user vendor opt-out): the default's twin without the `external` block. Served only when its record is in
	// the store too; nil on any failure, which leaves the module serving the default alone and describe publishing no opt_out_policy. A platform that asks
	// for the opt-out then gets a refusal, never a job that could reach the vendor.
	optOut := loadOptOutPolicy(ctx, pg)
	// Phase 2/3: wire the SMTP stage IF SMTP is enabled (kill-switch not Rung 1) AND a node list
	// exists. Otherwise the orchestrator stays cheap-layers-only (P1 steady state / Rung 3). P3 also
	// registers each node in the `nodes` table (provisioning) + starts the minimal re-audit ticker
	// (which rides appCtx so it lives for the whole process, not the 10s setup ctx).
	smtpDeps, cfgFingerprint := buildSMTP(ctx, appCtx, cfg, sec, pg, srv.Live(), waker)

	// P6 (§3): wire the external-fallback stage IFF it is deliberately enabled (Fallback==enabled AND
	// the §7.4 DPA confirmed) AND a vendor key is loaded. Otherwise externalDeps is nil → the layer
	// is fully OFF (the P1–P5 posture, the default). buildExternal enforces the "enabling is hard"
	// discipline: three independent affirmative switches, or no egress. The global-fallback-kill
	// (Fallback==off) forces it off regardless (ExternalFallbackEnabled returns false).
	externalDeps := buildExternal(cfg, sec)
	if externalDeps != nil {
		externalDeps.Live = externalLiveFrom(srv.Live()) // ADR-0026: the spend caps, the breaker and the fallback kill are read live at each vendor decision
	}

	// P7 (§4.6/§5.4): wire the flywheel's two LIVE-PATH touches (the historical-bounce gate + the
	// calibrated-confidence read). Both default OFF (opt-in flags) so a fresh P7 system behaves
	// identically to end-of-P6 (the DR-2 fresh-system invariant); even when enabled, the read only
	// overrides on an APPROVED calibration version, and the gate only fires on a confirmed ≥N in-TTL
	// history. The recalibration PASS (the writer) is a separate scheduled job (recommend-only by
	// default) — not started here; the live touches read what an approved pass produced.
	flywheelDeps := buildFlywheel(cfg)

	orch := orchestrator.New(orchestrator.Deps{
		Hasher:            hasher,
		Store:             pg,
		CacheTTL:          cfg.CacheTTL(),
		ConfigFingerprint: cfgFingerprint,
		SMTP:              smtpDeps,
		External:          externalDeps,
		Flywheel:          flywheelDeps,
	})
	mode := "cheap-layers-only"
	if smtpDeps != nil {
		mode = "SMTP-enabled (against node list)"
	}
	log.Printf("verify: orchestrator wired (%s, policy=%s v%d, cache_ttl=%s)",
		mode, def.Key, def.Version, cfg.CacheTTL())
	// PN-13 (§7.5): wire per-caller front-door auth. The store's LookupCaller reads api_callers
	// (SELECT-only for verify_app; issuance/rotation are verify_admin/DR-3). Once wired, a valid
	// per-caller key authenticates any endpoint and the P5 bulk surface requires one; the legacy
	// static token still authenticates the sync /v1/verify during transition (backward-compat).
	// WithPinger (fix-plan item 10): the SAME *store.PG, handed to /readyz as its readiness probe.
	// It is attached HERE, at the end of wiring, rather than next to OpenPG. Four early returns sit
	// above this line; two of them (policy load, default-policy seed) happen with a perfectly
	// reachable pg, and on those paths /v1/verify is NOT wired and answers 503. Pinging from OpenPG
	// would make readiness say `db:true, ready` on exactly those paths — the readiness-vs-serving
	// drift this item exists to remove, just relocated. Attaching it only once the serving path is
	// assembled means all four early returns leave the pinger nil, and a nil pinger reports
	// db:false → not_ready, which is the honest answer in every one of those states.
	srv = srv.WithVerifier(orch, def).WithCallerAuth(pg).WithPinger(pg)
	if optOut != nil {
		srv = srv.WithOptOutPolicy(optOut)
		log.Printf("verify: opt-out policy served (policy=%s v%d: no external block, so no address under it can reach the vendor)", optOut.Key, optOut.Version)
	}

	// P5 queue (§3/§7): wire the bulk endpoint + start the drainer, IFF the DR-4 key is present.
	// The queue holds plaintext at rest (the one bounded Door-3 exception), so it MUST NOT start
	// without its at-rest encryption key — a queue-enabled brain with no key is honestly not-ready
	// (the bulk endpoints return 503), never silently storing plaintext. The drainer reuses the
	// SAME orch (its ComputeForQueue runs the identical P4 gates — §8 master invariant). The drainer
	// resolves each work item's policy by (key, version), so the opt-out twin is handed to it too.
	var extraPolicies []*policy.Definition
	if optOut != nil {
		extraPolicies = append(extraPolicies, optOut)
	}
	buildQueue(appCtx, cfg, sec, pg, orch, hasher, def, srv, cfgFingerprint, extraPolicies...)
	return srv
}

// policyEnsurer is the one store method the seeding of the opt-out policy needs (the tests drive it with a fake; *store.PG satisfies it).
type policyEnsurer interface {
	EnsurePolicy(ctx context.Context, key string, version int, definition []byte, asDefault bool) error
}

// loadOptOutPolicy builds the second served policy (policy.ColdEmailNoVendorDefinition: the default's twin without the `external` block) and seeds its
// record into the store beside the default's (idempotent, never the default: asDefault=false, so the single-default index is untouched). It returns nil,
// having logged why, when the policy cannot be built or recorded; the caller then serves the default policy alone. A policy that opts in to the vendor is
// never returned from here, whatever the data says (the same refusal the API's WithOptOutPolicy makes).
func loadOptOutPolicy(ctx context.Context, st policyEnsurer) *policy.Definition {
	def, err := policy.ColdEmailNoVendorDefinition()
	if err != nil {
		log.Printf("verify: opt-out policy load failed (%v) — only the default policy is served", err)
		return nil
	}
	if !def.OptsOutOfVendor() {
		log.Printf("verify: opt-out policy %s still carries an escalating external block — not served", def.Key)
		return nil
	}
	raw, err := policy.ColdEmailNoVendorDefinitionJSON()
	if err != nil {
		log.Printf("verify: opt-out policy data failed (%v) — only the default policy is served", err)
		return nil
	}
	if err := st.EnsurePolicy(ctx, def.Key, def.Version, raw, false); err != nil {
		log.Printf("verify: could not ensure the opt-out policy (%v) — only the default policy is served", err)
		return nil
	}
	return def
}

// buildQueue wires the P5 bulk submitter + starts the drainer on appCtx, but ONLY when the DR-4
// at-rest key (TM_QUEUE_ADDR_KEY) is loaded. Without it the queue subsystem refuses to start
// (harden-toward-safety: never store the queue's plaintext exception unencrypted) — the bulk
// endpoints stay 503. The lease TTL must exceed the brain's max SMTP deadline (GAP-37); NewDrainer
// fails fast otherwise and we log + skip the queue rather than run with a race-prone lease.
//
// READINESS (WithQueueStatus). buildQueue is the only place that knows whether the queue came up, so it
// DECLARES the answer on every path out — and /readyz reports it. Each of the three early returns used
// to leave /readyz saying `ready` while the bulk/job routes answered 503 (or enqueued without
// draining): the process looked serviceable to an orchestrator and was not. The reason strings are
// operator-facing and are served unauthenticated, so they name the missing or broken input and never a
// secret value (the cipher error carries a length, never key bytes — pinned by a test). They are also
// the text Docs/operator-runbook.md §6.1 tells the operator to look for; TestBuildQueue_ReasonsAreInTheRunbook
// keeps the two in step.
//
// Paths that never reach buildQueue (no pepper, no DSN, store open failed, policy load/seed failed)
// need no declaration: buildAPI returns before WithPinger on every one of them, so /readyz is already
// not-ready there with db:false.
//
// def is the default policy; extra are the other policies the module serves (the opt-out twin, ADR-0024): the drainer resolves a work item's policy by the
// (key, version) the item was enqueued under, so a policy the API accepts and the resolver does not know would settle its items unknown/unknown_error.
func buildQueue(appCtx context.Context, cfg config.Config, sec *secrets.Secrets, pg *store.PG, orch *orchestrator.Orchestrator, hasher *hash.Hasher, def *policy.Definition, srv *api.Server, cfgFingerprint string, extra ...*policy.Definition) {
	live := srv.Live() // ADR-0026: the one accessor of the dials the operator API can change; the drainer reads its rung and its tunables through it
	key, prev, ok := sec.QueueAddrKey()
	if !ok {
		log.Printf("queue: %s not set — bulk endpoint disabled (won't store plaintext without the DR-4 key)", secrets.EnvQueueAddrKey)
		srv.WithQueueStatus(false, secrets.EnvQueueAddrKey+" is not set: the bulk and job routes answer 503 until it is")
		return
	}
	cipher, err := queue.NewAddrCipher(key, prev)
	if err != nil {
		log.Printf("queue: DR-4 cipher init failed (%v) — bulk endpoint disabled", err)
		srv.WithQueueStatus(false, fmt.Sprintf("DR-4 cipher init failed: %v", err))
		return
	}
	bulkMax := 0 // 0 => the handler's built-in safe hard cap applies (§7.5 dial is owner-OQ/UNSET)
	if cfg.Dials.QueueBulkMaxAddresses.Set {
		bulkMax = cfg.Dials.QueueBulkMaxAddresses.Value
	}
	enq := &queue.Enqueuer{Store: pg, Hasher: hasher, Cipher: cipher, ConfigFingerprint: cfgFingerprint}
	srv.WithBulk(enq, pg, bulkMax)

	// Backoff dials (§4.2) — ALL read from config now (promoted from code-defaults; PROJECT_RULES §6).
	bo := queue.Backoff{
		Base:       cfg.QueueBackoffBase(),
		Factor:     float64(cfg.Dials.QueueBackoffFactor),
		Cap:        cfg.QueueBackoffCap(),
		JitterFrac: float64(cfg.Dials.QueueBackoffJitterPct) / 100.0,
		RateWait:   cfg.QueueRateWait(),
	}
	// GAP-37: the lease TTL must EXCEED the brain's max SMTP client deadline so a live attempt never
	// loses its lease. maxSMTP falls back to 60s when the deadline dial is UNSET (X-7 coupling); the
	// TTL adds the configured margin (Validate() guarantees the margin > 0, so TTL > deadline).
	maxSMTP := cfg.SMTPClientDeadline()
	if maxSMTP <= 0 {
		maxSMTP = 60 * time.Second
	}
	leaseTTL := cfg.QueueLeaseTTL(maxSMTP)
	drainer, err := queue.NewDrainer(queue.Deps{
		Store: pg, Compute: orch, Policy: policyResolver{defs: append([]*policy.Definition{def}, extra...)}, Cipher: cipher, Backoff: bo,
		WorkerID: "drainer-1", LeaseTTL: leaseTTL, MaxSMTPDeadline: maxSMTP,
		MaxAttempts: cfg.Dials.QueueMaxAttempts, MaxRetryAge: cfg.QueueMaxRetryAge(), ErrorMaxAttempts: cfg.Dials.QueueErrorMaxAttempts,
		BatchSize: cfg.Dials.QueueDrainBatchSize, IdlePoll: cfg.QueueDrainIdlePoll(),
		// Kill-switch Rung 4 (fix-plan item 4 / D2): accept-and-defer means the front door keeps
		// accepting and storing work while THE DRAINER IS STOPPED. This is the line that makes the
		// rung real — before it, TM_FRONTDOOR_MODE=accept_and_defer validated and did nothing.
		// A closure over cfg, not a bool, so the decision is made per tick.
		Paused:   livePaused(live), // ADR-0026: the rung as it stands at THIS tick (the operator API moves it live); the closure over the start-up config could never see a change
		Tunables: drainTunablesFrom(live),
	})
	if err != nil {
		log.Printf("queue: drainer init failed (%v) — bulk submissions will enqueue but NOT drain until fixed", err)
		srv.WithQueueStatus(false, fmt.Sprintf("drainer init failed: %v; bulk submissions would enqueue but not drain", err))
		return
	}
	log.Printf("queue: bulk endpoint wired; drainer starting (lease_ttl=%s max_smtp=%s max_attempts=%d max_age=%s error_max_attempts=%d)",
		leaseTTL, maxSMTP, cfg.Dials.QueueMaxAttempts, cfg.QueueMaxRetryAge(), cfg.Dials.QueueErrorMaxAttempts)
	if live.Get().KillSwitch.VerdictProductionPaused() {
		// Loud at boot, not just at the first tick: starting a brain that is ALREADY at Rung 4 is a
		// deliberate act, and the operator must see the process agree with the config it was handed.
		log.Printf("queue: drainer starts PAUSED (frontdoor=%s, kill-switch Rung 4) — bulk submissions are accepted and stored durably; NOTHING will be processed until the rung is released",
			live.Get().KillSwitch.FrontDoor)
	}
	go drainer.Run(appCtx)
	srv.WithQueueStatus(true, "")
}

// buildExternal wires the P6 third-party-fallback stage with the ZeroBounce adapter — but ONLY when it is
// DELIBERATELY enabled. Every one of these is an independent switch; any one missing => nil => the layer is
// fully OFF (the P1–P5 posture, the safe default), so enabling is hard:
//
//  1. the kill-switch fallback rung is ON (TM_FALLBACK_MODE=enabled — DEFAULT off). The global-fallback-kill
//     (TM_FALLBACK_MODE=off) overrides everything below.
//  2. the §7.4 DPA is confirmed (TM_EXTERNAL_DPA_CONFIRMED=true — DEFAULT false).
//  3. the vendor key is present in the environment variable NAMED by TM_EXTERNAL_ZEROBOUNCE_KEY_ENV (default
//     ZEROBOUNCE_API_KEY). The dial holds the name, never the value.
//  4. even then, external.Budget carries the HARD daily spend cap (TM_EXTERNAL_DAILY_SPEND_CAP, default 0 =
//     NO CALLS), so a vendor enabled without choosing a cap sends nothing.
//
// The policy must also opt in (its external block + route_when) and the residue must be one of the four
// classes — that is the stage, not this wiring. The vendor adapter is ZeroBounce, named "zerobounce" for the
// budget/breaker/spend records; the shipped policy's external.vendor field is informational and currently
// names a different vendor (changing a policy is a separate, versioned decision — Docs/vendor-zerobounce.md).
func buildExternal(cfg config.Config, _ *secrets.Secrets) *orchestrator.ExternalDeps {
	return buildExternalWith(cfg, os.Getenv)
}

// buildExternalWith is buildExternal over an injectable environment lookup (the tests drive it with a map).
func buildExternalWith(cfg config.Config, getenv func(string) string) *orchestrator.ExternalDeps {
	// THE GATE (external/gate.go, owner ruling C3): every switch the stage requires, derived ONCE from the configuration and the environment. This is the
	// same derivation GET /v1/describe publishes (vendor_fallback.reachable), so the stage is wired exactly when the gate says it is Wirable.
	def, derr := policy.ColdEmailDefinition()
	if derr != nil {
		def = nil // an unloadable policy has no external block: PolicyBlock is false and the stage stays off
	}
	namesVendor, optsIn := def.ExternalGateFacts()
	gate := cfg.VendorGate(getenv, namesVendor, optsIn)
	if !gate.FallbackRungOn || !gate.DPAConfirmed {
		// The common, safe path: fallback off (default), or DPA not confirmed. No egress, ever.
		if !gate.FallbackRungOn {
			log.Printf("external: fallback OFF (kill-switch Rung 2 / global-fallback-kill) — no vendor egress")
		} else {
			log.Printf("external: fallback layer disabled (DPA not confirmed: set TM_EXTERNAL_DPA_CONFIRMED=true only AFTER the §7.4 checklist passes — pre-DPA egress is unlawful sub-processing)")
		}
		return nil
	}
	// Enabled + DPA confirmed: the policy must carry an external block, and the vendor key must be present.
	if !gate.PolicyBlock {
		log.Printf("external: no external policy block/vendor configured — fallback stays off")
		return nil
	}
	keyEnv := cfg.ExternalZeroBounceKeyEnvName()
	if !gate.VendorKey {
		// The variable NAME is logged, never a value.
		log.Printf("external: fallback enabled + DPA confirmed but the vendor key variable %s is empty or unset — fallback stays off (honest not-ready, never a fake vendor)", keyEnv)
		return nil
	}
	key := strings.TrimSpace(getenv(keyEnv))
	vendor, err := external.NewZeroBounce(external.ZeroBounceConfig{
		APIKey:            key,
		BaseURL:           cfg.ExternalZeroBounceBase(),
		Timeout:           cfg.ExternalZeroBounceTimeout(),
		AllowLoopbackHTTP: cfg.ExternalAllowsLoopbackHTTP(),
	})
	if err != nil {
		// NewZeroBounce errors are static strings: they never carry the key or the URL.
		log.Printf("external: the ZeroBounce adapter refused to start (%v) — fallback stays off", err)
		return nil
	}
	if def.External.Vendor != vendor.Name() {
		log.Printf("external: note — policy %s v%d names external.vendor %q (informational); the compiled vendor %q is used", def.Key, def.Version, def.External.Vendor, vendor.Name())
	}
	if cfg.Dials.ExternalDailySpendCap == 0 {
		log.Printf("external: ZeroBounce is wired but TM_EXTERNAL_DAILY_SPEND_CAP is 0 — EVERY vendor call will be refused until a cap above zero is chosen (owner action)")
	}
	deps := &orchestrator.ExternalDeps{
		Vendor:           vendor,
		Budget:           configToBudget(cfg),
		Breaker:          configToBreaker(cfg),
		GloballyDisabled: cfg.KillSwitch.Fallback == config.FallbackOff, // global-fallback-kill
	}
	log.Printf("external: ZeroBounce wired (endpoint=%s timeout=%s daily_spend_cap=%d credits breaker_cooldown=%s)",
		vendor.Endpoint(), vendor.Timeout(), cfg.Dials.ExternalDailySpendCap, cfg.ExternalBreakerCooldown())
	if !gate.Reachable() {
		// The stage exists but a vendor answer cannot happen yet (GET /v1/describe says vendor_fallback.reachable=false). Switch NAMES only: never a value.
		log.Printf("external: wired but NOT reachable — closed switch(es): %s", strings.Join(gate.Closed(), ", "))
	}
	return deps
}

// buildFlywheel wires the P7 live-path touches (§4.6 historical-bounce gate + §5.4 calibrated read).
// It is ALWAYS returned non-nil once a store is up (so the gate params + mode are readable), but BOTH
// touches default OFF via the opt-in flags — a fresh P7 system reads the P1 baseline + never gates
// (the DR-2 fresh-system invariant). The dials are CONSUMED here (never settable-but-ignored). This is
// the P7 analogue of buildExternal's config mapping — the mechanism is wired; enabling it is explicit.
func buildFlywheel(cfg config.Config) *orchestrator.FlywheelDeps {
	deps := &orchestrator.FlywheelDeps{
		GateEnabled:        cfg.FlywheelGateEnabled,
		CalibrationEnabled: cfg.FlywheelCalibrationEnabled,
		GateParams: flywheel.HistoricalGateParams{
			TTL:            cfg.HistoricalBounceTTL(),
			MinIndependent: cfg.Dials.HistoricalBounceMinN,
			PenaltyPoints:  cfg.Dials.HistoricalBouncePenalty,
		},
	}
	switch {
	case deps.GateEnabled && deps.CalibrationEnabled:
		log.Printf("flywheel: historical-bounce gate ON (ttl=%s minN=%d) + calibrated-read ON — verdicts read approved calibration; the gate short-circuits on confirmed ≥N in-TTL history",
			cfg.HistoricalBounceTTL(), cfg.Dials.HistoricalBounceMinN)
	case deps.CalibrationEnabled:
		log.Printf("flywheel: calibrated-read ON (gate OFF) — verdicts read an APPROVED calibration version; cold-start falls back to the P1 baseline")
	case deps.GateEnabled:
		log.Printf("flywheel: historical-bounce gate ON (ttl=%s minN=%d); calibrated-read OFF (P1 baseline confidence)", cfg.HistoricalBounceTTL(), cfg.Dials.HistoricalBounceMinN)
	default:
		log.Printf("flywheel: live-path touches OFF (fresh-system default) — behavior identical to end-of-P6; recalibration runs recommend-only and an owner approves + enables the reads to go live")
	}
	return deps
}

// configToBudget maps the §5.2 spend-ceiling dials to external.Budget. An UNSET dial (owner-OQ) →
// 0 → "not enforced" (never "unbounded" — the layer only egresses when deliberately enabled). This
// is where the TM_EXTERNAL_*_CAP / RATE_CEILING dials are consumed (not settable-but-ignored).
func configToBudget(cfg config.Config) external.Budget {
	return external.Budget{
		DailyCap:    cfg.Dials.ExternalDailyCap.Value, // 0 when UNSET (Dial.Value is 0 unless Set)
		MonthlyCap:  cfg.Dials.ExternalMonthlyCap.Value,
		PerJobCap:   cfg.Dials.ExternalPerJobCap.Value,
		RateCeiling: cfg.Dials.ExternalRateCeiling.Value, // §5.2 calls/min burst brake — now consumed
		// The HARD per-vendor daily cap: 0 means NO calls (not "unset"), and 0 is the default.
		VendorDailyCap:         cfg.Dials.ExternalDailySpendCap,
		VendorDailyCapEnforced: true,
	}
}

// configToBreaker maps the §5.3 circuit-breaker dials to external.BreakerParams.
func configToBreaker(cfg config.Config) external.BreakerParams {
	return external.BreakerParams{
		ErrorRateThreshold: float64(cfg.Dials.ExternalErrorRatePct) / 100.0,
		MinSamples:         cfg.Dials.ExternalErrorMinSamples,
		Cooldown:           cfg.ExternalBreakerCooldown(),
	}
}

// policyResolver adapts the policies this build serves to queue.PolicyResolver: the default and, since ADR-0024, its opt-out twin (the default without the
// `external` block). A request for any other (key, version) is not-found. When multi-policy grows past these two, this resolves from the policy store instead.
type policyResolver struct{ defs []*policy.Definition }

func (p policyResolver) Resolve(_ context.Context, key string, version int) (*policy.Definition, error) {
	for _, d := range p.defs {
		if d != nil && key == d.Key && version == d.Version {
			return d, nil
		}
	}
	return nil, fmt.Errorf("queue: unknown policy %s v%d", key, version)
}

// buildSMTP wires the Phase-2 SMTP stage when SMTP is enabled and a node list exists. It fetches
// the fork's /v1/config (§4.6, GAP-3) from the first eligible node and computes the CANONICAL
// config_fingerprint over the effective engine config — retiring the P1 "engine=unconfigured"
// placeholder. If SMTP is off, no node exists, or the config fetch fails, it returns
// (nil, P1-fingerprint): the brain degrades to cheap-layers-only rather than SMTP on an unknown
// engine config (harden-toward-unknown / §4.6 "refuse a confident fingerprint" on failure).
func buildSMTP(ctx, appCtx context.Context, cfg config.Config, sec *secrets.Secrets, pg *store.PG, live *config.Live, waker *auditWaker) (*orchestrator.SMTPDeps, string) {
	fallback := cfg.ConfigFingerprint() // P1 engine=unconfigured fingerprint
	if !cfg.SMTPEnabled() || len(cfg.Nodes) == 0 {
		return nil, fallback
	}
	tokenFor := func(id string) string {
		if t, ok := sec.NodeToken(id); ok {
			return t
		}
		return ""
	}
	client := node.NewHTTPClient(cfg.SMTPClientDeadline())

	// §4: the per-provider rate limiter (durable budget in Postgres, ephemeral in-flight in-process).
	// Its caps come from the policy rate_limits key (§4.7, global-with-override OQ-P4-5). §3.2/§3.4:
	// the router's Strategy is now sticky-by-domain (HRW) with a least-inflight fallback; it consults
	// the limiter for per-node rate headroom (§3.3) + in-flight ranking (§3.4). This is the "one
	// mechanism in two parts" — sticky concentrates, the limiter paces (§4.1). A nil rate_limits key
	// makes the limiter inert (no rate limiting), and the strategy degrades to pure sticky affinity.
	var rateLimits *policy.RateLimits
	if def, derr := policy.ColdEmailDefinition(); derr == nil {
		rateLimits = def.RateLimits
	}
	limiter := ratelimit.New(ratelimit.Config{Budget: pg, Limits: rateLimits})
	sticky := router.NewSticky(
		func(rctx context.Context, nodeID string, plan router.Plan) bool {
			ok, herr := limiter.HasHeadroom(rctx, nodeID, ratelimit.BucketForDomain(plan.Provider, plan.Domain))
			return herr == nil && ok // a headroom-read error fails closed (no headroom → not this home)
		},
		func(nodeID string, plan router.Plan) int {
			return limiter.Inflight(nodeID, ratelimit.BucketForDomain(plan.Provider, plan.Domain))
		},
	)
	reg := router.New(cfg.Nodes, sticky)

	// The bootstrap /v1/config fetch just needs SOME configured node's base URL; use the first enabled
	// one directly (the eligibility filter that gates :smtp is applied per request via SMTPRoute, not
	// here). This keeps N=1 and N>1 identical — the config-fetch node is a bootstrap detail.
	var n config.NodeDescriptor
	for _, nd := range cfg.Nodes {
		if nd.Enabled {
			n = nd
			break
		}
	}
	if n.ID == "" {
		log.Printf("verify: SMTP enabled but no enabled node in the config list — staying cheap-layers-only")
		return nil, fallback
	}

	// §4.6: fingerprint the engine's effective config. On failure, refuse a confident engine
	// fingerprint — degrade to cheap-only (don't run SMTP against an unknown config).
	fpCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ec, ferr := client.FetchConfig(fpCtx, n.BaseURL, tokenFor(n.ID))
	if ferr != nil {
		log.Printf("verify: /v1/config fetch failed (%v) — cheap-layers-only (won't SMTP on an unknown engine config)", ferr)
		return nil, fallback
	}
	fingerprint := cfg.EngineConfigFingerprint(ec.CanonicalFingerprint())
	log.Printf("verify: SMTP node=%s config_fingerprint=%s", n.ID, fingerprint)

	// §5.1/GAP-19/OQ-P3-8: provider :mx routing has ONE source (the policy provider_routing map);
	// the engine's validation_type_for is a GENERATED render of it. Assert the box's reported
	// validation_type_for matches the render — a mismatch is a LOGGED drift alarm (the brain is
	// authoritative; the box's map is a synced backstop), never silent divergence, never auto-fix.
	if def, derr := policy.ColdEmailDefinition(); derr == nil {
		expected := provrouting.Render(def.ProviderRouting)
		if drifts := provrouting.Drift(expected, ec.ValidationTypeFor()); len(drifts) > 0 {
			log.Printf("verify: WARNING provider-routing drift (engine validation_type_for out of sync with policy source, §5.1): %v", drifts)
		} else {
			log.Printf("verify: provider-routing backstop in sync (validation_type_for matches policy source)")
		}
	}

	// §3.6/§4.5: register each configured node in the `nodes` table as `provisioning` (config-list
	// is authoritative — P1 OQ-5; this mirrors it + gives the audit summary a row to update).
	//
	// SELF-PROMOTION (0019, owner ruling OD-4). RegisterNode NEVER trusts what an earlier process left behind: a node that was active before this
	// boot is `provisioning` again, with port25_open=false and a fresh registered_at, until an audit recorded AFTER this call promotes it. The
	// health watcher started below audits at once (its first tick is immediate, then every TM_WATCHER_CADENCE_SECONDS) and promotes a node ONLY
	// from a green audit row on the node's configured egress IP, taking port25_open from that audit and recording the audit row's id
	// (internal/health, Store.SettleProvisioningNode). So a restart re-registers, re-audits and re-promotes by itself; nobody has to run SQL.
	// Harden-toward-unknown: an unregisterable node just isn't eligible.
	for _, nd := range cfg.Nodes {
		if !nd.Enabled {
			continue
		}
		if rerr := pg.RegisterNode(ctx, nd.ID, nd.BaseURL); rerr != nil {
			log.Printf("verify: WARNING could not register node %s (%v) — it will not be :smtp-eligible", nd.ID, rerr)
		}
	}

	// §5: start the CONTINUOUS health-watcher (the P4 control loop). It REPLACES the P3 minimal
	// re-audit ticker (§1.2): it owns the audit cadence AND adds liveness polling + block-rate-driven
	// quarantine, with the three guards (sample gate, hysteresis, fleet-wide brake) + canary recovery.
	// The block-rate (statistical, A1) trigger is recommend-only by default (DR-2 shadow-mode) — the
	// watcher performs ZERO live block-rate mutation until an owner promotes A1 to auto (the
	// fresh-system invariant). Audit-red (A2) + canary (A3) stay auto. Runs on the process-lifetime
	// appCtx (cancelled on shutdown), the single writer of nodes.status (§5.1).
	startHealthWatcher(appCtx, cfg, client, pg, tokenFor, live, waker)

	return &orchestrator.SMTPDeps{
		Client:         client,
		Registry:       reg,
		TokenFor:       tokenFor,
		SafeCheckOn:    false, // OQ-P2-7: smtp_safe_check OFF by default
		ClientDeadline: cfg.SMTPClientDeadline(),
		// Phase 3 (§4.4/§4.5/§5.2): the eligibility gate reads health from the store; MaxAuditAge is
		// the staleness window; WarmupCap is the per-node/per-day ascending :smtp ceiling.
		Health:        pg,
		MaxAuditAge:   cfg.AuditMaxAge(),
		WarmupCap:     cfg.Dials.WarmupDailyCap,
		CanaryCap:     cfg.Dials.CanaryWarmupCap, // §5.4: the LOW cap a recovering canary node is metered by
		CanarySampleN: cfg.Dials.CanarySampleN,   // §5.4/GAP-30: canary domain-sample rate (real samples in a healthy pool)
		// Phase 4 (§4): the per-provider rate limiter + a real jitter sleeper.
		Limiter: limiter,
		// ADR-0026: the four reloadable SMTP-stage dials are read per check through the live accessor; the static fields above are what a hand-built SMTPDeps (a test) uses.
		Tunables: smtpTunablesFrom(live),
		Sleep:    time.Sleep,
	}, fingerprint
}

// startHealthWatcher launches the §5 CONTINUOUS health-watcher in the background — the P4 control
// loop that REPLACES the P3 minimal re-audit ticker (§1.2). It owns the audit cadence (via the P3
// scheduler's Observe: fetch + record, no transition) AND adds liveness polling + block-rate-driven
// quarantine, with the three guards (sample gate GAP-27, hysteresis, fleet-wide brake GAP-28) and
// the canary recovery (GAP-30). It is the SINGLE WRITER of nodes.status (§5.1). The block-rate (A1)
// trigger is recommend-only by default (DR-2) — zero live block-rate mutation until an owner
// promotes A1 to auto. The client is the live HTTPClient (real /v1/audit + /healthcheck); on the
// local build with no real box the audit fetch fails → no promotion (honest, harden-toward-unknown).
// startRawPartitionMaintenance launches the ADR-0017 loop on ctx. It takes the narrow
// store.RawPartitioner (not *store.PG) so the wiring is testable without a database, and it reads N and
// the cadence from the config dials — nothing is hardcoded here.
func startRawPartitionMaintenance(ctx context.Context, cfg config.Config, rp store.RawPartitioner) {
	log.Printf("raw-partitions: maintenance starting (keep %d future month(s); re-check every %s)",
		cfg.Dials.RawPartitionMonthsAhead, cfg.RawPartitionMaintainInterval())
	go store.RunRawPartitionMaintenance(ctx, rp, cfg.Dials.RawPartitionMonthsAhead, cfg.RawPartitionMaintainInterval(), log.Printf)
}

// startCancelSweepMaintenance launches the ADR-0025 loop on ctx: it finishes the sweep of every cancelled job that still holds unclaimed rows, so a job
// converges even when no caller repeats the cancel. It takes the narrow store.CancelSweeper (not *store.PG) so the wiring is testable without a database,
// and it reads the budget from the config dial: nothing is hardcoded here but the two cadences, which the store owns.
func startCancelSweepMaintenance(ctx context.Context, cfg config.Config, sw store.CancelSweeper) {
	log.Printf("cancel-sweep: maintenance starting (budget %s per pass; rechecks every %s after a pass that moved rows, every %s otherwise)",
		cfg.CancelSweepBudget(), store.CancelSweepBusyEvery, store.CancelSweepIdleEvery)
	// A store that can say "a cancel left rows behind" (the Postgres one) wakes the loop at once, so the sweep goes on between the caller's repeats; any other
	// sweeper just runs on its cadence.
	var kick <-chan struct{}
	if k, ok := sw.(interface{ CancelSweepKick() <-chan struct{} }); ok {
		kick = k.CancelSweepKick()
	}
	go store.RunCancelSweepMaintenanceKicked(ctx, sw, kick, cfg.CancelSweepBudget(), store.CancelSweepBusyEvery, store.CancelSweepIdleEvery, log.Printf)
}

func startHealthWatcher(ctx context.Context, cfg config.Config, client *node.HTTPClient, pg *store.PG, tokenFor func(string) string, live *config.Live, waker *auditWaker) {
	pool := make([]health.WatchedNode, 0, len(cfg.Nodes))
	for _, nd := range cfg.Nodes {
		if !nd.Enabled {
			continue
		}
		pool = append(pool, health.WatchedNode{
			NodeRef:    audit.NodeRef{ID: nd.ID, BaseURL: nd.BaseURL, Token: tokenFor(nd.ID), PublicEgressIP: nd.PublicEgressIP},
			VerifierIP: nd.PublicEgressIP, // == the node's egress IP (the block-rate GROUP BY key, §5.6)
		})
	}
	if len(pool) == 0 {
		return
	}
	sched := audit.NewScheduler(audit.Deps{Client: client, Store: pg}, cfg.Dials.CanaryRecoverGreens)
	blockMode := health.ModeRecommendOnly // DR-2: A1 statistical trigger defaults to recommend-only
	if cfg.ShadowModes.A1BlockRateQuarantine == config.ModeAuto {
		blockMode = health.ModeAuto // owner-promoted (admin-audited under DR-3)
	}
	params := health.Params{
		MinSamples:        cfg.Dials.BlockMinSamples,
		QuarThreshold:     float64(cfg.Dials.BlockQuarThresholdPct) / 100.0,
		RecoverThreshold:  float64(cfg.Dials.BlockRecoverThreshPct) / 100.0,
		RecoverGreens:     cfg.Dials.CanaryRecoverGreens,
		MinCanarySamples:  cfg.Dials.CanaryMinSamples, // §5.4/GAP-30 (no zero-sample promotion)
		LivenessMisses:    cfg.Dials.LivenessMisses,
		FleetWideFraction: float64(cfg.Dials.FleetWidePct) / 100.0,
		MinActiveFloor:    cfg.Dials.PoolEligibleFloor, // §5.5 backstop: block-rate never drops below the serving floor
		BlockMode:         blockMode,
	}
	w := health.NewWatcher(health.Deps{
		Audit: sched, Liveness: client, BlockRate: pg, Status: pg,
		CanaryCap: func() int { return live.Get().Dials.CanaryWarmupCap }, // ADR-0026: read at each recovery
	}, params, cfg.BlockRateWindow(), cfg.Dials.CanaryWarmupCap)
	log.Printf("health-watcher: starting (cadence=%s window=%s block_mode=%s fleet_brake=%d%%)",
		cfg.WatcherCadence(), cfg.BlockRateWindow(), blockMode, cfg.Dials.FleetWidePct)
	waker.set(w) // the operator API's re-audit wakes this loop (a no-op when the API is not mounted)
	go w.Run(ctx, pool, cfg.WatcherCadence())
}
