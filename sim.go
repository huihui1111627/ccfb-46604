package main

import (
	"container/heap"
	"fmt"
	"math/rand"
	"net/netip"
	"sort"
	"strings"
)

// 报文类型（对应 DHCPv6-PD 的交互）
const (
	tSolicit     = "Solicit"
	tAdvertise   = "Advertise"
	tRequest     = "Request"
	tReply       = "Reply"
	tRenew       = "Renew"
	tRelease     = "Release"
	tReconfigure = "Reconfigure"
)

type Msg struct {
	Type   string
	Xid    int
	Client string
	Hint   int    // 想要的前缀长度，-1 表示不提示
	Rapid  bool   // 请求两次报文快速提交
	Offer  string // 携带的前缀
	MaxLen int    // 上级最多能给的前缀长度，-1 表示一段都给不出
	Status string // max-available / no-binding / renumber
	Expire int    // 租约到期时刻
	Path   []string
}

func describe(m Msg) string {
	var b []string
	if m.Type == tSolicit && m.Hint >= 0 {
		b = append(b, fmt.Sprintf("想申请=/%d", m.Hint))
	}
	if m.Rapid && m.Type == tSolicit {
		b = append(b, "请求两次报文")
	}
	if m.Offer != "" {
		b = append(b, "段="+m.Offer)
	}
	if m.Status == "max-available" {
		if m.MaxLen >= 0 {
			b = append(b, fmt.Sprintf("给不出，最多=/%d", m.MaxLen))
		} else {
			b = append(b, "暂时没有可分的段")
		}
	} else if m.Status != "" {
		b = append(b, "状态="+m.Status)
	}
	if m.Expire > 0 {
		b = append(b, fmt.Sprintf("租期到t%d", m.Expire))
	}
	return strings.Join(b, " ")
}

type LogEntry struct {
	Tick    int    `json:"tick"`
	Path    string `json:"path"`
	Type    string `json:"type"`
	Detail  string `json:"detail"`
	Dropped bool   `json:"dropped"`
}

type Route struct {
	Prefix  netip.Prefix
	NextHop string
}

type Lease struct {
	Client string
	Prefix netip.Prefix
	Expire int
	Path   []string // 申请时经过的接力路径，回收通知按原路返回
}

type Resv struct {
	Prefix netip.Prefix
	Until  int
}

type Node struct {
	Name string
	Kind string // isp / core / relay / home / net
	Up   []*Node

	// 服务端（给下级分段）部分
	Alloc      *Allocator
	DefaultLen int // 下级不提示时默认给的长度
	PolicyLen  int // 策略：最多给到多长（0 表示不限制）
	AllowRapid bool
	LeaseTime  int
	Granted    map[string]*Lease
	Reserved   map[string]*Resv
	Revoked    map[string]int // 最近回收的客户端 -> 回收时刻（校验宽限用）
	Routes     []Route

	// 客户端（向上级要段）部分
	Hint      int
	BaseHint  int
	Rapid     bool
	HasPfx    bool
	Pfx       netip.Prefix
	Expire    int
	State     string
	Alive     bool
	xid       int
	gen       int
	timersGen int

	Children []*Node
}

func (n *Node) isServer() bool { return n.Alloc != nil }

// ---------- 事件引擎 ----------

type ev struct {
	tick, seq int
	f         func()
}

type evHeap []ev

func (h evHeap) Len() int { return len(h) }
func (h evHeap) Less(i, j int) bool {
	if h[i].tick != h[j].tick {
		return h[i].tick < h[j].tick
	}
	return h[i].seq < h[j].seq
}
func (h evHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *evHeap) Push(x any)   { *h = append(*h, x.(ev)) }
func (h *evHeap) Pop() any     { old := *h; n := len(old); e := old[n-1]; *h = old[:n-1]; return e }

type Engine struct {
	Tick   int
	rng    *rand.Rand
	Loss   float64
	Nodes  map[string]*Node
	Order  []*Node
	queue  evHeap
	seq    int
	Log    []LogEntry
	Fails  []string
	Checks int
	Msgs   int
	Drops  int

	Core     *Node
	ISP      *Node
	HomeSeq  int
	director func(e *Engine, tick int)
	stats    []StatRow
}

func (e *Engine) add(n *Node) {
	e.Nodes[n.Name] = n
	e.Order = append(e.Order, n)
}

func (e *Engine) after(ticks int, f func()) {
	if ticks < 0 {
		ticks = 0
	}
	e.seq++
	heap.Push(&e.queue, ev{e.Tick + ticks, e.seq, f})
}

