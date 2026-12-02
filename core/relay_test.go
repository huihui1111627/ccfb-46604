package core

import (
	"testing"

	"homestay-pd/ipnet"
)

// TestNestedRelayReturnPath verifies requirement 3 across three nested
// forwarding devices: the request accumulates RELAY-FORW capsules at every
// hop, and the reply must unwind the exact reverse chain to reach the
// originating router.
func TestNestedRelayReturnPath(t *testing.T) {
	sim := NewSim(321)
	isp := &Dev{ID: "isp", Role: RoleISP, Online: true, ServerID: "isp",
		RapidPolicy: true, Pool: NewPool(ipnet.MustParsePrefix("2001:db8::/48"))}
	sim.AddDevice(isp)

	// Chain: isp -> root -> fwd1 -> fwd2 -> fwd3 -> hs.
	root := &Dev{ID: "root", Role: RoleRoot, Online: true, ParentID: "isp",
		HintLen: 50, WantRapid: true, ServerID: "root", RapidPolicy: false,
		Pool: NewPool(ipnet.MustParsePrefix("2001:db8::/50"))}
	sim.AddDevice(root)
	sim.Connect("isp", "root", 1, 0)

	parent := "root"
	for i := 1; i <= 3; i++ {
		fid := "fwd" + string(rune('0'+i))
		f := &Dev{ID: fid, Role: RoleForwarder, Online: true, ParentID: parent}
		sim.AddDevice(f)
		sim.Connect(parent, fid, 1, 0)
		parent = fid
	}
	hs := &Dev{ID: "hs", Role: RoleRouter, Online: true, ParentID: parent,
		HintLen: 56, WantRapid: false}
	hs.Subnets = []*Subnet{{Name: "wifi"}, {Name: "cam"}}
	sim.AddDevice(hs)
	sim.Connect(parent, "hs", 1, 0)

	sim.Boot(root, false)
	sim.Boot(hs, false)
	sim.Run(400)

	if hs.Uplink == nil {
		t.Fatal("nested client never received a prefix")
	}
	// The deepest relay must have peeled its capsule and delivered a bare
	// ADVERTISE/REPLY to the client.
	var sawDeepest, sawClient bool
	maxDepth := 0
	for _, p := range sim.PacketLog() {
		if p.Depth > maxDepth {
			maxDepth = p.Depth
		}
		if p.To == "hs" && p.From == "fwd3" && (p.Kind == MsgAdvertise || p.Kind == MsgReply) {
			sawDeepest = true
		}
		if p.To == "hs" {
			sawClient = true
		}
	}
	if maxDepth != 3 {
		t.Fatalf("expected 3-layer capsule nesting, saw max %d", maxDepth)
	}
	if !sawDeepest || !sawClient {
		t.Fatalf("reply did not unwind the full relay chain to the originator: deepest=%v client=%v",
			sawDeepest, sawClient)
	}
	// All relay sessions must be cleaned up after the transaction completes.
	for _, id := range []string{"fwd1", "fwd2", "fwd3"} {
		if len(sim.Dev(id).Sessions) != 0 {
			t.Fatalf("%s leaked %d relay sessions", id, len(sim.Dev(id).Sessions))
		}
	}
	if fails := sim.CheckInvariants().Failures; len(fails) != 0 {
		t.Fatalf("invariants broken through nested relays:\n%s", FormatFailures(fails))
	}
}

// TestLossyLinkRecovers verifies retransmissions eventually succeed under
// heavy packet loss, exercising the reliability requirement end to end.
func TestLossyLinkRecovers(t *testing.T) {
	sim := NewSim(555)
	isp := &Dev{ID: "isp", Role: RoleISP, Online: true, ServerID: "isp",
		RapidPolicy: true, Pool: NewPool(ipnet.MustParsePrefix("2001:db8::/48"))}
	cli := &Dev{ID: "cli", Role: RoleRouter, Online: true, ParentID: "isp",
		HintLen: 56, WantRapid: false}
	sim.AddDevice(isp)
	sim.AddDevice(cli)
	sim.Connect("isp", "cli", 1, 30) // 30% loss: forces retransmits but stays recoverable
	sim.Boot(cli, false)
	sim.Run(3000)
	if cli.Uplink == nil {
		t.Fatal("client failed to bind even after retransmissions under 30% loss")
	}
	if sim.StatsSnapshot().Retransmits == 0 {
		t.Fatal("30% loss configured but no retransmission was exercised")
	}
}
