package core

import "homestay-pd/ipnet"

// handlePD is the server-side entry point invoked once a message reaches a
// delegating device (relay capsules already unwrapped).
func (s *Sim) handlePD(server *Dev, m *PDMsg, reqPkt *Packet) {
	if !server.Online || server.Pool == nil {
		return
	}
	switch m.Type {
	case MsgSolicit:
		s.serverSolicit(server, m, reqPkt)
	case MsgRequest:
		s.serverRequest(server, m, reqPkt)
	case MsgRenew:
		s.serverRenew(server, m, reqPkt)
	case MsgRebind:
		s.serverRebind(server, m, reqPkt)
	case MsgRelease:
		s.serverRelease(server, m, reqPkt)
	case MsgConfirm:
		s.serverConfirm(server, m, reqPkt)
	}
}

func (s *Sim) advertiseReply(server *Dev, m *PDMsg) *PDMsg {
	return &PDMsg{Type: MsgAdvertise, XID: m.XID, ClientID: m.ClientID,
		ServerID: server.ServerID}
}

func (s *Sim) genericReply(server *Dev, m *PDMsg) *PDMsg {
	return &PDMsg{Type: MsgReply, XID: m.XID, ClientID: m.ClientID,
		ServerID: server.ServerID}
}

// serverSolicit answers with an ADVERTISE, unless the client asked for rapid
// commit and this server's policy permits it, in which case the two-message
// exchange completes immediately with a REPLY carrying the lease.
func (s *Sim) serverSolicit(server *Dev, m *PDMsg, reqPkt *Packet) {
	res := server.Pool.AllocateBest(m.ClientID, m.HintLen, s.now+DefaultLeaseTime)
	if m.RapidCommit && server.RapidPolicy && res.OK {
		reply := s.genericReply(server, m)
		reply.RapidCommit = true
		reply.Prefix = &res.Prefix
		reply.PrefixS = res.Prefix.String()
		reply.LeaseTime = DefaultLeaseTime
		reply.Status = StatusSuccess
		reply.Reason = res.Reason
		s.refreshRIB(server, "rapid-commit delegation")
		s.sendDownstream(server, m.ClientID, reply, reqPkt)
		return
	}
	if !res.OK {
		// Nothing available at all: undo nothing, tell the client the ceiling.
		adv := s.advertiseReply(server, m)
		adv.Status = StatusNoPrefixAvail
		adv.MaxAvailLen = res.MaxAvailLen
		adv.Reason = res.Reason
		s.sendDownstream(server, m.ClientID, adv, reqPkt)
		return
	}
	// Four-message flow: reserve nothing yet, just advertise the offer.
	// (The trie commit above is rolled back; the REQUEST is the authority.)
	server.Pool.Release(res.Prefix)
	adv := s.advertiseReply(server, m)
	adv.Status = StatusSuccess
	pfx := res.Prefix
	adv.Prefix = &pfx
	adv.PrefixS = pfx.String()
	adv.LeaseTime = DefaultLeaseTime
	adv.Reason = res.Reason
	s.sendDownstream(server, m.ClientID, adv, reqPkt)
}

// serverRequest is the authoritative allocation step of the four-message flow.
func (s *Sim) serverRequest(server *Dev, m *PDMsg, reqPkt *Packet) {
	reply := s.genericReply(server, m)
	wantLen := m.HintLen
	if m.Prefix != nil {
		wantLen = m.Prefix.Len // honor the offered length when the client echoes it
	}
	// Rapid commit on REQUEST is invalid (it belongs on SOLICIT): fall through
	// to the normal path regardless of the flag.
	res := server.Pool.AllocateBest(m.ClientID, wantLen, s.now+DefaultLeaseTime)
	if !res.OK {
		reply.Status = StatusNoPrefixAvail
		reply.MaxAvailLen = res.MaxAvailLen
		reply.Reason = res.Reason
		s.sendDownstream(server, m.ClientID, reply, reqPkt)
		return
	}
	reply.Status = StatusSuccess
	reply.Prefix = &res.Prefix
	reply.PrefixS = res.Prefix.String()
	reply.LeaseTime = DefaultLeaseTime
	reply.Reason = res.Reason
	s.refreshRIB(server, "delegation via REQUEST")
	s.sendDownstream(server, m.ClientID, reply, reqPkt)
}

// serverRenew extends a binding the server still recognizes.
func (s *Sim) serverRenew(server *Dev, m *PDMsg, reqPkt *Packet) {
	reply := s.genericReply(server, m)
	if m.Prefix == nil {
		reply.Status = StatusUnspecFail
		s.sendDownstream(server, m.ClientID, reply, reqPkt)
		return
	}
	lease, ok := server.Pool.Lease(*m.Prefix)
	if !ok || lease.ClientID != m.ClientID {
		reply.Status = StatusNoBinding
		reply.Reason = "no matching binding on this server"
		s.sendDownstream(server, m.ClientID, reply, reqPkt)
		return
	}
	// Renumbering case: a held replacement block is waiting for this client.
	// The RENEW is the authenticated hand-off, so the reply carries the new
	// prefix instead of extending the old (soon-to-be-released) binding.
	if held := s.findHeldFor(server, m.ClientID); held != nil {
		reply.Status = StatusSuccess
		newPfx := held.Prefix
		reply.Prefix = &newPfx
		reply.PrefixS = newPfx.String()
		reply.RenumberFrom = m.Prefix
		reply.LeaseTime = DefaultLeaseTime
		reply.Reason = "renumber onto replacement prefix"
		s.sendDownstream(server, m.ClientID, reply, reqPkt)
		return
	}
	newExp := s.now + DefaultLeaseTime
	server.Pool.Renew(*m.Prefix, newExp)
	reply.Status = StatusSuccess
	reply.Prefix = m.Prefix
	reply.PrefixS = m.Prefix.String()
	reply.LeaseTime = DefaultLeaseTime
	s.refreshRIB(server, "renewal")
	s.sendDownstream(server, m.ClientID, reply, reqPkt)
}