// stepTo 推进到 target 时刻；每个 tick 边界做租约回收、不变量校验、统计。
func (e *Engine) stepTo(target int) {
	for {
		if len(e.queue) == 0 || e.queue[0].tick > e.Tick {
			e.expireLeases()
			e.check()
			e.recordStats()
			if e.Tick >= target {
				return
			}
			e.Tick++
			if e.director != nil {
				e.director(e, e.Tick)
			}
			continue
		}
		event := heap.Pop(&e.queue).(ev)
		event.f()
	}
}

func (e *Engine) addLog(path, typ, detail string, dropped bool) {
	e.Log = append(e.Log, LogEntry{Tick: e.Tick, Path: path, Type: typ, Detail: detail, Dropped: dropped})
	if len(e.Log) > 2000 {
		e.Log = e.Log[len(e.Log)-2000:]
	}
}

// ---------- 报文收发（含接力与丢包） ----------

func (e *Engine) deliver(from, to *Node, m Msg, pathStr string) {
	e.Msgs++
	dropped := e.rng.Float64() < e.Loss
	if dropped {
		e.Drops++
	}
	e.addLog(pathStr, m.Type, describe(m), dropped)
	if dropped {
		return
	}
	e.after(0, func() { to.handle(e, m) })
}

// sendToServer 客户端发往上级，途经 Up 链上的接力设备（可多层）。
func (e *Engine) sendToServer(c *Node, m Msg) {
	path := []string{c.Name}
	for _, r := range c.Up[:len(c.Up)-1] {
		path = append(path, r.Name)
	}
	m.Path = path
	srv := c.Up[len(c.Up)-1]
	e.deliver(c, srv, m, strings.Join(append(append([]string{}, path...), srv.Name), "→"))
}

// replyTo 应答按原路（接力链反向）找回发起者。
func (e *Engine) replyTo(srv *Node, req Msg, resp Msg) {
	cli := e.Nodes[req.Client]
	parts := []string{srv.Name}
	for i := len(req.Path) - 1; i >= 1; i-- {
		parts = append(parts, req.Path[i])
	}
	parts = append(parts, cli.Name)
	e.deliver(srv, cli, resp, strings.Join(parts, "→"))
}

func (n *Node) handle(e *Engine, m Msg) {
	switch m.Type {
	case tSolicit:
		n.onSolicit(e, m)
	case tRequest:
		n.onRequest(e, m)
	case tRenew:
		n.onRenew(e, m)
	case tRelease:
		n.onRelease(e, m)
	case tAdvertise:
		n.onAdvertise(e, m)
	case tReply:
		n.onReply(e, m)
	case tReconfigure:
		n.onReconfigure(e, m)
	}
}

// ---------- 服务端逻辑 ----------

func (n *Node) onSolicit(e *Engine, m Msg) {
	// 上次握手没完成的预留先清掉
	if _, ok := n.Reserved[m.Client]; ok {
		n.Alloc.Release("res:" + m.Client)
		delete(n.Reserved, m.Client)
	}
	if !n.HasPfx {
		e.replyTo(n, m, Msg{Type: tAdvertise, Xid: m.Xid, Client: m.Client, Status: "max-available", MaxLen: -1})
		return
	}
	hint := m.Hint
	if hint < 0 {
		hint = n.DefaultLen
	}
	if n.PolicyLen > 0 && hint < n.PolicyLen { // 上级策略：不给比 PolicyLen 更大的段
		hint = n.PolicyLen
	}
	var offer netip.Prefix
	reused := false
	if old, ok := n.Granted[m.Client]; ok && !n.Alloc.ExcludedHit(old.Prefix) && old.Prefix.Bits() <= hint {
		offer = old.Prefix // 重启后再来，给回原来的段
		reused = true
	} else {
		if ok {
			n.freeLease(e, m.Client, "旧段不合要求，重新分配")
		}
		p, ok2 := n.Alloc.Allocate("res:"+m.Client, hint)
		if !ok2 {
			e.replyTo(n, m, Msg{Type: tAdvertise, Xid: m.Xid, Client: m.Client,
				Status: "max-available", MaxLen: n.Alloc.MaxAvailable()})
			return
		}
		offer = p
	}
	if m.Rapid && n.AllowRapid {
		// 同意两次报文：直接给结果
		n.commit(e, m.Client, offer, m.Path)
		e.replyTo(n, m, Msg{Type: tReply, Xid: m.Xid, Client: m.Client,
			Offer: offer.String(), Expire: e.Tick + n.LeaseTime})
		return
	}
	// 不同意快速提交（或下级没要求）：走四次报文
	if !reused {
		n.Reserved[m.Client] = &Resv{Prefix: offer, Until: e.Tick + 8}
	} else {
		n.Reserved[m.Client] = &Resv{Prefix: offer, Until: e.Tick + 8}
	}
	e.replyTo(n, m, Msg{Type: tAdvertise, Xid: m.Xid, Client: m.Client, Offer: offer.String()})
}

