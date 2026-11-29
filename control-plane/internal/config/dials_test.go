package config

// dials_test.go — the registry of dials (dials.go) and the live holder (live.go) of ADR-0026.
//
// WHAT IS PROVED. (1) The environment read and an override use ONE parser: for every reloadable dial the same text, fed through Load and through Live.Apply, lands on the same value,
// and the same refusals refuse. (2) An override is applied atomically, whole or not at all, and a refusal changes nothing (each refusal test is paired with the same call that
// succeeds). (3) A reader sees one complete snapshot or the other, never a mixture, while a writer swaps them. (4) The registry cannot drift from the code: every environment
// variable the code reads is in it, and its reloadable flag is what the document says (that half is in internal/operator, which owns the document).
//
// NOT PROVED HERE. That each reloadable dial's CONSUMER reads it through Live at the point of use: that is each consumer package's own test (the ledger in TestLiveConsumers_Ledger names them).

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
)

// sampleFor gives, for each kind of reloadable dial, a value that is valid and different from the default, as the text the environment would carry and as the JSON an override carries.
func sampleFor(t *testing.T, spec DialSpec) (env string, js json.RawMessage) {
	t.Helper()
	switch spec.Kind {
	case KindInteger:
		n := "7"
		switch spec.Key {
		case "warmup_daily_cap":
			n = "321"
		case "canary_warmup_cap":
			n = "77" // stays above canary_min_samples
		case "queue_backoff_cap_seconds":
			n = "5000"
		}
		return n, json.RawMessage(n)
	case KindString:
		switch spec.Key {
		case "frontdoor_mode":
			return "accept_and_defer", json.RawMessage(`"accept_and_defer"`)
		case "fallback_mode":
			return "enabled", json.RawMessage(`"enabled"`)
		}
	}
	t.Fatalf("no sample for %s (%s): add one", spec.Key, spec.Kind)
	return "", nil
}

func loadWith(t *testing.T, env map[string]string) Config {
	t.Helper()
	c, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(%v): %v", env, err)
	}
	return c
}

// TestRegistry_EnvironmentAndOverrideUseOneParser: for every reloadable dial the value read from the environment and the value of an override of the same text are identical, and a
// value the environment refuses is refused as an override. That is the property "validated with the same parser the env read uses", asserted for all of them at once.
func TestRegistry_EnvironmentAndOverrideUseOneParser(t *testing.T) {
	n := 0
	for _, spec := range AllDials() {
		if !spec.Reloadable {
			continue
		}
		n++
		envText, js := sampleFor(t, spec)
		viaEnv := loadWith(t, map[string]string{spec.Env: envText})

		boot := Defaults()
		if spec.Key == "fallback_mode" {
			boot.KillSwitch.Fallback = FallbackEnabled // the vendor rung can be set to enabled live only by a process that started with it enabled
		}
		live := NewLive(boot)
		if verr := live.Apply(map[string]json.RawMessage{spec.Key: js}, spec.Key); verr != nil {
			t.Fatalf("%s: override %s refused: %v", spec.Key, js, verr)
		}
		viaOverride := live.Get()
		if a, b := spec.ValueOf(viaEnv), spec.ValueOf(viaOverride); a != b {
			t.Errorf("%s: the environment gave %v and an override of the same text gave %v: two parsers", spec.Key, a, b)
		}
		if got := spec.ValueOf(viaOverride); got == spec.ValueOf(Defaults()) {
			t.Errorf("%s: the sample equals the default, so this test would pass for a parser that ignores its input", spec.Key)
		}
	}
	if n < 20 {
		t.Fatalf("only %d reloadable dials found: the registry is nearly empty or the flag is lost", n)
	}

	// The refusals agree too: text the environment rejects is rejected as an override (and the paired control above accepted the same dial with a good value).
	for _, bad := range []struct{ key, env, js string }{
		{"queue_drain_batch_size", "0", `0`}, {"queue_drain_batch_size", "-3", `-3`}, {"queue_backoff_jitter_pct", "-1", `-1`},
		{"external_daily_cap", "0", `0`}, {"queue_bulk_max_addresses", "0", `0`}, {"audit_max_age_seconds", "0", `0`},
		{"frontdoor_mode", "paused", `"paused"`}, {"fallback_mode", "maybe", `"maybe"`},
	} {
		spec, _ := LookupDial(bad.key)
		if _, err := Load(func(k string) string {
			if k == spec.Env {
				return bad.env
			}
			return ""
		}); err == nil {
			t.Errorf("%s=%q: the environment accepted it (the premise of this case)", bad.key, bad.env)
		}
		live := NewLive(Defaults())
		if verr := live.Apply(map[string]json.RawMessage{bad.key: json.RawMessage(bad.js)}, bad.key); verr == nil {
			t.Errorf("%s=%s: the environment refuses it but the override was accepted", bad.key, bad.js)
		}
	}
}

