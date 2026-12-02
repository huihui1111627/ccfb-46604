package core

import (
	"fmt"

	"homestay-pd/ipnet"
)

// ApplyExclusion marks a block unusable on a delegating device and starts the
// renumbering workflow for every existing lease that overlaps it.
func (s *Sim) ApplyExclusion(server *Dev, pfx ipnet.Prefix, mark string) error {
	affected, err := server.Pool.Exclude(pfx, mark)
	if err != nil {
		return err
	}
	s.stats.Exclusions++
	s.refreshRIB(server, "exclusion "+mark)
	for _, lease := range affected {
		server.Pool.MarkRenumbering(lease.Prefix)
		s.beginRenumber(server, lease, mark)
	}
	return nil
}

// LiftExclusion removes an operator mark. Space returns to the free pool;
// clients that moved away are not force-moved back.
func (s *Sim) LiftExclusion(server *Dev, pfx ipnet.Prefix) error {
	if err := server.Pool.Unexclude(pfx); err != nil {
		return err
	}
	s.refreshRIB(server, "exclusion lifted")
	return nil
}

// beginRenumber reserves a replacement block and pushes a RECONFIGURE to the
// affected client. The old lease stays LEASED (and routable) until the client
// confirms the move, so connectivity never has a two-leases gap.
func (s *Sim) beginRenumber(server *Dev, lease *Lease, mark string) {
	res, ok := s.holdReplacement(server, lease.ClientID, lease.Prefix)
	client := s.devs[lease.ClientID]
	if !ok || client == nil {
		// No replacement space: queue the job and keep retrying; the mark is
		// recorded so the block will never be re-delegated meanwhile.
		if client != nil {
			client.PendingRenumber = append(client.PendingRenumber, RenumberJob{
				OldPrefix: lease.Prefix, Mark: mark, ServerID: server.ID,
				Phase: "waiting-for-space", Attempts: 1})
			client.RenumberTimer = s.now + RenumberRetry
			s.schedule(client.RenumberTimer, EvRenumber, client.ID, nil, "renumber retry")
		}
		return
	}
	job := RenumberJob{OldPrefix: lease.Prefix, NewPrefix: res.Prefix,
		Mark: mark, ServerID: server.ID, Phase: "offered",
		XID: s.newXID()}
	if client != nil {
		client.PendingRenumber = append(client.PendingRenumber, job)
		client.State = DevRenumbering
		// Watchdog: if the push or the follow-up RENEW is lost, the client
		// re-attempts the whole renumber handshake until it completes.
		client.RenumberTimer = s.now + RenumberRetry
		s.schedule(client.RenumberTimer, EvRenumber, client.ID, &Packet{XID: job.XID}, "reconfigure-watchdog")
	}
	s.sendReconfigure(server, lease.ClientID, job)
}

// sendReconfigure emits one server-initiated RECONFIGURE along the relay path.
func (s *Sim) sendReconfigure(server *Dev, clientID string, job RenumberJob) {
	m := &PDMsg{Type: MsgReconfigure, XID: job.XID, ClientID: clientID,
		ServerID: server.ID, Prefix: &job.NewPrefix, PrefixS: job.NewPrefix.String(),
		RenumberFrom: &job.OldPrefix, Reason: "operator exclusion " + job.Mark}
	s.stats.Renumbers++
	s.sendDownstream(server, clientID, m, nil)
}

// handleReconfigure is the client-side reaction to a server push. The client
// must RENEW through the normal authenticated flow to actually take the new
// prefix; the RECONFIGURE itself only announces the change.
func (s *Sim) handleReconfigure(d *Dev, m *PDMsg) {
	var job *RenumberJob
	for i := range d.PendingRenumber {
		if d.PendingRenumber[i].XID == m.XID {
			job = &d.PendingRenumber[i]
			break
		}
	}
	if job == nil {
		// Unrequested reconfigure: ignore.
		return
	}
	job.Phase = "renewing"
	xid := s.newXID()
	msg := &PDMsg{Type: MsgRenew, XID: xid, ClientID: d.ID,
		ServerID: m.ServerID, Prefix: &job.OldPrefix,
		LeaseTime: d.Uplink.LeaseTime}
	if m.Prefix != nil {
		msg.Reason = "accept renumber to " + m.Prefix.String()
	}
	tx := &Tx{XID: xid, Kind: MsgRenew, StartedAt: s.now, Attempts: 1,
		NextAt: s.now + retransmitDelay(0)}
	pkt := s.sendUpstream(d, msg)
	if pkt != nil {
		tx.LastPacket = pkt
	}
	d.Tx[xid] = tx
	job.XID = xid // tie the job to the RENEW transaction
	s.scheduleRetransmit(d, tx)
}