func (n *Node) commit(e *Engine, client string, p netip.Prefix, path []string) {
	if _, ok := n.Alloc.Allocs["res:"+client]; ok {
		n.Alloc.Rename("res:"+client, client)
	} else if _, ok := n.Alloc.Allocs[client]; !ok {
		n.Alloc.Allocs[client] = p
	}
	delete(n.Reserved, client)
	delete(n.Revoked, client)
	n.Granted[client] = &Lease{Client: client, Prefix: p, Expire: e.Tick + n.LeaseTime, Path: path}
	n.rebuildRoutes(e.Nodes)
}

func (n *Node) onRequest(e *Engine, m Msg) {
	p, err := netip.ParsePrefix(m.Offer)
	if r, ok := n.Reserved[m.Client]; ok && err == nil && r.Prefix == p {
		n.commit(e, m.Client, p, m.Path)
		e.replyTo(n, m, Msg{Type: tReply, Xid: m.Xid, Client: m.Client,
			Offer: m.Offer, Expire: e.Tick + n.LeaseTime})
		return
	}
	// Reply 丢了导致下级重发 Request：租约已在就直接确认
	if g, ok := n.Granted[m.Client]; ok && err == nil && g.Prefix == p {
		e.replyTo(n, m, Msg{Type: tReply, Xid: m.Xid, Client: m.Client, Offer: m.Offer, Expire: g.Expire})
		return
	}
	e.replyTo(n, m, Msg{Type: tReply, Xid: m.Xid, Client: m.Client, Status: "no-binding"})
}

func (n *Node) onRenew(e *Engine, m Msg) {
	p, err := netip.ParsePrefix(m.Offer)
	g, ok := n.Granted[m.Client]
	if ok && err == nil && g.Prefix == p && !n.Alloc.ExcludedHit(p) {
		g.Expire = e.Tick + n.LeaseTime
		e.replyTo(n, m, Msg{Type: tReply, Xid: m.Xid, Client: m.Client, Offer: m.Offer, Expire: g.Expire})
		return
	}
	e.replyTo(n, m, Msg{Type: tReply, Xid: m.Xid, Client: m.Client, Status: "renumber"})
}

func (n *Node) onRelease(e *Engine, m Msg) {
	p, err := netip.ParsePrefix(m.Offer)
	if g, ok := n.Granted[m.Client]; ok && err == nil && g.Prefix == p {
		n.freeLease(e, m.Client, "下级主动释放")
	}
}

func (n *Node) freeLease(e *Engine, client, why string) {
	l, ok := n.Granted[client]
	if !ok {
		return
	}
	delete(n.Granted, client)
	n.Alloc.Release(client)
	n.Revoked[client] = e.Tick
	n.rebuildRoutes(e.Nodes)
	e.addLog(n.Name, "回收租约", client+" "+l.Prefix.String()+" "+why, false)
}

// nexthopFor 从本节点看，去往 client 的下一跳：隔着接力时是接力设备，直连时是 client 自己。
func nexthopFor(client string, nodes map[string]*Node) string {
	c := nodes[client]
	if c == nil || len(c.Up) < 2 {
		return client
	}
	return c.Up[len(c.Up)-2].Name
}

// rebuildRoutes 每个租约一条指向下级（或其接力）的路由，相邻同下一跳的合并。
func (n *Node) rebuildRoutes(nodes map[string]*Node) {
	byNH := map[string][]netip.Prefix{}
	for _, l := range n.Granted {
		nh := nexthopFor(l.Client, nodes)
		byNH[nh] = append(byNH[nh], l.Prefix)
	}
	var routes []Route
	for nh, ps := range byNH {
		for _, m := range mergeCIDRs(ps) {
			routes = append(routes, Route{Prefix: m, NextHop: nh})
		}
	}
	sort.Slice(routes, func(i, j int) bool {
		if c := routes[i].Prefix.Addr().Compare(routes[j].Prefix.Addr()); c != 0 {
			return c < 0
		}
		return routes[i].Prefix.Bits() < routes[j].Prefix.Bits()
	})
	n.Routes = routes
}