// TestRegistry_Shape: keys are unique and well formed, an environment variable is listed once, a reloadable dial is never a secret and always parseable, and every dial that cannot
// change says why (the API shows that sentence).
func TestRegistry_Shape(t *testing.T) {
	keyRe := regexp.MustCompile(`^[a-z][a-z0-9_]{0,99}$`)
	seenKey, seenEnv := map[string]bool{}, map[string]bool{}
	for _, d := range AllDials() {
		if !keyRe.MatchString(d.Key) {
			t.Errorf("key %q is not a valid dial key", d.Key)
		}
		if seenKey[d.Key] {
			t.Errorf("key %s listed twice", d.Key)
		}
		seenKey[d.Key] = true
		if seenEnv[d.Env] {
			t.Errorf("environment variable %s listed twice", d.Env)
		}
		seenEnv[d.Env] = true
		if d.Description == "" {
			t.Errorf("%s has no description", d.Key)
		}
		if d.Reloadable && (d.Secret || !d.Readable()) {
			t.Errorf("%s is reloadable but secret or unparseable", d.Key)
		}
		if !d.Reloadable && d.RestartReason == "" {
			t.Errorf("%s is restart-only and says nothing about why", d.Key)
		}
		if d.Secret {
			if d.ValueOf(Defaults()) != nil {
				t.Errorf("%s is a secret and renders a value", d.Key)
			}
		}
		// No reloadable key may look like a credential: an override's before/after is audited in the clear.
		if d.Reloadable && regexp.MustCompile(`token|secret|password|pepper|dsn|_url$|hash|_key$`).MatchString(d.Key) {
			t.Errorf("%s is reloadable and its name looks like a credential", d.Key)
		}
	}
}

// TestRegistry_CoversEveryEnvironmentVariableTheCodeReads is the drift gate: an environment variable that config.go reads with getenv, that the secrets package names, or that is
// the vendor key variable must be a registry entry (or a TM_NODE_ family member). A dial added in code and forgotten here would be one the console could neither list nor say
// anything about.
func TestRegistry_CoversEveryEnvironmentVariableTheCodeReads(t *testing.T) {
	listed := map[string]bool{}
	for _, d := range AllDials() {
		listed[d.Env] = true
	}
	read := map[string]string{}
	scan := func(path string, re *regexp.Regexp) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		src := stripComments(string(b))
		ms := re.FindAllStringSubmatch(src, -1)
		if len(ms) == 0 {
			t.Fatalf("%s: found no environment variable at all: the scan is broken", path)
		}
		for _, m := range ms {
			read[m[1]] = path
		}
	}
	scan("config.go", regexp.MustCompile(`getenv\("([A-Z0-9_]+)"\)`))
	scan("../secrets/secrets.go", regexp.MustCompile(`=\s*"((?:TM_)[A-Z0-9_]+)"`))
	read[DefaultZeroBounceKeyEnv] = "config.go (the vendor key variable)"

	var missing []string
	for env, where := range read {
		if listed[env] || strings.HasPrefix(env, "TM_NODE_") {
			continue
		}
		missing = append(missing, env+" ("+where+")")
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("environment variables the code reads that are not in the dial registry (dials.go): %s", strings.Join(missing, ", "))
	}
}

