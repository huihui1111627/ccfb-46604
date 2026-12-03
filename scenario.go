package main

import (
	"fmt"
	"math/rand"
	"net/netip"
	"os"
	"sort"
)

func pf(s string) netip.Prefix {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		panic(err)
	}
	return p.Masked()
}

func newNode(name, kind string) *Node {
	return &Node{
		Name: name, Kind: kind, Alive: true, State: "down",
		Hint: -1, Granted: map[string]*Lease{}, Reserved: map[string]*Resv{},
		Revoked: map[string]int{},
	}
}

// subPrefix 取 root 内第 idx 个 bits 长子段。
func subPrefix(root netip.Prefix, bits, idx int) netip.Prefix {
	width := bits - root.Bits()
	a := root.Addr()
	for k := 0; k < width; k++ {
		if idx&(1<<(width-1-k)) != 0 {
			a = addrSetBit(a, root.Bits()+k)
		}
	}
	return netip.PrefixFrom(a, bits)
}

func buildScenario(seed int64) *Engine {
	e := &Engine{rng: rand.New(rand.NewSource(seed)), Loss: 0.10, Nodes: map[string]*Node{}, HomeSeq: 1}

	isp := newNode("运营商", "isp")
	isp.Alloc = NewAllocator(pf("2001:db8::/32"))
	isp.HasPfx = true
	isp.Pfx = isp.Alloc.Root
	isp.State = "bound"
	isp.DefaultLen = 48
	isp.PolicyLen = 48 // 运营商策略：集群再大也只给到 /48
	isp.AllowRapid = false
	isp.LeaseTime = 300
	e.ISP = isp
	e.add(isp)

	core := newNode("集群总路由", "core")
	core.Up = []*Node{isp}
	core.Hint, core.BaseHint = 44, 44 // 总路由想要 /44，运营商策略只给 /48
	core.Rapid = true                 // 总路由想两次报文拿段，但运营商不同意 -> 退回四次
	core.AllowRapid = true
	core.LeaseTime = 120
	core.DefaultLen = 56
	core.Alloc = NewAllocator(pf("2001:db8::/48")) // 占位，拿到段后替换
	e.Core = core
	e.add(core)

	r1 := newNode("山口中继", "relay")
	r1.Up = []*Node{core}
	e.add(r1)
	r2 := newNode("谷底中继", "relay")
	r2.Up = []*Node{r1, core} // 谷底中继再挂在山口中继后面（接力套接力）
	e.add(r2)

	e.after(0, func() { e.solicit(core) })
	e.installDirector()
	return e
}

func (e *Engine) addHome(idx int) {
	name := fmt.Sprintf("民宿-%02d", idx)
	var up []*Node
	switch r := e.rng.Intn(10); {
	case r < 5:
		up = []*Node{e.Core}
	case r < 8:
		up = []*Node{e.Nodes["山口中继"], e.Core}
	default:
		up = []*Node{e.Nodes["谷底中继"], e.Nodes["山口中继"], e.Core}
	}
	hint := 56
	switch r := e.rng.Intn(20); {
	case r < 1:
		hint = 50 // 个别民宿狮子大开口
	case r < 4:
		hint = 52 // 有的民宿贪心想要更大的段
	}
	h := newNode(name, "home")
	h.Up = up
	h.Hint, h.BaseHint = hint, hint
	h.Rapid = e.rng.Intn(2) == 0
	h.AllowRapid = false // 民宿对客房网段只走四次报文
	h.LeaseTime = 90
	h.DefaultLen = 64
	h.Alloc = NewAllocator(pf("2001:db8::/56")) // 占位

	wifi := newNode(name+"·客房无线", "net")
	wifi.Up = []*Node{h}
	wifi.Hint, wifi.BaseHint = 64, 64
	mon := newNode(name+"·监控", "net")
	mon.Up = []*Node{h}
	mon.Hint, mon.BaseHint = 64, 64
	h.Children = []*Node{wifi, mon}

	e.add(h)
	e.add(wifi)
	e.add(mon)
	e.after(e.rng.Intn(3), func() { e.solicit(h) })
	e.after(e.rng.Intn(3), func() { e.solicit(wifi) })
	e.after(e.rng.Intn(3), func() { e.solicit(mon) })
}

func (e *Engine) aliveHomes() (out []*Node) {
	for _, n := range e.Order {
		if n.Kind == "home" && n.Alive {
			out = append(out, n)
		}
	}
	return
}

func (e *Engine) killHome(h *Node) {
	h.Alive = false
	h.gen++
	h.timersGen++
	for _, ch := range h.Children {
		ch.Alive = false
		ch.gen++
		ch.timersGen++
	}
}

// rebootClient 重启：丢客户端状态（租约还在上级手里，重新申请会拿回同一段）。
func (e *Engine) rebootClient(c *Node) {
	c.gen++
	c.timersGen++
	c.HasPfx = false
	c.State = "down"
	c.Hint = c.BaseHint
	e.after(2+e.rng.Intn(4), func() {
		if c.Alive {
			e.solicit(c)
		}
	})
}