// setExcluded 运营商标记不可用段；已分出且受影响的通知下级换掉。
func (e *Engine) setExcluded(n *Node, ex []netip.Prefix) {
	n.Alloc.Excluded = mergeCIDRs(ex)
	var parts []string
	for _, p := range n.Alloc.Excluded {
		parts = append(parts, p.String())
	}
	e.addLog("运营商→"+n.Name, "标记不可用段", strings.Join(parts, " "), false)
	type victim struct {
		name string
		le   *Lease
	}
	var victims []victim
	for c, l := range n.Granted {
		if n.Alloc.ExcludedHit(l.Prefix) {
			victims = append(victims, victim{c, l})
		}
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].name < victims[j].name })
	for c, r := range n.Reserved {
		if n.Alloc.ExcludedHit(r.Prefix) {
			n.Alloc.Release("res:" + c)
			delete(n.Reserved, c)
		}
	}
	for _, v := range victims {
		pfx := v.le.Prefix
		path := v.le.Path
		n.freeLease(e, v.name, "落在运营商排除段内")
		n.sendReconfigure(e, v.name, pfx, path)
	}
}

// sendReconfigure 通知下级换段；丢了会重发直到下级确认停用。
func (n *Node) sendReconfigure(e *Engine, client string, old netip.Prefix, path []string) {
	cli := e.Nodes[client]
	if cli == nil || !cli.Alive {
		return
	}
	parts := []string{n.Name}
	for i := len(path) - 1; i >= 1; i-- {
		parts = append(parts, path[i])
	}
	parts = append(parts, client)
	e.deliver(n, cli, Msg{Type: tReconfigure, Client: client, Offer: old.String()}, strings.Join(parts, "→"))
	e.after(5, func() {
		if cli.Alive && cli.HasPfx && cli.Pfx == old {
			n.sendReconfigure(e, client, old, path)
		}
	})
}

// revokeOutOfRange 自己换段后，把不在新段内的下级租约全部收回。
func (n *Node) revokeOutOfRange(e *Engine) {
	type victim struct {
		name string
		le   *Lease
	}
	var victims []victim
	for c, l := range n.Granted {
		if !n.HasPfx || !covers(n.Pfx, l.Prefix) {
			victims = append(victims, victim{c, l})
		}
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].name < victims[j].name })
	for _, v := range victims {
		pfx, path := v.le.Prefix, v.le.Path
		n.freeLease(e, v.name, "上级前缀变更")
		n.sendReconfigure(e, v.name, pfx, path)
	}
}

// ---------- 客户端逻辑 ----------

func (e *Engine) solicit(c *Node) {
	if !c.Alive || len(c.Up) == 0 {
		return
	}
	c.xid++
	c.State = "soliciting"
	xid, gen := c.xid, c.gen
	e.sendToServer(c, Msg{Type: tSolicit, Xid: xid, Client: c.Name, Hint: c.Hint, Rapid: c.Rapid})
	e.after(3+e.rng.Intn(3), func() {
		if c.Alive && c.gen == gen && c.State == "soliciting" && c.xid == xid {
			e.solicit(c) // 没收到应答，重传
		}
	})
}

func (n *Node) onAdvertise(e *Engine, m Msg) {
	if n.State != "soliciting" || m.Xid != n.xid {
		return
	}
	gen := n.gen
	if m.Status == "max-available" {
		if m.MaxLen >= 0 && m.MaxLen <= 128 {
			if n.Hint != m.MaxLen {
				e.addLog(n.Name, "调整请求", fmt.Sprintf("上级最多能给 /%d，改按这个大小重新申请", m.MaxLen), false)
				n.Hint = m.MaxLen
			}
			e.after(1, func() {
				if n.gen == gen && n.State == "soliciting" {
					e.solicit(n)
				}
			})
		} else {
			e.addLog(n.Name, "等待", "上级暂时没有可分的段，稍后再试", false)
			e.after(15, func() {
				if n.gen == gen && n.State == "soliciting" {
					e.solicit(n)
				}
			})
		}
		return
	}
	// 收到Offer，发Request确认
	n.State = "requesting"
	xid := n.xid
	e.sendToServer(n, Msg{Type: tRequest, Xid: xid, Client: n.Name, Offer: m.Offer})
	e.after(3+e.rng.Intn(3), func() {
		if n.Alive && n.gen == gen && n.State == "requesting" && n.xid == xid {
			n.State = "soliciting"
			e.solicit(n)
		}
	})
}

