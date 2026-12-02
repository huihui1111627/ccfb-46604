package core

import "fmt"

// dispatch moves a packet one hop toward its destination, applying per-link
// latency and loss, and records the hop in the packet log. The simulator is
// single-threaded with one virtual clock, so all delivery is deterministic.
func (s *Sim) dispatch(pkt *Packet) {
	s.stats.PacketsSent++
	link := s.linkFor(pkt.From, pkt.To)
	if link == nil {
		// No physical edge: the packet never makes it onto a wire.
		s.stats.PacketsDropped++
		s.logPacket(PktRecord{At: s.now, From: pkt.From, To: pkt.To,
			Kind: s.pktKind(pkt), XID: pkt.XID, Dropped: true,
			Note: "no link between devices", Depth: pkt.RelayDepth()})
		return
	}
	pkt.LinkID = link.id()
	rec := PktRecord{At: s.now, From: pkt.From, To: pkt.To,
		Kind: s.pktKind(pkt), XID: pkt.XID, Depth: pkt.RelayDepth(),
		Summary: s.pktSummary(pkt)}
	if link.LossPct > 0 && s.rng.Chance(link.LossPct) {
		pkt.Dropped = true
		pkt.DropNote = fmt.Sprintf("random loss on %s (%d%%)", link.id(), link.LossPct)
		rec.Dropped = true
		rec.Note = pkt.DropNote
		s.stats.PacketsDropped++
		s.logPacket(rec)
		return // silently lost, as on a real wire; the client must retransmit
	}
	s.logPacket(rec)
	pkt.DueAt = s.now + link.Latency
	s.schedule(pkt.DueAt, EvPacket, pkt.To, pkt, "")
}

func (s *Sim) linkFor(from, to string) *Link {
	if l, ok := s.links[from+"->"+to]; ok {
		return l
	}
	if l, ok := s.links[to+"->"+from]; ok {
		return l
	}
	return nil
}

func (s *Sim) pktKind(pkt *Packet) string {
	if pkt.IsRelay() {
		return pkt.Relay.Type
	}
	if pkt.Msg != nil {
		return pkt.Msg.Type
	}
	return "?"
}

func (s *Sim) pktSummary(pkt *Packet) string {
	m := pkt.Innermost()
	if m == nil {
		return s.pktKind(pkt)
	}
	return m.String()
}

// nextHopUp finds the immediate next device on the path from devID toward
// the delegation server (its parent), skipping nothing — relays are real hops.
func (s *Sim) nextHopUp(devID string) *Dev {
	d := s.devs[devID]
	if d == nil || d.ParentID == "" {
		return nil
	}
	return s.devs[d.ParentID]
}

// sendUpstream is used by a router's client side. If the parent is a
// forwarding device, the message enters relay encapsulation there.
func (s *Sim) sendUpstream(client *Dev, msg *PDMsg) *Packet {
	next := s.nextHopUp(client.ID)
	if next == nil {
		return nil
	}
	pkt := &Packet{From: client.ID, To: next.ID, Msg: msg, XID: msg.XID}
	if next.Role == RoleForwarder {
		// First relay hop performs the initial encapsulation.
		s.forwarderReceive(pkt)
	} else {
		s.dispatch(pkt)
	}
	return pkt
}

// forwarderReceive handles any packet arriving at a forwarding device.
// Requests travelling up get wrapped one layer deeper; replies travelling
// down get one layer unwrapped and forwarded to the recorded inbound iface.
func (s *Sim) forwarderReceive(pkt *Packet) {
	fwd := s.devs[pkt.To]
	if fwd == nil || fwd.Role != RoleForwarder {
		s.dispatch(pkt)
		return
	}
	if !fwd.Online {
		s.stats.PacketsDropped++
		s.logPacket(PktRecord{At: s.now, From: pkt.From, To: pkt.To,
			Kind: s.pktKind(pkt), XID: pkt.XID, Dropped: true,
			Note: "forwarder offline", Depth: pkt.RelayDepth()})
		return
	}

	if pkt.Msg != nil || (pkt.IsRelay() && pkt.Relay.Type == MsgRelayForward) {
		// Upstream request path: wrap / re-wrap.
		m := pkt.Innermost()
		sess := fwd.Sessions[m.XID]
		if sess == nil {
			sess = &RelaySession{XID: m.XID, ClientID: m.ClientID,
				InIface: pkt.From, OutIface: fwd.ParentID, StartedAt: s.now}
			fwd.Sessions[m.XID] = sess
		}
		capsule := &RelayCapsule{Type: MsgRelayForward, RelayID: fwd.ID,
			InIface: pkt.From, OutIface: fwd.ParentID}
		if pkt.IsRelay() {
			capsule.Nested = pkt.Relay
		} else {
			capsule.Inner = pkt.Msg
		}
		next := s.nextHopUp(fwd.ID)
		if next == nil {
			return
		}
		out := &Packet{From: fwd.ID, To: next.ID, Relay: capsule, XID: m.XID}
		if next.Role == RoleForwarder {
			s.forwarderReceive(out)
		} else {
			s.dispatch(out)
		}
		return
	}

	if pkt.IsRelay() && pkt.Relay.Type == MsgRelayReply {
		// Downstream reply path.
		c := pkt.Relay
		sess := fwd.Sessions[pkt.XID]
		var outPkt *Packet
		if sess != nil {
			// Response to a request we relayed upstream: unwind along the
			// exact inbound interface recorded for this transaction. Peeling
			// our capsule finishes this relay's role, so drop the session
			// whether or not more capsules remain for lower relays.
			if c.Nested != nil {
				outPkt = &Packet{From: fwd.ID, To: sess.InIface, Relay: c.Nested, XID: pkt.XID}
			} else {
				outPkt = &Packet{From: fwd.ID, To: sess.InIface, Msg: c.Inner, XID: pkt.XID}
			}
			delete(fwd.Sessions, pkt.XID)
		} else {
			// Server-initiated downstream message (e.g. RECONFIGURE) with no
			// matching upstream transaction: route by the capsule's declared
			// outbound interface, which names the next downstream device.
			next := s.devs[c.OutIface]
			if next == nil {
				s.stats.PacketsDropped++
				s.logPacket(PktRecord{At: s.now, From: pkt.From, To: pkt.To,
					Kind: MsgRelayReply, XID: pkt.XID, Dropped: true,
					Note: "downstream route unresolved", Depth: pkt.RelayDepth()})
				return
			}
			if c.Nested != nil {
				outPkt = &Packet{From: fwd.ID, To: next.ID, Relay: c.Nested, XID: pkt.XID}
			} else {
				outPkt = &Packet{From: fwd.ID, To: next.ID, Msg: c.Inner, XID: pkt.XID}
			}
		}
		nextDev := s.devs[outPkt.To]
		if nextDev != nil && nextDev.Role == RoleForwarder {
			s.forwarderReceive(outPkt)
		} else {
			s.dispatch(outPkt)
		}
		return
	}

	// Anything else (e.g. bare server-to-client reply with no relay on path).
	s.dispatch(pkt)
}

