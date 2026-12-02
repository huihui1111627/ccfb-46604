package core

import (
	"testing"

	"homestay-pd/ipnet"
)

func TestPoolAllocateNoOverlap(t *testing.T) {
	pool := NewPool(ipnet.MustParsePrefix("2001:db8::/48"))
	granted := map[string]bool{}
	for i := 0; i < 8; i++ {
		res := pool.AllocateBest(string(rune('a'+i)), 51, 100)
		if !res.OK {
			t.Fatalf("alloc %d failed: %s", i, res.Reason)
		}
		if granted[res.Prefix.String()] {
			t.Fatalf("duplicate grant %s", res.Prefix)
		}
		granted[res.Prefix.String()] = true
	}
	// Verify leaves never overlap pairwise.
	rows := pool.Snapshot()
	for i := range rows {
		for j := i + 1; j < len(rows); j++ {
			if rows[i].Prefix.Overlaps(rows[j].Prefix) {
				t.Fatalf("overlap %s vs %s", rows[i].Prefix, rows[j].Prefix)
			}
		}
	}
}

func TestPoolClosestFit(t *testing.T) {
	pool := NewPool(ipnet.MustParsePrefix("2001:db8::/48"))
	// Occupy one half of each /49 so no contiguous /49 remains, but two /50
	// free blocks do. A /49 request must get the closest /50 fit and be
	// flagged as not exactly satisfiable.
	r1 := pool.AllocateExact("a", 50, 100) // 2001:db8::/50
	r2 := pool.AllocateExact("b", 50, 100) // 2001:db8:0:8000::/50
	r3 := pool.AllocateExact("c", 50, 100) // 2001:db8:0:10000::/50
	for _, r := range []AllocResult{r1, r2, r3} {
		if !r.OK {
			t.Fatal(r.Reason)
		}
	}
	res := pool.AllocateBest("d", 49, 100)
	if !res.OK || res.ExactPossible || res.GrantedLen != 50 {
		t.Fatalf("closest fit broken: %+v", res)
	}
}

func TestPoolExactReportsMaxOffer(t *testing.T) {
	pool := NewPool(ipnet.MustParsePrefix("2001:db8::/48"))
	_ = pool.AllocateExact("a", 49, 100)
	res := pool.AllocateExact("b", 49, 100) // other /49 exists -> OK
	if !res.OK {
		t.Fatal("second /49 should fit")
	}
	fail := pool.AllocateExact("c", 49, 100)
	if fail.OK || fail.MaxAvailLen != 255 {
		t.Fatalf("exhaustion reporting wrong: %+v", fail)
	}
}

func TestPoolReleaseMerges(t *testing.T) {
	pool := NewPool(ipnet.MustParsePrefix("2001:db8::/48"))
	// Allocate both /49 halves, then release them: the full /48 must reform.
	r1 := pool.AllocateExact("a", 49, 100)
	r2 := pool.AllocateExact("b", 49, 100)
	if !r1.OK || !r2.OK {
		t.Fatal("setup failed")
	}
	// Release in allocation order's reverse; releasing the first /49 would
	// merge the pair and invalidate the second leaf's handle.
	if !pool.Release(r2.Prefix) || !pool.Release(r1.Prefix) {
		t.Fatal("release failed")
	}
	rows := pool.Snapshot()
	if len(rows) != 1 || rows[0].State != StateFree {
		t.Fatalf("siblings did not merge: %+v", rows)
	}
}

func TestPoolExcludeAndRenumberTargets(t *testing.T) {
	pool := NewPool(ipnet.MustParsePrefix("2001:db8::/48"))
	r1 := pool.AllocateExact("hs-1", 50, 100)
	affected, err := pool.Exclude(r1.Prefix, "RESERVED")
	if err != nil {
		t.Fatal(err)
	}
	if len(affected) != 1 || affected[0].ClientID != "hs-1" {
		t.Fatalf("affected leases wrong: %+v", affected)
	}
	// Excluded space must never be handed out.
	res := pool.AllocateBest("hs-2", 48, 100)
	if res.OK && res.Prefix.Overlaps(r1.Prefix) {
		t.Fatal("allocation inside exclusion")
	}
	if err := pool.Unexclude(r1.Prefix); err != nil {
		t.Fatal(err)
	}
	// After lifting, the block is free again and allocatable.
	back := pool.AllocateExact("hs-3", 50, 100)
	if !back.OK {
		t.Fatalf("space did not return: %+v", back)
	}
}

func TestPoolHoldAndPromote(t *testing.T) {
	pool := NewPool(ipnet.MustParsePrefix("2001:db8::/48"))
	old := pool.AllocateExact("hs-1", 50, 100)
	if !old.OK {
		t.Fatal(old.Reason)
	}
	held := pool.Hold("hs-1", 50, 200)
	if !held.OK {
		t.Fatal(held.Reason)
	}
	if !pool.PromoteHeld(held.Prefix, 300) {
		t.Fatal("promote failed")
	}
	if !pool.Release(old.Prefix) {
		t.Fatal("old lease release failed")
	}
	if l, ok := pool.Lease(held.Prefix); !ok || l.Expires != 300 {
		t.Fatal("promoted lease missing")
	}
}
