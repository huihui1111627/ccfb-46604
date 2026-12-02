package core

import (
	"fmt"

	"homestay-pd/ipnet"
)

// Lease timing constants, in simulated ticks (1 tick = 1 second of virtual time).
const (
	DefaultLeaseTime = 2400 // 40 virtual minutes
	T1Numerator      = 5    // renew at 50% of lease
	T1Denominator    = 10
	T2Numerator      = 8 // rebind at 80% of lease
	T2Denominator    = 10
	MaxRetransmit    = 6
	RetransmitBase   = 4
	RetransmitMax    = 64
	RenumberRetry    = 30
)

func t1(lease int64) int64 { return lease * T1Numerator / T1Denominator }
func t2(lease int64) int64 { return lease * T2Numerator / T2Denominator }

func retransmitDelay(attempt int) int64 {
	d := int64(RetransmitBase)
	for i := 0; i < attempt && d < RetransmitMax; i++ {
		d *= 2
	}
	if d > RetransmitMax {
		d = RetransmitMax
	}
	// Deterministic jitter from the sim RNG.
	return d
}

// scheduleRetransmit queues the next attempt marker for a transaction.
func (s *Sim) scheduleRetransmit(d *Dev, tx *Tx) {
	tx.NextAt = s.now + retransmitDelay(tx.Attempts)
	s.schedule(tx.NextAt, EvRetransmit, d.ID, &Packet{XID: tx.XID}, tx.Kind)
}

// newXID produces the next transaction ID from the deterministic stream.
func (s *Sim) newXID() uint32 { return uint32(s.rng.Uint64() & 0xffffff) }

// ---------------------------------------------------------------------------
// Client FSM (every router's upstream-facing side)
// ---------------------------------------------------------------------------

// startDelegation puts a router on the wire asking for its prefix.
func (s *Sim) startDelegation(d *Dev) {
	if !d.Online {
		return
	}
	d.State = DevSelecting
	xid := s.newXID()
	msg := &PDMsg{Type: MsgSolicit, XID: xid, ClientID: d.ID,
		HintLen: d.HintLen, RapidCommit: d.WantRapid}
	tx := &Tx{XID: xid, Kind: MsgSolicit, StartedAt: s.now, Attempts: 1,
		NextAt: s.now + retransmitDelay(0), Rapid: d.WantRapid}
	pkt := s.sendUpstream(d, msg)
	if pkt != nil {
		tx.LastPacket = pkt
	}
	d.Tx[xid] = tx
	s.scheduleRetransmit(d, tx)
}

// retransmit handles one client retransmission, giving up after MaxRetransmit.
func (s *Sim) retransmit(d *Dev, xid uint32) {
	tx, ok := d.Tx[xid]
	if !ok || tx.Done {
		return
	}
	if tx.Attempts >= MaxRetransmit {
		tx.Done = true
		d.State = DevInit
		s.logPacket(PktRecord{At: s.now, From: d.ID, To: d.ParentID,
			Kind: tx.Kind, XID: xid, Dropped: true,
			Note: fmt.Sprintf("gave up after %d attempts", tx.Attempts)})
		// Back off and start a fresh transaction later.
		s.schedule(s.now+RetransmitMax, EvScript, d.ID, nil, "restart-delegation")
		return
	}
	tx.Attempts++
	s.stats.Retransmits++
	// Re-send the original message through the relay path.
	pkt := s.sendUpstream(d, s.cloneTxMsg(d, tx))
	if pkt != nil {
		tx.LastPacket = pkt
	}
	s.scheduleRetransmit(d, tx)
}

