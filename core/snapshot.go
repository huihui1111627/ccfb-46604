package core

import (
	"sort"
)

// TreeNode is one node of the JSON address-allocation tree rendered in the UI.
type TreeNode struct {
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	Role     string      `json:"role"`
	Online   bool        `json:"online"`
	State    string      `json:"state"`
	ParentID string      `json:"parentId,omitempty"`
	Pool     string      `json:"pool,omitempty"`
	Leaves   []LeafView  `json:"leaves,omitempty"`
	Uplink   *LeaseViewJ `json:"uplink,omitempty"`
	Subnets  []SubnetJ   `json:"subnets,omitempty"`
	Children []*TreeNode `json:"children,omitempty"`
	RIB      []RIBView   `json:"rib,omitempty"`
	Excluded []string    `json:"excluded,omitempty"`
	Pending  []string    `json:"pendingRenumbers,omitempty"`
	Util     *UtilView   `json:"utilization,omitempty"`
}

// LeafView is a pool trie leaf with lease timing for the tree panel.
type LeafView struct {
	Prefix    string `json:"prefix"`
	State     string `json:"state"`
	Holder    string `json:"holder,omitempty"`
	ExclMark  string `json:"exclMark,omitempty"`
	ExpiresIn int64  `json:"expiresIn,omitempty"`
	ExpiresAt int64  `json:"expiresAt,omitempty"`
	SizeLog2  uint   `json:"sizeLog2"`
}

// LeaseViewJ is the JSON form of a client's granted prefix.
type LeaseViewJ struct {
	Prefix    string `json:"prefix"`
	ServerID  string `json:"serverId"`
	LeaseTime int64  `json:"leaseTime"`
	GrantedAt int64  `json:"grantedAt"`
	ExpiresAt int64  `json:"expiresAt"`
	ExpiresIn int64  `json:"expiresIn"`
}

// SubnetJ is a LAN segment with its live hosts.
type SubnetJ struct {
	Name   string  `json:"name"`
	Prefix string  `json:"prefix"`
	Hosts  []HostJ `json:"hosts,omitempty"`
}

// HostJ is one terminal device.
type HostJ struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
	Kind string `json:"kind"`
	TTL  int64  `json:"ttl"`
}

// RIBView is one routing-table row in JSON form.
type RIBView struct {
	Prefix  string `json:"prefix"`
	NextHop string `json:"nextHop"`
}

// UtilView mirrors PoolUtilization for the dashboard.
type UtilView struct {
	Total       string  `json:"total"`
	Free        string  `json:"free"`
	Leased      string  `json:"leased"`
	Held        string  `json:"held"`
	Excluded    string  `json:"excluded"`
	UsedPct     float64 `json:"usedPct"`
	ExcludedPct float64 `json:"excludedPct"`
	LeaseCount  int     `json:"leaseCount"`
}

// Dashboard is the full snapshot served to the web page.
type Dashboard struct {
	Now     int64              `json:"now"`
	Stats   SimStats           `json:"stats"`
	Tree    *TreeNode          `json:"tree"`
	Packets []PktRecord        `json:"packets"`
	RIBLog  []RIBEvent         `json:"ribEvents"`
	Utils   []PoolUtilization  `json:"utils"`
	Checks  []CheckpointResult `json:"checks"`
	Links   []LinkView         `json:"links"`
}

// LinkView exposes edge loss/latency for the topology view.
type LinkView struct {
	ParentID string `json:"parentId"`
	ChildID  string `json:"childId"`
	Latency  int64  `json:"latency"`
	LossPct  int    `json:"lossPct"`
}

