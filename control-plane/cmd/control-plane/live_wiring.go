package main

// live_wiring.go — how the process connects its consumers to the live configuration (config.Live, ADR-0026) and mounts the operator API. Every function here is a thin, testable
// adapter: it reads config.Live.Get() at the moment it is called and maps the Config onto the consumer's own small struct. A consumer is handed ONE of these functions, never a copy of
// a value, so a change made through the operator API reaches it at its next use and nothing in the process holds a stale dial.

import (
	"context"
	"errors"
	"log"
	"sync/atomic"

	"github.com/coldmail-verify/control-plane/internal/api"
	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/health"
	"github.com/coldmail-verify/control-plane/internal/operator"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/store"
)

// livePaused is the drainer's Paused function: kill-switch rung 4 (accept-and-defer or reject) as it stands at THIS tick. It replaced a closure over the Config read at start, which could
// never see a change.
func livePaused(live *config.Live) func() bool {
	return func() bool { return live.Get().KillSwitch.VerdictProductionPaused() }
}

// drainTunablesFrom maps the live configuration onto the drainer's tunables (the same mapping buildQueue used once at start for its static values).
func drainTunablesFrom(live *config.Live) func() queue.Tunables {
	return func() queue.Tunables {
		c := live.Get()
		return queue.Tunables{
			Backoff: queue.Backoff{
				Base:       c.QueueBackoffBase(),
				Factor:     float64(c.Dials.QueueBackoffFactor),
				Cap:        c.QueueBackoffCap(),
				JitterFrac: float64(c.Dials.QueueBackoffJitterPct) / 100.0,
				RateWait:   c.QueueRateWait(),
			},
			MaxAttempts:      c.Dials.QueueMaxAttempts,
			MaxRetryAge:      c.QueueMaxRetryAge(),
			ErrorMaxAttempts: c.Dials.QueueErrorMaxAttempts,
			BatchSize:        c.Dials.QueueDrainBatchSize,
			IdlePoll:         c.QueueDrainIdlePoll(),
		}
	}
}

// smtpTunablesFrom maps the live configuration onto the SMTP stage's four tunables.
func smtpTunablesFrom(live *config.Live) func() orchestrator.SMTPTunables {
	return func() orchestrator.SMTPTunables {
		c := live.Get()
		return orchestrator.SMTPTunables{
			MaxAuditAge:   c.AuditMaxAge(),
			WarmupCap:     c.Dials.WarmupDailyCap,
			CanaryCap:     c.Dials.CanaryWarmupCap,
			CanarySampleN: c.Dials.CanarySampleN,
		}
	}
}

// externalLiveFrom maps the live configuration onto what the vendor stage reads at each decision: the spend caps, the breaker and the global fallback kill.
func externalLiveFrom(live *config.Live) func() orchestrator.ExternalLive {
	return func() orchestrator.ExternalLive {
		c := live.Get()
		return orchestrator.ExternalLive{
			Budget:           configToBudget(c),
			Breaker:          configToBreaker(c),
			GloballyDisabled: c.KillSwitch.Fallback == config.FallbackOff, // global-fallback-kill, as it stands now
		}
	}
}

// auditWaker is the operator API's handle on the health watcher, which is built later than the API and only when SMTP is on.
type auditWaker struct {
	w atomic.Pointer[health.Watcher]
}

func (a *auditWaker) set(w *health.Watcher) { a.w.Store(w) }

// Available is true only while the watcher is on its ticker: a request for a re-audit is refused otherwise rather than accepted and forgotten.
func (a *auditWaker) Available() bool {
	w := a.w.Load()
	return w != nil && w.Looping()
}

func (a *auditWaker) Wake() {
	if w := a.w.Load(); w != nil {
		w.Wake()
	}
}

var _ operator.AuditWaker = (*auditWaker)(nil)

// wireOperator mounts the operator API when, and only when, an operator key is configured and the store is open. Everything else leaves the subtree absent (every /v1/admin/ path is the
// ordinary not-found): no key, no store, a key list that does not parse. It returns whether the subtree was mounted. The overrides stored by an earlier run are installed before the
// listener starts, so an override survives a restart.
func wireOperator(ctx context.Context, srv *api.Server, sec *secrets.Secrets, ops store.OperatorStore, waker *auditWaker, getenv func(string) string) bool {
	raw, set := sec.OperatorKeyHashes()
	if !set {
		log.Printf("operator: API disabled (%s is not set): every /v1/admin/ path answers not found", secrets.EnvOperatorKeyHashes)
		return false
	}
	keys, err := operator.ParseKeyHashes(raw)
	if err != nil || len(keys) == 0 {
		log.Printf("operator: API disabled (the key hash list does not parse): every /v1/admin/ path answers not found")
		return false
	}
	op, err := operator.New(operator.Deps{Store: ops, Live: srv.Live(), Keys: keys, Getenv: getenv, Waker: waker})
	if err != nil {
		log.Printf("operator: API disabled (%v)", err)
		return false
	}
	if err := op.Reload(ctx); err != nil {
		// The store could not be read: the process runs on its environment (the safe configuration) and says so; the first successful change reloads everything.
		log.Printf("operator: stored overrides could not be read (%v): running on the environment's configuration", err)
	} else if n := len(srv.Live().Overrides()); n > 0 {
		log.Printf("operator: %d stored dial override(s) installed", n)
	}
	routes := make([]api.OperatorRoute, 0, len(op.Routes()))
	for _, r := range op.Routes() {
		routes = append(routes, api.OperatorRoute{Pattern: r.Pattern, Handler: r.Handler})
	}
	srv.WithOperator(routes)
	log.Printf("operator: API enabled under %s (%d key(s), %d route(s))", operator.Prefix, len(keys), len(routes))
	return true
}

// checkOperatorKeys is the start-up check of the operator credentials (ADR-0026): the list must parse (a typo in a rotation entry stops the process rather than silently leaving one key
// active) and no listed key may be the front-door token (one string must not open both the callers' surface and this one). An unset list is fine: the API is then simply absent.
func checkOperatorKeys(sec *secrets.Secrets) error {
	raw, set := sec.OperatorKeyHashes()
	if !set {
		return nil
	}
	keys, err := operator.ParseKeyHashes(raw)
	if err != nil {
		return err
	}
	if fd := sec.FrontDoorTokenSHA256Hex(); fd != "" {
		for _, k := range keys {
			if k.String() == fd {
				return errors.New("operator: a listed operator key is the front-door token: the two credentials must differ")
			}
		}
	}
	return nil
}
