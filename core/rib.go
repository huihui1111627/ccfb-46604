package core

import (
	"sort"

	"homestay-pd/ipnet"
)

// ribFromPool derives the aggregated routing table for a device's pool.
// Recursive rule: when both children of a trie node are delegated (or held)
// for the same next-hop, the two routes merge into the parent prefix.
func ribFromPool(p *Pool) []RIBEntry {
	type frame struct {
		node   *poolNode
		hop    string
		pfx    ipnet.Prefix
		merged bool
	}
	var entries []RIBEntry

	var walk func(n *poolNode) (string, bool)
	walk = func(n *poolNode) (string, bool) {
		if n.leaf() {
			switch n.state {
			case StateLeased, StateHeld:
				return n.holder, true
			default:
				return "", false
			}
		}
		h0, ok0 := walk(n.children[0])
		h1, ok1 := walk(n.children[1])
		if ok0 && ok1 && h0 == h1 {
			// Same next-hop on both halves: merge into the coarser route.
			return h0, true
		}
		// Cannot merge; emit concrete routes for each delegated side.
		if ok0 {
			entries = append(entries, RIBEntry{Prefix: n.children[0].prefix, NextHop: h0})
		}
		if ok1 {
			entries = append(entries, RIBEntry{Prefix: n.children[1].prefix, NextHop: h1})
		}
		return "", false
	}

	hop, ok := walk(p.trie)
	if ok {
		// Entire pool delegated to one client.
		entries = append(entries, RIBEntry{Prefix: p.root, NextHop: hop})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Prefix.Len != entries[j].Prefix.Len {
			return entries[i].Prefix.Len < entries[j].Prefix.Len
		}
		return entries[i].Prefix.Addr.Less(entries[j].Prefix.Addr)
	})
	return entries
}

// refreshRIB recomputes the device's routing table after a pool mutation and
// emits ADD / WITHDRAW events for every difference. Withdraws are logged
// before adds so a renumber never shows two routes for the same space.
func (s *Sim) refreshRIB(d *Dev, reason string) {
	if d.Pool == nil {
		return
	}
	want := ribFromPool(d.Pool)
	have := map[string]RIBEntry{}
	for _, e := range d.RIB {
		have[e.Prefix.String()] = e
	}
	wantSet := map[string]bool{}

	var withdraws, adds []RIBEntry
	for _, e := range want {
		wantSet[e.Prefix.String()] = true
		if old, ok := have[e.Prefix.String()]; !ok || old.NextHop != e.NextHop {
			if ok {
				withdraws = append(withdraws, old)
			}
			adds = append(adds, e)
		}
	}
	for k, old := range have {
		if !wantSet[k] {
			withdraws = append(withdraws, old)
		}
	}
	sort.Slice(withdraws, func(i, j int) bool {
		return withdraws[i].Prefix.Addr.Less(withdraws[j].Prefix.Addr)
	})
	for _, e := range withdraws {
		d.RIBLog = append(d.RIBLog, RIBEvent{At: s.now, Action: "WITHDRAW",
			Prefix: e.Prefix.String(), NextHop: e.NextHop, Reason: reason})
		s.stats.RIBWithdraws++
	}
	for _, e := range adds {
		d.RIBLog = append(d.RIBLog, RIBEvent{At: s.now, Action: "ADD",
			Prefix: e.Prefix.String(), NextHop: e.NextHop, Reason: reason})
		s.stats.RIBAdds++
	}
	d.RIB = want
}