func (s *Sim) cloneTxMsg(d *Dev, tx *Tx) *PDMsg {
	switch tx.Kind {
	case MsgSolicit:
		return &PDMsg{Type: MsgSolicit, XID: tx.XID, ClientID: d.ID,
			HintLen: d.HintLen, RapidCommit: tx.Rapid}
	case MsgRequest:
		return &PDMsg{Type: MsgRequest, XID: tx.XID, ClientID: d.ID,
			ServerID: tx.LastPacket.Innermost().ServerID,
			HintLen:  d.HintLen, RapidCommit: tx.Rapid,
			Prefix: tx.LastPacket.Innermost().Prefix}
	case MsgRenew:
		v := d.Uplink
		return &PDMsg{Type: MsgRenew, XID: tx.XID, ClientID: d.ID,
			ServerID: v.ServerID, Prefix: &v.Prefix, LeaseTime: v.LeaseTime}
	case MsgRebind:
		v := d.Uplink
		return &PDMsg{Type: MsgRebind, XID: tx.XID, ClientID: d.ID,
			Prefix: &v.Prefix, LeaseTime: v.LeaseTime}
	case MsgRelease:
		v := d.Uplink
		return &PDMsg{Type: MsgRelease, XID: tx.XID, ClientID: d.ID,
			ServerID: v.ServerID, Prefix: &v.Prefix}
	case MsgConfirm:
		v := d.Uplink
		return &PDMsg{Type: MsgConfirm, XID: tx.XID, ClientID: d.ID,
			Prefix: &v.Prefix}
	}
	return nil
}

// handleAdvertise processes a server offer.
func (s *Sim) handleAdvertise(d *Dev, m *PDMsg, reqPkt *Packet) {
	tx, ok := d.Tx[m.XID]
	if !ok || tx.Done {
		return
	}
	if m.Status != StatusSuccess {
		// Server cannot satisfy us at all; record and retry later.
		tx.Done = true
		d.State = DevInit
		s.schedule(s.now+RetransmitMax, EvScript, d.ID, nil,
			fmt.Sprintf("retry after %s (max /%d)", m.Status, m.MaxAvailLen))
		return
	}
	tx.Done = true
	d.State = DevRequesting
	xid := s.newXID()
	req := &PDMsg{Type: MsgRequest, XID: xid, ClientID: d.ID,
		ServerID: m.ServerID, HintLen: d.HintLen, Prefix: m.Prefix,
		RapidCommit: d.WantRapid}
	ntx := &Tx{XID: xid, Kind: MsgRequest, StartedAt: s.now, Attempts: 1,
		NextAt: s.now + retransmitDelay(0), Rapid: d.WantRapid}
	pkt := s.sendUpstream(d, req)
	if pkt != nil {
		ntx.LastPacket = pkt
	}
	d.Tx[xid] = ntx
	s.scheduleRetransmit(d, ntx)
}

// handleReply is the single entry point for REPLY messages on the client side.
func (s *Sim) handleReply(d *Dev, m *PDMsg, reqPkt *Packet) {
	// A RENEW reply that carries a new prefix is the completion of a
	// server-pushed renumbering job.
	if m.Type == MsgReply && len(d.PendingRenumber) > 0 && m.Status == StatusSuccess {
		if s.completeRenumber(d, m) {
			return
		}
	}
	switch {
	case d.Tx[m.XID] != nil && d.Tx[m.XID].Kind == MsgRequest:
		s.bindLease(d, m, reqPkt)
	case d.Tx[m.XID] != nil && d.Tx[m.XID].Kind == MsgSolicit:
		// Two-message rapid commit: the REPLY answers the SOLICIT directly.
		s.bindLease(d, m, reqPkt)
	case d.Tx[m.XID] != nil && d.Tx[m.XID].Kind == MsgRenew:
		s.finishRenew(d, m)
	case d.Tx[m.XID] != nil && d.Tx[m.XID].Kind == MsgRebind:
		s.finishRebind(d, m)
	case d.Tx[m.XID] != nil && d.Tx[m.XID].Kind == MsgRelease:
		s.finishRelease(d, m)
	case d.Tx[m.XID] != nil && d.Tx[m.XID].Kind == MsgConfirm:
		s.finishConfirm(d, m)
	default:
		// Late reply to a dead transaction; ignore.
	}
}

// finishConfirm handles the warm-boot CONFIRM answer: reclaim the binding on
// success, otherwise restart delegation from zero.
func (s *Sim) finishConfirm(d *Dev, m *PDMsg) {
	tx := d.Tx[m.XID]
	if tx != nil {
		tx.Done = true
	}
	if m.Status != StatusSuccess || m.Prefix == nil {
		d.Uplink = nil
		s.startDelegation(d)
		return
	}
	d.Uplink = &LeaseView{Prefix: *m.Prefix, ServerID: m.ServerID,
		LeaseTime: m.LeaseTime, GrantedAt: s.now, ExpiresAt: s.now + m.LeaseTime}
	d.State = DevBound
	d.T1At = s.now + t1(m.LeaseTime)
	d.T2At = s.now + t2(m.LeaseTime)
	d.ExpireAt = s.now + m.LeaseTime
	s.schedule(d.T1At, EvT1, d.ID, nil, "T1 renew")
	s.schedule(d.T2At, EvT2, d.ID, nil, "T2 rebind")
	s.schedule(d.ExpireAt, EvExpire, d.ID, nil, "lease expiry")
	s.rebuildSubnets(d)
}