// Snapshot builds the full dashboard payload.
func (s *Sim) Snapshot() Dashboard {
	s.mu.Lock()
	defer s.mu.Unlock()

	db := Dashboard{Now: s.now, Stats: s.stats, Packets: s.PacketLog(),
		Utils: s.utilizationImpl(), Checks: append([]CheckpointResult{}, s.checkpoints...)}
	utilByDev := map[string]PoolUtilization{}
	for _, u := range db.Utils {
		utilByDev[u.Device] = u
	}

	// Build the topology tree starting at the parentless device.
	roots := []string{}
	for _, d := range s.Devices() {
		if d.ParentID == "" {
			roots = append(roots, d.ID)
		}
	}
	sort.Strings(roots)
	if len(roots) > 0 {
		db.Tree = s.buildTreeNode(roots[0], utilByDev)
	}

	for _, l := range s.links {
		db.Links = append(db.Links, LinkView{
			ParentID: l.ParentID, ChildID: l.ChildID,
			Latency: l.Latency, LossPct: l.LossPct})
	}
	sort.Slice(db.Links, func(i, j int) bool {
		if db.Links[i].ParentID != db.Links[j].ParentID {
			return db.Links[i].ParentID < db.Links[j].ParentID
		}
		return db.Links[i].ChildID < db.Links[j].ChildID
	})

	// RIB change log, newest first but capped.
	for _, d := range s.Devices() {
		for _, e := range d.RIBLog {
			db.RIBLog = append(db.RIBLog, e)
		}
	}
	sort.Slice(db.RIBLog, func(i, j int) bool { return db.RIBLog[i].At > db.RIBLog[j].At })
	if len(db.RIBLog) > 300 {
		db.RIBLog = db.RIBLog[:300]
	}
	return db
}

func (s *Sim) buildTreeNode(id string, util map[string]PoolUtilization) *TreeNode {
	d := s.devs[id]
	if d == nil {
		return nil
	}
	n := &TreeNode{ID: d.ID, Name: d.Name, Role: d.Role, Online: d.Online,
		State: d.State, ParentID: d.ParentID}
	if d.Pool != nil {
		n.Pool = d.Pool.Root().String()
		for _, r := range d.Pool.Snapshot() {
			lv := LeafView{Prefix: r.PrefixS, State: r.State, Holder: r.Holder,
				ExclMark: r.ExclMark, SizeLog2: r.Prefix.SizeLog2()}
			if l, ok := d.Pool.leases[r.Prefix.String()]; ok {
				lv.ExpiresAt = l.Expires
				lv.ExpiresIn = max64(l.Expires-s.now, 0)
			} else if l, ok := d.Pool.held[r.Prefix.String()]; ok {
				lv.ExpiresAt = l.Expires
				lv.ExpiresIn = max64(l.Expires-s.now, 0)
			}
			n.Leaves = append(n.Leaves, lv)
		}
		for _, ex := range d.Pool.ExcludedPrefixes() {
			n.Excluded = append(n.Excluded, ex.String())
		}
		for _, e := range d.RIB {
			n.RIB = append(n.RIB, RIBView{Prefix: e.Prefix.String(), NextHop: e.NextHop})
		}
		if u, ok := util[d.ID]; ok {
			n.Util = &UtilView{Total: u.Total.String(), Free: u.Free.String(),
				Leased: u.Leased.String(), Held: u.Held.String(),
				Excluded: u.Excluded.String(), UsedPct: u.UsedPct,
				ExcludedPct: u.ExcludedPct, LeaseCount: u.LeaseCount}
		}
	}
	if d.Uplink != nil {
		n.Uplink = &LeaseViewJ{Prefix: d.Uplink.Prefix.String(),
			ServerID: d.Uplink.ServerID, LeaseTime: d.Uplink.LeaseTime,
			GrantedAt: d.Uplink.GrantedAt, ExpiresAt: d.Uplink.ExpiresAt,
			ExpiresIn: max64(d.Uplink.ExpiresAt-s.now, 0)}
	}
	for _, sn := range d.Subnets {
		sj := SubnetJ{Name: sn.Name, Prefix: sn.PrefixS}
		for _, h := range sn.Hosts {
			sj.Hosts = append(sj.Hosts, HostJ{ID: h.ID, Addr: h.AddrS,
				Kind: h.Kind, TTL: max64(h.Expire-s.now, 0)})
		}
		n.Subnets = append(n.Subnets, sj)
	}
	for _, job := range d.PendingRenumber {
		n.Pending = append(n.Pending, job.OldPrefix.String()+" -> "+job.NewPrefix.String()+" ("+job.Mark+")")
	}
	kids := append([]string{}, s.children[d.ID]...)
	sort.Strings(kids)
	for _, kid := range kids {
		if c := s.buildTreeNode(kid, util); c != nil {
			n.Children = append(n.Children, c)
		}
	}
	return n
}
