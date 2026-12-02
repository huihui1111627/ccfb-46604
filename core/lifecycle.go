package core

// Boot brings a device online. Routers immediately start prefix delegation;
// on a warm boot (reboot with intact flash) they first try CONFIRM to reclaim
// the previous binding instead of starting from scratch.
func (s *Sim) Boot(d *Dev, warm bool) {
	d.Online = true
	d.WarmBoot = warm
	d.Tx = map[uint32]*Tx{}
	d.Sessions = map[uint32]*RelaySession{}
	if d.Role == RoleForwarder {
		d.State = DevBound // forwarders have no prefix FSM
		return
	}
	if d.Role == RoleISP {
		d.State = DevBound
		return
	}
	d.State = DevInit
	if warm && d.Uplink != nil {
		s.confirmLease(d)
		return
	}
	d.Uplink = nil
	s.startDelegation(d)
}

// Shutdown takes a device offline gracefully: clients RELEASE their lease and
// servers stop answering. Forwarders simply drop their relay sessions.
func (s *Sim) Shutdown(d *Dev, graceful bool) {
	if !d.Online {
		return
	}
	d.Online = false
	if d.Role == RoleForwarder {
		d.Sessions = map[uint32]*RelaySession{}
		d.State = DevOffline
		return
	}
	if graceful && d.Uplink != nil && d.State != DevReleaseDone {
		// Flush one RELEASE even while going offline; the server may or may
		// not receive it (loss is still applied).
		d.Online = true
		s.startRelease(d)
		d.Online = false
		return
	}
	d.State = DevOffline
}

// Crash simulates abrupt power loss: no RELEASE is sent, timers and open
// transactions vanish, but the "flash" copy of the last lease survives.
func (s *Sim) Crash(d *Dev) {
	d.Crashes++
	d.Online = false
	d.State = DevOffline
	d.Tx = map[uint32]*Tx{}
	d.Sessions = map[uint32]*RelaySession{}
	d.PendingRenumber = nil
	// Note: d.Uplink deliberately retained as the flash record.
}

// confirmLease revalidates a remembered prefix after a warm restart.
func (s *Sim) confirmLease(d *Dev) {
	d.State = DevRequesting
	xid := s.newXID()
	msg := &PDMsg{Type: MsgConfirm, XID: xid, ClientID: d.ID,
		Prefix: &d.Uplink.Prefix}
	tx := &Tx{XID: xid, Kind: MsgConfirm, StartedAt: s.now, Attempts: 1,
		NextAt: s.now + retransmitDelay(0)}
	pkt := s.sendUpstream(d, msg)
	if pkt != nil {
		tx.LastPacket = pkt
	}
	d.Tx[xid] = tx
	s.scheduleRetransmit(d, tx)
}