func (e *Engine) randomHomeEvent() {
	homes := e.aliveHomes()
	if len(homes) == 0 {
		return
	}
	h := homes[e.rng.Intn(len(homes))]
	switch r := e.rng.Intn(10); {
	case r < 3: // 正常下线：发 Release
		e.addLog(h.Name, "民宿下线", "主动释放租约后关闭", false)
		if h.HasPfx {
			e.sendToServer(h, Msg{Type: tRelease, Xid: h.xid + 1, Client: h.Name, Offer: h.Pfx.String()})
		}
		h.HasPfx = false
		e.killHome(h)
	case r < 5: // 断电：租约只能等自然过期
		e.addLog(h.Name, "民宿断电", "没来得及释放，租约等自然过期", false)
		e.killHome(h)
	default: // 重启
		e.addLog(h.Name, "民宿重启", "丢失客户端状态，重新申请", false)
		e.rebootClient(h)
	}
}

// coreExclusionEvent 运营商在集群段里标几块不可用，常命中已分出的段触发换段。
func (e *Engine) coreExclusionEvent() {
	core := e.Core
	if !core.HasPfx {
		return
	}
	var ex []netip.Prefix
	if e.rng.Intn(2) == 0 && len(core.Granted) > 0 {
		var ls []*Lease
		for _, l := range core.Granted {
			ls = append(ls, l)
		}
		sort.Slice(ls, func(i, j int) bool { return ls[i].Client < ls[j].Client })
		l := ls[e.rng.Intn(len(ls))]
		ex = append(ex, netip.PrefixFrom(l.Prefix.Addr(), core.Pfx.Bits()+4).Masked())
	}
	ex = append(ex, subPrefix(core.Pfx, core.Pfx.Bits()+4, e.rng.Intn(16)))
	e.setExcluded(core, ex)
}

func (e *Engine) ispExclusionEvent() {
	isp := e.ISP
	var ex []netip.Prefix
	for len(ex) < 2 {
		p := subPrefix(isp.Alloc.Root, 36, e.rng.Intn(16))
		if e.Core.HasPfx && p.Overlaps(e.Core.Pfx) {
			continue
		}
		dup := false
		for _, q := range ex {
			if q == p {
				dup = true
			}
		}
		if !dup {
			ex = append(ex, p)
		}
	}
	e.setExcluded(isp, ex)
}

// installDirector 固定种子的剧本：逐步加民宿、随机增减/重启、改排除段。
func (e *Engine) installDirector() {
	e.director = func(e *Engine, t int) {
		if t <= 130 && t%3 == 2 && e.HomeSeq <= 44 {
			e.addHome(e.HomeSeq)
			e.HomeSeq++
		}
		if t == 150 || t == 235 || t == 320 {
			e.coreExclusionEvent()
		}
		if t == 200 {
			e.ispExclusionEvent()
		}
		if t > 140 && t%8 == 4 {
			e.randomHomeEvent()
		}
		if t > 140 && t%11 == 5 && e.HomeSeq <= 48 {
			e.addHome(e.HomeSeq)
			e.HomeSeq++
		}
		if t > 420 { // 网页模式持续演化
			if t%6 == 0 {
				e.randomHomeEvent()
			}
			if t%60 == 0 {
				e.coreExclusionEvent()
			}
			if t%9 == 0 && e.HomeSeq <= 60 && len(e.aliveHomes()) < 48 {
				e.addHome(e.HomeSeq)
				e.HomeSeq++
			}
		}
	}
}

func selftest(seed int64, ticks int) {
	e := buildScenario(seed)
	e.stepTo(ticks)

	fmt.Println("时刻 | 民宿 | 已分租约 | 利用率% | 空闲块 | 最大可给 | 报文 | 丢包 | 校验失败")
	fmt.Println("-----+------+----------+---------+--------+----------+------+------+---------")
	for i, s := range e.stats {
		if s.Tick%20 == 0 || i == len(e.stats)-1 {
			max := "  -"
			if s.MaxAvail >= 0 {
				max = fmt.Sprintf("/%d", s.MaxAvail)
			}
			fmt.Printf("%4d | %4d | %8d | %7.1f | %6d | %8s | %4d | %4d | %d\n",
				s.Tick, s.Homes, s.Leases, s.Util, s.FreeBlks, max, s.Msgs, s.Drops, s.Fails)
		}
	}
	fmt.Println()
	if len(e.Fails) == 0 {
		fmt.Printf("全部通过：共 %d 次不变量校验（无重叠 / 不越界 / 不碰排除段 / 回收后无残留 / 路由齐全），0 失败\n", e.Checks)
	} else {
		fmt.Printf("校验失败 %d 处：\n", len(e.Fails))
		for _, f := range e.Fails {
			fmt.Println("  " + f)
		}
		os.Exit(1)
	}
}
