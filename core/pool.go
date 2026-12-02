// Package core implements the hierarchical prefix-delegation simulation:
// the address pool trie, the DHCPv6-PD-style protocol state machines,
// relaying across forwarding devices, the event-driven simulated network,
// deterministic scenario generation and invariant checking.
package core

import (
	"fmt"
	"sort"
	"strings"

	"homestay-pd/ipnet"
)

// Node states inside the allocation trie.
const (
	StateFree     = "FREE"     // whole block available
	StateLeased   = "LEASED"   // whole block delegated to a client
	StateHeld     = "HELD"     // reserved replacement delegation during renumbering
	StateExcluded = "EXCLUDED" // operator-marked unusable, may not be delegated
	StateSplit    = "SPLIT"    // mixed children
)

// Lease is one delegation record held by an upstream device.
type Lease struct {
	Prefix   ipnet.Prefix
	ClientID string
	Expires  int64 // absolute simulated time (ticks); 0 = never expires
	State    string
}

func (l *Lease) key() string { return l.Prefix.String() }

type poolNode struct {
	prefix   ipnet.Prefix
	state    string
	holder   string // client ID for LEASED / HELD
	exclMark string // operator tag for EXCLUDED
	children [2]*poolNode
}

func newPoolNode(p ipnet.Prefix, state string) *poolNode {
	return &poolNode{prefix: p, state: state}
}

func (n *poolNode) leaf() bool { return n.children[0] == nil && n.children[1] == nil }

// Pool is one device's delegatable address space, backed by a binary prefix
// trie. All mutations keep the trie canonical: sibling FREE/EXCLUDED leaves
// merge immediately, and delegations never overlap.
type Pool struct {
	root        ipnet.Prefix
	trie        *poolNode
	leases      map[string]*Lease
	held        map[string]*Lease
	excluded    map[string]string // prefix text -> operator mark
	renumbering map[string]bool   // leased prefixes currently being moved off an exclusion
	generation  int               // bumped on every mutation for RIB diffing
}

// NewPool creates a pool covering root entirely.
func NewPool(root ipnet.Prefix) *Pool {
	return &Pool{
		root:        root,
		trie:        newPoolNode(root, StateFree),
		leases:      map[string]*Lease{},
		held:        map[string]*Lease{},
		excluded:    map[string]string{},
		renumbering: map[string]bool{},
	}
}

// MarkRenumbering flags a leased prefix as actively moving due to an exclusion.
func (p *Pool) MarkRenumbering(pfx ipnet.Prefix) { p.renumbering[pfx.String()] = true }

// ClearRenumbering removes the flag once the client has accepted the move.
func (p *Pool) ClearRenumbering(pfx ipnet.Prefix) { delete(p.renumbering, pfx.String()) }

// IsRenumbering reports whether the prefix is mid-move.
func (p *Pool) IsRenumbering(pfx ipnet.Prefix) bool { return p.renumbering[pfx.String()] }

func (p *Pool) Root() ipnet.Prefix { return p.root }

// findNode descends to the node exactly covering want, or returns the first
// leaf that contains it (which may be coarser).
func (p *Pool) findNode(want ipnet.Prefix) *poolNode {
	n := p.trie
	if n.prefix.Equal(want) && n.leaf() {
		return n
	}
	for !n.leaf() {
		if n.prefix.Equal(want) {
			return n
		}
		bit := want.AtBit(uint(n.prefix.Len))
		c := n.children[bit]
		if c == nil {
			return n
		}
		n = c
	}
	return n
}

// walkSplit splits n down to targetLen following want's address bits.
func walkSplit(n *poolNode, want ipnet.Prefix, targetLen uint8) *poolNode {
	for n.prefix.Len < targetLen {
		c0 := newPoolNode(n.prefix.Child(0), n.state)
		c1 := newPoolNode(n.prefix.Child(1), n.state)
		c0.holder, c1.holder = n.holder, n.holder
		c0.exclMark, c1.exclMark = n.exclMark, n.exclMark
		n.children = [2]*poolNode{c0, c1}
		n.state = StateSplit
		n.holder = ""
		n.exclMark = ""
		bit := want.AtBit(uint(n.prefix.Len))
		n = n.children[bit]
	}
	return n
}