// serverReceive unwraps relay capsules at a delegating device and returns
// the innermost message plus the capsule chain needed to reply.
func serverReceive(pkt *Packet) *PDMsg {
	return pkt.Innermost()
}

// replyCapsule builds the RELAY-REPL chain mirroring the request's RELAY-FORW
// chain, innermost-first, so each forwarder can peel exactly one layer.
func replyCapsule(chain *RelayCapsule, reply *PDMsg) *RelayCapsule {
	// Flatten the forward chain bottom-up, then rebuild in reverse.
	var hops []*RelayCapsule
	c := chain
	for c != nil {
		hops = append(hops, c)
		if c.Nested != nil {
			c = c.Nested
		} else {
			break
		}
	}
	var out *RelayCapsule
	for i := len(hops) - 1; i >= 0; i-- {
		rc := &RelayCapsule{Type: MsgRelayReply, RelayID: hops[i].RelayID,
			InIface: hops[i].OutIface, OutIface: hops[i].InIface}
		if out == nil {
			rc.Inner = reply
		} else {
			rc.Nested = out
		}
		out = rc
	}
	return out
}

// sendDownstream delivers a server reply to clientID, encapsulating it when
// the request arrived through forwarding devices.
func (s *Sim) sendDownstream(server *Dev, clientID string, reply *PDMsg, requestPkt *Packet) {
	next := s.devs[clientID]
	// Direct child?
	if next != nil && next.ParentID == server.ID {
		s.dispatch(&Packet{From: server.ID, To: clientID, Msg: reply, XID: reply.XID})
		return
	}
	// Relayed path: mirror the capsule chain, first hop is the topmost relay.
	if requestPkt != nil && requestPkt.IsRelay() {
		chain := replyCapsule(requestPkt.Relay, reply)
		top := chain
		// The topmost capsule's relay sits directly below the server.
		firstHop := s.devs[top.RelayID]
		if firstHop == nil {
			return
		}
		s.dispatch(&Packet{From: server.ID, To: firstHop.ID, Relay: chain, XID: reply.XID})
		return
	}
	// Fallback: walk the topology (used for server-initiated Reconfigure).
	chainIDs := s.parentChain(clientID)
	// chainIDs lists closest parent first and may run past the sending server
	// (e.g. client -> forwarder -> root -> isp, while root is the sender).
	// Cut everything above the server so the path starts exactly there.
	cut := len(chainIDs)
	for i, id := range chainIDs {
		if id == server.ID {
			cut = i
			break
		}
	}
	chainIDs = chainIDs[:cut+1]
	// Reverse to get server -> client order.
	var path []string
	for i := len(chainIDs) - 1; i >= 0; i-- {
		path = append(path, chainIDs[i])
	}
	path = append(path, clientID)
	if len(path) < 2 || path[0] != server.ID {
		return
	}
	first := s.devs[path[1]]
	if first.Role == RoleForwarder {
		// Build a synthetic chain from the forwarders on the path.
		var chain *RelayCapsule
		for i := len(path) - 2; i >= 1; i-- {
			rc := &RelayCapsule{Type: MsgRelayReply, RelayID: path[i],
				InIface: path[i-1], OutIface: path[i+1], Inner: reply}
			if chain != nil {
				rc.Inner = nil
				rc.Nested = chain
			}
			chain = rc
		}
		s.dispatch(&Packet{From: server.ID, To: path[1], Relay: chain, XID: reply.XID})
		return
	}
	s.dispatch(&Packet{From: server.ID, To: path[1], Msg: reply, XID: reply.XID})
}
