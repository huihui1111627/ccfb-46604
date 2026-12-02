package core

import (
	"fmt"

	"homestay-pd/ipnet"
)

// Scripted event actions produced by the deterministic scenario generator.
const (
	ScriptBoot        = "boot"
	ScriptShutdown    = "shutdown"
	ScriptCrash       = "crash"
	ScriptWarmBoot    = "warm-boot"
	ScriptExclude     = "exclude"
	ScriptUnexclude   = "unexclude"
	ScriptSetLoss     = "set-loss"
	ScriptAddHost     = "add-host"
	ScriptRestartDele = "restart-delegation"
	ScriptCheckpoint  = "checkpoint"
)

// ScriptedEvent is one pre-rolled timeline entry.
type ScriptedEvent struct {
	At     int64
	Action string
	DevID  string
	Detail string
	Prefix ipnet.Prefix
	Mark   string
	Loss   int
	Kind   string
}

// runScriptHook dispatches scripted and internally generated EvScript items.
func (s *Sim) runScriptHook(ev *TimedEvent) {
	// Internal restart markers carry "restart-delegation" in Detail.
	if ev.Detail == ScriptRestartDele {
		if d := s.devs[ev.DevID]; d != nil && d.Online && d.Uplink == nil {
			s.startDelegation(d)
		}
		return
	}
	for i := range s.script {
		se := &s.script[i]
		if se.At == ev.At && se.DevID == ev.DevID && se.Action == ev.Detail {
			if se.Action == ScriptCheckpoint {
				s.lastCheckpoint = s.CheckInvariants()
				s.checkpoints = append(s.checkpoints, s.lastCheckpoint)
				s.script[i].At = -1
				return
			}
			s.applyScripted(se)
			s.script[i].At = -1 // consume
			return
		}
	}
}

func (s *Sim) applyScripted(se *ScriptedEvent) {
	d := s.devs[se.DevID]
	switch se.Action {
	case ScriptBoot:
		if d != nil {
			s.Boot(d, false)
		}
	case ScriptWarmBoot:
		if d != nil {
			s.Boot(d, true)
		}
	case ScriptShutdown:
		if d != nil {
			s.Shutdown(d, true)
		}
	case ScriptCrash:
		if d != nil {
			s.Crash(d)
		}
	case ScriptExclude:
		if d != nil && d.Pool != nil {
			if err := s.ApplyExclusion(d, se.Prefix, se.Mark); err != nil {
				s.recordInvariant("exclude failed: " + err.Error())
			}
		}
	case ScriptUnexclude:
		if d != nil && d.Pool != nil {
			if err := s.LiftExclusion(d, se.Prefix); err != nil {
				s.recordInvariant("unexclude failed: " + err.Error())
			}
		}
	case ScriptSetLoss:
		if l := s.LinkForChild(se.DevID); l != nil {
			l.LossPct = se.Loss
		}
	case ScriptAddHost:
		if d != nil && len(d.Subnets) > 0 {
			idx := 0
			if len(d.Subnets) > 1 {
				idx = s.rng.Intn(len(d.Subnets))
			}
			if _, err := s.AddHost(d, idx, se.Kind); err != nil {
				s.recordInvariant("add-host failed: " + err.Error())
			}
		}
	}
}

func (s *Sim) recordInvariant(msg string) {
	s.stats.InvariantFails++
	s.pktLog = append(s.pktLog, PktRecord{At: s.now, Kind: "INVARIANT",
		Note: msg, Dropped: true})
}

// LoadScript registers a pre-generated timeline and schedules every entry.
func (s *Sim) LoadScript(events []ScriptedEvent) {
	s.script = events
	for _, se := range events {
		s.schedule(se.At, EvScript, se.DevID, nil, se.Action)
	}
}

// ScenarioConfig controls the generated homestay-cluster scenario.
type ScenarioConfig struct {
	Seed          int64
	InitialHouses int
	MaxHouses     int
	Duration      int64
	Forwarders    int // nested forwarding layers
	LossPct       int // baseline link loss
	SubnetsPer    int // LAN segments per homestay
	RootPool      string
	ISPPool       string
}

