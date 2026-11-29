package config

// dials.go is the REGISTRY of every dial the control plane reads from its environment: its key (the name in the operator API), its environment variable, its type, its
// description, whether it can change at runtime, and THE ONE PARSER that turns text into a value. Load (the environment read at start) and the operator API's override
// both call that parser, so what the environment refuses an override refuses too, and a dial can never be settable through one path and checked by another.
//
// RELOADABLE means: a consumer reads the dial through Live.Get() at the point of use (per request, per tick, per call) and keeps no copy. A dial whose consumer is built once
// at start (a listener, a pool, a loop's parameters, a lease invariant) is restart-only and says why (RestartReason). Docs/operator-api.md lists both kinds and a test holds
// the document to this table in both directions. Adding a dial = one entry here, a consumer, and a row in that document.

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The reasons a dial cannot change at runtime. One sentence each, shown by the API as restart_reason. They are stated once so the registry and the document cannot drift.
const (
	reasonBoot     = "Read once when the process starts and bound into something built then."
	reasonWatcher  = "Parameter of the health watcher, fixed when its loop starts; the watcher is the single writer of node lifecycle and its hysteresis state is tied to it. The live levers are node drain, quarantine and re-audit."
	reasonSecret   = "A credential or key material: never shown and never changed through an API."
	reasonFlywheel = "Captured into the flywheel wiring when the process starts; turning on a learning mechanism is a deployment decision."
	reasonRecal    = "Validated at start; the recalibration pass that would read it is not wired."
	reasonVendor   = "The vendor adapter is built once at start with it."
	reasonLease    = "The lease time must always exceed the SMTP deadline (GAP-37); both are fixed when the drainer is built, so a lease in flight can never be shortened."
	reasonPartn    = "The partition maintenance loop is started once at start with it."
)

// Kind is the value_type word of a dial in the API.
type Kind string

const (
	KindInteger Kind = "integer"
	KindString  Kind = "string"
	KindBoolean Kind = "boolean"
)

// RuleError is a refusal of a value by a dial's own live rule (RuleFunc).
type RuleError struct {
	// Restart is true when the value is not refused as wrong but as not possible without a restart.
	Restart bool
	// Issue is the closed word of the refusal (out_of_range, forbidden_value, ordering, malformed).
	Issue string
}

func (e *RuleError) Error() string { return "config: " + e.Issue }

// RuleFunc is an extra check an override must pass on top of the parser and Validate. boot is the configuration at start, cand the candidate.
type RuleFunc func(boot, cand Config) *RuleError

// DialSpec describes one dial. The zero value is not useful; build entries in the registry below.
type DialSpec struct {
	Key         string // the name in the API: the environment variable without TM_, lower case
	Env         string // the environment variable ("TM_NODE_*" for the node list, which is a family)
	Kind        Kind
	Description string
	Constraint  string // a short human statement of what the parser accepts
	Secret      bool
	Reloadable  bool
	// RestartReason is set for every dial that is not reloadable.
	RestartReason string
	// Allowed lists the accepted words of an enumerated string dial.
	Allowed []string

	// parse applies one value, as the text the environment would carry, to c. nil for a dial that Load does not read (the node list, a secret).
	parse func(c *Config, raw string) error
	// value renders the dial's value in c: nil (an UNSET optional dial, or a secret), an int, a string or a bool.
	value func(c Config) any
	// rule is an extra live check (see RuleFunc); nil = none.
	rule RuleFunc
}

// ValueOf is the dial's value in c as the API shows it: nil for an unset optional dial and for every secret, else an int, a string or a bool.
func (d DialSpec) ValueOf(c Config) any {
	if d.Secret || d.value == nil {
		return nil
	}
	return d.value(c)
}

// Parse applies raw to c with THE parser of the dial. An error says the text is not acceptable (it never echoes the text).
func (d DialSpec) Parse(c *Config, raw string) error {
	if d.parse == nil {
		return fmt.Errorf("config: %s is not read from the environment", d.Key)
	}
	return d.parse(c, raw)
}

// Readable reports whether the environment read has a parser for the dial (false for the node family and the secrets, which other code reads).
func (d DialSpec) Readable() bool { return d.parse != nil }

// Rule applies the dial's live rule; nil when the dial has none or the candidate passes.
func (d DialSpec) Rule(boot, cand Config) *RuleError {
	if d.rule == nil {
		return nil
	}
	return d.rule(boot, cand)
}

