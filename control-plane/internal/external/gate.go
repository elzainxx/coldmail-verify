package external

// gate.go — THE predicate "can a vendor answer happen now?" (owner ruling C3, ADR-0023). It exists so that the external stage and the `vendor_fallback`
// field of GET /v1/describe cannot disagree: both take the answer from this one place, and there is no second copy of the logic anywhere.
//
// WHO CALLS IT.
//
//   - config.Config.VendorGate builds a Gate from the configuration and the environment (the ONE derivation of the seven switches).
//   - cmd/control-plane buildExternalWith (the stage's constructor) wires the vendor adapter exactly when Gate.Wirable(), and names each closed switch in
//     its log, so the stage exists iff the gate says so; the hard daily cap (SpendCapPositive) is then enforced by Decide from the same dial, which is the
//     stage's per-call refusal when the cap is 0.
//   - orchestrator.runExternal asks PolicyOptsIn (below) for the policy half of the same question before it routes a residue.
//   - internal/api handleDescribe publishes Gate.Reachable() as `vendor_fallback.reachable`, computed per request.
//
// TestVendorGate_PinnedToTheStage (cmd/control-plane) runs the REAL wiring and the REAL stage over every row of the switch table and requires the number
// of vendor calls to be non-zero exactly when Reachable() says so, so a switch added to the stage and not here (or the reverse) fails a test.
//
// WHAT IT IS NOT. It is a statement about CONFIGURATION: every switch the stage requires is on at this moment. It does not read the database, so it says
// nothing about today's spend already used against the cap, an open circuit breaker, or whether any particular address reaches the stage (only a
// residue verdict does). It is the answer to "could a vendor answer happen for an address that is a residue", which is what a caller deciding whether to
// reserve the vendor's price at preview needs; it is never a promise that one will.

// Gate is every switch the external-fallback stage requires before a vendor answer can happen, each true when ON. The zero value is everything OFF, the
// state the module ships in.
type Gate struct {
	// FallbackRungOn: the kill-switch fallback rung is `enabled` (TM_FALLBACK_MODE=enabled; default `off`). `off` is the global-fallback-kill (Rung 2 /
	// Global A): it forces the layer off over every other switch.
	FallbackRungOn bool
	// DPAConfirmed: the operator affirmed the §7.4 DPA (TM_EXTERNAL_DPA_CONFIRMED is exactly "true"; default false). Egress before that is unlawful
	// sub-processing, so it is its own switch.
	DPAConfirmed bool
	// PolicyBlock: the policy the stage runs under carries an `external` block that names a vendor (what buildExternal requires to wire the stage).
	PolicyBlock bool
	// VendorKey: a non-blank value sits in the environment variable the key dial names (TM_EXTERNAL_ZEROBOUNCE_KEY_ENV, default ZEROBOUNCE_API_KEY).
	VendorKey bool
	// AdapterConfig: the adapter would accept its non-secret configuration (base URL, timeout): CheckZeroBounceConfig.
	AdapterConfig bool
	// PolicyOptsIn: that block is enabled and routes at least one residue class (route_when): what runExternal requires before it escalates anything.
	PolicyOptsIn bool
	// SpendCapPositive: the hard per-vendor daily spend cap is above zero (TM_EXTERNAL_DAILY_SPEND_CAP; default 0 = NO calls, enforced by Decide).
	SpendCapPositive bool
}

// Wirable reports whether the stage is BUILT: everything buildExternal requires to construct the vendor adapter. A wired stage with a zero cap exists
// but refuses every call (Decide), which is why Wirable and Reachable differ.
func (g Gate) Wirable() bool {
	return g.FallbackRungOn && g.DPAConfirmed && g.PolicyBlock && g.VendorKey && g.AdapterConfig
}

// Reachable reports whether a vendor answer can happen now: the stage is built AND the policy escalates AND the daily cap allows a call. It is the field
// `vendor_fallback.reachable` of GET /v1/describe.
func (g Gate) Reachable() bool {
	return g.Wirable() && g.PolicyOptsIn && g.SpendCapPositive
}

// Closed returns the names of the switches that are OFF, in a fixed order (empty when Reachable). The names are for the operator's log and for tests;
// they are never published to a caller (PROJECT_RULES §3: no mechanics or cost structure in a caller-facing field).
func (g Gate) Closed() []string {
	var out []string
	for _, sw := range []struct {
		name string
		on   bool
	}{
		{"fallback_rung", g.FallbackRungOn},
		{"dpa_confirmed", g.DPAConfirmed},
		{"policy_external_block", g.PolicyBlock},
		{"vendor_key", g.VendorKey},
		{"adapter_config", g.AdapterConfig},
		{"policy_opts_in", g.PolicyOptsIn},
		{"daily_spend_cap", g.SpendCapPositive},
	} {
		if !sw.on {
			out = append(out, sw.name)
		}
	}
	return out
}

// ResidueClasses returns the closed set of the four residue classes (§4.1), in declaration order. Classify only ever returns one of them.
func ResidueClasses() []ResidueClass {
	return []ResidueClass{ResidueCatchAll, ResidueProviderNoSMTP, ResidueRetryExhausted, ResidueGaveUpRateLimited}
}

// PolicyOptsIn reports whether a policy's `external` block escalates anything at all: it is enabled AND its route_when names at least one of the four
// residue classes. runExternal calls it (then RouteWhenAllows for the particular class) and Gate.PolicyOptsIn is built from it, so the policy half of the
// question is answered in one place.
func PolicyOptsIn(enabled bool, routeWhen []string) bool {
	if !enabled {
		return false
	}
	for _, c := range ResidueClasses() {
		if RouteWhenAllows(routeWhen, c) {
			return true
		}
	}
	return false
}

// PolicyNamesVendor reports whether a policy's `external` block names a vendor: what buildExternal requires before it wires the stage.
func PolicyNamesVendor(vendor string) bool { return vendor != "" }

// SpendCapAllowsCalls reports whether a hard daily cap lets ANY call through (a cap of 0 or less means none). Decide enforces the cap per call from the
// same number; Gate.SpendCapPositive is built from this.
func SpendCapAllowsCalls(cap int) bool { return cap > 0 }
