package operator

// config_handlers.go — the dial routes. The list of dials is internal/config's registry (every dial the control plane reads, with whether it can change at runtime); an override is
// validated by THE parser the environment read uses and judged against the whole configuration (config.Live.Candidate), stored and audited in one transaction, and only then
// installed on the process (config.Live.Reload, which re-reads the stored overrides, so the process always holds exactly what the database holds).

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/store"
)

type overrideView struct {
	SetBy   string `json:"set_by"`
	SetByID string `json:"set_by_id"`
	SetAt   string `json:"set_at"`
	Reason  string `json:"reason"`
	AuditID string `json:"audit_id"`
}

// configEntry is a superset of module 2 and 3's entry (key, value, default_value, value_type, description, updated_at).
type configEntry struct {
	Key           string          `json:"key"`
	Env           string          `json:"env"`
	Value         json.RawMessage `json:"value"`
	DefaultValue  json.RawMessage `json:"default_value"`
	EnvValue      json.RawMessage `json:"env_value"`
	EnvSet        bool            `json:"env_set"`
	ValueType     string          `json:"value_type"`
	Source        string          `json:"source"`
	Reloadable    bool            `json:"reloadable"`
	RestartReason *string         `json:"restart_reason"`
	Secret        bool            `json:"secret"`
	Description   string          `json:"description"`
	Constraint    string          `json:"constraint"`
	Allowed       []string        `json:"allowed,omitempty"`
	Override      *overrideView   `json:"override"`
	UpdatedAt     *string         `json:"updated_at"`
}

// jsonOf renders a dial value: nil is JSON null.
func jsonOf(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// envIsSet reports whether the dial's variable is set in the environment (only presence is ever read; for the node family any TM_NODE_ID, for the vendor key the variable the key
// dial names, for the operator key hashes whether a key is configured).
func (a *API) envIsSet(spec config.DialSpec, boot config.Config) bool {
	switch spec.Key {
	case "nodes":
		return len(boot.Nodes) > 0
	case "external_zerobounce_api_key":
		return a.d.Getenv(boot.ExternalZeroBounceKeyEnvName()) != ""
	case "operator_key_hashes":
		return len(a.auth.hashes) > 0
	}
	return a.d.Getenv(spec.Env) != ""
}

// entry builds one dial's entry. over is the override in force (the stored row, for its metadata) or nil; value is what the process uses (nil = the start configuration's). The
// secret dials never carry a value, a default or an environment value: only whether they are set.
func (a *API) entry(spec config.DialSpec, over *store.ConfigOverrideRow) configEntry {
	boot := a.d.Live.Boot()
	e := configEntry{
		Key: spec.Key, Env: spec.Env, ValueType: string(spec.Kind), Reloadable: spec.Reloadable, Secret: spec.Secret, Description: spec.Description,
		Constraint: spec.Constraint, Allowed: spec.Allowed, Source: "env", EnvSet: a.envIsSet(spec, boot),
		DefaultValue: jsonOf(spec.ValueOf(config.Defaults())), EnvValue: jsonOf(spec.ValueOf(boot)),
	}
	if !spec.Reloadable {
		why := spec.RestartReason
		e.RestartReason = &why
	}
	e.Value = e.EnvValue
	if over != nil {
		e.Source = "override"
		e.Value = over.Value
		e.Override = &overrideView{SetBy: over.SetBy, SetByID: over.SetByID, SetAt: over.SetAt.UTC().Format(time.RFC3339), Reason: over.Reason, AuditID: over.AuditID}
		e.UpdatedAt = stamp(over.SetAt)
	}
	return e
}

// entryNow is the entry as the process sees the dial right now: the override in force (from the live holder, with its stored metadata when the database has it) or the start value.
func (a *API) entryNow(spec config.DialSpec, rows map[string]store.ConfigOverrideRow) configEntry {
	inForce := a.d.Live.Overrides()
	val, has := inForce[spec.Key]
	if !has {
		return a.entry(spec, nil)
	}
	row, ok := rows[spec.Key]
	if !ok {
		row = store.ConfigOverrideRow{Key: spec.Key}
	}
	row.Value = val // what is in force is the truth; the row only supplies who and when
	return a.entry(spec, &row)
}

func (a *API) overrideRows(ctx context.Context) (map[string]store.ConfigOverrideRow, error) {
	rows, err := a.d.Store.ConfigOverrides(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]store.ConfigOverrideRow, len(rows))
	for _, r := range rows {
		out[r.Key] = r
	}
	return out, nil
}

var dialKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,99}$`)

func (a *API) handleConfigList(w http.ResponseWriter, r *http.Request, c *call) {
	rows, err := a.overrideRows(r.Context())
	if err != nil {
		writeErr(w, c.rid, newErr(codeInternalError, "override read failed"))
		return
	}
	specs := config.AllDials() // sorted by key
	items := make([]configEntry, 0, len(specs))
	for _, s := range specs {
		items = append(items, a.entryNow(s, rows))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *API) handleConfigGet(w http.ResponseWriter, r *http.Request, c *call) {
	spec, ok := config.LookupDial(r.PathValue("key"))
	if !ok || !dialKeyRe.MatchString(spec.Key) {
		writeErr(w, c.rid, newErr(codeNotFound, "no such dial"))
		return
	}
	rows, err := a.overrideRows(r.Context())
	if err != nil {
		writeErr(w, c.rid, newErr(codeInternalError, "override read failed"))
		return
	}
	writeJSON(w, http.StatusOK, a.entryNow(spec, rows))
}

type configSetBody struct {
	ident
	Value json.RawMessage `json:"value"`
}

// handleConfigSet sets one override. The order is the order of cost and of refusal: the dial must exist, the identification must be complete, a restart-only dial is refused whatever
// its value, the value must be of the dial's type; everything that needs the other dials (the parser's range is applied with them, Validate, the dial's live rule) is judged INSIDE the
// transaction, under the lock that serialises config writes, by the store's Check callback.
func (a *API) handleConfigSet(w http.ResponseWriter, r *http.Request, c *call) {
	spec, ok := config.LookupDial(r.PathValue("key"))
	if !ok {
		writeErr(w, c.rid, newErr(codeNotFound, "no such dial", fieldDetail{Field: "key", Issue: issueNotFound}))
		return
	}
	var body configSetBody
	if e := decodeBody(w, r, &body); e != nil {
		writeErr(w, c.rid, e)
		return
	}
	who, bad := body.ident.validate()
	if len(body.Value) == 0 {
		bad = append(bad, fieldDetail{Field: "value", Issue: issueRequired})
	}
	if len(bad) > 0 {
		writeErr(w, c.rid, newErr(codeValidationFailed, "identification or value missing", bad...))
		return
	}
	if !spec.Reloadable {
		writeErr(w, c.rid, valueErrAnswer(&config.ValueError{Key: spec.Key, Issue: issueForbiddenValue, Restart: true}))
		return
	}
	canon, err := config.CanonicalValue(spec, body.Value)
	if err != nil {
		writeErr(w, c.rid, newErr(codeValidationFailed, "value is not of the dial's type", fieldDetail{Field: "value", Issue: issueMalformed}))
		return
	}
	a.applyConfig(w, r, c, store.OpConfigSet, spec, canon, who)
}

func (a *API) handleConfigClear(w http.ResponseWriter, r *http.Request, c *call) {
	spec, ok := config.LookupDial(r.PathValue("key"))
	if !ok {
		writeErr(w, c.rid, newErr(codeNotFound, "no such dial", fieldDetail{Field: "key", Issue: issueNotFound}))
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
	a.applyConfig(w, r, c, store.OpConfigClear, spec, nil, who)
}

// stateOf is the audit's before / after of a dial: where its value comes from and what it is. Never a secret (only reloadable, non-secret dials get here).
func (a *API) stateOf(spec config.DialSpec, over *store.ConfigOverrideRow) json.RawMessage {
	if over != nil {
		return jsonOf(map[string]any{"source": "override", "value": over.Value})
	}
	return jsonOf(map[string]any{"source": "env", "value": spec.ValueOf(a.d.Live.Boot())})
}

func (a *API) applyConfig(w http.ResponseWriter, r *http.Request, c *call, action store.OperatorAction, spec config.DialSpec, canon json.RawMessage, who identity) {
	idem, bad := idempotencyKey(r)
	if bad != nil {
		writeErr(w, c.rid, bad)
		return
	}
	req := store.OperatorRequest{
		Action: action, Target: spec.Key, RequestedBy: who.by, RequestedByID: who.byID, Reason: who.reason, RequestID: c.rid, KeyID: c.keyID, IdemKey: idem, ConfigValue: canon,
	}
	if idem != "" {
		req.Fingerprint = fingerprint(string(action), spec.Key, string(canon), who.reason, who.by, who.byID)
	}
	plan := store.ConfigPlan{
		Check: func(next map[string]json.RawMessage) error {
			if _, verr := a.d.Live.Candidate(next, spec.Key); verr != nil {
				return verr
			}
			return nil
		},
		Describe: func(before, after *store.ConfigOverrideRow) (json.RawMessage, json.RawMessage, json.RawMessage) {
			resp, _ := json.Marshal(map[string]any{"config": a.entry(spec, after)})
			return a.stateOf(spec, before), a.stateOf(spec, after), resp
		},
	}
	res, err := a.d.Store.ApplyConfigOperation(r.Context(), req, plan)
	if err != nil {
		a.failStore(w, c, err)
		return
	}
	// The change is committed: install what the database now holds. A fresh change only (a replay or an unchanged request changed nothing); the reload re-reads every override under
	// the holder's lock, so two changes that commit close together can never install an older read over a newer one.
	if res.Op.Outcome == store.OperatorOutcomeApplied && !res.Op.Replayed {
		if err := a.Reload(r.Context()); err != nil {
			writeErr(w, c.rid, newErr(codeInternalError, "the change is stored but could not be applied to the running process"))
			return
		}
	}
	writeResult(w, c, res)
}

// Reload installs the overrides the database holds on the running process. main.go calls it once at start (an override survives a restart), and every config write calls it after its
// commit. An override that no longer validates is skipped, never fatal (the start configuration must always be reachable).
func (a *API) Reload(ctx context.Context) error {
	_, err := a.d.Live.Reload(func() (map[string]json.RawMessage, error) {
		rows, err := a.d.Store.ConfigOverrides(ctx)
		if err != nil {
			return nil, err
		}
		out := make(map[string]json.RawMessage, len(rows))
		for _, r := range rows {
			out[r.Key] = r.Value
		}
		return out, nil
	})
	return err
}
