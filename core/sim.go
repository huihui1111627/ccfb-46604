package core

import (
	"container/heap"
	"fmt"
	"sort"
	"strings"
	"sync"

	"homestay-pd/ipnet"
)

// Device roles.
const (
	RoleISP       = "isp"
	RoleRoot      = "root-router"
	RoleForwarder = "forwarder"
	RoleRouter    = "router"
)

// DevState values for the client FSM.
const (
	DevInit        = "INIT"
	DevSelecting   = "SELECTING"
	DevRequesting  = "REQUESTING"
	DevBound       = "BOUND"
	DevRenewing    = "RENEWING"
	DevRebinding   = "REBINDING"
	DevReleaseDone = "RELEASED"
	DevOffline     = "OFFLINE"
	DevRenumbering = "RENUMBERING"
)

// Timed event types.
const (
	EvPacket     = "packet"
	EvRetransmit = "retransmit"
	EvT1         = "t1"
	EvT2         = "t2"
	EvExpire     = "expire"
	EvScript     = "script"
	EvHostExpire = "host-expire"
	EvRenumber   = "renumber-retry"
	EvReap       = "lease-reap"
)

// LeaseReapInterval is how often delegating devices sweep stale bindings.
const LeaseReapInterval int64 = 120

// TimedEvent is the single-queue item driving the whole simulation.
type TimedEvent struct {
	At     int64
	Seq    int64
	Kind   string
	DevID  string
	Packet *Packet
	Detail string
}

type eventHeap []*TimedEvent

