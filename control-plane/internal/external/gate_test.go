package external

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// The reachability gate (gate.go; owner ruling C3). Every switch is independent: all on is reachable, and each one off ALONE makes it unreachable and is
// the ONLY name Closed() reports. The table is over the struct's own fields (reflect), so a switch added to Gate without a row here is red.

func allOn() Gate {
	return Gate{FallbackRungOn: true, DPAConfirmed: true, PolicyBlock: true, VendorKey: true, AdapterConfig: true, PolicyOptsIn: true, SpendCapPositive: true}
}

func TestGate_EverySwitchOffAloneMakesItUnreachable(t *testing.T) {
	if g := allOn(); !g.Reachable() || !g.Wirable() || len(g.Closed()) != 0 {
		t.Fatalf("control: all seven on must be reachable and wirable with nothing closed, got reachable=%v wirable=%v closed=%v", g.Reachable(), g.Wirable(), g.Closed())
	}
	if (Gate{}).Reachable() || (Gate{}).Wirable() {
		t.Fatal("the zero Gate (every switch off: how the module ships) must be neither wirable nor reachable")
	}

	// Which switches the WIRING requires (what buildExternal needs to construct the adapter); the other two are the stage's own, past the wiring.
	wiring := map[string]bool{"FallbackRungOn": true, "DPAConfirmed": true, "PolicyBlock": true, "VendorKey": true, "AdapterConfig": true}
	closedName := map[string]string{
		"FallbackRungOn": "fallback_rung", "DPAConfirmed": "dpa_confirmed", "PolicyBlock": "policy_external_block", "VendorKey": "vendor_key",
		"AdapterConfig": "adapter_config", "PolicyOptsIn": "policy_opts_in", "SpendCapPositive": "daily_spend_cap",
	}
	ty := reflect.TypeOf(Gate{})
	if ty.NumField() != len(closedName) {
		t.Fatalf("Gate has %d switch(es) and this table names %d: a new switch needs its own row", ty.NumField(), len(closedName))
	}
	for i := 0; i < ty.NumField(); i++ {
		name := ty.Field(i).Name
		t.Run(name+" off alone", func(t *testing.T) {
			g := allOn()
			reflect.ValueOf(&g).Elem().Field(i).SetBool(false)
			if g.Reachable() {
				t.Errorf("%s off: still reachable", name)
			}
			if got := g.Wirable(); got != !wiring[name] {
				t.Errorf("%s off: Wirable = %v, want %v (it is a %s switch)", name, got, !wiring[name], map[bool]string{true: "wiring", false: "stage-time"}[wiring[name]])
			}
			if c := g.Closed(); len(c) != 1 || c[0] != closedName[name] {
				t.Errorf("%s off: Closed() = %v, want [%s]", name, c, closedName[name])
			}
		})
	}
	// Closed() lists several in a fixed order, so a log line is stable.
	g := Gate{}
	want := []string{"fallback_rung", "dpa_confirmed", "policy_external_block", "vendor_key", "adapter_config", "policy_opts_in", "daily_spend_cap"}
	if !reflect.DeepEqual(g.Closed(), want) {
		t.Errorf("Closed() of the zero gate = %v, want %v", g.Closed(), want)
	}
}