// stripComments removes // comments (the scan must not be satisfied by prose, the project's recurring defect).
func stripComments(src string) string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		if i := strings.Index(line, "//"); i >= 0 && !strings.Contains(line[:i], `"`) {
			line = line[:i]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestLive_ApplyClearAndRefusals walks one dial through set, read, clear and the refusals, each refusal beside the call that succeeds.
func TestLive_ApplyClearAndRefusals(t *testing.T) {
	live := NewLive(Defaults())
	if got := live.Get().Dials.QueueDrainBatchSize; got != 10 {
		t.Fatalf("default batch = %d, want 10", got)
	}
	// Set: the next Get sees it.
	if verr := live.Apply(map[string]json.RawMessage{"queue_drain_batch_size": json.RawMessage(`25`)}, "queue_drain_batch_size"); verr != nil {
		t.Fatalf("apply: %v", verr)
	}
	if got := live.Get().Dials.QueueDrainBatchSize; got != 25 {
		t.Fatalf("after the override batch = %d, want 25", got)
	}
	if ov := live.Overrides(); string(ov["queue_drain_batch_size"]) != "25" {
		t.Fatalf("overrides = %v", ov)
	}
	// The boot configuration is untouched (what clearing returns to).
	if live.Boot().Dials.QueueDrainBatchSize != 10 {
		t.Fatal("Boot() moved")
	}

	// Refusals leave the snapshot exactly as it was.
	before := live.Get()
	for name, over := range map[string]map[string]json.RawMessage{
		"restart-only dial":     {"queue_lease_margin_seconds": json.RawMessage(`30`)},
		"secret":                {"pepper": json.RawMessage(`"x"`)},
		"unknown key":           {"no_such_dial": json.RawMessage(`1`)},
		"wrong type":            {"queue_drain_batch_size": json.RawMessage(`"ten"`)},
		"a fraction":            {"queue_drain_batch_size": json.RawMessage(`2.5`)},
		"null":                  {"queue_drain_batch_size": json.RawMessage(`null`)},
		"out of range":          {"queue_drain_batch_size": json.RawMessage(`0`)},
		"two values":            {"queue_drain_batch_size": json.RawMessage(`1 2`)},
		"unknown enum word":     {"frontdoor_mode": json.RawMessage(`"paused"`)},
		"a good one beside bad": {"queue_drain_batch_size": json.RawMessage(`40`), "queue_lease_margin_seconds": json.RawMessage(`30`)},
	} {
		if verr := live.Apply(over, ""); verr == nil {
			t.Errorf("%s: accepted", name)
		}
		if live.Get().Dials != before.Dials || live.Get().KillSwitch != before.KillSwitch {
			t.Errorf("%s: a refused override changed the snapshot", name)
		}
	}
	// The restart-only refusals say so (the API answers restart_required for them).
	if verr := live.Apply(map[string]json.RawMessage{"queue_lease_margin_seconds": json.RawMessage(`30`)}, "queue_lease_margin_seconds"); verr == nil || !verr.Restart || verr.Issue != "forbidden_value" {
		t.Errorf("restart-only dial: got %+v, want a Restart refusal", verr)
	}
	// Clearing = applying the set without the key: the environment value is back.
	if verr := live.Apply(map[string]json.RawMessage{}, ""); verr != nil {
		t.Fatal(verr)
	}
	if got := live.Get().Dials.QueueDrainBatchSize; got != 10 {
		t.Fatalf("after clear batch = %d, want the environment's 10", got)
	}
}

// TestLive_OrderingIsRefusedAndNamed: a value that is fine alone but breaks a relation between dials is refused as ordering (the API's config_ordering_violation); the same dial with a
// value that keeps the relation is accepted (the paired control).
func TestLive_OrderingIsRefusedAndNamed(t *testing.T) {
	live := NewLive(Defaults()) // canary_min_samples is 10 and restart-only
	if verr := live.Apply(map[string]json.RawMessage{"canary_warmup_cap": json.RawMessage(`10`)}, "canary_warmup_cap"); verr != nil {
		t.Fatalf("control: a cap equal to the minimum samples must be accepted: %v", verr)
	}
	verr := live.Apply(map[string]json.RawMessage{"canary_warmup_cap": json.RawMessage(`5`)}, "canary_warmup_cap")
	if verr == nil || verr.Issue != "ordering" || verr.Key != "canary_warmup_cap" {
		t.Fatalf("a canary cap below canary_min_samples: got %+v, want an ordering refusal naming canary_warmup_cap", verr)
	}
	if got := live.Get().Dials.CanaryWarmupCap; got != 10 {
		t.Fatalf("the refused override changed the cap to %d", got)
	}
}

// TestLive_FallbackRaisesOnlyWhatStartedEnabled: off is always allowed; enabled is allowed live only if the process started with the rung on (the vendor stage exists only then).
func TestLive_FallbackRaisesOnlyWhatStartedEnabled(t *testing.T) {
	off := NewLive(Defaults())
	if verr := off.Apply(map[string]json.RawMessage{"fallback_mode": json.RawMessage(`"off"`)}, "fallback_mode"); verr != nil {
		t.Fatalf("off must always be accepted: %v", verr)
	}
	verr := off.Apply(map[string]json.RawMessage{"fallback_mode": json.RawMessage(`"enabled"`)}, "fallback_mode")
	if verr == nil || !verr.Restart {
		t.Fatalf("raising the rung on a process that started with it off must be a restart refusal, got %+v", verr)
	}
	started := Defaults()
	started.KillSwitch.Fallback = FallbackEnabled
	on := NewLive(started)
	if verr := on.Apply(map[string]json.RawMessage{"fallback_mode": json.RawMessage(`"off"`)}, "fallback_mode"); verr != nil {
		t.Fatalf("the panic direction: %v", verr)
	}
	if on.Get().KillSwitch.Fallback != FallbackOff {
		t.Fatal("off did not take effect")
	}
	if verr := on.Apply(map[string]json.RawMessage{}, ""); verr != nil || on.Get().KillSwitch.Fallback != FallbackEnabled {
		t.Fatalf("clearing must return to the started value (enabled): %+v %v", verr, on.Get().KillSwitch.Fallback)
	}
	if verr := on.Apply(map[string]json.RawMessage{"fallback_mode": json.RawMessage(`"enabled"`)}, "fallback_mode"); verr != nil {
		t.Fatalf("enabled on a process that started enabled: %v", verr)
	}
}

// TestLive_WarmupCapGuard: the API moves the global warm-up cap only inside 1..ceiling; the environment may still say 0 (a mature node).
func TestLive_WarmupCapGuard(t *testing.T) {
	if c := loadWith(t, map[string]string{"TM_WARMUP_DAILY_CAP": "0"}); c.Dials.WarmupDailyCap != 0 {
		t.Fatal("the environment must still accept 0 (warm-up not enforced)")
	}
	live := NewLive(Defaults())
	ceiling := live.Boot().WarmupCeiling()
	if ceiling != DefaultWarmupCapCeiling {
		t.Fatalf("default ceiling = %d, want %d", ceiling, DefaultWarmupCapCeiling)
	}
	for _, v := range []string{"0", "-1"} {
		if verr := live.Apply(map[string]json.RawMessage{"warmup_daily_cap": json.RawMessage(v)}, "warmup_daily_cap"); verr == nil {
			t.Errorf("warmup_daily_cap=%s accepted through the API", v)
		}
	}
	if verr := live.Apply(map[string]json.RawMessage{"warmup_daily_cap": json.RawMessage(`5001`)}, "warmup_daily_cap"); verr == nil || verr.Issue != "out_of_range" {
		t.Errorf("above the ceiling: %+v", verr)
	}
	if verr := live.Apply(map[string]json.RawMessage{"warmup_daily_cap": json.RawMessage(`5000`)}, "warmup_daily_cap"); verr != nil {
		t.Errorf("control: exactly the ceiling must be accepted: %v", verr)
	}
	// The ceiling is itself restart-only: the API cannot move the limit it is held to.
	if verr := live.Apply(map[string]json.RawMessage{"warmup_cap_ceiling": json.RawMessage(`9999`)}, "warmup_cap_ceiling"); verr == nil || !verr.Restart {
		t.Errorf("the ceiling must be restart-only, got %+v", verr)
	}
}

// TestLive_ReloadSkipsWhatIsNoLongerValid: a stored override that does not validate any more is skipped (never a failed start), the rest is applied.
func TestLive_ReloadSkipsWhatIsNoLongerValid(t *testing.T) {
	live := NewLive(Defaults())
	skipped, err := live.Reload(func() (map[string]json.RawMessage, error) {
		return map[string]json.RawMessage{
			"queue_drain_batch_size":     json.RawMessage(`33`),
			"queue_lease_margin_seconds": json.RawMessage(`30`),  // stopped being reloadable
			"gone_dial":                  json.RawMessage(`1`),   // no such dial
			"queue_max_attempts":         json.RawMessage(`"x"`), // wrong type
		}, nil
	})
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	sort.Strings(skipped)
	if strings.Join(skipped, ",") != "gone_dial,queue_lease_margin_seconds,queue_max_attempts" {
		t.Fatalf("skipped = %v", skipped)
	}
	if got := live.Get().Dials.QueueDrainBatchSize; got != 33 {
		t.Fatalf("the valid override was not applied: %d", got)
	}
}

// TestLive_ReaderNeverSeesAMixedSnapshot: a writer swaps between two complete override sets that each keep queue_backoff_base <= queue_backoff_cap, but whose two dials move in
// opposite directions between the sets; readers must always find base <= cap. A holder that updated the two fields one after the other would be caught here. The contention is
// proved, not hoped for: both states must have been observed many times.
func TestLive_ReaderNeverSeesAMixedSnapshot(t *testing.T) {
	live := NewLive(Defaults())
	a := map[string]json.RawMessage{"queue_backoff_base_seconds": json.RawMessage(`1`), "queue_backoff_cap_seconds": json.RawMessage(`10`)}
	b := map[string]json.RawMessage{"queue_backoff_base_seconds": json.RawMessage(`500`), "queue_backoff_cap_seconds": json.RawMessage(`900`)}
	if verr := live.Apply(a, ""); verr != nil {
		t.Fatal(verr)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var mu sync.Mutex
	seenA, seenB, torn := 0, 0, 0
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				d := live.Get().Dials
				mu.Lock()
				switch {
				case d.QueueBackoffBaseSeconds == 1 && d.QueueBackoffCapSeconds == 10:
					seenA++
				case d.QueueBackoffBaseSeconds == 500 && d.QueueBackoffCapSeconds == 900:
					seenB++
				default:
					torn++
				}
				mu.Unlock()
			}
		}()
	}
	for i := 0; i < 4000; i++ {
		set := a
		if i%2 == 1 {
			set = b
		}
		if verr := live.Apply(set, ""); verr != nil {
			t.Fatal(verr)
		}
	}
	close(stop)
	wg.Wait()
	if torn != 0 {
		t.Fatalf("%d reads saw a mixture of the two snapshots", torn)
	}
	if seenA < 10 || seenB < 10 {
		t.Fatalf("the readers saw state A %d times and state B %d times: no contention was demonstrated, so this test proves nothing", seenA, seenB)
	}
}