func (n *Node) onReply(e *Engine, m Msg) {
	if m.Xid != n.xid {
		return
	}
	if m.Status != "" { // no-binding / renumber
		n.dropPrefix(e, "上级应答："+m.Status)
		gen := n.gen
		e.after(1, func() {
			if n.gen == gen {
				e.solicit(n)
			}
		})
		return
	}
	switch n.State {
	case "soliciting", "requesting", "renewing", "bound":
	default:
		return
	}
	p, err := netip.ParsePrefix(m.Offer)
	if err != nil {
		return
	}
	changed := !n.HasPfx || n.Pfx != p
	if changed && n.HasPfx {
		e.addLog(n.Name, "换段", fmt.Sprintf("%s -> %s", n.Pfx, p), false)
	}
	if changed && p.Bits() != n.Hint {
		e.addLog(n.Name, "重新划分", fmt.Sprintf("想要 /%d 实际拿到 /%d，调整自己的网段规划", n.Hint, p.Bits()), false)
	}
	n.HasPfx = true
	n.Pfx = p
	n.Expire = m.Expire
	n.State = "bound"
	if changed && n.isServer() {
		n.Alloc.Root = p
		n.revokeOutOfRange(e)
		n.replanSubnets(e)
	}
	// 排定续租与到期定时器
	n.timersGen++
	tg := n.timersGen
	leaseLen := m.Expire - e.Tick
	if leaseLen < 2 {
		leaseLen = 2
	}
	e.after(leaseLen/2, func() {
		if n.Alive && n.HasPfx && n.timersGen == tg {
			e.renew(n, 1)
		}
	})
	e.after(leaseLen, func() {
		if n.Alive && n.HasPfx && n.timersGen == tg && n.Expire <= e.Tick {
			n.dropPrefix(e, "租期到期，续租未成功")
			gen := n.gen
			e.after(1, func() {
				if n.gen == gen {
					e.solicit(n)
				}
			})
		}
	})
}

func (e *Engine) renew(c *Node, attempt int) {
	if !c.Alive || !c.HasPfx {
		return
	}
	c.State = "renewing"
	c.xid++
	xid, gen := c.xid, c.gen
	e.sendToServer(c, Msg{Type: tRenew, Xid: xid, Client: c.Name, Offer: c.Pfx.String()})
	e.after(3+e.rng.Intn(3), func() {
		if c.Alive && c.gen == gen && c.State == "renewing" && c.xid == xid {
			if attempt < 3 {
				e.renew(c, attempt+1)
			} else {
				c.State = "bound" // 等租期到期定时器处理
			}
		}
	})
}

func (n *Node) onReconfigure(e *Engine, m Msg) {
	if !n.Alive {
		return
	}
	if n.HasPfx && m.Offer != "" && n.Pfx.String() != m.Offer {
		return // 已经换过段了，是重发的旧通知
	}
	n.dropPrefix(e, "上级通知该段被运营商标记不可用")
	gen := n.gen
	e.after(1+e.rng.Intn(3), func() {
		if n.gen == gen {
			e.solicit(n)
		}
	})
}

func (n *Node) dropPrefix(e *Engine, why string) {
	if !n.HasPfx {
		return
	}
	e.addLog(n.Name, "停用前缀", n.Pfx.String()+" "+why, false)
	n.HasPfx = false
	n.timersGen++
	if n.isServer() {
		n.revokeOutOfRange(e)
	}
}

// replanSubnets 拿到新段后重新划分自己的几个网段（客房无线、监控）。
func (n *Node) replanSubnets(e *Engine) {
	if !n.HasPfx {
		return
	}
	plen := n.Pfx.Bits() + 1
	if plen < 64 {
		plen = 64
	}
	if plen > 126 {
		plen = 126
	}
	if plen > 64 {
		e.addLog(n.Name, "重新划分", fmt.Sprintf("只拿到 /%d，客房无线和监控改用 /%d 细分", n.Pfx.Bits(), plen), false)
	}
	for _, ch := range n.Children {
		if ch.Kind != "net" {
			continue
		}
		if ch.Hint == plen {
			continue
		}
		ch.Hint = plen
		old := ch.Pfx
		if ch.HasPfx {
			n.freeLease(e, ch.Name, "网段重新划分")
			n.sendReconfigure(e, ch.Name, old, []string{ch.Name})
		} else if ch.Alive {
			gen := ch.gen
			e.after(1, func() {
				if ch.gen == gen && ch.Alive && !ch.HasPfx {
					e.solicit(ch)
				}
			})
		}
	}
}