// mergeFree collapses FREE sibling leaves upward as far as possible.
func mergeFree(n *poolNode) {
	if n.leaf() {
		return
	}
	for _, c := range n.children {
		mergeFree(c)
	}
	if n.children[0].leaf() && n.children[1].leaf() &&
		n.children[0].state == StateFree && n.children[1].state == StateFree {
		n.children = [2]*poolNode{}
		n.state = StateFree
	}
}

// AllocResult explains what an allocation attempt produced.
type AllocResult struct {
	OK            bool
	Prefix        ipnet.Prefix
	GrantedLen    uint8
	MaxAvailLen   uint8 // longest (smallest block) length available anywhere
	ExactPossible bool  // a block of the requested size exists
	Reason        string
}

// AllocateBest gives the client a block no larger (in length terms) than
// wantLen, choosing the closest fitting free block. If no block as large as
// requested exists, it returns the largest block it could offer instead of
// silently handing over something smaller than the client assumes.
func (p *Pool) AllocateBest(clientID string, wantLen uint8, expires int64) AllocResult {
	p.generation++
	if wantLen < p.root.Len {
		wantLen = p.root.Len
	}
	exact := p.findFree(wantLen)
	if exact != nil {
		granted := p.commitLease(exact, clientID, expires, StateLeased)
		return AllocResult{OK: true, Prefix: granted, GrantedLen: granted.Len,
			ExactPossible: true, MaxAvailLen: wantLen}
	}
	// No free block of the wanted size. Report the biggest block available.
	biggest := p.largestFree()
	if biggest == nil {
		return AllocResult{OK: false, ExactPossible: false,
			MaxAvailLen: 255, Reason: "pool exhausted"}
	}
	granted := p.commitLease(biggest, clientID, expires, StateLeased)
	return AllocResult{OK: true, Prefix: granted, GrantedLen: granted.Len,
		ExactPossible: false, MaxAvailLen: biggest.prefix.Len,
		Reason: fmt.Sprintf("requested /%d unavailable, granted closest fit /%d", wantLen, granted.Len)}
}

// AllocateExact allocates precisely wantLen or fails; on failure MaxAvailLen
// carries the length of the largest free block (255 if the pool is full).
// A free block may be split DOWN to wantLen (a coarse free block contains
// room for the requested size), but a block already smaller than the request
// can never satisfy it.
func (p *Pool) AllocateExact(clientID string, wantLen uint8, expires int64) AllocResult {
	p.generation++
	if wantLen < p.root.Len {
		wantLen = p.root.Len
	}
	node := p.findFree(wantLen)
	if node == nil {
		biggest := p.largestFree()
		res := AllocResult{OK: false, ExactPossible: false}
		if biggest == nil {
			res.MaxAvailLen = 255
			res.Reason = "pool exhausted"
		} else {
			res.MaxAvailLen = biggest.prefix.Len
			res.Reason = fmt.Sprintf("no free /%d block; largest offer is /%d", wantLen, biggest.prefix.Len)
		}
		return res
	}
	granted := p.commitLease(node, clientID, expires, StateLeased)
	return AllocResult{OK: true, Prefix: granted, GrantedLen: granted.Len, ExactPossible: true}
}

// findFree returns a free leaf with length <= wantLen (a block at least as
// big as asked), split down to exactly wantLen. Leaves longer than wantLen
// (blocks already smaller than the request) are skipped. Ties break on the
// lowest address for determinism.
// allocatable reports whether a free leaf may be handed out: it must not be
// trie-EXCLUDED and must not fall inside any active operator mark, even when
// a later release/merge reshaped the trie after the mark was installed.
func (p *Pool) allocatable(n *poolNode) bool {
	if n.state != StateFree {
		return false
	}
	for ex := range p.excluded {
		ep, err := ipnet.ParsePrefix(ex)
		if err != nil {
			continue
		}
		if ep.Overlaps(n.prefix) {
			return false
		}
	}
	return true
}

