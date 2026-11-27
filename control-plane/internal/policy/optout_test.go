package policy

// The second served policy (ADR-0024, the per-user vendor opt-out): the default policy's twin WITHOUT the `external` block. These pin what makes it a twin
// and not a second policy someone could let drift: it is DERIVED from the default's data, differs from it in exactly the one block, shares its version, has
// its own key, and can never escalate to the vendor (the gate's own facts say so).

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestOptOutPolicy_IsTheDefaultsTwinWithoutTheExternalBlock(t *testing.T) {
	def, err := ColdEmailDefinition()
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	twin, err := ColdEmailNoVendorDefinition()
	if err != nil {
		t.Fatalf("twin: %v", err)
	}

	// Its own key, the default's plus "-no-vendor"; the default's version (one constant to bump, so the two cannot be versioned apart).
	if twin.Key != "cold-email-no-vendor" || ColdEmailNoVendorKey != "cold-email-no-vendor" || twin.Key == def.Key {
		t.Errorf("key = %q, want %q and different from the default's %q", twin.Key, "cold-email-no-vendor", def.Key)
	}
	if twin.Version != def.Version || ColdEmailNoVendorVersion != ColdEmailVersion {
		t.Errorf("version = %d (default %d): the twin must carry the default's version", twin.Version, def.Version)
	}

	// The whole difference is the block. CONTROL first: the default has one and opts in; then the twin has none and cannot.
	if def.External == nil || def.OptsOutOfVendor() {
		t.Fatalf("control: the default policy must carry an escalating external block (External=%v)", def.External)
	}
	if twin.External != nil || !twin.OptsOutOfVendor() {
		t.Fatalf("the twin must have NO external block and opt out of the vendor (External=%v)", twin.External)
	}
	if named, in := twin.ExternalGateFacts(); named || in {
		t.Errorf("the gate's facts for the twin = (names vendor %v, opts in %v), want (false, false)", named, in)
	}
	if named, in := def.ExternalGateFacts(); !named || !in {
		t.Errorf("control: the gate's facts for the default = (%v, %v), want (true, true)", named, in)
	}

	// Everything else is the default's, field for field: the default with its key and block replaced IS the twin.
	want := *def
	want.Key, want.External = twin.Key, nil
	if !reflect.DeepEqual(&want, twin) {
		t.Errorf("the twin differs from the default in more than the block:\n default-minus-block %+v\n twin                 %+v", want, *twin)
	}
}

// The data, not just the parsed struct: the twin's JSON is the default's JSON with the one top-level key removed, byte-stable across calls, and a
// reader of the stored row sees no `external` key anywhere.
func TestOptOutPolicy_DataIsTheDefaultsDataMinusExactlyOneKey(t *testing.T) {
	raw, err := ColdEmailNoVendorDefinitionJSON()
	if err != nil {
		t.Fatalf("twin json: %v", err)
	}
	again, _ := ColdEmailNoVendorDefinitionJSON()
	if !bytes.Equal(raw, again) {
		t.Error("the twin's data must be the same bytes on every call (the policies table is immutable per key and version)")
	}
	var twin, def map[string]json.RawMessage
	if err := json.Unmarshal(raw, &twin); err != nil {
		t.Fatalf("twin json does not parse: %v", err)
	}
	if err := json.Unmarshal([]byte(ColdEmailDefinitionJSON), &def); err != nil {
		t.Fatalf("default json does not parse: %v", err)
	}
	if _, ok := twin["external"]; ok {
		t.Fatal("the twin's data has a top-level external key")
	}
	if _, ok := def["external"]; !ok {
		t.Fatal("control: the default's data has a top-level external key")
	}
	// Every other top-level key is present and means the same thing (compared as decoded values, so spacing is not a difference).
	for k, dv := range def {
		if k == "external" {
			continue
		}
		tv, ok := twin[k]
		if !ok {
			t.Errorf("the twin lost the key %q", k)
			continue
		}
		var a, b any
		_ = json.Unmarshal(dv, &a)
		_ = json.Unmarshal(tv, &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("key %q differs between the default and the twin", k)
		}
	}
	if len(twin) != len(def)-1 {
		t.Errorf("the twin has %d top-level keys, the default %d: it must have exactly one fewer", len(twin), len(def))
	}
}

// OptsOutOfVendor is the one reading of "can this policy ever escalate", and it is nil-safe and honest about a half-opted-in block.
func TestOptsOutOfVendor_ReadsThePolicyTheWayTheGateDoes(t *testing.T) {
	def, _ := ColdEmailDefinition()
	disabled := *def
	ext := *def.External
	ext.Enabled = false
	disabled.External = &ext
	noRoutes := *def
	ext2 := *def.External
	ext2.RouteWhen = nil
	noRoutes.External = &ext2
	oneRoute := *def
	ext3 := *def.External
	ext3.RouteWhen = []string{"catch_all"}
	oneRoute.External = &ext3

	var nilDef *Definition
	rows := []struct {
		name string
		d    *Definition
		want bool
	}{
		{"control: the shipped default opts in", def, false},
		{"one routed class still opts in", &oneRoute, false},
		{"no policy at all", nilDef, true},
		{"no external block", &Definition{}, true},
		{"a disabled block", &disabled, true},
		{"a block that routes nothing", &noRoutes, true},
	}
	for _, row := range rows {
		if got := row.d.OptsOutOfVendor(); got != row.want {
			t.Errorf("%s: OptsOutOfVendor = %v, want %v", row.name, got, row.want)
		}
	}
}