// ---- constructors ------------------------------------------------------------------------------------------------------------------------------------------------

// intDial is a non-negative integer dial held in an int field. zero says whether 0 is a legal value. The error text is the one Load always gave.
func intDial(key, env, desc, constraint string, reloadable bool, why string, field func(*Config) *int, zero bool) DialSpec {
	return DialSpec{
		Key: key, Env: env, Kind: KindInteger, Description: desc, Constraint: constraint, Reloadable: reloadable, RestartReason: why,
		parse: func(c *Config, raw string) error {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || (!zero && n == 0) {
				return fmt.Errorf("config: invalid %s %q", env, raw)
			}
			*field(c) = n
			return nil
		},
		value: func(c Config) any { return *field(&c) },
	}
}

// optDial is an optional integer dial (Dial: Set distinguishes 0 from "the owner has not chosen"). min is the smallest legal value (0 or 1); msg is appended to the error.
func optDial(key, env, desc, constraint string, reloadable bool, why string, field func(*Config) *Dial, min int, msg string) DialSpec {
	return DialSpec{
		Key: key, Env: env, Kind: KindInteger, Description: desc, Constraint: constraint, Reloadable: reloadable, RestartReason: why,
		parse: func(c *Config, raw string) error {
			n, err := strconv.Atoi(raw)
			if err != nil || n < min {
				return fmt.Errorf("config: invalid %s %q%s", env, raw, msg)
			}
			*field(c) = Dial{Value: n, Set: true}
			return nil
		},
		value: func(c Config) any {
			d := *field(&c)
			if !d.Set {
				return nil
			}
			return d.Value
		},
	}
}

// restartOnly marks a dial the environment read still parses but that no consumer can take live.
func restartOnly(d DialSpec, why string) DialSpec {
	d.Reloadable, d.RestartReason = false, why
	return d
}

// secretDial lists a credential: it is never parsed here (the secrets package reads it), never shown, never reloadable.
func secretDial(key, env, desc string) DialSpec {
	return DialSpec{Key: key, Env: env, Kind: KindString, Description: desc, Secret: true, RestartReason: reasonSecret, Constraint: "never shown"}
}

// ---- the registry ------------------------------------------------------------------------------------------------------------------------------------------------

// registry is built once. Its ORDER is the order Load reads the environment in; AllDials() returns it sorted by key.
var registry = buildRegistry()