// bindLease installs a granted prefix and (re)builds the LAN side.
func (s *Sim) bindLease(d *Dev, m *PDMsg, reqPkt *Packet) {
	if m.Status != StatusSuccess || m.Prefix == nil {
		tx := d.Tx[m.XID]
		if tx != nil {
			tx.Done = true
		}
		d.State = DevInit
		s.schedule(s.now+RetransmitMax, EvScript, d.ID, nil, "retry after failed REPLY")
		return
	}
	tx := d.Tx[m.XID]
	if tx != nil {
		tx.Done = true
	}
	granted := *m.Prefix
	d.Uplink = &LeaseView{Prefix: granted, ServerID: m.ServerID,
		LeaseTime: m.LeaseTime, GrantedAt: s.now, ExpiresAt: s.now + m.LeaseTime}
	d.State = DevBound
	d.T1At = s.now + t1(m.LeaseTime)
	d.T2At = s.now + t2(m.LeaseTime)
	d.ExpireAt = s.now + m.LeaseTime
	s.schedule(d.T1At, EvT1, d.ID, nil, "T1 renew")
	s.schedule(d.T2At, EvT2, d.ID, nil, "T2 rebind")
	s.schedule(d.ExpireAt, EvExpire, d.ID, nil, "lease expiry")
	s.stats.Allocations++
	s.rebuildSubnets(d)
}

// rebuildSubnets re-carves the granted prefix into the router's LAN segments.
// If the grant is smaller (longer prefix) than the hint, the router adapts by
// choosing a feasible subnet length instead of assuming the hint worked.
// Hosts are cleared: after a renumber, terminals re-join on the new segments
// via SLAAC/DHCP rather than keeping addresses from the old prefix.
func (s *Sim) rebuildSubnets(d *Dev) {
	if len(d.Subnets) == 0 || d.Uplink == nil {
		return
	}
	renumbering := d.State == DevRenumbering
	need := len(d.Subnets)
	root := d.Uplink.Prefix
	// Smallest subnet length that still fits `need` segments.
	bits := 0
	for (1 << bits) < need {
		bits++
	}
	subLen := int(root.Len) + bits
	if subLen > 128 {
		subLen = 128
	}
	// Respect the operator's preferred subnet hint when space allows.
	if d.SubnetHint > root.Len && int(d.SubnetHint) >= subLen {
		subLen = int(d.SubnetHint)
	}
	for i, sn := range d.Subnets {
		pfx, err := root.SubPrefix(ipnet.U128From64(uint64(i)), uint8(subLen))
		if err != nil {
			continue
		}
		sn.Prefix = pfx
		sn.PrefixS = pfx.String()
		if renumbering {
			// Old host addresses are inside the prefix being abandoned.
			sn.Hosts = nil
		}
	}
}

// startRenew implements T1: unicast RENEW to the known server.
func (s *Sim) startRenew(d *Dev) {
	if d.State != DevBound || d.Uplink == nil {
		return
	}
	d.State = DevRenewing
	xid := s.newXID()
	msg := &PDMsg{Type: MsgRenew, XID: xid, ClientID: d.ID,
		ServerID: d.Uplink.ServerID, Prefix: &d.Uplink.Prefix,
		LeaseTime: d.Uplink.LeaseTime}
	tx := &Tx{XID: xid, Kind: MsgRenew, StartedAt: s.now, Attempts: 1,
		NextAt: s.now + retransmitDelay(0)}
	pkt := s.sendUpstream(d, msg)
	if pkt != nil {
		tx.LastPacket = pkt
	}
	d.Tx[xid] = tx
	s.scheduleRetransmit(d, tx)
}