// findHeldFor returns the client's in-flight replacement reservation, if any.
func (s *Sim) findHeldFor(server *Dev, clientID string) *Lease {
	for _, l := range server.Pool.HeldLeases() {
		if l.ClientID == clientID {
			return &l
		}
	}
	return nil
}

// reapExpiredLeases walks every pool and reclaims delegations whose lease
// clock has elapsed without renewal. It mirrors the server behaviour in real
// DHCPv6-PD and guarantees a crashed client cannot hold address space forever.
func (s *Sim) reapExpiredLeases() {
	for _, d := range s.Devices() {
		if d.Pool == nil {
			continue
		}
		for _, l := range d.Pool.ActiveLeases() {
			if l.Expires > 0 && l.Expires <= s.now {
				client := s.devs[l.ClientID]
				// A live, bound client should have renewed; only reap when the
				// binding is genuinely stale (offline or using another prefix).
				if client != nil && client.Online && client.State == DevBound &&
					client.Uplink != nil && client.Uplink.Prefix.Equal(l.Prefix) {
					continue
				}
				d.Pool.ClearRenumbering(l.Prefix)
				d.Pool.Release(l.Prefix)
				s.refreshRIB(d, "lease expiry reaped "+l.ClientID)
				s.stats.Releases++
			}
		}
	}
}

// serverRebind answers only when the binding lives on this server.
func (s *Sim) serverRebind(server *Dev, m *PDMsg, reqPkt *Packet) {
	reply := s.genericReply(server, m)
	if m.Prefix == nil {
		return // silent on rebind to foreign bindings
	}
	lease, ok := server.Pool.Lease(*m.Prefix)
	if !ok || lease.ClientID != m.ClientID {
		return
	}
	newExp := s.now + DefaultLeaseTime
	server.Pool.Renew(*m.Prefix, newExp)
	reply.Status = StatusSuccess
	reply.Prefix = m.Prefix
	reply.PrefixS = m.Prefix.String()
	reply.LeaseTime = DefaultLeaseTime
	s.refreshRIB(server, "rebind")
	s.sendDownstream(server, m.ClientID, reply, reqPkt)
}

// serverRelease frees the binding and withdraws the route.
func (s *Sim) serverRelease(server *Dev, m *PDMsg, reqPkt *Packet) {
	reply := s.genericReply(server, m)
	if m.Prefix == nil {
		reply.Status = StatusUnspecFail
		s.sendDownstream(server, m.ClientID, reply, reqPkt)
		return
	}
	lease, ok := server.Pool.Lease(*m.Prefix)
	if !ok || lease.ClientID != m.ClientID {
		reply.Status = StatusNoBinding
		s.sendDownstream(server, m.ClientID, reply, reqPkt)
		return
	}
	server.Pool.Release(*m.Prefix)
	reply.Status = StatusSuccess
	reply.Prefix = m.Prefix
	reply.PrefixS = m.Prefix.String()
	s.refreshRIB(server, "release")
	s.sendDownstream(server, m.ClientID, reply, reqPkt)
}

// serverConfirm validates that a prefix remembered across a restart is still
// valid for the client on this server.
func (s *Sim) serverConfirm(server *Dev, m *PDMsg, reqPkt *Packet) {
	reply := s.genericReply(server, m)
	if m.Prefix != nil {
		if lease, ok := server.Pool.Lease(*m.Prefix); ok && lease.ClientID == m.ClientID {
			reply.Status = StatusSuccess
			reply.Prefix = m.Prefix
			reply.PrefixS = m.Prefix.String()
			reply.LeaseTime = max64(lease.Expires-s.now, DefaultLeaseTime)
			s.sendDownstream(server, m.ClientID, reply, reqPkt)
			return
		}
	}
	reply.Status = StatusNoBinding
	reply.Reason = "prefix no longer valid; re-run delegation"
	s.sendDownstream(server, m.ClientID, reply, reqPkt)
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// holdReplacement reserves a new block for a client whose current delegation
// overlaps a fresh operator exclusion.
func (s *Sim) holdReplacement(server *Dev, clientID string, old ipnet.Prefix) (AllocResult, bool) {
	res := server.Pool.Hold(clientID, old.Len, s.now+DefaultLeaseTime)
	if res.OK {
		// HELD blocks carry traffic during the renumber window, so the route
		// must be in place before the RECONFIGURE is sent.
		s.refreshRIB(server, "hold replacement for "+clientID)
	}
	return res, res.OK
}