func (p *Pool) findFree(wantLen uint8) *poolNode {
	var best *poolNode
	var walk func(n *poolNode)
	walk = func(n *poolNode) {
		if n.leaf() {
			if p.allocatable(n) && n.prefix.Len <= wantLen {
				if best == nil || n.prefix.Addr.Less(best.prefix.Addr) {
					best = n
				}
			}
			return
		}
		walk(n.children[0])
		walk(n.children[1])
	}
	walk(p.trie)
	if best == nil {
		return nil
	}
	return walkSplit(best, best.prefix, wantLen)
}

// largestFree returns the free leaf with the smallest prefix length (= biggest
// block); ties broken by lowest address. Excluded space is never offered.
func (p *Pool) largestFree() *poolNode {
	var best *poolNode
	var walk func(n *poolNode)
	walk = func(n *poolNode) {
		if n.leaf() {
			if p.allocatable(n) {
				if best == nil || n.prefix.Len < best.prefix.Len ||
					(n.prefix.Len == best.prefix.Len && n.prefix.Addr.Less(best.prefix.Addr)) {
					best = n
				}
			}
			return
		}
		walk(n.children[0])
		walk(n.children[1])
	}
	walk(p.trie)
	return best
}

func (p *Pool) commitLease(node *poolNode, clientID string, expires int64, state string) ipnet.Prefix {
	node.state = state
	node.holder = clientID
	l := &Lease{Prefix: node.prefix, ClientID: clientID, Expires: expires, State: state}
	if state == StateHeld {
		p.held[l.key()] = l
	} else {
		p.leases[l.key()] = l
	}
	return node.prefix
}

// Lease returns the active lease for prefix, if any.
func (p *Pool) Lease(pfx ipnet.Prefix) (*Lease, bool) {
	l, ok := p.leases[pfx.String()]
	return l, ok
}

// Renew extends an existing lease.
func (p *Pool) Renew(pfx ipnet.Prefix, expires int64) bool {
	p.generation++
	l, ok := p.leases[pfx.String()]
	if !ok {
		return false
	}
	l.Expires = expires
	return true
}

// Release frees a LEASED or HELD block and merges siblings. The block may be
// a current leaf or a previously-valid lease whose node gained children due
// to later allocations (the map lookup is authoritative, not the tree shape).
func (p *Pool) Release(pfx ipnet.Prefix) bool {
	p.generation++
	n := p.findNode(pfx)
	if !n.prefix.Equal(pfx) || (n.state != StateLeased && n.state != StateHeld) {
		return false
	}
	key := pfx.String()
	if n.state == StateHeld {
		delete(p.held, key)
	} else {
		delete(p.leases, key)
	}
	// If this block sits inside an active operator mark, it must return to
	// EXCLUDED rather than FREE — otherwise the next allocation could hand
	// marked space straight back out.
	if p.coveredByExclusion(n.prefix) {
		n.state = StateExcluded
		if exKey := matchExclusion(p.excluded, n.prefix); exKey != "" {
			n.exclMark = p.excluded[exKey]
		}
		n.holder = ""
		return true
	}
	// If this node is internal (rare: split after delegation), collapse it.
	if !n.leaf() {
		n.children = [2]*poolNode{}
	}
	n.state = StateFree
	n.holder = ""
	mergeFree(p.trie)
	return true
}

func (p *Pool) coveredByExclusion(pfx ipnet.Prefix) bool {
	for ex := range p.excluded {
		ep, err := ipnet.ParsePrefix(ex)
		if err != nil {
			continue
		}
		if ep.Overlaps(pfx) {
			return true
		}
	}
	return false
}

func matchExclusion(marks map[string]string, pfx ipnet.Prefix) string {
	for ex := range marks {
		ep, err := ipnet.ParsePrefix(ex)
		if err != nil {
			continue
		}
		if ep.Overlaps(pfx) {
			return ex
		}
	}
	return ""
}