// DefaultScenarioConfig mirrors the real deployment: one cluster router,
// nested relays, and ~40 homestays.
func DefaultScenarioConfig() ScenarioConfig {
	return ScenarioConfig{
		Seed:          20261203,
		InitialHouses: 12,
		MaxHouses:     42,
		Duration:      6000,
		Forwarders:    2,
		LossPct:       8,
		SubnetsPer:    3,
		ISPPool:       "2001:db8:100::/40",
		RootPool:      "2001:db8:100::/48",
	}
}

// BuildScenario constructs devices, links and the scripted timeline.
func BuildScenario(cfg ScenarioConfig) (*Sim, error) {
	sim := NewSim(cfg.Seed)
	rng := sim.rng

	// ISP edge device with the operator's whole block.
	isp := &Dev{ID: "isp", Name: "运营商边缘路由器", Role: RoleISP,
		Online: true, ServerID: "isp", RapidPolicy: true,
		Pool: NewPool(ipnet.MustParsePrefix(cfg.ISPPool))}
	sim.AddDevice(isp)

	// Cluster root router gets the first /48 from the ISP.
	root := &Dev{ID: "root", Name: "集群总路由器", Role: RoleRoot,
		ParentID: "isp", HintLen: 48, WantRapid: true, ServerID: "root",
		RapidPolicy: rng.Chance(50),
		Pool:        NewPool(ipnet.MustParsePrefix(cfg.RootPool))}
	sim.AddDevice(root)
	sim.Connect("isp", "root", 2, 0)

	// Nested forwarding devices between root and homestays.
	parent := "root"
	for i := 0; i < cfg.Forwarders; i++ {
		fid := fmt.Sprintf("fwd-%d", i+1)
		f := &Dev{ID: fid, Name: fmt.Sprintf("转发设备%d", i+1),
			Role: RoleForwarder, ParentID: parent, Online: true}
		sim.AddDevice(f)
		sim.Connect(parent, fid, 1, cfg.LossPct/2)
		parent = fid
	}

	// Initial homestays. Each requests /56 (needs 3 x /64 LAN segments).
	for i := 1; i <= cfg.InitialHouses; i++ {
		id := fmt.Sprintf("hs-%02d", i)
		hs := newHomestay(id, fmt.Sprintf("民宿%02d", i), parent, cfg.SubnetsPer, rng)
		sim.AddDevice(hs)
		sim.Connect(parent, id, 1, cfg.LossPct)
	}

	sim.buildScript(cfg, parent, rng)
	return sim, nil
}

func newHomestay(id, name, parent string, subnets int, rng *DeterministicRNG) *Dev {
	d := &Dev{ID: id, Name: name, Role: RoleRouter, ParentID: parent,
		HintLen: 56, WantRapid: rng.Chance(60), SubnetHint: 64}
	for i := 0; i < subnets; i++ {
		d.Subnets = append(d.Subnets, &Subnet{
			Name: fmt.Sprintf("%s-net%d", id, i+1)})
	}
	return d
}