func TestPolicyOptsIn_NeedsEnabledAndAKnownRouteClass(t *testing.T) {
	all := []string{"catch_all", "provider_no_smtp", "retry_exhausted_greylisted", "gave_up_rate_limited"}
	for name, tc := range map[string]struct {
		enabled bool
		route   []string
		want    bool
	}{
		"enabled, all four":                {true, all, true},
		"enabled, one class":               {true, []string{"catch_all"}, true},
		"enabled, one known among strange": {true, []string{"nonsense", "gave_up_rate_limited"}, true},
		"enabled, route_when empty":        {true, nil, false},
		"enabled, only an unknown class":   {true, []string{"nonsense"}, false},
		"enabled, a class in another case": {true, []string{"CATCH_ALL"}, false},
		"disabled, all four":               {false, all, false},
		"disabled, nothing":                {false, nil, false},
	} {
		if got := PolicyOptsIn(tc.enabled, tc.route); got != tc.want {
			t.Errorf("%s: PolicyOptsIn = %v, want %v", name, got, tc.want)
		}
	}
	// It agrees with the per-class question the stage asks: opts in iff the policy is enabled and RouteWhenAllows says yes for at least one class.
	for _, route := range [][]string{nil, {"catch_all"}, {"x"}, {"provider_no_smtp", "gave_up_rate_limited"}} {
		anyClass := false
		for _, c := range ResidueClasses() {
			anyClass = anyClass || RouteWhenAllows(route, c)
		}
		if PolicyOptsIn(true, route) != anyClass {
			t.Errorf("PolicyOptsIn(true, %v) disagrees with RouteWhenAllows over the four classes (%v)", route, anyClass)
		}
	}
	if len(ResidueClasses()) != 4 {
		t.Errorf("the residue classes are a closed set of four, got %v", ResidueClasses())
	}
}

func TestSpendCapAllowsCalls_AndDecideAgreeOnTheCap(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, cap := range []int{-5, -1, 0, 1, 2, 100} {
		allows := SpendCapAllowsCalls(cap)
		dec := Decide(Budget{VendorDailyCap: cap, VendorDailyCapEnforced: true}, BreakerParams{Cooldown: time.Minute}, SpendFacts{}, now)
		if dec.Allow != allows {
			t.Errorf("cap %d: SpendCapAllowsCalls = %v but Decide (nothing spent yet) allows = %v: the gate and the stage's refusal read the cap differently", cap, allows, dec.Allow)
		}
		if !allows && dec.Reason != TripVendorCap {
			t.Errorf("cap %d: refused with %q, want %q", cap, dec.Reason, TripVendorCap)
		}
	}
	if SpendCapAllowsCalls(0) || !SpendCapAllowsCalls(1) {
		t.Error("a cap of 0 sends nothing; a cap of 1 allows a call")
	}
}

// CheckZeroBounceConfig is the one validation NewZeroBounce builds from: it agrees with the constructor on every non-secret input, and never looks at the key.
func TestCheckZeroBounceConfig_IsTheConstructorsOwnCheck(t *testing.T) {
	for name, cfg := range map[string]ZeroBounceConfig{
		"default":                   {},
		"explicit https":            {BaseURL: "https://api-eu.zerobounce.net"},
		"http to a real host":       {BaseURL: "http://api.zerobounce.net"},
		"http loopback not allowed": {BaseURL: "http://127.0.0.1:18081"},
		"http loopback allowed":     {BaseURL: "http://127.0.0.1:18081", AllowLoopbackHTTP: true},
		"a path":                    {BaseURL: "https://api.zerobounce.net/v2"},
		"credentials":               {BaseURL: "https://u:p@api.zerobounce.net"},
		"timeout at the max":        {Timeout: ZeroBounceMaxTimeout},
		"timeout over the max":      {Timeout: ZeroBounceMaxTimeout + time.Second},
		"negative timeout":          {Timeout: -time.Second},
	} {
		withKey := cfg
		withKey.APIKey = "throwaway-test-key"
		_, ctorErr := NewZeroBounce(withKey)
		checkErr := CheckZeroBounceConfig(cfg)
		if (ctorErr == nil) != (checkErr == nil) {
			t.Errorf("%s: NewZeroBounce err=%v but CheckZeroBounceConfig err=%v: the gate would call a configuration reachable that the stage refuses to build (or the reverse)", name, ctorErr, checkErr)
		}
		if checkErr != nil && strings.Contains(checkErr.Error(), "throwaway-test-key") {
			t.Errorf("%s: the check's error carries the key", name)
		}
	}
	// A blank key is the constructor's refusal and NOT the check's: the check is about the non-secret half only.
	if CheckZeroBounceConfig(ZeroBounceConfig{}) != nil {
		t.Error("CheckZeroBounceConfig must not require a key")
	}
	if _, err := NewZeroBounce(ZeroBounceConfig{}); err == nil {
		t.Error("control: NewZeroBounce must still refuse a blank key")
	}
}
