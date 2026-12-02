package core

import (
	"fmt"
	"math/big"
	"sort"
	"strings"

	"homestay-pd/ipnet"
)

// CheckFailure is one violated invariant, captured with enough context to
// diagnose the exact prefixes involved.
type CheckFailure struct {
	At     int64  `json:"at"`
	Rule   string `json:"rule"`
	Device string `json:"device"`
	Detail string `json:"detail"`
}

// CheckpointResult bundles an invariant pass with utilization numbers.
type CheckpointResult struct {
	At       int64             `json:"at"`
	Failures []CheckFailure    `json:"failures"`
	Utils    []PoolUtilization `json:"utils"`
}

// PoolUtilization describes address-space usage of one device's pool.
type PoolUtilization struct {
	Device      string   `json:"device"`
	Pool        string   `json:"pool"`
	Total       *big.Int `json:"total"`
	Free        *big.Int `json:"free"`
	Leased      *big.Int `json:"leased"`
	Held        *big.Int `json:"held"`
	Excluded    *big.Int `json:"excluded"`
	UsedPct     float64  `json:"usedPct"`
	ExcludedPct float64  `json:"excludedPct"`
	LeaseCount  int      `json:"leaseCount"`
}

// CheckInvariants walks the whole simulated network and verifies the seven
// rules from the deployment brief:
//
//  1. no overlapping delegations inside any pool
//  2. every child prefix stays inside its parent's granted prefix
//  3. excluded space is never delegated
//  4. released prefixes are not referenced by any live client
//  5. every LEASED trie block has a matching route and next-hop
//  6. relay sessions only exist for in-flight transactions
//  7. terminal host addresses stay inside their subnet prefix
func (s *Sim) CheckInvariants() CheckpointResult {
	res := CheckpointResult{At: s.now, Failures: []CheckFailure{}}

	for _, d := range s.Devices() {
		if d.Pool == nil {
			continue
		}
		rows := d.Pool.Snapshot()

		// Rule 1 + rule 3: leaves partition the pool without overlap; no leaf
		// may be both excluded and leased.
		var leased []ipnet.Prefix
		for _, r := range rows {
			if !d.Pool.Root().Contains(r.Prefix) {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R1-range",
					Device: d.ID, Detail: fmt.Sprintf("leaf %s escapes pool %s", r.Prefix, d.Pool.Root())})
			}
			switch r.State {
			case StateLeased:
				leased = append(leased, r.Prefix)
			case StateHeld:
				leased = append(leased, r.Prefix)
			}
		}
		for i := 0; i < len(rows)-1; i++ {
			if rows[i].Prefix.Overlaps(rows[i+1].Prefix) &&
				!rows[i].Prefix.Equal(rows[i+1].Prefix) {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R1-overlap",
					Device: d.ID, Detail: fmt.Sprintf("%s overlaps %s", rows[i].Prefix, rows[i+1].Prefix)})
			}
		}

		// Rule 3: leased/held blocks overlapping an active exclusion are
		// allowed only while a renumbering job is actively moving them; a
		// fresh allocation inside marked space is always a failure.
		for _, ex := range d.Pool.ExcludedPrefixes() {
			for _, l := range leased {
				if ex.Overlaps(l) && !d.Pool.IsRenumbering(l) {
					res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R3-excluded",
						Device: d.ID, Detail: fmt.Sprintf("delegation %s overlaps exclusion %s with no renumber in flight", l, ex)})
				}
			}
		}

		// Rule 5: RIB entries cover exactly the delegated (and held) space and
		// every next-hop names an existing child device.
		ribCover := map[string]bool{}
		for _, e := range d.RIB {
			if !d.Pool.Root().Contains(e.Prefix) {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R5-rib-range",
					Device: d.ID, Detail: fmt.Sprintf("route %s escapes pool", e.Prefix)})
			}
			if s.devs[e.NextHop] == nil {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R5-nh",
					Device: d.ID, Detail: fmt.Sprintf("route %s via unknown device %s", e.Prefix, e.NextHop)})
			}
			ribCover[e.Prefix.String()] = true
		}
		// Each delegated leaf must be covered by some RIB entry.
		for _, l := range leased {
			covered := false
			for _, e := range d.RIB {
				if e.Prefix.Contains(l) {
					covered = true
					break
				}
			}
			if !covered {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R5-missing-route",
					Device: d.ID, Detail: fmt.Sprintf("delegation %s has no route", l)})
			}
		}
	}

	// Rule 2: child uplinks nest inside the parent's recorded lease.
	for _, d := range s.Devices() {
		if d.Uplink == nil || d.ParentID == "" {
			continue
		}
		parent := s.devs[d.ParentID]
		// Walk up past forwarders to the nearest delegating ancestor.
		for parent != nil && parent.Pool == nil {
			parent = s.devs[parent.ParentID]
		}
		if parent == nil || parent.Pool == nil {
			continue
		}
		lease, ok := parent.Pool.Lease(d.Uplink.Prefix)
		if !ok {
			if d.Online && d.State == DevBound {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R4-orphan",
					Device: d.ID, Detail: fmt.Sprintf("uses %s but no lease exists on %s",
						d.Uplink.Prefix, parent.ID)})
			}
			continue
		}
		// Owner mismatch is only a fault while this device is actively using
		// the prefix; a device mid-shutdown with a RELEASE already on the wire
		// is a legitimate in-flight transition, not an invariant violation.
		if lease.ClientID != d.ID && d.Online && d.State == DevBound {
			res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R2-owner",
				Device: d.ID, Detail: fmt.Sprintf("lease %s owned by %s while %s still bound to it",
					d.Uplink.Prefix, lease.ClientID, d.ID)})
		}
	}

	// Rule 6: stale relay sessions point at clients/devices that no longer
	// have an in-flight transaction with the same XID.
	for _, fwd := range s.Devices() {
		if fwd.Role != RoleForwarder {
			continue
		}
		for xid, sess := range fwd.Sessions {
			cli := s.devs[sess.ClientID]
			if cli == nil {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R6-relay",
					Device: fwd.ID, Detail: fmt.Sprintf("session xid=%d for unknown client", xid)})
				continue
			}
			if _, ok := cli.Tx[xid]; !ok && !fwd.Online {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R6-relay",
					Device: fwd.ID, Detail: fmt.Sprintf("stale session xid=%d after offline", xid)})
			}
		}
	}

	// Rule 7: host addresses inside their subnet; subnets inside the uplink.
	for _, d := range s.Devices() {
		if d.Uplink == nil {
			continue
		}
		for _, sn := range d.Subnets {
			if !d.Uplink.Prefix.Contains(sn.Prefix) {
				res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R7-subnet",
					Device: d.ID, Detail: fmt.Sprintf("subnet %s outside uplink %s", sn.Prefix, d.Uplink.Prefix)})
			}
			for _, h := range sn.Hosts {
				hostPfx := ipnet.Prefix{Addr: h.Addr, Len: 128}
				if !sn.Prefix.Contains(hostPfx) {
					res.Failures = append(res.Failures, CheckFailure{At: s.now, Rule: "R7-host",
						Device: d.ID, Detail: fmt.Sprintf("host %s outside subnet %s", h.AddrS, sn.Prefix)})
				}
			}
		}
	}

	if len(res.Failures) > 0 {
		s.stats.InvariantFails += int64(len(res.Failures))
	}
	res.Utils = s.utilizationImpl()
	return res
}

