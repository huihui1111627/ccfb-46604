// Package web serves the simulation's HTTP API and embedded single-page
// dashboard. The simulator itself stays single-threaded; a fixed-rate ticker
// advances the virtual clock while the page polls JSON snapshots.
package web

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"time"

	"homestay-pd/core"
)

//go:embed static/*
var staticFS embed.FS

// Server wraps a running simulation with its control endpoints.
type Server struct {
	Sim      *core.Sim
	Duration int64
	tickStep int64
	stopCh   chan struct{}
}

// NewServer builds the HTTP handler set around an existing simulation.
func NewServer(sim *core.Sim, duration int64) *Server {
	return &Server{Sim: sim, Duration: duration, tickStep: 10, stopCh: make(chan struct{})}
}

// Handler returns the rooted http.Handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/snapshot", s.handleSnapshot)
	mux.HandleFunc("POST /api/control", s.handleControl)
	mux.HandleFunc("GET /api/check", s.handleCheck)
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	return mux
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	db := s.Sim.Snapshot()
	writeJSON(w, db)
}

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	res := s.Sim.CheckInvariants()
	writeJSON(w, res)
}

// ControlRequest drives the simulation from dashboard buttons.
type ControlRequest struct {
	Action string `json:"action"` // run | pause | step | reset
	Ticks  int64  `json:"ticks,omitempty"`
	Seed   int64  `json:"seed,omitempty"`
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	var req ControlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch req.Action {
	case "step":
		n := req.Ticks
		if n <= 0 {
			n = s.tickStep
		}
		s.Sim.RunUntil(s.Sim.Now() + n)
	case "run":
		s.Sim.RunUntil(s.Sim.Now() + s.tickStep)
	case "reset":
		cfg := core.DefaultScenarioConfig()
		if req.Seed != 0 {
			cfg.Seed = req.Seed
		}
		sim, err := core.BuildScenario(cfg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.Sim = sim
	}
	writeJSON(w, map[string]any{"ok": true, "now": s.Sim.Now()})
}

// AutoRunner advances the virtual clock on a wall-clock ticker until the
// scenario duration is reached or Stop is called.
func (s *Server) AutoRunner(speed time.Duration) {
	ticker := time.NewTicker(speed)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			if s.Sim.Now() >= s.Duration {
				return
			}
			s.Sim.RunUntil(s.Sim.Now() + s.tickStep)
		}
	}
}

// Stop halts the auto-runner.
func (s *Server) Stop() { close(s.stopCh) }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
