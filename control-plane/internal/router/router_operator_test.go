package router

// router_operator_test.go — what the operator API's node actions (ADR-0026) mean to the router. Each refusal is paired with the SAME node and setup routing normally, so a router that
// refused everything (or nothing) cannot pass.

import (
	"context"
	"testing"

	"github.com/coldmail-verify/control-plane/internal/audit"
	"github.com/coldmail-verify/control-plane/internal/store"
)

func TestSMTPRoute_DrainedNodeGetsNoNewWork(t *testing.T) {
	reg, h := eligibleSetup()
	if res := reg.SMTPRoute(context.Background(), Plan{Domain: "acme.com"}, h, fc()); res.Err != nil {
		t.Fatalf("CONTROL: the undrained node must route: %v", res.Err)
	}
	n := h.byID["n1"]
	n.Drained = true // verify.nodes.enabled = false
	h.byID["n1"] = n
	res := reg.SMTPRoute(context.Background(), Plan{Domain: "acme.com"}, h, fc())
	if res.Err != ErrNoEligibleNode {
		t.Fatalf("a drained node must be excluded, got err=%v node=%v", res.Err, res.Node.ID)
	}
	if res.PerNode["n1"] != audit.SkipNotActive {
		t.Fatalf("a drain is the operator switch (not_active), got %q", res.PerNode["n1"])
	}
	// A drain is a capacity gap, never a health failure: the signal must not say audit_red.
	if res.SkipToken != "no_eligible_node" {
		t.Fatalf("skip token = %q, want no_eligible_node (a drained node is not an audit failure)", res.SkipToken)
	}
	// Undrain: routable again at the very next decision (the router reads the row each time).
	n.Drained = false
	h.byID["n1"] = n
	if res := reg.SMTPRoute(context.Background(), Plan{Domain: "acme.com"}, h, fc()); res.Err != nil {
		t.Fatalf("after the undrain the node must route again: %v", res.Err)
	}
}

func TestSMTPRoute_OperatorQuarantineHoldsWhateverTheLifecycleSays(t *testing.T) {
	reg, h := eligibleSetup()
	n := h.byID["n1"]
	n.OperatorQuarantined = true // the node's lifecycle status is still "active", green and fresh
	h.byID["n1"] = n
	res := reg.SMTPRoute(context.Background(), Plan{Domain: "acme.com"}, h, fc())
	if res.Err != ErrNoEligibleNode || res.PerNode["n1"] != audit.SkipNotActive {
		t.Fatalf("an operator quarantine must exclude an otherwise perfect node: err=%v reason=%q", res.Err, res.PerNode["n1"])
	}
	n.OperatorQuarantined = false
	h.byID["n1"] = n
	if res := reg.SMTPRoute(context.Background(), Plan{Domain: "acme.com"}, h, fc()); res.Err != nil {
		t.Fatalf("CONTROL: with the hold lifted the node routes: %v", res.Err)
	}
}

func TestSMTPRoute_DrainedNodeLeavesItsPeersAlone(t *testing.T) {
	nodes := []Node{
		{ID: "a", BaseURL: "http://a", Enabled: true, PublicEgressIP: "203.0.113.10"},
		{ID: "b", BaseURL: "http://b", Enabled: true, PublicEgressIP: "203.0.113.11"},
	}
	reg := New(nodes, nil)
	green := func(id, ip string, drained bool) store.NodeHealth {
		return store.NodeHealth{NodeID: id, Status: "active", AuditStatus: "green", Port25Open: true, LastAuditAt: t0, LastAuditHostIP: ip, Drained: drained}
	}
	h := fakeHealth{byID: map[string]store.NodeHealth{"a": green("a", "203.0.113.10", true), "b": green("b", "203.0.113.11", false)}}
	for i := 0; i < 20; i++ {
		res := reg.SMTPRoute(context.Background(), Plan{Domain: "d" + string(rune('a'+i)) + ".com"}, h, fc())
		if res.Err != nil || res.Node.ID != "b" {
			t.Fatalf("with a drained, every check must go to b: got %v err=%v", res.Node.ID, res.Err)
		}
	}
}

func TestSMTPRoute_ReportsTheNodesCapOverride(t *testing.T) {
	reg, h := eligibleSetup()
	if res := reg.SMTPRoute(context.Background(), Plan{Domain: "acme.com"}, h, fc()); res.WarmupCapOverride != 0 {
		t.Fatalf("a node nobody set a cap on must report none, got %d", res.WarmupCapOverride)
	}
	n := h.byID["n1"]
	n.WarmupCapOverride = 123
	h.byID["n1"] = n
	if res := reg.SMTPRoute(context.Background(), Plan{Domain: "acme.com"}, h, fc()); res.WarmupCapOverride != 123 {
		t.Fatalf("the picked node's cap override = %d, want 123", res.WarmupCapOverride)
	}
}
