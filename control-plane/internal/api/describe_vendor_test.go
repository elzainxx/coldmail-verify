package api

// GET /v1/describe `vendor_fallback` (owner ruling C3, ADR-0023): can an answer from the external vendor happen NOW? These drive the REAL handler over the
// REAL configuration loader (config.Load) and a real environment lookup, and require:
//
//   - every switch of the external-fallback stage, off ALONE, makes `reachable` false, and all on makes it true (the table is typed here, not derived);
//   - flipping a switch changes the field in the live handler: the environment is read PER REQUEST (the same server answers differently after the key
//     variable is unset), and a configuration change is a new server (the module has no hot reload: a restart is how a dial changes);
//   - the field is `{"reachable": <bool>}` and nothing else: no key, no variable name, no reason (PROJECT_RULES §3);
//   - the body carries no secret, scanned for the configured vendor key (a run-time-generated canary), with a control that finds one planted;
//   - the existing top-level keys of describe are all still there, the only new one being `vendor_fallback`.
//
// The pin between this field and the stage itself (that a vendor request is made exactly when the field says so) is cmd/control-plane
// TestVendorGate_* and internal/orchestrator TestStage_CallsTheVendorExactlyWhenTheGateIsReachable.

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/store"
)

func runtimeKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return "zbk-" + hex.EncodeToString(b)
}

func vendorEnv(key string) map[string]string {
	return map[string]string{
		"TM_FALLBACK_MODE":            "enabled",
		"TM_EXTERNAL_DPA_CONFIRMED":   "true",
		"TM_EXTERNAL_DAILY_SPEND_CAP": "25",
		"ZEROBOUNCE_API_KEY":          key,
	}
}

// vendorServer builds the real Server over the configuration that env describes, reading the vendor key from env as it is AT EACH REQUEST (the closure
// reads the map, so a test can change it between two requests of the same server). withPolicy=false leaves the server with no policy wired.
func vendorServer(t *testing.T, env map[string]string, withPolicy bool) *Server {
	t.Helper()
	get := func(k string) string { return env[k] }
	cfg, err := config.Load(get)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	sec, _ := secrets.Load(fakeSource{}, false)
	mem := store.NewMem(func() time.Time { return idsNow })
	mem.SeedCallerWithUser(sha("bulk-key"), "caller_a", bulkOwner, idsNow.Add(-time.Hour), time.Time{})
	srv := New(cfg, sec, mustHasher(t)).WithCallerAuth(mem).WithEnv(get)
	srv.now = func() time.Time { return idsNow }
	if withPolicy {
		def, err := policy.ColdEmailDefinition()
		if err != nil {
			t.Fatalf("policy: %v", err)
		}
		srv.WithVerifier(stubVerifier{}, def)
		// The second served policy, wired as cmd/control-plane wires it (ADR-0024): describe then carries vendor_fallback.opt_out_policy beside reachable.
		twin, err := policy.ColdEmailNoVendorDefinition()
		if err != nil {
			t.Fatalf("opt-out policy: %v", err)
		}
		srv.WithOptOutPolicy(twin)
	}
	return srv
}

func reachableOf(t *testing.T, srv *Server) bool {
	t.Helper()
	rec := getDescribe(t, srv, "bulk-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("describe: %d %s", rec.Code, rec.Body.String())
	}
	vf, ok := jsonMap(t, rec.Body.Bytes())["vendor_fallback"].(map[string]any)
	if !ok {
		t.Fatalf("describe has no vendor_fallback object: %s", rec.Body.String())
	}
	r, ok := vf["reachable"].(bool)
	if !ok {
		t.Fatalf("vendor_fallback.reachable is not a boolean: %v", vf)
	}
	return r
}

func TestDescribeVendorFallback_EverySwitchOffAloneIsFalse_AllOnIsTrue(t *testing.T) {
	key := runtimeKey(t)
	rows := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{"the rung is off (global-fallback-kill)", func(m map[string]string) { m["TM_FALLBACK_MODE"] = "off" }},
		{"the rung was never turned on", func(m map[string]string) { delete(m, "TM_FALLBACK_MODE") }},
		{"the DPA is not confirmed", func(m map[string]string) { delete(m, "TM_EXTERNAL_DPA_CONFIRMED") }},
		{"the DPA flag is not exactly \"true\"", func(m map[string]string) { m["TM_EXTERNAL_DPA_CONFIRMED"] = "1" }},
		{"the vendor key variable is unset", func(m map[string]string) { delete(m, "ZEROBOUNCE_API_KEY") }},
		{"the vendor key variable is blank", func(m map[string]string) { m["ZEROBOUNCE_API_KEY"] = "  " }},
		{"the key dial names a variable that is unset", func(m map[string]string) { m["TM_EXTERNAL_ZEROBOUNCE_KEY_ENV"] = "ELSEWHERE_ZB_KEY" }},
		{"the daily spend cap is 0 (the default)", func(m map[string]string) { delete(m, "TM_EXTERNAL_DAILY_SPEND_CAP") }},
		{"the daily spend cap is set to 0", func(m map[string]string) { m["TM_EXTERNAL_DAILY_SPEND_CAP"] = "0" }},
	}
	// CONTROL: all on is true. Without it every false below could be a server that never says true.
	if !reachableOf(t, vendorServer(t, vendorEnv(key), true)) {
		t.Fatal("control: with every switch on, vendor_fallback.reachable must be true")
	}
	for _, row := range rows {
		env := vendorEnv(key)
		row.mutate(env)
		if reachableOf(t, vendorServer(t, env, true)) {
			t.Errorf("%s: vendor_fallback.reachable is true, want false", row.name)
		}
	}
	// The module ships with the vendor off: a default configuration with a key present is not reachable.
	if reachableOf(t, vendorServer(t, map[string]string{"ZEROBOUNCE_API_KEY": key}, true)) {
		t.Error("a default configuration must not be reachable: the vendor ships disabled")
	}
	// A key variable the dial names, with the key there and not in the default variable, is reachable.
	named := vendorEnv(key)
	delete(named, "ZEROBOUNCE_API_KEY")
	named["TM_EXTERNAL_ZEROBOUNCE_KEY_ENV"] = "MY_ZB_KEY"
	named["MY_ZB_KEY"] = key
	if !reachableOf(t, vendorServer(t, named, true)) {
		t.Error("the key in the variable the dial names must make it reachable")
	}
	// No policy wired: nothing could escalate, so not reachable.
	if reachableOf(t, vendorServer(t, vendorEnv(key), false)) {
		t.Error("a server with no policy must not be reachable")
	}
}

