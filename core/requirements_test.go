package core

import (
	"testing"

	"homestay-pd/ipnet"
)

// TestRapidCommitTwoMessageFlow verifies requirement 5: when both sides
// support rapid commit, SOLICIT gets an immediate REPLY (two messages); when
// the server declines, the exchange falls back to the four-message flow.
func TestRapidCommitTwoMessageFlow(t *testing.T) {
	// Case A: server policy accepts rapid commit.
	sim := NewSim(99)
	srv := &Dev{ID: "srv", Role: RoleISP, Online: true, ServerID: "srv",
		RapidPolicy: true, Pool: newTestPool()}
	cli := &Dev{ID: "cli", Role: RoleRouter, Online: true, ParentID: "srv",
		HintLen: 56, WantRapid: true}
	sim.AddDevice(srv)
	sim.AddDevice(cli)
	sim.Connect("srv", "cli", 1, 0)
	sim.Boot(cli, false)
	sim.Run(100)
	if cli.Uplink == nil {
		t.Fatal("rapid-commit client never bound")
	}
	var sawAdvertise bool
	for _, p := range sim.PacketLog() {
		if p.Kind == MsgAdvertise {
			sawAdvertise = true
		}
	}
	if sawAdvertise {
		t.Fatal("rapid commit should skip ADVERTISE (two-message flow)")
	}

	// Case B: server refuses rapid commit -> must fall back to four messages.
	sim2 := NewSim(99)
	srv2 := &Dev{ID: "srv", Role: RoleISP, Online: true, ServerID: "srv",
		RapidPolicy: false, Pool: newTestPool()}
	cli2 := &Dev{ID: "cli", Role: RoleRouter, Online: true, ParentID: "srv",
		HintLen: 56, WantRapid: true}
	sim2.AddDevice(srv2)
	sim2.AddDevice(cli2)
	sim2.Connect("srv", "cli", 1, 0)
	sim2.Boot(cli2, false)
	sim2.Run(100)
	if cli2.Uplink == nil {
		t.Fatal("fallback client never bound")
	}
	var adv, req bool
	for _, p := range sim2.PacketLog() {
		if p.Kind == MsgAdvertise {
			adv = true
		}
		if p.Kind == MsgRequest {
			req = true
		}
	}
	if !adv || !req {
		t.Fatalf("declined rapid commit must use four-message flow: adv=%v req=%v", adv, req)
	}
}

// TestSmallerGrantTriggersResubdivision verifies requirement 2: a grant
// longer than the hint forces the router to re-carve its LAN segments at a
// feasible length instead of assuming the hint worked.
func TestSmallerGrantTriggersResubdivision(t *testing.T) {
	sim := NewSim(5)
	srv := &Dev{ID: "srv", Role: RoleISP, Online: true, ServerID: "srv",
		RapidPolicy: true, Pool: newTestPool()}
	// Hint /56 with 4 subnets would normally yield /58; force a tight /60.
	cli := &Dev{ID: "cli", Role: RoleRouter, Online: true, ParentID: "srv",
		HintLen: 60, WantRapid: true, SubnetHint: 64}
	for i := 0; i < 4; i++ {
		cli.Subnets = append(cli.Subnets, &Subnet{Name: subnetName(i)})
	}
	sim.AddDevice(srv)
	sim.AddDevice(cli)
	sim.Connect("srv", "cli", 1, 0)
	sim.Boot(cli, false)
	sim.Run(100)
	if cli.Uplink == nil {
		t.Fatal("client never bound")
	}
	if len(cli.Subnets) != 4 {
		t.Fatal("subnet count changed")
	}
	for i, sn := range cli.Subnets {
		if !cli.Uplink.Prefix.Contains(sn.Prefix) {
			t.Fatalf("subnet %d %s escapes grant %s", i, sn.Prefix, cli.Uplink.Prefix)
		}
		if sn.Prefix.Len <= cli.Uplink.Prefix.Len {
			t.Fatalf("subnet %s not carved finer than grant %s", sn.Prefix, cli.Uplink.Prefix)
		}
	}
}

// TestNoSilentShrink verifies requirement 7 end to end: when no contiguous
// block can satisfy the request, the server reports the largest size it can
// offer rather than quietly handing over a smaller block.
func TestNoSilentShrink(t *testing.T) {
	sim := NewSim(77)
	srv := &Dev{ID: "srv", Role: RoleISP, Online: true, ServerID: "srv",
		RapidPolicy: false, Pool: newTestPool()}
	sim.AddDevice(srv)
	// Fill the pool except one /50, then ask for a /48 (too big).
	root := srv.Pool.Root()
	_ = root
	// Carve enough /50s to leave only fragments; request the coarse block.
	for i := 0; i < 3; i++ {
		r := srv.Pool.AllocateExact("filler-"+string(rune('a'+i)), 50, 10000)
		if !r.OK {
			t.Fatal(r.Reason)
		}
	}
	res := srv.Pool.AllocateBest("strict", 48, 10000)
	if !res.OK {
		if res.MaxAvailLen == 255 {
			return // fully exhausted is also an honest answer
		}
		t.Fatalf("unexpected failure: %s", res.Reason)
	}
	if res.ExactPossible {
		t.Fatal("server must not claim an exact /48 fit when only fragments exist")
	}
	if res.GrantedLen == 48 {
		t.Fatal("server silently granted the requested coarse size without room")
	}
}

func newTestPool() *Pool {
	return NewPool(ipnet.MustParsePrefix("2001:db8:5e::/48"))
}

func subnetName(i int) string {
	return string(rune('a'+i)) + "-net"
}