// buildScript rolls the full random timeline using only the seeded RNG.
func (s *Sim) buildScript(cfg ScenarioConfig, leafParent string, rng *DeterministicRNG) {
	var script []ScriptedEvent
	houseCount := cfg.InitialHouses

	// Boot order: ISP/root are online from time 0; routers stagger their
	// SOLICITs so the first wave exercises contention.
	for i := 1; i <= houseCount; i++ {
		id := fmt.Sprintf("hs-%02d", i)
		script = append(script, ScriptedEvent{At: int64(20 + i*15), Action: ScriptBoot, DevID: id})
	}
	// The root also requests its prefix from the ISP.
	script = append(script, ScriptedEvent{At: 5, Action: ScriptBoot, DevID: "root"})

	// Operator marks space unusable. ISP-side marks land in blocks that are
	// not delegated to the cluster root, so they exercise the exclusion
	// machinery without forcing the whole cluster to renumber; root-side marks
	// deliberately overlap homestay leases to drive the renumber workflow.
	ispMarks := []string{"2001:db8:110::/48", "2001:db8:120::/48"}
	for i, m := range ispMarks {
		script = append(script, ScriptedEvent{At: int64(900 + i*400), Action: ScriptExclude,
			DevID: "isp", Prefix: ipnet.MustParsePrefix(m), Mark: fmt.Sprintf("ISP-RESERVED-%d", i+1)})
	}
	rootMarks := []string{"2001:db8:100:0008::/54"}
	for i, m := range rootMarks {
		script = append(script, ScriptedEvent{At: int64(1500 + i*500), Action: ScriptExclude,
			DevID: "root", Prefix: ipnet.MustParsePrefix(m), Mark: fmt.Sprintf("RESERVED-%d", i+1)})
	}
	// Lift one mark later to prove space returns to the pool.
	script = append(script, ScriptedEvent{At: 3600, Action: ScriptUnexclude,
		DevID: "root", Prefix: ipnet.MustParsePrefix(rootMarks[0])})

	t := int64(400)
	for t < cfg.Duration-600 {
		t += int64(rng.IntRange(120, 320))
		roll := rng.Intn(100)
		switch {
		case roll < 35 && houseCount < cfg.MaxHouses:
			// Add a homestay: create device, link, then boot it.
			houseCount++
			id := fmt.Sprintf("hs-%02d", houseCount)
			hs := newHomestay(id, fmt.Sprintf("民宿%02d", houseCount), leafParent,
				cfg.SubnetsPer, rng)
			s.AddDevice(hs)
			s.Connect(leafParent, id, 1, cfg.LossPct)
			script = append(script, ScriptedEvent{At: t, Action: ScriptBoot, DevID: id})
		case roll < 55 && houseCount > 4:
			// Graceful shutdown (RELEASE path).
			id := fmt.Sprintf("hs-%02d", rng.IntRange(1, houseCount))
			script = append(script, ScriptedEvent{At: t, Action: ScriptShutdown, DevID: id})
			// Re-add the same house later with a fresh boot to prove reuse.
			script = append(script, ScriptedEvent{At: t + int64(rng.IntRange(300, 700)),
				Action: ScriptWarmBoot, DevID: id})
		case roll < 70 && houseCount > 4:
			// Crash (no RELEASE) followed by warm boot CONFIRM.
			id := fmt.Sprintf("hs-%02d", rng.IntRange(1, houseCount))
			script = append(script, ScriptedEvent{At: t, Action: ScriptCrash, DevID: id})
			script = append(script, ScriptedEvent{At: t + int64(rng.IntRange(150, 400)),
				Action: ScriptWarmBoot, DevID: id})
		case roll < 82:
			// Toggle loss on a random link to force retransmissions.
			id := fmt.Sprintf("hs-%02d", rng.IntRange(1, houseCount))
			loss := []int{0, 20, 40, 60}[rng.Intn(4)]
			script = append(script, ScriptedEvent{At: t, Action: ScriptSetLoss,
				DevID: id, Loss: loss})
		case roll < 92:
			// Terminals joining guest-room subnets.
			id := fmt.Sprintf("hs-%02d", rng.IntRange(1, houseCount))
			kind := []string{"wifi", "camera"}[rng.Intn(2)]
			script = append(script, ScriptedEvent{At: t, Action: ScriptAddHost,
				DevID: id, Kind: kind})
		default:
			// Restart a forwarder to clear relay sessions mid-flight.
			fid := fmt.Sprintf("fwd-%d", 1+rng.Intn(cfg.Forwarders))
			script = append(script, ScriptedEvent{At: t, Action: ScriptCrash, DevID: fid})
			script = append(script, ScriptedEvent{At: t + 60, Action: ScriptWarmBoot, DevID: fid})
		}
	}

	// Periodic invariant checkpoints.
	for ct := int64(300); ct < cfg.Duration; ct += 300 {
		script = append(script, ScriptedEvent{At: ct, Action: ScriptCheckpoint, DevID: "root"})
	}
	// Server-side stale-lease reclamation runs independently of the script.
	s.schedule(LeaseReapInterval, EvReap, "root", nil, "periodic reap")
	s.LoadScript(script)
}
