package config

import (
	"fmt"
	"strings"
	"testing"
)

// VendorGate (owner ruling C3) derives every switch of the external-fallback stage from the configuration and the environment. These tests drive it
// through Load, the way a process meets it: an environment in, a Gate out. The vendor key in them is a throwaway string.

const gateKey = "ZBKEY-GATE-0000-0000"

func gateEnv() map[string]string {
	return map[string]string{
		"TM_FALLBACK_MODE":            "enabled",
		"TM_EXTERNAL_DPA_CONFIRMED":   "true",
		"TM_EXTERNAL_DAILY_SPEND_CAP": "25",
		"ZEROBOUNCE_API_KEY":          gateKey,
	}
}

func gateOf(t *testing.T, env map[string]string) (Config, func(string) string) {
	t.Helper()
	get := func(k string) string { return env[k] }
	cfg, err := Load(get)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg, get
}

func TestVendorGate_EachSwitchComesFromItsOwnDial(t *testing.T) {
	cfg, get := gateOf(t, gateEnv())
	g := cfg.VendorGate(get, true, true)
	if !g.Reachable() || !g.Wirable() || len(g.Closed()) != 0 {
		t.Fatalf("control: the smallest environment that switches the vendor fully on must be reachable, got closed=%v", g.Closed())
	}

	for name, tc := range map[string]struct {
		mutate func(map[string]string)
		closed string
	}{
		"the rung is off (global-fallback-kill)":  {func(m map[string]string) { m["TM_FALLBACK_MODE"] = "off" }, "fallback_rung"},
		"the rung was never turned on":            {func(m map[string]string) { delete(m, "TM_FALLBACK_MODE") }, "fallback_rung"},
		"the DPA is not confirmed":                {func(m map[string]string) { delete(m, "TM_EXTERNAL_DPA_CONFIRMED") }, "dpa_confirmed"},
		"the DPA flag is not exactly \"true\"":    {func(m map[string]string) { m["TM_EXTERNAL_DPA_CONFIRMED"] = "yes" }, "dpa_confirmed"},
		"the key variable is unset":               {func(m map[string]string) { delete(m, "ZEROBOUNCE_API_KEY") }, "vendor_key"},
		"the key variable is blank":               {func(m map[string]string) { m["ZEROBOUNCE_API_KEY"] = "  \t " }, "vendor_key"},
		"the dial names another variable (unset)": {func(m map[string]string) { m["TM_EXTERNAL_ZEROBOUNCE_KEY_ENV"] = "OTHER_ZB_KEY" }, "vendor_key"},
		"the cap is 0 (the default)":              {func(m map[string]string) { delete(m, "TM_EXTERNAL_DAILY_SPEND_CAP") }, "daily_spend_cap"},
		"the cap is set to 0":                     {func(m map[string]string) { m["TM_EXTERNAL_DAILY_SPEND_CAP"] = "0" }, "daily_spend_cap"},
	} {
		env := gateEnv()
		tc.mutate(env)
		cfg, get := gateOf(t, env)
		g := cfg.VendorGate(get, true, true)
		if g.Reachable() {
			t.Errorf("%s: still reachable", name)
		}
		if c := g.Closed(); len(c) != 1 || c[0] != tc.closed {
			t.Errorf("%s: closed = %v, want exactly [%s]", name, c, tc.closed)
		}
	}

	// The named variable is the one that counts: the dial pointed at MY_ZB_KEY, with the key there and not in the default variable, is reachable.
	env := gateEnv()
	delete(env, "ZEROBOUNCE_API_KEY")
	env["TM_EXTERNAL_ZEROBOUNCE_KEY_ENV"] = "MY_ZB_KEY"
	env["MY_ZB_KEY"] = gateKey
	if cfg, get := gateOf(t, env); !cfg.VendorGate(get, true, true).Reachable() {
		t.Error("the key in the variable the dial names must be enough")
	}
	// The two policy switches are the caller's to say, and each alone closes the gate.
	if g := cfg.VendorGate(get, false, true); g.Reachable() || g.Wirable() {
		t.Error("a policy with no external block must not be wirable or reachable")
	}
	if g := cfg.VendorGate(get, true, false); g.Reachable() || !g.Wirable() {
		t.Errorf("a policy that does not opt in leaves the stage wirable but unreachable: reachable=%v wirable=%v", g.Reachable(), g.Wirable())
	}
	// A nil environment is an empty one: no key, so never reachable (and no panic).
	if g := cfg.VendorGate(nil, true, true); g.VendorKey || g.Reachable() {
		t.Error("a nil getenv must read as no key")
	}
}

// The vendor ships OFF: the built-in defaults, with a key present, are neither wirable nor reachable.
func TestVendorGate_TheDefaultsShipTheVendorOff(t *testing.T) {
	cfg, get := gateOf(t, map[string]string{"ZEROBOUNCE_API_KEY": gateKey})
	g := cfg.VendorGate(get, true, true)
	if g.Reachable() || g.Wirable() {
		t.Fatalf("defaults + a key present must not switch the vendor on: %+v", g)
	}
	if !g.VendorKey || !g.AdapterConfig || !g.PolicyBlock || !g.PolicyOptsIn {
		t.Errorf("the switches that are not the rung, the DPA or the cap should read ON here (key present, adapter default, policy opts in): %+v", g)
	}
	want := []string{"fallback_rung", "dpa_confirmed", "daily_spend_cap"}
	if c := g.Closed(); strings.Join(c, ",") != strings.Join(want, ",") {
		t.Errorf("closed by default = %v, want %v", c, want)
	}
}

// ExternalFallbackEnabled (the guard that existed before the gate) and the gate's own first two switches are one fact.
func TestVendorGate_AgreesWithExternalFallbackEnabled(t *testing.T) {
	for _, fb := range []string{"", "enabled", "off"} {
		for _, dpa := range []string{"", "true", "false", "yes", "TRUE"} {
			env := gateEnv()
			delete(env, "TM_FALLBACK_MODE")
			delete(env, "TM_EXTERNAL_DPA_CONFIRMED")
			if fb != "" {
				env["TM_FALLBACK_MODE"] = fb
			}
			if dpa != "" {
				env["TM_EXTERNAL_DPA_CONFIRMED"] = dpa
			}
			cfg, get := gateOf(t, env)
			g := cfg.VendorGate(get, true, true)
			if (g.FallbackRungOn && g.DPAConfirmed) != cfg.ExternalFallbackEnabled() {
				t.Errorf("fallback=%q dpa=%q: the gate says rung=%v dpa=%v, ExternalFallbackEnabled says %v", fb, dpa, g.FallbackRungOn, g.DPAConfirmed, cfg.ExternalFallbackEnabled())
			}
		}
	}
}

// The gate never holds the key: it is a struct of booleans, and its textual forms carry nothing of the environment.
func TestVendorGate_HoldsNoSecret(t *testing.T) {
	cfg, get := gateOf(t, gateEnv())
	g := cfg.VendorGate(get, true, true)
	for _, s := range []string{strings.TrimSpace(gateKey), "ZEROBOUNCE_API_KEY"} {
		if strings.Contains(strings.Join(g.Closed(), " ")+" "+fmtGate(g), s) {
			t.Errorf("the gate's textual form carries %q", s)
		}
	}
}

func fmtGate(g any) string { return fmt.Sprintf("%+v %#v", g, g) }