// The field is computed PER REQUEST: the same server answers differently once the environment changes under it.
func TestDescribeVendorFallback_IsComputedPerRequest(t *testing.T) {
	key := runtimeKey(t)
	env := vendorEnv(key)
	srv := vendorServer(t, env, true)
	if !reachableOf(t, srv) {
		t.Fatal("control: reachable at the start")
	}
	delete(env, "ZEROBOUNCE_API_KEY")
	if reachableOf(t, srv) {
		t.Error("after the key variable was unset under the running server, the very next describe must say false (the field is never cached)")
	}
	env["ZEROBOUNCE_API_KEY"] = key
	if !reachableOf(t, srv) {
		t.Error("after the key variable came back, the very next describe must say true again")
	}
	// A server whose lookup is nil reads an empty environment: false, and no panic.
	nilEnv := vendorServer(t, vendorEnv(key), true).WithEnv(nil)
	if reachableOf(t, nilEnv) {
		t.Error("a nil environment lookup is an empty environment: no key, not reachable")
	}
}

// The field is `{"reachable": bool, "opt_out_policy": "<policy key>"}` and nothing more, the body holds no key (a run-time-generated canary, with a control that finds a planted one) and
// no name of any vendor switch, and describe's other top-level keys are all still there with `vendor_fallback` the only addition.
func TestDescribeVendorFallback_RevealsNothingAndChangesNothingElse(t *testing.T) {
	key := runtimeKey(t)
	env := vendorEnv(key)
	env["TM_EXTERNAL_ZEROBOUNCE_KEY_ENV"] = "MY_ZB_KEY"
	env["MY_ZB_KEY"] = key
	srv := vendorServer(t, env, true)
	rec := getDescribe(t, srv, "bulk-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("describe: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	d := jsonMap(t, rec.Body.Bytes())

	// {reachable} since 0020, and ADDITIVELY {reachable, opt_out_policy} since ADR-0024: nothing else, and reachable keeps its meaning.
	vf := d["vendor_fallback"].(map[string]any)
	if len(vf) != 2 || vf["reachable"] != true || vf["opt_out_policy"] != policy.ColdEmailNoVendorKey {
		t.Errorf("vendor_fallback = %v, want exactly {reachable: true, opt_out_policy: %q}", vf, policy.ColdEmailNoVendorKey)
	}
	leaks := func(s string) []string {
		var out []string
		for name, frag := range map[string]string{
			"the vendor key": key, "the key variable's name": "MY_ZB_KEY", "the default key variable": "ZEROBOUNCE_API_KEY",
			"the DPA flag": "TM_EXTERNAL_DPA_CONFIRMED", "the fallback dial": "TM_FALLBACK_MODE", "the cap dial": "TM_EXTERNAL_DAILY_SPEND_CAP",
			"the key dial": "TM_EXTERNAL_ZEROBOUNCE_KEY_ENV", "a vendor's name": "zerobounce", "an api_key parameter": "api_key",
		} {
			if strings.Contains(strings.ToLower(s), strings.ToLower(frag)) {
				out = append(out, name)
			}
		}
		return out
	}
	if l := leaks(body); len(l) != 0 {
		t.Fatalf("describe reveals %v: the caller learns whether a vendor answer can happen, never how or with what (PROJECT_RULES §3)", l)
	}
	if l := leaks(body + key); len(l) == 0 {
		t.Fatal("control: the scanner must find a planted vendor key")
	}
	// The same body with the field FALSE reveals nothing more either (a false does not name the switch that is off).
	delete(env, "MY_ZB_KEY")
	off := getDescribe(t, srv, "bulk-key").Body.String()
	if l := leaks(off); len(l) != 0 {
		t.Errorf("describe with the key variable unset reveals %v", l)
	}
	if !strings.Contains(off, `"reachable":false`) {
		t.Errorf("control: with the key variable unset the field must read false: %s", off)
	}

	// Every top-level key describe had before is still there; vendor_fallback is the only one added.
	var keys []string
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"api_version", "capabilities", "error_codes", "idempotency", "module", "routes", "schemas", "vendor_fallback", "vocabularies"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("describe's top-level keys = %v, want %v (every earlier key kept, vendor_fallback the one addition)", keys, want)
	}
	if d["module"] != "verify" || d["api_version"] != "v1" {
		t.Errorf("module/api_version changed: %v/%v", d["module"], d["api_version"])
	}
	caps := d["capabilities"].(map[string]any)
	for _, k := range []string{"sync_verify", "bulk_verify", "idempotent_bulk_create", "job_totals"} {
		if caps[k] != true {
			t.Errorf("capabilities.%s = %v, want true (unchanged)", k, caps[k])
		}
	}
	for _, k := range []string{"quote", "run", "report"} {
		if caps[k] != false {
			t.Errorf("capabilities.%s = %v, want false (unchanged)", k, caps[k])
		}
	}
}