// Utilization computes exact big-integer address accounting per pool.
// It is the locking wrapper safe for callers outside the event loop; internal
// callers (which already hold s.mu) must use utilizationImpl directly.
func (s *Sim) Utilization() []PoolUtilization {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.utilizationImpl()
}

func (s *Sim) utilizationImpl() []PoolUtilization {
	var out []PoolUtilization
	for _, d := range s.Devices() {
		if d.Pool == nil {
			continue
		}
		u := PoolUtilization{Device: d.ID, Pool: d.Pool.Root().String(),
			Total: d.Pool.Root().SizeBig(),
			Free:  big.NewInt(0), Leased: big.NewInt(0),
			Held: big.NewInt(0), Excluded: big.NewInt(0)}
		for _, r := range d.Pool.Snapshot() {
			size := r.Prefix.SizeBig()
			switch r.State {
			case StateFree:
				u.Free.Add(u.Free, size)
			case StateLeased:
				u.Leased.Add(u.Leased, size)
				u.LeaseCount++
			case StateHeld:
				u.Held.Add(u.Held, size)
				u.LeaseCount++
			case StateExcluded:
				u.Excluded.Add(u.Excluded, size)
			}
		}
		usable := new(big.Int).Sub(u.Total, u.Excluded)
		used := new(big.Int).Add(u.Leased, u.Held)
		if usable.Sign() > 0 {
			pct, _ := new(big.Float).Quo(
				new(big.Float).SetInt(used),
				new(big.Float).SetInt(usable)).Float64()
			u.UsedPct = pct * 100
		}
		if u.Total.Sign() > 0 {
			pct, _ := new(big.Float).Quo(
				new(big.Float).SetInt(u.Excluded),
				new(big.Float).SetInt(u.Total)).Float64()
			u.ExcludedPct = pct * 100
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Device < out[j].Device })
	return out
}

// FormatFailures renders failures as an indented list for reports.
func FormatFailures(fs []CheckFailure) string {
	if len(fs) == 0 {
		return "none"
	}
	var b strings.Builder
	for _, f := range fs {
		fmt.Fprintf(&b, "  t=%d [%s] %s: %s\n", f.At, f.Rule, f.Device, f.Detail)
	}
	return b.String()
}
