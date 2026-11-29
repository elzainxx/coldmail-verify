package config

// live.go is the ONE accessor of the dials that can change while the process runs (ADR-0026). A Live holds the configuration read at start (the environment on top of the
// built-in defaults) and the operator's overrides on top of it, and publishes the result as an immutable snapshot through an atomic pointer. Get() is the only way a consumer
// reads a reloadable dial: it takes the snapshot at the point of use (per request, per tick, per call) and drops it, so a change is seen by the very next use and no code path
// holds a copy that could go stale. A swap replaces the whole snapshot, so a reader never sees half of a change.
//
// What an override may be is decided here and nowhere else: only a dial the registry marks reloadable, with a value the dial's own parser accepts (the same parser the environment
// read used), that leaves the whole configuration valid as Validate judges it, and that passes the dial's own live rule. A refusal never changes the snapshot.

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
)

// Live is the holder of the effective configuration. The zero value is not usable; build one with NewLive. It is safe for concurrent use.
type Live struct {
	boot Config
	mu   sync.Mutex // serialises Apply and Reload (readers never take it)
	cur  atomic.Pointer[liveSnapshot]
}

type liveSnapshot struct {
	cfg       Config
	overrides map[string]json.RawMessage
}

// NewLive builds a holder whose snapshot is boot with no override.
func NewLive(boot Config) *Live {
	l := &Live{boot: boot}
	l.cur.Store(&liveSnapshot{cfg: boot, overrides: map[string]json.RawMessage{}})
	return l
}

// Get returns the effective configuration: the snapshot in force right now. The Config is a copy (its Nodes slice is shared and read-only by convention).
func (l *Live) Get() Config { return l.cur.Load().cfg }

// Boot returns the configuration read at start, with no override: what clearing every override returns to.
func (l *Live) Boot() Config { return l.boot }

// Overrides returns a copy of the overrides in force (canonical JSON values by dial key).
func (l *Live) Overrides() map[string]json.RawMessage {
	src := l.cur.Load().overrides
	out := make(map[string]json.RawMessage, len(src))
	for k, v := range src {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

// ValueError is a refused override. It names the dial and a closed issue word and never carries the value.
type ValueError struct {
	Key string
	// Issue is one of: not_found (no such dial), forbidden_value (not reloadable, or not in that direction), malformed (the wrong JSON type), out_of_range (the dial's own parser or rule
	// refuses the value), ordering (the value is fine alone but the resulting configuration would not start).
	Issue string
	// Restart is true when the refusal is "this needs a restart" (a restart-only dial, or a value only a restart can reach).
	Restart bool
}

func (e *ValueError) Error() string { return "config: override of " + e.Key + " refused: " + e.Issue }

// CanonicalValue checks that raw is a JSON value of the type the dial takes (an integer for an integer dial, a string, a boolean) and returns its canonical JSON text. It does not apply
// the dial's range: that is the parser's, reached through Candidate. `null` is not a value (an override is cleared, never set to nothing).
func CanonicalValue(spec DialSpec, raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errors.New("not JSON")
	}
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("more than one JSON value")
	}
	switch spec.Kind {
	case KindInteger:
		n, ok := v.(json.Number)
		if !ok {
			return nil, errors.New("not a number")
		}
		i, err := strconv.ParseInt(n.String(), 10, 64)
		if err != nil {
			return nil, errors.New("not an integer")
		}
		return json.RawMessage(strconv.FormatInt(i, 10)), nil
	case KindString:
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("not a string")
		}
		b, _ := json.Marshal(s)
		return b, nil
	case KindBoolean:
		b, ok := v.(bool)
		if !ok {
			return nil, errors.New("not a boolean")
		}
		return json.RawMessage(strconv.FormatBool(b)), nil
	}
	return nil, errors.New("unsupported dial type")
}

// textOf renders a canonical value as the text the environment would carry (the form the dial's parser takes).
func textOf(spec DialSpec, canon json.RawMessage) string {
	if spec.Kind == KindString {
		var s string
		_ = json.Unmarshal(canon, &s)
		return s
	}
	return string(canon) // an integer's digits, or true / false
}