func (s *Sim) finishRenew(d *Dev, m *PDMsg) {
	tx := d.Tx[m.XID]
	if tx != nil {
		tx.Done = true
	}
	if m.Status != StatusSuccess {
		// Renew refused; fall through to rebind at T2.
		d.State = DevBound
		return
	}
	s.stats.Renewals++
	d.State = DevBound
	if m.LeaseTime > 0 {
		d.Uplink.LeaseTime = m.LeaseTime
	}
	d.Uplink.ExpiresAt = s.now + d.Uplink.LeaseTime
	d.T1At = s.now + t1(d.Uplink.LeaseTime)
	d.T2At = s.now + t2(d.Uplink.LeaseTime)
	d.ExpireAt = d.Uplink.ExpiresAt
	s.schedule(d.T1At, EvT1, d.ID, nil, "T1 renew")
	s.schedule(d.T2At, EvT2, d.ID, nil, "T2 rebind")
	s.schedule(d.ExpireAt, EvExpire, d.ID, nil, "lease expiry")
}

// startRebind implements T2: broadcast-style REBIND without ServerID, so any
// authoritative server may answer.
func (s *Sim) startRebind(d *Dev) {
	if (d.State != DevBound && d.State != DevRenewing) || d.Uplink == nil {
		return
	}
	d.State = DevRebinding
	d.RebindRetry++
	xid := s.newXID()
	msg := &PDMsg{Type: MsgRebind, XID: xid, ClientID: d.ID,
		Prefix: &d.Uplink.Prefix, LeaseTime: d.Uplink.LeaseTime}
	tx := &Tx{XID: xid, Kind: MsgRebind, StartedAt: s.now, Attempts: 1,
		NextAt: s.now + retransmitDelay(d.RebindRetry)}
	pkt := s.sendUpstream(d, msg)
	if pkt != nil {
		tx.LastPacket = pkt
	}
	d.Tx[xid] = tx
	s.scheduleRetransmit(d, tx)
}

func (s *Sim) finishRebind(d *Dev, m *PDMsg) {
	tx := d.Tx[m.XID]
	if tx != nil {
		tx.Done = true
	}
	if m.Status != StatusSuccess {
		d.State = DevBound // keep trying until expiry
		return
	}
	s.stats.Renewals++
	d.State = DevBound
	if m.ServerID != "" {
		d.Uplink.ServerID = m.ServerID
	}
	if m.LeaseTime > 0 {
		d.Uplink.LeaseTime = m.LeaseTime
	}
	d.Uplink.ExpiresAt = s.now + d.Uplink.LeaseTime
	d.T1At = s.now + t1(d.Uplink.LeaseTime)
	d.T2At = s.now + t2(d.Uplink.LeaseTime)
	d.ExpireAt = d.Uplink.ExpiresAt
	s.schedule(d.T1At, EvT1, d.ID, nil, "T1 renew")
	s.schedule(d.T2At, EvT2, d.ID, nil, "T2 rebind")
	s.schedule(d.ExpireAt, EvExpire, d.ID, nil, "lease expiry")
}

// leaseExpire handles an unrenewed lease: the client stops using the prefix.
func (s *Sim) leaseExpire(d *Dev) {
	if d.State == DevOffline || d.Uplink == nil {
		return
	}
	// Only fire if this is still the live expiry.
	if d.ExpireAt != s.now {
		return
	}
	d.State = DevInit
	d.Uplink = nil
	d.Subnets = nil
	// Begin a fresh round after a short pause.
	s.schedule(s.now+RetransmitBase, EvScript, d.ID, nil, "restart-delegation")
}

// startRelease sends RELEASE during graceful shutdown.
func (s *Sim) startRelease(d *Dev) {
	if d.Uplink == nil {
		d.State = DevReleaseDone
		return
	}
	xid := s.newXID()
	msg := &PDMsg{Type: MsgRelease, XID: xid, ClientID: d.ID,
		ServerID: d.Uplink.ServerID, Prefix: &d.Uplink.Prefix}
	tx := &Tx{XID: xid, Kind: MsgRelease, StartedAt: s.now, Attempts: 1,
		NextAt: s.now + retransmitDelay(0)}
	pkt := s.sendUpstream(d, msg)
	if pkt != nil {
		tx.LastPacket = pkt
	}
	d.Tx[xid] = tx
	s.scheduleRetransmit(d, tx)
}

func (s *Sim) finishRelease(d *Dev, m *PDMsg) {
	tx := d.Tx[m.XID]
	if tx != nil {
		tx.Done = true
	}
	s.stats.Releases++
	d.State = DevReleaseDone
	d.Uplink = nil
	d.Subnets = nil
}
