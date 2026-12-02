package core

import "container/heap"

// Step processes the next scheduled event. It returns false when the queue is
// empty. All state changes happen here, under one virtual clock, so runs are
// fully reproducible.
func (s *Sim) Step() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events.Len() == 0 {
		return false
	}
	ev := s.popEvent()
	s.now = ev.At
	switch ev.Kind {
	case EvPacket:
		s.deliver(ev.Packet)
	case EvRetransmit:
		if d := s.devs[ev.DevID]; d != nil && d.Online {
			var xid uint32
			if ev.Packet != nil {
				xid = ev.Packet.XID
			}
			s.retransmit(d, xid)
		}
	case EvT1:
		if d := s.devs[ev.DevID]; d != nil && d.Online && d.T1At == s.now {
			s.startRenew(d)
		}
	case EvT2:
		if d := s.devs[ev.DevID]; d != nil && d.Online && d.T2At == s.now {
			s.startRebind(d)
		}
	case EvExpire:
		if d := s.devs[ev.DevID]; d != nil && d.Online {
			s.leaseExpire(d)
		}
		// Server-side sweep: any delegation whose clock ran out is reclaimed
		// even if the client vanished without sending RELEASE (crash + lost
		// rebind). This is what prevents orphaned leases after a hard stop.
		s.reapExpiredLeases()
	case EvHostExpire:
		if d := s.devs[ev.DevID]; d != nil {
			s.expireHost(d, ev.Detail)
		}
	case EvRenumber:
		if d := s.devs[ev.DevID]; d != nil && d.Online {
			s.retryRenumber(d)
		}
	case EvReap:
		s.reapExpiredLeases()
		s.schedule(s.now+LeaseReapInterval, EvReap, "root", nil, "periodic reap")
	case EvScript:
		s.runScriptHook(ev)
	}
	return true
}

func (s *Sim) popEvent() *TimedEvent {
	for s.events.Len() > 0 {
		ev := heapPop(&s.events)
		// Stale markers are simply skipped.
		return ev
	}
	return nil
}

// deliver routes one inbound packet to the correct handler at its destination.
func (s *Sim) deliver(pkt *Packet) {
	dst := s.devs[pkt.To]
	if dst == nil {
		return
	}
	if !dst.Online {
		s.stats.PacketsDropped++
		s.logPacket(PktRecord{At: s.now, From: pkt.From, To: pkt.To,
			Kind: s.pktKind(pkt), XID: pkt.XID, Dropped: true,
			Note: "destination offline", Depth: pkt.RelayDepth()})
		return
	}
	if dst.Role == RoleForwarder {
		s.forwarderReceive(pkt)
		return
	}
	// Delegating device (ISP / router): unwrap and process the inner message.
	m := serverReceive(pkt)
	if m == nil {
		return
	}
	if m.Type == MsgReconfigure {
		// Server-pushed message terminating at a client router.
		s.handleReconfigure(dst, m)
		return
	}
	if m.Type == MsgAdvertise {
		// Offer in the four-message flow; client follows up with REQUEST.
		s.handleAdvertise(dst, m, pkt)
		return
	}
	if m.Type == MsgReply {
		s.handleReply(dst, m, pkt)
		return
	}
	s.handlePD(dst, m, pkt)
}

// Run drains events until maxTicks virtual seconds have elapsed or the queue
// is empty. Lease timers keep rescheduling themselves, so a time bound is
// mandatory for headless runs.
func (s *Sim) Run(maxTicks int64) {
	if maxTicks <= 0 {
		maxTicks = 1 << 62
	}
	for s.Step() {
		if s.now > maxTicks {
			break
		}
	}
}

// RunUntil drains events up to (but not past) the given virtual time.
func (s *Sim) RunUntil(until int64) {
	for s.events.Len() > 0 && s.events[0].At <= until {
		s.Step()
	}
	s.mu.Lock()
	s.now = until
	s.mu.Unlock()
}

// PendingEvents reports how many events remain queued.
func (s *Sim) PendingEvents() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.events.Len()
}

// NextEventAt returns the timestamp of the next event, or -1 when idle.
func (s *Sim) NextEventAt() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events.Len() == 0 {
		return -1
	}
	return s.events[0].At
}

func heapPop(h *eventHeap) *TimedEvent { return heap.Pop(h).(*TimedEvent) }