// apply puts one override on cand with the dial's own parser and live rule. It returns the refusal, or nil.
func (l *Live) apply(cand *Config, key string, raw json.RawMessage) *ValueError {
	spec, ok := LookupDial(key)
	if !ok {
		return &ValueError{Key: key, Issue: "not_found"}
	}
	if !spec.Reloadable {
		return &ValueError{Key: key, Issue: "forbidden_value", Restart: true}
	}
	canon, err := CanonicalValue(spec, raw)
	if err != nil {
		return &ValueError{Key: key, Issue: "malformed"}
	}
	text := textOf(spec, canon)
	if len(spec.Allowed) > 0 {
		found := false
		for _, a := range spec.Allowed {
			if a == text {
				found = true
			}
		}
		if !found {
			return &ValueError{Key: key, Issue: "out_of_range"}
		}
	}
	if err := spec.Parse(cand, text); err != nil {
		return &ValueError{Key: key, Issue: "out_of_range"}
	}
	if re := spec.Rule(l.boot, *cand); re != nil {
		return &ValueError{Key: key, Issue: re.Issue, Restart: re.Restart}
	}
	return nil
}

// Candidate computes the configuration that Apply would install for the overrides, without installing it. focus is the key being changed (the one a validation failure is
// attributed to); it may be empty. Every override is applied in key order on top of the start configuration, each with its dial's own parser, and the result must pass Validate.
func (l *Live) Candidate(over map[string]json.RawMessage, focus string) (Config, *ValueError) {
	cand := l.boot
	keys := make([]string, 0, len(over))
	for k := range over {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if verr := l.apply(&cand, k, over[k]); verr != nil {
			return Config{}, verr
		}
	}
	if err := cand.Validate(); err != nil {
		if focus == "" {
			focus = firstKey(keys)
		}
		// Every dial's own bound was checked above (its parser and its rule), so what Validate still refuses is a relation between dials: an ordering problem.
		return Config{}, &ValueError{Key: focus, Issue: "ordering"}
	}
	return cand, nil
}

func firstKey(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

// Apply installs the overrides atomically: the snapshot is replaced only if Candidate accepts them all. A refusal changes nothing.
func (l *Live) Apply(over map[string]json.RawMessage, focus string) *ValueError {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.applyLocked(over, focus)
}

func (l *Live) applyLocked(over map[string]json.RawMessage, focus string) *ValueError {
	cand, verr := l.Candidate(over, focus)
	if verr != nil {
		return verr
	}
	canon := make(map[string]json.RawMessage, len(over))
	for k, v := range over {
		spec, _ := LookupDial(k)
		c, _ := CanonicalValue(spec, v) // Candidate has already accepted it
		canon[k] = c
	}
	l.cur.Store(&liveSnapshot{cfg: cand, overrides: canon})
	return nil
}

// Reload reads the overrides with load, inside the holder's lock (so two reloads can never install an older read over a newer one), and installs the ones that are still valid. An
// override that is not valid any more (a dial that stopped being reloadable, a value a newer build refuses, a combination that no longer validates) is SKIPPED, never a failure:
// the start configuration must always be reachable. It returns the keys it skipped.
func (l *Live) Reload(load func() (map[string]json.RawMessage, error)) (skipped []string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	over, err := load()
	if err != nil {
		return nil, err
	}
	// What was stored together was accepted together: try it all at once first, so a combination that is valid only as a whole is never broken up by the one-at-a-time pass below.
	if verr := l.applyLocked(over, ""); verr == nil {
		return nil, nil
	}
	keys := make([]string, 0, len(over))
	for k := range over {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	good := map[string]json.RawMessage{}
	for _, k := range keys {
		try := make(map[string]json.RawMessage, len(good)+1)
		for gk, gv := range good {
			try[gk] = gv
		}
		try[k] = over[k]
		if _, verr := l.Candidate(try, k); verr != nil {
			skipped = append(skipped, k)
			continue
		}
		good[k] = over[k]
	}
	if verr := l.applyLocked(good, ""); verr != nil {
		return skipped, verr
	}
	return skipped, nil
}

// Overridden reports whether any override is in force. A consumer that was built with its own copy of the start configuration (the API server keeps the Config it was built with, which
// tests also set fields of) uses it to know that the live snapshot, not that copy, is the truth.
func (l *Live) Overridden() bool { return len(l.cur.Load().overrides) > 0 }
