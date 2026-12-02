package core

import (
	"fmt"

	"homestay-pd/ipnet"
)

// DHCPv6-PD-style message types.
const (
	MsgSolicit      = "SOLICIT"
	MsgAdvertise    = "ADVERTISE"
	MsgRequest      = "REQUEST"
	MsgConfirm      = "CONFIRM"
	MsgRenew        = "RENEW"
	MsgRebind       = "REBIND"
	MsgReply        = "REPLY"
	MsgRelease      = "RELEASE"
	MsgReconfigure  = "RECONFIGURE"
	MsgRelayForward = "RELAY-FORW"
	MsgRelayReply   = "RELAY-REPL"
)

// Protocol status codes.
const (
	StatusSuccess       = "SUCCESS"
	StatusNoPrefixAvail = "NO_PREFIX_AVAIL"
	StatusNoBinding     = "NO_BINDING"
	StatusUnspecFail    = "UNSPEC_FAIL"
)

// PDMsg is one end-to-end delegation message. HintLen is the client's desired
// prefix length; MaxAvailLen carries the server's best offer on failure.
type PDMsg struct {
	Type         string        `json:"type"`
	XID          uint32        `json:"xid"`
	ClientID     string        `json:"clientId"`
	ServerID     string        `json:"serverId,omitempty"`
	HintLen      uint8         `json:"hintLen,omitempty"`
	RapidCommit  bool          `json:"rapidCommit,omitempty"`
	Prefix       *ipnet.Prefix `json:"prefix,omitempty"`
	PrefixS      string        `json:"prefixStr,omitempty"`
	LeaseTime    int64         `json:"leaseTime,omitempty"`
	Status       string        `json:"status,omitempty"`
	MaxAvailLen  uint8         `json:"maxAvailLen,omitempty"`
	Reason       string        `json:"reason,omitempty"`
	RenumberFrom *ipnet.Prefix `json:"renumberFrom,omitempty"`
}

func (m *PDMsg) String() string {
	switch m.Type {
	case MsgSolicit:
		return fmt.Sprintf("%s xid=%d from=%s hint=/%d rapid=%v", m.Type, m.XID, m.ClientID, m.HintLen, m.RapidCommit)
	case MsgAdvertise:
		return fmt.Sprintf("%s xid=%d to=%s offer=%s status=%s", m.Type, m.XID, m.ClientID, m.PrefixS, m.Status)
	case MsgReply:
		return fmt.Sprintf("%s xid=%d to=%s prefix=%s ttl=%d status=%s", m.Type, m.XID, m.ClientID, m.PrefixS, m.LeaseTime, m.Status)
	case MsgReconfigure:
		return fmt.Sprintf("%s to=%s old=%s new=%s", m.Type, m.ClientID, m.PrefixStr(m.RenumberFrom), m.PrefixS)
	default:
		return fmt.Sprintf("%s xid=%d from=%s prefix=%s status=%s", m.Type, m.XID, m.ClientID, m.PrefixS, m.Status)
	}
}

func (m *PDMsg) PrefixStr(p *ipnet.Prefix) string {
	if p == nil {
		return "-"
	}
	return p.String()
}

// RelayCapsule wraps a delegation message while it crosses a forwarding
// device. Each hop appends one capsule; replies unwind the same chain, which
// is how a response finds its way back through arbitrarily nested forwarders.
type RelayCapsule struct {
	Type     string        `json:"type"` // RELAY-FORW / RELAY-REPL
	RelayID  string        `json:"relayId"`
	InIface  string        `json:"inIface"`
	OutIface string        `json:"outIface"`
	Inner    *PDMsg        `json:"inner,omitempty"`
	Nested   *RelayCapsule `json:"nested,omitempty"`
}

// Packet is the envelope actually delivered hop by hop on the simulated wire.
type Packet struct {
	From     string        `json:"from"`
	To       string        `json:"to"`
	Msg      *PDMsg        `json:"msg,omitempty"`
	Relay    *RelayCapsule `json:"relay,omitempty"`
	DueAt    int64         `json:"dueAt"`
	XID      uint32        `json:"xid"`
	Dropped  bool          `json:"dropped,omitempty"`
	DropNote string        `json:"dropNote,omitempty"`
	LinkID   string        `json:"linkId"`
}

// IsRelay reports whether the envelope carries a relay capsule.
func (p *Packet) IsRelay() bool { return p.Relay != nil }

// Innermost unwraps nested capsules to the delegation message.
func (p *Packet) Innermost() *PDMsg {
	if p.Msg != nil {
		return p.Msg
	}
	c := p.Relay
	for c != nil && c.Inner == nil {
		c = c.Nested
	}
	if c != nil {
		return c.Inner
	}
	return nil
}

// RelayDepth counts capsule nesting (0 for a bare message).
func (p *Packet) RelayDepth() int {
	d := 0
	c := p.Relay
	for c != nil {
		d++
		c = c.Nested
	}
	return d
}

// Terminal lease / host model for guest-room subnets.
const (
	KindRouter    = "router"
	KindForwarder = "forwarder"
	KindISP       = "isp"
)

// Subnet is one LAN segment on a leaf router (guest wifi, camera VLAN...).
type Subnet struct {
	Name    string       `json:"name"`
	Prefix  ipnet.Prefix `json:"-"`
	PrefixS string       `json:"prefix"`
	Hosts   []*Host      `json:"hosts,omitempty"`
}

// Host is an end device (guest AP client, camera) auto-addressed inside a subnet.
type Host struct {
	ID     string     `json:"id"`
	Addr   ipnet.U128 `json:"-"`
	AddrS  string     `json:"addr"`
	Kind   string     `json:"kind"` // wifi | camera
	Expire int64      `json:"expire"`
}