// ---------- 租约到期与不变量校验 ----------

func (e *Engine) expireLeases() {
	for _, s := range e.Order {
		if !s.isServer() {
			continue
		}
		var expired []string
		for c, l := range s.Granted {
			if l.Expire <= e.Tick {
				expired = append(expired, c)
			}
		}
		sort.Strings(expired)
		for _, c := range expired {
			s.freeLease(e, c, "租期到期未续")
		}
		for c, r := range s.Reserved {
			if r.Until <= e.Tick {
				s.Alloc.Release("res:" + c)
				delete(s.Reserved, c)
			}
		}
	}
}

// check 每个 tick 边界核对：无重叠、不越界、不碰排除段、回收后无残留使用、路由齐全。
func (e *Engine) check() {
	e.Checks++
	fail := func(format string, a ...any) {
		if len(e.Fails) < 50 {
			e.Fails = append(e.Fails, fmt.Sprintf("t%d: ", e.Tick)+fmt.Sprintf(format, a...))
		}
	}
	for _, s := range e.Order {
		if !s.isServer() || !s.HasPfx {
			continue
		}
		var ls []*Lease
		for _, l := range s.Granted {
			ls = append(ls, l)
		}
		sort.Slice(ls, func(i, j int) bool { return ls[i].Prefix.Addr().Compare(ls[j].Prefix.Addr()) < 0 })
		for i, l := range ls {
			if !covers(s.Alloc.Root, l.Prefix) {
				fail("越界: %s 的租约 %s 超出 %s 的范围 %s", l.Client, l.Prefix, s.Name, s.Alloc.Root)
			}
			if s.Alloc.ExcludedHit(l.Prefix) {
				fail("排除段: %s 的租约 %s 落在运营商排除段内", l.Client, l.Prefix)
			}
			for j := i + 1; j < len(ls); j++ {
				if ls[i].Prefix.Overlaps(ls[j].Prefix) {
					fail("重叠: %s 的 %s 与 %s 的 %s", ls[i].Client, ls[i].Prefix, ls[j].Client, ls[j].Prefix)
				}
			}
			ok := false
			nh := nexthopFor(l.Client, e.Nodes)
			for _, r := range s.Routes {
				if r.NextHop == nh && covers(r.Prefix, l.Prefix) {
					ok = true
					break
				}
			}
			if !ok {
				fail("缺路由: %s 没有指向 %s(%s) 的路由", s.Name, l.Client, l.Prefix)
			}
		}
	}
	for _, c := range e.Order {
		if !c.Alive || !c.HasPfx || len(c.Up) == 0 {
			continue
		}
		srv := c.Up[len(c.Up)-1]
		g, ok := srv.Granted[c.Name]
		if ok && g.Prefix == c.Pfx {
			continue
		}
		if rt, revoked := srv.Revoked[c.Name]; revoked && e.Tick-rt <= 25 {
			continue // 回收通知还在路上（可能丢包重发），给宽限
		}
		fail("残留使用: %s 还在用 %s，但 %s 已没有对应租约", c.Name, c.Pfx, srv.Name)
	}
}

// ---------- 统计 ----------

type StatRow struct {
	Tick     int
	Homes    int
	Leases   int
	FreeBlks int
	MaxAvail int
	Util     float64
	Msgs     int
	Drops    int
	Fails    int
}

func (e *Engine) recordStats() {
	row := StatRow{Tick: e.Tick, Msgs: e.Msgs, Drops: e.Drops, Fails: len(e.Fails), MaxAvail: -1}
	for _, n := range e.Order {
		if n.Kind == "home" && n.Alive {
			row.Homes++
		}
	}
	core := e.Core
	if core.HasPfx {
		row.Leases = len(core.Granted)
		row.FreeBlks = len(core.Alloc.freeBlocks())
		row.MaxAvail = core.Alloc.MaxAvailable()
		used := 0.0
		for _, l := range core.Granted {
			used += units(l.Prefix)
		}
		usable := units(core.Pfx)
		for _, ex := range core.Alloc.Excluded {
			usable -= units(ex)
		}
		if usable > 0 {
			row.Util = used / usable * 100
		}
	}
	e.stats = append(e.stats, row)
}