func buildRegistry() []DialSpec {
	modeEnum := func(key, env, desc string, reloadable bool, why string, allowed []string, set func(*Config, string), get func(Config) string) DialSpec {
		return DialSpec{
			Key: key, Env: env, Kind: KindString, Description: desc, Constraint: "one of " + strings.Join(allowed, ", "), Allowed: allowed, Reloadable: reloadable, RestartReason: why,
			// Like the environment read always did, the word is stored as given; Validate is what refuses an unknown one.
			parse: func(c *Config, raw string) error { set(c, raw); return nil },
			value: func(c Config) any { return get(c) },
		}
	}
	str := func(key, env, desc string, why string, field func(*Config) *string) DialSpec {
		return DialSpec{
			Key: key, Env: env, Kind: KindString, Description: desc, Constraint: "text", RestartReason: why,
			parse: func(c *Config, raw string) error { *field(c) = raw; return nil },
			value: func(c Config) any { return *field(&c) },
		}
	}
	flag := func(key, env, desc string, reloadable bool, why string, field func(*Config) *bool) DialSpec {
		return DialSpec{
			Key: key, Env: env, Kind: KindBoolean, Description: desc, Constraint: "true or false (only the exact word true turns it on in the environment)", Reloadable: reloadable, RestartReason: why,
			parse: func(c *Config, raw string) error { *field(c) = raw == "true"; return nil },
			value: func(c Config) any { return *field(&c) },
		}
	}
	var specs []DialSpec

	// -- identity and listener -----------------------------------------------------------------------------------------------------------------------------------
	specs = append(specs,
		str("env", "TM_ENV", "Environment name: development or production. Production requires the core secrets and has no open development auth.", reasonBoot, func(c *Config) *string { return &c.Env }),
		str("listen_addr", "TM_LISTEN_ADDR", "Address the front door binds.", reasonBoot, func(c *Config) *string { return &c.ListenAddr }),
	)
	db := str("database_url", "TM_DATABASE_URL", "Database connection string (a credential).", reasonSecret, func(c *Config) *string { return &c.DatabaseURL })
	db.Secret, db.Constraint = true, "never shown"
	specs = append(specs, db)

	// -- optional integers read before the modes ----------------------------------------------------------------------------------------------------------------
	specs = append(specs,
		optDial("cache_ttl_seconds", "TM_CACHE_TTL_SECONDS", "How long a verdict stays in the cache; unset means no caching.", "integer >= 0", false,
			"Read once when the orchestrator is built; not routed through the live snapshot.", func(c *Config) *Dial { return &c.Dials.CacheTTLSeconds }, 0, ""),
		optDial("smtp_client_deadline_ms", "TM_SMTP_CLIENT_DEADLINE_MS", "The control plane's own deadline on one node call; the queue lease time is built from it.", "integer > 0", false,
			reasonLease, func(c *Config) *Dial { return &c.Dials.SMTPClientDeadlineMS }, 1, ""),
	)

	// -- kill-switch ladder -------------------------------------------------------------------------------------------------------------------------------------
	specs = append(specs,
		modeEnum("smtp_mode", "TM_SMTP_MODE", "Kill-switch rung 1: whether SMTP probing is allowed on eligible nodes.", false,
			"The SMTP stage, the node registration and the health watcher exist only if it was on at start. The live lever is draining a node.",
			[]string{string(SMTPEnabled), string(SMTPDisabled)}, func(c *Config, v string) { c.KillSwitch.SMTP = SMTPMode(v) }, func(c Config) string { return string(c.KillSwitch.SMTP) }),
		modeEnum("fallback_mode", "TM_FALLBACK_MODE", "Kill-switch rung 2 and the global fallback kill: off stops every vendor call at once; enabled lets the vendor stage run when its other switches are on.", true, "",
			[]string{string(FallbackEnabled), string(FallbackOff)}, func(c *Config, v string) { c.KillSwitch.Fallback = FallbackMode(v) }, func(c Config) string { return string(c.KillSwitch.Fallback) }),
		modeEnum("frontdoor_mode", "TM_FRONTDOOR_MODE", "Kill-switch rung 4: serving, accept_and_defer (bulk work is accepted and stored, nothing new is processed) or reject.", true, "",
			[]string{string(FrontDoorServing), string(FrontDoorDefer), string(FrontDoorReject)}, func(c *Config, v string) { c.KillSwitch.FrontDoor = FrontDoorMode(v) }, func(c Config) string { return string(c.KillSwitch.FrontDoor) }),
	)
	// The vendor stage is wired at start only when the fallback rung was on, so a live "enabled" is possible only if the process started with it.
	for i := range specs {
		if specs[i].Key == "fallback_mode" {
			specs[i].rule = func(boot, cand Config) *RuleError {
				if cand.KillSwitch.Fallback == FallbackEnabled && boot.KillSwitch.Fallback != FallbackEnabled {
					return &RuleError{Restart: true, Issue: "forbidden_value"}
				}
				return nil
			}
		}
	}

	// -- the node list (a family: the node code reads it, Load handles it after the dials) ---------------------------------------------------------------------
	specs = append(specs, DialSpec{
		Key: "nodes", Env: "TM_NODE_*", Kind: KindString, Description: "The node list: TM_NODE_ID, TM_NODE_BASE_URL, TM_NODE_ENABLED, TM_NODE_PUBLIC_EGRESS_IP and the numbered TM_NODE_<i>_* blocks.",
		Constraint: "see the install guide", RestartReason: "The node list is the module's list of record (Door 5) and is registered at start. Drain, quarantine and re-audit act on it live.", Secret: false,
	})

	// -- audit freshness and warm-up ---------------------------------------------------------------------------------------------------------------------------
	audit := intDial("audit_max_age_seconds", "TM_AUDIT_MAX_AGE_SECONDS", "How old a green audit may be before a node stops taking SMTP checks.", "integer > 0", true, "",
		func(c *Config) *int { return &c.Dials.AuditMaxAgeSeconds }, false)
	warm := intDial("warmup_daily_cap", "TM_WARMUP_DAILY_CAP", "The daily SMTP-check ceiling per node (a node's own cap override wins); 0 means warm-up is not enforced.", "integer >= 0 (the API accepts 1..warmup_cap_ceiling)", true, "",
		func(c *Config) *int { return &c.Dials.WarmupDailyCap }, true)
	warm.rule = func(_, cand Config) *RuleError {
		// The environment may say 0 (a mature node) or any size; the API only moves the cap inside the guard rail.
		if v := cand.Dials.WarmupDailyCap; v < 1 || v > cand.WarmupCeiling() {
			return &RuleError{Issue: "out_of_range"}
		}
		return nil
	}
	specs = append(specs, audit, warm)

	// -- the health watcher (restart-only) and the canary pair (live) -------------------------------------------------------------------------------------------
	wi := func(key, env, desc, constraint string, field func(*Config) *int, zero bool) DialSpec {
		return intDial(key, env, desc, constraint, false, reasonWatcher, field, zero)
	}
	specs = append(specs,
		wi("watcher_cadence_seconds", "TM_WATCHER_CADENCE_SECONDS", "How often the health watcher audits and judges the pool; 0 means one pass at start.", "integer >= 0", func(c *Config) *int { return &c.Dials.WatcherCadenceSeconds }, true),
		wi("block_rate_window_seconds", "TM_BLOCK_RATE_WINDOW_SECONDS", "The rolling window of the block-rate measure.", "integer > 0", func(c *Config) *int { return &c.Dials.BlockRateWindowSeconds }, false),
		wi("block_min_samples", "TM_BLOCK_MIN_SAMPLES", "Attempts needed before the block rate can quarantine a node.", "integer > 0", func(c *Config) *int { return &c.Dials.BlockMinSamples }, false),
		wi("block_quar_threshold_pct", "TM_BLOCK_QUAR_THRESHOLD_PCT", "Block rate, in percent, at which a node becomes quarantine-eligible.", "integer > 0", func(c *Config) *int { return &c.Dials.BlockQuarThresholdPct }, false),
		wi("block_recover_threshold_pct", "TM_BLOCK_RECOVER_THRESHOLD_PCT", "Canary block rate, in percent, at or below which a recovering node may recover.", "integer > 0", func(c *Config) *int { return &c.Dials.BlockRecoverThreshPct }, false),
		wi("canary_recover_greens", "TM_CANARY_RECOVER_GREENS", "Clean canary cycles in a row before a recovering node becomes active.", "integer > 0", func(c *Config) *int { return &c.Dials.CanaryRecoverGreens }, false),
		wi("canary_min_samples", "TM_CANARY_MIN_SAMPLES", "Real canary attempts needed before a recovering node may be promoted.", "integer > 0", func(c *Config) *int { return &c.Dials.CanaryMinSamples }, false),
		intDial("canary_sample_n", "TM_CANARY_SAMPLE_N", "About one in N distinct domains is routed to a recovering node so it earns real samples.", "integer > 0", true, "", func(c *Config) *int { return &c.Dials.CanarySampleN }, false),
		wi("liveness_misses", "TM_LIVENESS_MISSES", "Consecutive failed liveness probes before a node is quarantined.", "integer > 0", func(c *Config) *int { return &c.Dials.LivenessMisses }, false),
		wi("fleet_wide_pct", "TM_FLEET_WIDE_PCT", "Percent of active nodes tripping at once that makes the cascade brake hold (1..99).", "integer 1..99", func(c *Config) *int { return &c.Dials.FleetWidePct }, false),
		intDial("canary_warmup_cap", "TM_CANARY_WARMUP_CAP", "The low daily cap of a recovering node (at least canary_min_samples).", "integer > 0", true, "", func(c *Config) *int { return &c.Dials.CanaryWarmupCap }, false),
		wi("pool_eligible_floor", "TM_POOL_ELIGIBLE_FLOOR", "Alert when the eligible node set is at or below this size.", "integer >= 0", func(c *Config) *int { return &c.Dials.PoolEligibleFloor }, true),
		wi("rate_saturation_count", "TM_RATE_SATURATION_COUNT", "Alert when rate-limited degrades in the window reach this count.", "integer >= 0", func(c *Config) *int { return &c.Dials.RateSaturationCount }, true),
	)

	// -- the queue ----------------------------------------------------------------------------------------------------------------------------------------------
	qi := func(key, env, desc, constraint string, field func(*Config) *int, zero bool) DialSpec {
		return intDial(key, env, desc, constraint, true, "", field, zero)
	}
	specs = append(specs,
		qi("queue_backoff_base_seconds", "TM_QUEUE_BACKOFF_BASE_SECONDS", "First retry wait for a greylisted or transient item.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueBackoffBaseSeconds }, false),
		qi("queue_backoff_factor", "TM_QUEUE_BACKOFF_FACTOR", "Multiplier applied to the retry wait on every retry.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueBackoffFactor }, false),
		qi("queue_backoff_cap_seconds", "TM_QUEUE_BACKOFF_CAP_SECONDS", "Longest single retry wait.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueBackoffCapSeconds }, false),
		qi("queue_backoff_jitter_pct", "TM_QUEUE_BACKOFF_JITTER_PCT", "Random spread added to a retry wait, in percent.", "integer >= 0", func(c *Config) *int { return &c.Dials.QueueBackoffJitterPct }, true),
		qi("queue_rate_wait_seconds", "TM_QUEUE_RATE_WAIT_SECONDS", "Short wait when no node has capacity right now.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueRateWaitSeconds }, false),
		qi("queue_max_attempts", "TM_QUEUE_MAX_ATTEMPTS", "Retry ceiling before an item settles as unknown.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueMaxAttempts }, false),
		qi("queue_max_retry_age_seconds", "TM_QUEUE_MAX_RETRY_AGE_SECONDS", "Longest time an item may keep retrying.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueMaxRetryAgeSeconds }, false),
		intDial("queue_lease_margin_seconds", "TM_QUEUE_LEASE_MARGIN_SECONDS", "Seconds the lease time exceeds the SMTP deadline by.", "integer > 0", false, reasonLease, func(c *Config) *int { return &c.Dials.QueueLeaseMarginSeconds }, false),
		qi("queue_drain_batch_size", "TM_QUEUE_DRAIN_BATCH_SIZE", "How many work items one drain tick leases.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueDrainBatchSize }, false),
		qi("queue_drain_idle_poll_seconds", "TM_QUEUE_DRAIN_IDLE_POLL_SECONDS", "How long the drainer sleeps when the queue is empty.", "integer > 0", func(c *Config) *int { return &c.Dials.QueueDrainIdlePollSeconds }, false),
		qi("queue_error_max_attempts", "TM_QUEUE_ERROR_MAX_ATTEMPTS", "How many times one item may fail to be computed before it settles unknown/unknown_error.", "integer 1..50", func(c *Config) *int { return &c.Dials.QueueErrorMaxAttempts }, false),
	)

	// -- the external-verifier fallback -------------------------------------------------------------------------------------------------------------------------
	ei := func(key, env, desc, constraint string, field func(*Config) *int, zero bool) DialSpec {
		return intDial(key, env, desc, constraint, true, "", field, zero)
	}
	specs = append(specs,
		ei("external_error_rate_pct", "TM_EXTERNAL_ERROR_RATE_PCT", "Vendor error rate, in percent, that opens the breaker; 0 disables that condition.", "integer >= 0", func(c *Config) *int { return &c.Dials.ExternalErrorRatePct }, true),
		ei("external_error_min_samples", "TM_EXTERNAL_ERROR_MIN_SAMPLES", "Vendor calls needed in the window before the error rate can trip the breaker.", "integer >= 0", func(c *Config) *int { return &c.Dials.ExternalErrorMinSamples }, true),
		ei("external_breaker_cooldown_seconds", "TM_EXTERNAL_BREAKER_COOLDOWN_SECONDS", "How long the vendor breaker stays open before a probe call.", "integer >= 0", func(c *Config) *int { return &c.Dials.ExternalBreakerCooldownSeconds }, true),
		ei("external_daily_spend_cap", "TM_EXTERNAL_DAILY_SPEND_CAP", "The hard daily vendor credit cap; 0 means no vendor calls are allowed.", "integer >= 0", func(c *Config) *int { return &c.Dials.ExternalDailySpendCap }, true),
		ei("historical_bounce_ttl_days", "TM_HISTORICAL_BOUNCE_TTL_DAYS", "Days a confirmed mailbox_not_found stays authoritative.", "integer >= 0", func(c *Config) *int { return &c.Dials.HistoricalBounceTTLDays }, true),
		ei("historical_bounce_min_n", "TM_HISTORICAL_BOUNCE_MIN_N", "Independent invalid outcomes needed before the historical-bounce gate fires.", "integer >= 0", func(c *Config) *int { return &c.Dials.HistoricalBounceMinN }, true),
		ei("historical_bounce_penalty", "TM_HISTORICAL_BOUNCE_PENALTY", "Confidence penalty after the historical-bounce TTL.", "integer >= 0", func(c *Config) *int { return &c.Dials.HistoricalBouncePenalty }, true),
		ei("recal_min_bucket_samples", "TM_RECAL_MIN_BUCKET_SAMPLES", "Recalibration: samples a bucket needs.", "integer > 0", func(c *Config) *int { return &c.Dials.RecalMinBucketSamples }, false),
		ei("recal_max_step", "TM_RECAL_MAX_STEP", "Recalibration: largest confidence step per cycle.", "integer > 0", func(c *Config) *int { return &c.Dials.RecalMaxStep }, false),
		ei("recal_up_step_pct", "TM_RECAL_UP_STEP_PCT", "Recalibration: how much of max step an upward move may take, in percent.", "integer 1..100", func(c *Config) *int { return &c.Dials.RecalUpStepPct }, false),
		ei("recal_brake_window_cycles", "TM_RECAL_BRAKE_WINDOW_CYCLES", "Recalibration: cycles in the cascade-brake window.", "integer >= 1", func(c *Config) *int { return &c.Dials.RecalBrakeWindowCycles }, false),
		ei("recal_brake_bucket_pct", "TM_RECAL_BRAKE_BUCKET_PCT", "Recalibration: percent of touched buckets at max step that holds the pass.", "integer 1..99", func(c *Config) *int { return &c.Dials.RecalBrakeBucketPct }, false),
		ei("recal_brake_min_buckets", "TM_RECAL_BRAKE_MIN_BUCKETS", "Recalibration: buckets needed before the brake may trip.", "integer > 0", func(c *Config) *int { return &c.Dials.RecalBrakeMinBuckets }, false),
		ei("recal_cadence_seconds", "TM_RECAL_CADENCE_SECONDS", "Recalibration: how often the pass would run.", "integer >= 0", func(c *Config) *int { return &c.Dials.RecalCadenceSeconds }, true),
		ei("raw_partition_months_ahead", "TM_RAW_PARTITION_MONTHS_AHEAD", "Future months of verification_raw partitions kept created (1..120).", "integer 1..120", func(c *Config) *int { return &c.Dials.RawPartitionMonthsAhead }, false),
		ei("raw_partition_maintain_interval_seconds", "TM_RAW_PARTITION_MAINTAIN_INTERVAL_SECONDS", "How often the partition maintenance loop re-checks.", "integer > 0", func(c *Config) *int { return &c.Dials.RawPartitionMaintainIntervalSeconds }, false),
	)
	// Restart-only reasons for the ones the helper above made reloadable by default.
	restart := map[string]string{
		"historical_bounce_ttl_days": reasonFlywheel, "historical_bounce_min_n": reasonFlywheel, "historical_bounce_penalty": reasonFlywheel,
		"recal_min_bucket_samples": reasonRecal, "recal_max_step": reasonRecal, "recal_up_step_pct": reasonRecal, "recal_brake_window_cycles": reasonRecal,
		"recal_brake_bucket_pct": reasonRecal, "recal_brake_min_buckets": reasonRecal, "recal_cadence_seconds": reasonRecal,
		"raw_partition_months_ahead": reasonPartn, "raw_partition_maintain_interval_seconds": reasonPartn,
	}
	for i := range specs {
		if why, ok := restart[specs[i].Key]; ok {
			specs[i] = restartOnly(specs[i], why)
		}
	}

	// -- bulk size and the external ceilings (optional dials: unset means not enforced) ------------------------------------------------------------------------
	specs = append(specs,
		optDial("queue_bulk_max_addresses", "TM_QUEUE_BULK_MAX_ADDRESSES", "Most rows one bulk submission may carry; unset uses the built-in cap.", "integer > 0", true, "",
			func(c *Config) *Dial { return &c.Dials.QueueBulkMaxAddresses }, 1, " (must be > 0)"),
		optDial("external_daily_cap", "TM_EXTERNAL_DAILY_CAP", "Vendor cost units per day; unset means not enforced.", "integer > 0", true, "",
			func(c *Config) *Dial { return &c.Dials.ExternalDailyCap }, 1, " (must be > 0)"),
		optDial("external_monthly_cap", "TM_EXTERNAL_MONTHLY_CAP", "Vendor cost units per month; unset means not enforced.", "integer > 0", true, "",
			func(c *Config) *Dial { return &c.Dials.ExternalMonthlyCap }, 1, " (must be > 0)"),
		optDial("external_per_job_cap", "TM_EXTERNAL_PER_JOB_CAP", "Vendor cost units per bulk job; unset means not enforced.", "integer > 0", true, "",
			func(c *Config) *Dial { return &c.Dials.ExternalPerJobCap }, 1, " (must be > 0)"),
		optDial("external_rate_ceiling", "TM_EXTERNAL_RATE_CEILING", "Vendor calls per minute; unset means not enforced.", "integer > 0", true, "",
			func(c *Config) *Dial { return &c.Dials.ExternalRateCeiling }, 1, " (must be > 0)"),
	)

	// -- the vendor adapter and the legal gate (restart-only) -------------------------------------------------------------------------------------------------
	specs = append(specs,
		flag("external_dpa_confirmed", "TM_EXTERNAL_DPA_CONFIRMED", "Asserts the vendor data-processing checklist passed. The vendor layer never runs without it.", false,
			"A legal enablement gate (the data-processing agreement): enabling it is a deployment act, never a live toggle.", func(c *Config) *bool { return &c.ExternalDPAConfirmed }),
		DialSpec{
			Key: "external_zerobounce_timeout_ms", Env: "TM_EXTERNAL_ZEROBOUNCE_TIMEOUT_MS", Kind: KindInteger, Description: "Per-call timeout of the vendor adapter.", Constraint: "integer 3000..60000",
			RestartReason: reasonVendor,
			parse: func(c *Config, raw string) error {
				n, err := strconv.Atoi(raw)
				if err != nil || n < ZeroBounceTimeoutMinMS || n > ZeroBounceTimeoutMaxMS {
					return fmt.Errorf("config: invalid TM_EXTERNAL_ZEROBOUNCE_TIMEOUT_MS (must be an integer in %d..%d)", ZeroBounceTimeoutMinMS, ZeroBounceTimeoutMaxMS)
				}
				c.Dials.ExternalZeroBounceTimeoutMS = n
				return nil
			},
			value: func(c Config) any { return c.Dials.ExternalZeroBounceTimeoutMS },
		},
		str("external_zerobounce_key_env", "TM_EXTERNAL_ZEROBOUNCE_KEY_ENV", "The NAME of the environment variable that holds the vendor key (never the key).", reasonVendor, func(c *Config) *string { return &c.ExternalZeroBounceKeyEnv }),
		str("external_zerobounce_base_url", "TM_EXTERNAL_ZEROBOUNCE_BASE_URL", "Vendor API base address (https; http only for a loopback fixture in development or test).", reasonVendor, func(c *Config) *string { return &c.ExternalZeroBounceBaseURL }),
		flag("flywheel_gate_enabled", "TM_FLYWHEEL_GATE_ENABLED", "Turns on the historical-bounce gate on the verdict path.", false, reasonFlywheel, func(c *Config) *bool { return &c.FlywheelGateEnabled }),
		flag("flywheel_calibration_enabled", "TM_FLYWHEEL_CALIBRATION_ENABLED", "Turns on the calibrated-confidence read on the verdict path.", false, reasonFlywheel, func(c *Config) *bool { return &c.FlywheelCalibrationEnabled }),
	)

	// -- the cancel sweep (ADR-0025, owned by the cancel chunk): its own block in Load reads it, so the entry has no parser here; it is restart-only, so no override needs one --
	specs = append(specs, DialSpec{
		Key: "cancel_sweep_budget_ms", Env: "TM_CANCEL_SWEEP_BUDGET_MS", Kind: KindInteger, Description: "Time budget of one cancel sweep call and of one maintenance pass, in milliseconds.",
		Constraint: "integer 100..30000", RestartReason: "Read once at start and handed to the cancel sweep (ADR-0025); not routed through the live snapshot.",
		value: func(c Config) any { return c.Dials.CancelSweepBudgetMS },
	})

	// -- the operator API's own dials ---------------------------------------------------------------------------------------------------------------------------
	ceiling := intDial("warmup_cap_ceiling", "TM_WARMUP_CAP_CEILING", "The module's hard limit on a node's warm-up cap through the operator API.", "integer 1..1000000", false,
		"The guard rail of the operator API itself: the API cannot move the limit it is held to.", func(c *Config) *int { return &c.Dials.WarmupCapCeiling }, false)
	rate := intDial("operator_rate_per_minute", "TM_OPERATOR_RATE_PER_MINUTE", "Authenticated requests per minute the operator API accepts.", "integer 1..6000", true, "",
		func(c *Config) *int { return &c.Dials.OperatorRatePerMinute }, false)
	specs = append(specs, ceiling, rate)

	// -- credentials (listed, never read here, never shown) -----------------------------------------------------------------------------------------------------
	specs = append(specs,
		secretDial("pepper", "TM_PEPPER", "The Door 3 email-hash pepper."),
		secretDial("supabase_key", "TM_SUPABASE_KEY", "The service-role key of the database service."),
		secretDial("frontdoor_token", "TM_FRONTDOOR_TOKEN", "The legacy front-door bearer for the synchronous verify route."),
		secretDial("node_tokens", "TM_NODE_TOKENS", "The control plane's bearer tokens for the verifier nodes."),
		secretDial("vendor_keys", "TM_VENDOR_KEYS", "Legacy vendor keys (no longer read; listed so it is never logged)."),
		secretDial("queue_addr_key", "TM_QUEUE_ADDR_KEY", "The at-rest key of the work-item address column."),
		secretDial("queue_addr_key_prev", "TM_QUEUE_ADDR_KEY_PREV", "The previous at-rest key during a rotation."),
		secretDial("external_zerobounce_api_key", "ZEROBOUNCE_API_KEY", "The vendor API key, read from the variable external_zerobounce_key_env names."),
		secretDial("operator_key_hashes", "TM_OPERATOR_KEY_HASHES", "SHA-256 hashes of the operator keys of this API."),
	)

	// Stated restart reasons for the secrets other than the generic one.
	for i := range specs {
		switch specs[i].Key {
		case "operator_key_hashes":
			specs[i].RestartReason = "The operator credentials' hashes: an API must not be able to change who may call it."
		case "pepper", "queue_addr_key", "queue_addr_key_prev":
			specs[i].RestartReason = "Key material: never shown and never changed through an API."
		}
	}

	// A reloadable dial whose Validate bound depends on nothing else states that bound as its own rule, so an override outside it is `out_of_range`. Whatever Validate still
	// refuses after every rule has passed is therefore a relation between dials, which the API reports as an ordering violation.
	for i := range specs {
		switch specs[i].Key {
		case "queue_error_max_attempts":
			specs[i].rule = func(_, cand Config) *RuleError {
				if v := cand.Dials.QueueErrorMaxAttempts; v < 1 || v > 50 {
					return &RuleError{Issue: "out_of_range"}
				}
				return nil
			}
		case "operator_rate_per_minute":
			specs[i].rule = func(_, cand Config) *RuleError {
				if v := cand.Dials.OperatorRatePerMinute; v < 1 || v > MaxOperatorRatePerMinute {
					return &RuleError{Issue: "out_of_range"}
				}
				return nil
			}
		}
	}

	// Every reloadable dial is non-secret by construction; every restart-only dial carries a reason. Checked at start so a bad entry is a panic in a test, not a silent API.
	for _, s := range specs {
		if s.Reloadable && (s.Secret || s.parse == nil) {
			panic("config: reloadable dial " + s.Key + " must be non-secret and parseable")
		}
		if !s.Reloadable && s.RestartReason == "" {
			panic("config: restart-only dial " + s.Key + " has no reason")
		}
	}
	return specs
}

// AllDials returns every dial, sorted by key. The slice is a copy; the entries are read-only values.
func AllDials() []DialSpec {
	out := make([]DialSpec, len(registry))
	copy(out, registry)
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// LookupDial finds a dial by its API key.
func LookupDial(key string) (DialSpec, bool) {
	for _, s := range registry {
		if s.Key == key {
			return s, true
		}
	}
	return DialSpec{}, false
}

// WarmupCeiling is the hard limit on a warm-up cap set through the operator API (TM_WARMUP_CAP_CEILING; 5000 when unset).
func (c Config) WarmupCeiling() int {
	if c.Dials.WarmupCapCeiling <= 0 {
		return DefaultWarmupCapCeiling
	}
	return c.Dials.WarmupCapCeiling
}

// OperatorRate is the live rate limit of the operator API, in authenticated requests per minute (TM_OPERATOR_RATE_PER_MINUTE; 120 when unset).
func (c Config) OperatorRate() int {
	if c.Dials.OperatorRatePerMinute <= 0 {
		return DefaultOperatorRatePerMinute
	}
	return c.Dials.OperatorRatePerMinute
}

// The defaults of the two dials this API added.
const (
	DefaultWarmupCapCeiling      = 5000
	DefaultOperatorRatePerMinute = 120
	MaxOperatorRatePerMinute     = 6000
	MaxWarmupCapCeiling          = 1_000_000
)