// PromoteHeld turns a HELD replacement block into a normal LEASED block once
// the client has moved onto it.
func (p *Pool) PromoteHeld(pfx ipnet.Prefix, expires int64) bool {
	p.generation++
	l, ok := p.held[pfx.String()]
	if !ok {
		return false
	}
	n := p.findNode(pfx)
	if !n.prefix.Equal(pfx) || n.state != StateHeld {
		return false
	}
	n.state = StateLeased
	l.State = StateLeased
	l.Expires = expires
	delete(p.held, pfx.String())
	p.leases[pfx.String()] = l
	return true
}

// Hold reserves a replacement block for clientID without touching its
// current lease. Returns the same closest-fit semantics as AllocateBest.
func (p *Pool) Hold(clientID string, wantLen uint8, expires int64) AllocResult {
	p.generation++
	if wantLen < p.root.Len {
		wantLen = p.root.Len
	}
	if node := p.findFree(wantLen); node != nil {
		granted := p.commitLease(node, clientID, expires, StateHeld)
		return AllocResult{OK: true, Prefix: granted, GrantedLen: granted.Len, ExactPossible: true}
	}
	biggest := p.largestFree()
	if biggest == nil {
		return AllocResult{OK: false, MaxAvailLen: 255, Reason: "pool exhausted"}
	}
	granted := p.commitLease(biggest, clientID, expires, StateHeld)
	return AllocResult{OK: true, Prefix: granted, GrantedLen: granted.Len, ExactPossible: false,
		Reason: fmt.Sprintf("requested /%d unavailable, held closest fit /%d", wantLen, granted.Len)}
}

// Exclude marks a block as operator-unusable. The mark may be coarser, equal
// to, or finer than existing delegations: the trie is expanded as needed so
// only the address space inside pfx becomes EXCLUDED. Existing LEASED/HELD
// blocks overlapping it are returned (deduplicated) so the caller can drive
// renumbering; the leases themselves stay valid until the client moves.
func (p *Pool) Exclude(pfx ipnet.Prefix, mark string) ([]*Lease, error) {
	if !p.root.Contains(pfx) {
		return nil, fmt.Errorf("%s is outside pool %s", pfx, p.root)
	}
	p.generation++
	p.excluded[pfx.String()] = mark
	seen := map[string]bool{}
	var affected []*Lease

	// expand opens leaf nodes along pfx until a node of pfx.Len exists.
	expand := func(n *poolNode) *poolNode {
		for n.prefix.Len < pfx.Len {
			if !n.leaf() {
				n = n.children[pfx.AtBit(uint(n.prefix.Len))]
				continue
			}
			c0 := newPoolNode(n.prefix.Child(0), n.state)
			c1 := newPoolNode(n.prefix.Child(1), n.state)
			c0.holder, c1.holder = n.holder, n.holder
			c0.exclMark, c1.exclMark = n.exclMark, n.exclMark
			n.children = [2]*poolNode{c0, c1}
			n.state = StateSplit
			n.holder = ""
			n.exclMark = ""
			n = n.children[pfx.AtBit(uint(n.prefix.Len))]
		}
		return n
	}
	target := expand(p.trie)

	// Mark every leaf inside the target region; collect leases it overlaps.
	var markLeaves func(n *poolNode)
	markLeaves = func(n *poolNode) {
		if n.leaf() {
			switch n.state {
			case StateFree:
				n.state = StateExcluded
				n.exclMark = mark
			case StateExcluded:
				n.exclMark = mark
			case StateLeased, StateHeld:
				if l := p.leaseRecord(n); l != nil {
					key := l.ClientID + n.prefix.String()
					if !seen[key] {
						seen[key] = true
						affected = append(affected, l)
					}
				}
				// Lease stays in the trie until renumber completes; the
				// exclusion map blocks future allocation of this space.
			}
			return
		}
		markLeaves(n.children[0])
		markLeaves(n.children[1])
	}
	markLeaves(target)
	return affected, nil
}

// leaseRecord fetches the lease map entry backing a LEASED/HELD leaf.
func (p *Pool) leaseRecord(n *poolNode) *Lease {
	if l, ok := p.leases[n.prefix.String()]; ok {
		return l
	}
	if l, ok := p.held[n.prefix.String()]; ok {
		return l
	}
	return nil
}