// completeRenumber is called from handleReply when a RENEW tied to a job
// returns successfully: swap the client's prefix, then release the old one.
func (s *Sim) completeRenumber(d *Dev, m *PDMsg) bool {
	for i := range d.PendingRenumber {
		job := &d.PendingRenumber[i]
		if job.Phase == "renewing" && m.Prefix != nil && m.Prefix.Equal(job.NewPrefix) {
			server := s.devs[job.ServerID]
			if server != nil {
				// Release old, promote held replacement to a real lease.
				server.Pool.ClearRenumbering(job.OldPrefix)
				server.Pool.Release(job.OldPrefix)
				server.Pool.PromoteHeld(job.NewPrefix, s.now+DefaultLeaseTime)
				s.refreshRIB(server, "renumber complete "+job.Mark)
			}
			// Swap client-side view and re-carve LAN segments. Keep the
			// RENUMBERING state across rebuildSubnets so stale hosts on the
			// abandoned prefix are purged, then return to BOUND.
			d.Uplink.Prefix = job.NewPrefix
			d.Uplink.GrantedAt = s.now
			d.Uplink.ExpiresAt = s.now + DefaultLeaseTime
			d.T1At = s.now + t1(DefaultLeaseTime)
			d.T2At = s.now + t2(DefaultLeaseTime)
			d.ExpireAt = s.now + DefaultLeaseTime
			d.State = DevRenumbering
			s.rebuildSubnets(d)
			d.State = DevBound
			d.PendingRenumber = append(d.PendingRenumber[:i], d.PendingRenumber[i+1:]...)
			return true
		}
	}
	return false
}

// retryRenumber drives all in-flight renumbering jobs forward. It covers both
// "waiting for replacement space" and a handshake whose RECONFIGURE/RENEW was
// lost on a lossy link, so no job can get stranded permanently.
func (s *Sim) retryRenumber(d *Dev) {
	if len(d.PendingRenumber) == 0 {
		return
	}
	// Ignore stale watchdogs for jobs that already finished.
	if d.RenumberTimer != s.now {
		return
	}
	for i := 0; i < len(d.PendingRenumber); i++ {
		job := &d.PendingRenumber[i]
		server := s.devs[job.ServerID]
		if server == nil {
			continue
		}
		// The old lease is already gone: nothing left to renumber.
		if _, ok := server.Pool.Lease(job.OldPrefix); !ok {
			d.PendingRenumber = append(d.PendingRenumber[:i], d.PendingRenumber[i+1:]...)
			i--
			continue
		}
		job.Attempts++

		if job.Phase == "waiting-for-space" {
			res, ok := s.holdReplacement(server, d.ID, job.OldPrefix)
			if !ok {
				d.RenumberTimer = s.now + RenumberRetry
				s.schedule(d.RenumberTimer, EvRenumber, d.ID, nil, "renumber retry")
				continue
			}
			job.NewPrefix = res.Prefix
			job.Phase = "offered"
			job.XID = s.newXID()
			d.State = DevRenumbering
		}

		if job.Phase == "offered" {
			// Re-push the announcement; a fresh XID invalidates any partial
			// state from a previous attempt that died mid-flight.
			job.XID = s.newXID()
			s.sendReconfigure(server, d.ID, *job)
			d.RenumberTimer = s.now + RenumberRetry
			s.schedule(d.RenumberTimer, EvRenumber, d.ID, &Packet{XID: job.XID}, "reconfigure-watchdog")
			continue
		}

		if job.Phase == "renewing" {
			// The RENEW transaction died after MaxRetransmit: restart the
			// handshake from the RECONFIGURE so the server re-arms the reply.
			job.Phase = "offered"
			job.XID = s.newXID()
			s.sendReconfigure(server, d.ID, *job)
			d.RenumberTimer = s.now + RenumberRetry
			s.schedule(d.RenumberTimer, EvRenumber, d.ID, &Packet{XID: job.XID}, "reconfigure-watchdog")
		}
	}
	if len(d.PendingRenumber) == 0 && d.State == DevRenumbering {
		d.State = DevBound
	}
}

// AddHost auto-addresses one terminal inside a leaf router's subnet.
func (s *Sim) AddHost(router *Dev, subnetIdx int, kind string) (*Host, error) {
	if subnetIdx < 0 || subnetIdx >= len(router.Subnets) {
		return nil, fmt.Errorf("subnet index %d out of range", subnetIdx)
	}
	sn := router.Subnets[subnetIdx]
	router.HostCounter++
	id := fmt.Sprintf("%s-h%d", router.ID, router.HostCounter)
	// Address = subnet network + host counter, kept inside the block.
	hostNo := ipnet.U128From64(uint64(router.HostCounter) + 1)
	addr := sn.Prefix.Addr.Or(hostNo)
	h := &Host{ID: id, Addr: addr,
		AddrS: ipnet.Prefix{Addr: addr, Len: 128}.Netip().Addr().String(),
		Kind:  kind, Expire: s.now + DefaultLeaseTime}
	sn.Hosts = append(sn.Hosts, h)
	s.schedule(h.Expire, EvHostExpire, router.ID, nil, sn.Name+"/"+h.ID)
	return h, nil
}

func (s *Sim) expireHost(router *Dev, detail string) {
	for _, sn := range router.Subnets {
		for i, h := range sn.Hosts {
			if sn.Name+"/"+h.ID == detail && h.Expire == s.now {
				sn.Hosts = append(sn.Hosts[:i], sn.Hosts[i+1:]...)
				return
			}
		}
	}
}
