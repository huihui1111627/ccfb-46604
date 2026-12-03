package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

var mu sync.Mutex

type nodeView struct {
	Name     string      `json:"name"`
	Kind     string      `json:"kind"`
	State    string      `json:"state"`
	Prefix   string      `json:"prefix"`
	Hint     int         `json:"hint"`
	ExpireIn int         `json:"expireIn"`
	Alive    bool        `json:"alive"`
	Server   bool        `json:"server"`
	Util     float64     `json:"util"`
	Free     []string    `json:"free"`
	Routes   []string    `json:"routes"`
	Children []*nodeView `json:"children"`
}

type stateView struct {
	Tick     int        `json:"tick"`
	Homes    int        `json:"homes"`
	Util     float64    `json:"util"`
	Msgs     int        `json:"msgs"`
	Drops    int        `json:"drops"`
	Checks   int        `json:"checks"`
	Fails    int        `json:"fails"`
	Loss     float64    `json:"loss"`
	Tree     *nodeView  `json:"tree"`
	Log      []LogEntry `json:"log"`
	FailList []string   `json:"failList"`
}

func buildNodeView(e *Engine, n *Node, kids map[string][]*Node) *nodeView {
	v := &nodeView{
		Name: n.Name, Kind: n.Kind, State: n.State, Alive: n.Alive, Hint: n.Hint,
	}
	if n.HasPfx {
		v.Prefix = n.Pfx.String()
		v.ExpireIn = n.Expire - e.Tick
	}
	if n.isServer() && n.HasPfx {
		v.Server = true
		used := 0.0
		for _, l := range n.Granted {
			used += units(l.Prefix)
		}
		usable := units(n.Alloc.Root)
		for _, ex := range n.Alloc.Excluded {
			usable -= units(ex)
		}
		if usable > 0 {
			v.Util = used / usable * 100
		}
		fb := n.Alloc.freeBlocks()
		for i, p := range fb {
			if i >= 4 {
				v.Free = append(v.Free, "…")
				break
			}
			v.Free = append(v.Free, p.String())
		}
		for _, r := range n.Routes {
			v.Routes = append(v.Routes, r.Prefix.String()+" → "+r.NextHop)
		}
	}
	for _, c := range kids[n.Name] {
		v.Children = append(v.Children, buildNodeView(e, c, kids))
	}
	return v
}

func buildState(e *Engine) stateView {
	kids := map[string][]*Node{}
	var root *Node
	for _, n := range e.Order {
		if len(n.Up) == 0 {
			root = n
			continue
		}
		parent := n.Up[0].Name
		kids[parent] = append(kids[parent], n)
	}
	st := stateView{
		Tick: e.Tick, Msgs: e.Msgs, Drops: e.Drops, Checks: e.Checks,
		Fails: len(e.Fails), Loss: e.Loss, FailList: e.Fails,
	}
	if root != nil {
		st.Tree = buildNodeView(e, root, kids)
	}
	if len(e.stats) > 0 {
		last := e.stats[len(e.stats)-1]
		st.Homes = last.Homes
		st.Util = last.Util
	}
	start := 0
	if len(e.Log) > 120 {
		start = len(e.Log) - 120
	}
	for i := len(e.Log) - 1; i >= start; i-- {
		st.Log = append(st.Log, e.Log[i])
	}
	return st
}

func serveWeb(e *Engine, addr string) {
	go func() {
		for {
			mu.Lock()
			e.stepTo(e.Tick + 1)
			mu.Unlock()
			time.Sleep(150 * time.Millisecond)
		}
	}()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	http.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := buildState(e)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(st)
	})
	http.HandleFunc("/api/action", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch r.URL.Query().Get("do") {
		case "add":
			e.addHome(e.HomeSeq)
			e.HomeSeq++
		case "remove", "restart":
			e.randomHomeEvent()
		case "exclude":
			e.coreExclusionEvent()
		case "loss":
			if e.Loss > 0 {
				e.Loss = 0
			} else {
				e.Loss = 0.15
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	fmt.Println("网页: http://localhost" + addr)
	if err := http.ListenAndServe(addr, nil); err != nil {
		fmt.Println("启动失败:", err)
	}
}