func (h eventHeap) Len() int { return len(h) }
func (h eventHeap) Less(i, j int) bool {
	if h[i].At != h[j].At {
		return h[i].At < h[j].At
	}
	return h[i].Seq < h[j].Seq
}
func (h eventHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *eventHeap) Push(x any)   { *h = append(*h, x.(*TimedEvent)) }
func (h *eventHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

// Link describes one parent-child edge with its delivery characteristics.
type Link struct {
	ParentID string
	ChildID  string
	Latency  int64 // ticks
	LossPct  int   // 0..100, per-direction drop probability
}

func (l *Link) id() string { return l.ParentID + "->" + l.ChildID }

// RelaySession lets a forwarder validate that a reply comes back along the
// same chain the request went out on.
type RelaySession struct {
	XID       uint32
	ClientID  string
	InIface   string
	OutIface  string
	StartedAt int64
}

// Tx is a client-side transaction used for retransmission bookkeeping.
type Tx struct {
	XID        uint32
	Kind       string
	StartedAt  int64
	Attempts   int
	NextAt     int64
	LastPacket *Packet
	Rapid      bool
	Done       bool
}

// Dev is every node in the simulated network. Only routers and the ISP own a
// Pool; forwarders only relay.
type Dev struct {
	ID       string
	Name     string
	Role     string
	ParentID string
	Online   bool
	WarmBoot bool // restarted with intact "flash" vs cold boot

	// Server side (ISP, root and leaf routers that delegate further).
	Pool        *Pool
	RIB         []RIBEntry
	RIBLog      []RIBEvent
	ServerID    string
	RapidPolicy bool // server accepts rapid-commit requests

	// Client side.
	State       string
	Uplink      *LeaseView
	HintLen     uint8
	WantRapid   bool
	Tx          map[uint32]*Tx
	T1At        int64
	T2At        int64
	ExpireAt    int64
	RebindRetry int

	// Forwarder side.
	Sessions map[uint32]*RelaySession

	// Leaf router LAN side.
	Subnets     []*Subnet
	SubnetHint  uint8
	HostCounter int

	// Pending renumbering work caused by operator exclusions.
	PendingRenumber []RenumberJob
	RenumberTimer   int64

	// Crash bookkeeping.
	Crashes int
}

// LeaseView is the client's own record of the prefix it was granted.
type LeaseView struct {
	Prefix    ipnet.Prefix
	ServerID  string
	LeaseTime int64
	GrantedAt int64
	ExpiresAt int64
}

// RenumberJob tracks one "your prefix now overlaps an exclusion" workflow.
type RenumberJob struct {
	OldPrefix ipnet.Prefix
	NewPrefix ipnet.Prefix
	Mark      string
	ServerID  string
	XID       uint32
	Phase     string // offered -> renewing -> done
	Attempts  int
}

// RIBEntry is one aggregated routing-table row: Prefix via NextHop.
type RIBEntry struct {
	Prefix  ipnet.Prefix
	NextHop string
}

// RIBEvent records every routing-table add / withdraw for the UI.
type RIBEvent struct {
	At      int64  `json:"at"`
	Action  string `json:"action"` // ADD | WITHDRAW
	Prefix  string `json:"prefix"`
	NextHop string `json:"nextHop"`
	Reason  string `json:"reason"`
}

// PktRecord is one hop-level log entry rendered in the web message panel.
type PktRecord struct {
	At      int64  `json:"at"`
	From    string `json:"from"`
	To      string `json:"to"`
	Kind    string `json:"kind"`
	XID     uint32 `json:"xid"`
	Summary string `json:"summary"`
	Depth   int    `json:"depth"`
	Dropped bool   `json:"dropped"`
	Note    string `json:"note,omitempty"`
	LinkID  string `json:"linkId"`
}

// Sim is the whole in-process network.
type Sim struct {
	mu       sync.Mutex
	rng      *DeterministicRNG
	now      int64
	seq      int64
	devs     map[string]*Dev
	links    map[string]*Link
	children map[string][]string
	events   eventHeap

	pktLog    []PktRecord
	maxPktLog int
	stats     SimStats
	stopCh    chan struct{}
	running   bool

	// Scripted scenario hooks.
	script         []ScriptedEvent
	checkpoints    []CheckpointResult
	lastCheckpoint CheckpointResult
}

// SimStats are running counters surfaced on the dashboard.
type SimStats struct {
	PacketsSent    int64 `json:"packetsSent"`
	PacketsDropped int64 `json:"packetsDropped"`
	Retransmits    int64 `json:"retransmits"`
	Allocations    int64 `json:"allocations"`
	Renewals       int64 `json:"renewals"`
	Releases       int64 `json:"releases"`
	Renumbers      int64 `json:"renumbers"`
	Exclusions     int64 `json:"exclusions"`
	RIBAdds        int64 `json:"ribAdds"`
	RIBWithdraws   int64 `json:"ribWithdraws"`
	InvariantFails int64 `json:"invariantFails"`
}

// NewSim builds an empty simulation.
func NewSim(seed int64) *Sim {
	s := &Sim{
		rng:       NewRNG(seed),
		devs:      map[string]*Dev{},
		links:     map[string]*Link{},
		children:  map[string][]string{},
		events:    eventHeap{},
		maxPktLog: 2000,
		stopCh:    make(chan struct{}),
	}
	heap.Init(&s.events)
	return s
}

func (s *Sim) Now() int64 { return s.now }

// Dev looks up a device.
func (s *Sim) Dev(id string) *Dev { return s.devs[id] }

// Devices returns devices sorted by ID for stable rendering.
func (s *Sim) Devices() []*Dev {
	out := make([]*Dev, 0, len(s.devs))
	for _, d := range s.devs {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AddDevice registers a device.
func (s *Sim) AddDevice(d *Dev) {
	d.Tx = map[uint32]*Tx{}
	d.Sessions = map[uint32]*RelaySession{}
	if d.State == "" {
		d.State = DevInit
	}
	s.devs[d.ID] = d
}

// Connect records a parent-child link and the topology index.
func (s *Sim) Connect(parentID, childID string, latency int64, lossPct int) {
	l := &Link{ParentID: parentID, ChildID: childID, Latency: latency, LossPct: lossPct}
	s.links[l.id()] = l
	s.children[parentID] = append(s.children[parentID], childID)
}

// LinkBetween returns the edge under child (child is the unique key).
func (s *Sim) LinkForChild(childID string) *Link {
	for _, l := range s.links {
		if l.ChildID == childID {
			return l
		}
	}
	return nil
}

func (s *Sim) parentChain(id string) []string {
	var chain []string
	cur := id
	for {
		d := s.devs[cur]
		if d == nil || d.ParentID == "" {
			break
		}
		chain = append(chain, d.ParentID)
		cur = d.ParentID
	}
	return chain
}

// schedule pushes a timed event.
func (s *Sim) schedule(at int64, kind, devID string, pkt *Packet, detail string) {
	s.seq++
	heap.Push(&s.events, &TimedEvent{At: at, Seq: s.seq, Kind: kind, DevID: devID, Packet: pkt, Detail: detail})
}

// logPacket appends a hop record, trimming the ring buffer.
func (s *Sim) logPacket(rec PktRecord) {
	s.pktLog = append(s.pktLog, rec)
	if len(s.pktLog) > s.maxPktLog {
		s.pktLog = s.pktLog[len(s.pktLog)-s.maxPktLog:]
	}
}

// PacketLog returns a copy of recent hop records.
func (s *Sim) PacketLog() []PktRecord {
	out := make([]PktRecord, len(s.pktLog))
	copy(out, s.pktLog)
	return out
}

// StatsSnapshot returns a copy of counters.
func (s *Sim) StatsSnapshot() SimStats { return s.stats }

// String renders a short topology summary.
func (s *Sim) String() string {
	var b strings.Builder
	for _, d := range s.Devices() {
		fmt.Fprintf(&b, "%s [%s] parent=%s state=%s online=%v\n", d.ID, d.Role, d.ParentID, d.State, d.Online)
	}
	return b.String()
}
