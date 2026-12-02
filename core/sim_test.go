package core

import (
	"testing"

	"homestay-pd/ipnet"
)

// TestEndToEndDelegation builds a small topology (ISP -> root -> forwarder ->
// two routers), runs the whole protocol with loss, and checks the final tree
// satisfies every invariant.
func TestEndToEndDelegation(t *testing.T) {
	cfg := ScenarioConfig{
		Seed: 42, InitialHouses: 4, MaxHouses: 8, Duration: 2000,
		Forwarders: 2, LossPct: 30, SubnetsPer: 3,
		ISPPool: "2001:db8:100::/40", RootPool: "2001:db8:100::/48",
	}
	sim, err := BuildScenario(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sim.Run(cfg.Duration + 500)

	res := sim.CheckInvariants()
	if len(res.Failures) != 0 {
		t.Fatalf("invariant failures:\n%s", FormatFailures(res.Failures))
	}
	root := sim.Dev("root")
	if root.Uplink == nil || root.Uplink.Prefix.Len != 48 {
		t.Fatalf("root never bound: %+v", root.Uplink)
	}
	if len(root.Pool.ActiveLeases()) == 0 {
		t.Fatal("root delegated nothing")
	}
	for _, d := range sim.Devices() {
		if d.Role != RoleRouter {
			continue
		}
		if !d.Online || d.Uplink == nil {
			t.Fatalf("router %s not bound (state=%s)", d.ID, d.State)
		}
		if len(d.Subnets) != 3 {
			t.Fatalf("%s lost subnets", d.ID)
		}
	}
	stats := sim.StatsSnapshot()
	if stats.PacketsDropped == 0 {
		t.Fatal("30% loss configured but no drops recorded")
	}
	if stats.Retransmits == 0 {
		t.Fatal("drops happened but no retransmissions")
	}
}

// TestExhaustionReportsMaxOffer makes the root pool tiny so a request must
// fail with NO_PREFIX_AVAIL carrying the largest available block size.
func TestExhaustionReportsMaxOffer(t *testing.T) {
	sim := NewSim(7)
	isp := &Dev{ID: "isp", Role: RoleISP, Online: true, ServerID: "isp",
		Pool: NewPool(ipnet.MustParsePrefix("2001:db8::/48"))}
	sim.AddDevice(isp)
	// Fill the pool completely with /49s.
	a := isp.Pool.AllocateExact("a", 49, 1000)
	b := isp.Pool.AllocateExact("b", 49, 1000)
	if !a.OK || !b.OK {
		t.Fatal("setup alloc failed")
	}
	res := isp.Pool.AllocateExact("c", 56, 1000)
	if res.OK || res.MaxAvailLen != 255 {
		t.Fatalf("full pool must report exhaustion: %+v", res)
	}
	// Free one half: the largest block available anywhere is now /49.
	isp.Pool.Release(a.Prefix)
	big := isp.Pool.largestFree()
	if big == nil || big.prefix.Len != 49 {
		t.Fatalf("largest free block should be /49, got %+v", big)
	}
	// A /48 request cannot fit: the closest offer must be reported, not
	// silently shrunk.
	fail := isp.Pool.AllocateExact("c", 48, 1000)
	if fail.OK || fail.MaxAvailLen != 49 {
		t.Fatalf("oversized request must report /49 ceiling: %+v", fail)
	}
	// A /56 request still fits inside the free /49 and is split out.
	small := isp.Pool.AllocateExact("c", 56, 1000)
	if !small.OK || small.GrantedLen != 56 {
		t.Fatalf("splittable request should succeed: %+v", small)
	}
}

// TestRenumberOnExclusion verifies the full reconfigure dance through a
// nested forwarder path.
func TestRenumberOnExclusion(t *testing.T) {
	sim := NewSim(11)
	isp := &Dev{ID: "isp", Role: RoleISP, Online: true, ServerID: "isp",
		Pool: NewPool(ipnet.MustParsePrefix("2001:db8::/48"))}
	root := &Dev{ID: "root", Role: RoleRoot, Online: true, ServerID: "root",
		ParentID: "isp", HintLen: 50, RapidPolicy: true,
		Pool: NewPool(ipnet.MustParsePrefix("2001:db8::/50"))}
	fwd := &Dev{ID: "fwd-1", Role: RoleForwarder, Online: true, ParentID: "root"}
	hs := &Dev{ID: "hs-1", Role: RoleRouter, Online: true, ParentID: "fwd-1",
		HintLen: 52, SubnetHint: 64}
	hs.Subnets = []*Subnet{{Name: "wifi"}, {Name: "cam"}}
	for _, d := range []*Dev{isp, root, fwd, hs} {
		sim.AddDevice(d)
	}
	sim.Connect("isp", "root", 1, 0)
	sim.Connect("root", "fwd-1", 1, 0)
	sim.Connect("fwd-1", "hs-1", 1, 0)
	sim.Boot(root, false)
	sim.Boot(hs, false)
	sim.Run(500)
	if hs.Uplink == nil {
		t.Fatal("hs never got a prefix")
	}
	old := hs.Uplink.Prefix
	// Mark the granted block excluded on the root and expect renumbering.
	if err := sim.ApplyExclusion(root, old, "TEST-MARK"); err != nil {
		t.Fatal(err)
	}
	sim.Run(sim.Now() + 500)
	if hs.Uplink == nil || hs.Uplink.Prefix.Equal(old) {
		t.Fatalf("renumber did not move prefix: old=%s new=%v", old, hs.Uplink)
	}
	if _, ok := root.Pool.Lease(old); ok {
		t.Fatal("old prefix still leased after renumber")
	}
	res := sim.CheckInvariants()
	if len(res.Failures) != 0 {
		t.Fatalf("invariants after renumber:\n%s", FormatFailures(res.Failures))
	}
}

// TestDeterminism proves two runs with the same seed produce identical logs.
func TestDeterminism(t *testing.T) {
	cfg := DefaultScenarioConfig()
	run := func() []PktRecord {
		sim, err := BuildScenario(cfg)
		if err != nil {
			t.Fatal(err)
		}
		sim.Run(cfg.Duration)
		return sim.PacketLog()
	}
	a := run()
	b := run()
	if len(a) != len(b) {
		t.Fatalf("log lengths differ: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("first divergence at packet %d:\n%+v\n%+v", i, a[i], b[i])
		}
	}
}