// Unexclude lifts an operator mark. EXCLUDED leaves return to FREE unless
// another active mark still covers them; the canonicalization pass then
// re-merges siblings. Leased/held space is never touched here.
func (p *Pool) Unexclude(pfx ipnet.Prefix) error {
	if _, ok := p.excluded[pfx.String()]; !ok {
		return fmt.Errorf("exclusion %s not found", pfx)
	}
	p.generation++
	delete(p.excluded, pfx.String())
	var walk func(n *poolNode)
	walk = func(n *poolNode) {
		if n.leaf() {
			if n.state == StateExcluded && !p.stillExcluded(n.prefix) {
				n.state = StateFree
				n.exclMark = ""
			}
			return
		}
		walk(n.children[0])
		walk(n.children[1])
	}
	walk(p.trie)
	mergeFree(p.trie)
	return nil
}

func (p *Pool) stillExcluded(n ipnet.Prefix) bool {
	for ex := range p.excluded {
		ep, err := ipnet.ParsePrefix(ex)
		if err != nil {
			continue
		}
		if ep.Contains(n) {
			return true
		}
	}
	return false
}

// ExcludedPrefixes lists active operator marks in address order.
func (p *Pool) ExcludedPrefixes() []ipnet.Prefix {
	out := make([]ipnet.Prefix, 0, len(p.excluded))
	for s := range p.excluded {
		out = append(out, ipnet.MustParsePrefix(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr.Less(out[j].Addr) })
	return out
}

// SnapshotRow is one leaf of the canonical trie as seen by the web UI / tests.
type SnapshotRow struct {
	Prefix   ipnet.Prefix `json:"-"`
	PrefixS  string       `json:"prefix"`
	State    string       `json:"state"`
	Holder   string       `json:"holder,omitempty"`
	ExclMark string       `json:"exclMark,omitempty"`
}

// Snapshot returns the trie's leaves in address order.
func (p *Pool) Snapshot() []SnapshotRow {
	var rows []SnapshotRow
	var walk func(n *poolNode)
	walk = func(n *poolNode) {
		if n.leaf() {
			rows = append(rows, SnapshotRow{
				Prefix: n.prefix, PrefixS: n.prefix.String(),
				State: n.state, Holder: n.holder, ExclMark: n.exclMark,
			})
			return
		}
		walk(n.children[0])
		walk(n.children[1])
	}
	walk(p.trie)
	return rows
}

// FreeLeaves / LeasedLeaves expose leaf details for utilization accounting.
func (p *Pool) FreeLeaves() (free, excluded []ipnet.Prefix) {
	for _, r := range p.Snapshot() {
		switch r.State {
		case StateFree:
			free = append(free, r.Prefix)
		case StateExcluded:
			excluded = append(excluded, r.Prefix)
		}
	}
	return
}

// ActiveLeases returns current LEASED delegation records sorted by address.
func (p *Pool) ActiveLeases() []Lease {
	out := make([]Lease, 0, len(p.leases))
	for _, l := range p.leases {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Prefix.Addr.Less(out[j].Prefix.Addr) })
	return out
}

// HeldLeases returns in-flight replacement reservations.
func (p *Pool) HeldLeases() []Lease {
	out := make([]Lease, 0, len(p.held))
	for _, l := range p.held {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Prefix.Addr.Less(out[j].Prefix.Addr) })
	return out
}

// Generation changes whenever the trie or lease set changes.
func (p *Pool) Generation() int { return p.generation }

// String renders an indented trie for debugging and reports.
func (p *Pool) String() string {
	var b strings.Builder
	var walk func(n *poolNode, depth int)
	walk = func(n *poolNode, depth int) {
		indent := strings.Repeat("  ", depth)
		tag := n.state
		if n.holder != "" {
			tag += "(" + n.holder + ")"
		}
		if n.exclMark != "" {
			tag += "[" + n.exclMark + "]"
		}
		fmt.Fprintf(&b, "%s%s %s\n", indent, n.prefix, tag)
		if !n.leaf() {
			walk(n.children[0], depth+1)
			walk(n.children[1], depth+1)
		}
	}
	walk(p.trie, 0)
	return b.String()
}
