package main

import (
	"net/netip"
	"testing"
)

// 分配器：不重叠、最佳匹配、排除段、最大可给
func TestAllocator(t *testing.T) {
	a := NewAllocator(pf("2001:db8::/48"))
	p1, ok := a.Allocate("h1", 56)
	if !ok || p1 != pf("2001:db8::/56") {
		t.Fatalf("首次分配: %v %v", p1, ok)
	}
	p2, _ := a.Allocate("h2", 56)
	if p1.Overlaps(p2) {
		t.Fatalf("分配重叠: %v %v", p1, p2)
	}
	if got := a.MaxAvailable(); got != 49 { // /48 切走两个 /56 后最大块是 /49
		t.Fatalf("MaxAvailable=%d, 期望 49", got)
	}
	// 排除段：把最大的空闲块拦腰标掉一段
	a.Excluded = []netip.Prefix{pf("2001:db8:0:8000::/49")}
	if got := a.MaxAvailable(); got != 50 {
		t.Fatalf("加排除段后 MaxAvailable=%d, 期望 50", got)
	}
	// 要 /49 给不出
	if _, ok := a.Allocate("h3", 49); ok {
		t.Fatal("/49 应该分不出")
	}
	// 释放后又能分
	a.Release("h2")
	if _, ok := a.Allocate("h3", 50); !ok {
		t.Fatal("释放后 /50 应该能分出")
	}
	// 全分光后 MaxAvailable = -1
	full := NewAllocator(pf("2001:db8::/64"))
	if _, ok := full.Allocate("x", 64); !ok {
		t.Fatal("整个 /64 应该能分出")
	}
	if got := full.MaxAvailable(); got != -1 {
		t.Fatalf("分光后 MaxAvailable=%d, 期望 -1", got)
	}
}

// 重新划分：民宿只拿到 /64 时，两个客房网段要改用 /65 细分
func TestReplanSubnets(t *testing.T) {
	e := buildScenario(7)
	h := newNode("测试民宿", "home")
	h.Alloc = NewAllocator(pf("2001:db8::/56"))
	wifi := newNode("测试民宿·客房无线", "net")
	wifi.Up = []*Node{h}
	wifi.Hint = 64
	mon := newNode("测试民宿·监控", "net")
	mon.Up = []*Node{h}
	mon.Hint = 64
	h.Children = []*Node{wifi, mon}
	e.add(h)
	e.add(wifi)
	e.add(mon)

	h.HasPfx = true
	h.Pfx = pf("2001:db8:0:100::/64") // 只拿到 /64
	h.Alloc.Root = h.Pfx
	h.replanSubnets(e)
	if wifi.Hint != 65 || mon.Hint != 65 {
		t.Fatalf("拿到 /64 时子网应改用 /65, 实际 /%d /%d", wifi.Hint, mon.Hint)
	}

	h.Pfx = pf("2001:db8:0:200::/56")
	h.Alloc.Root = h.Pfx
	h.replanSubnets(e)
	if wifi.Hint != 64 {
		t.Fatalf("拿到 /56 时子网应用 /64, 实际 /%d", wifi.Hint)
	}
}

// 路由：隔接力的下级路由下一跳是接力设备；相邻同下一跳合并；回收后撤掉
func TestRouteMerge(t *testing.T) {
	e := &Engine{Nodes: map[string]*Node{}}
	srv := newNode("srv", "core")
	srv.Alloc = NewAllocator(pf("2001:db8::/48"))
	relay := newNode("relay", "relay")
	relay.Up = []*Node{srv}
	e.add(srv)
	e.add(relay)
	mk := func(name string) *Node {
		c := newNode(name, "home")
		c.Up = []*Node{relay, srv}
		e.add(c)
		return c
	}
	mk("h1")
	mk("h2")
	srv.commit(e, "h1", pf("2001:db8::/56"), nil)
	srv.commit(e, "h2", pf("2001:db8:0:100::/56"), nil)
	// 两个民宿都隔同一台接力，两段相邻 -> 合并成一条 /55，下一跳是接力
	if len(srv.Routes) != 1 {
		t.Fatalf("应合并成 1 条路由, 实际 %d: %v", len(srv.Routes), srv.Routes)
	}
	r := srv.Routes[0]
	if r.Prefix != pf("2001:db8::/55") || r.NextHop != "relay" {
		t.Fatalf("合并结果不对: %v -> %v", r.Prefix, r.NextHop)
	}
	// 回收一条，路由跟着撤
	srv.freeLease(e, "h1", "测试")
	if len(srv.Routes) != 1 || srv.Routes[0].Prefix != pf("2001:db8:0:100::/56") {
		t.Fatalf("回收后路由不对: %v", srv.Routes)
	}
	srv.freeLease(e, "h2", "测试")
	if len(srv.Routes) != 0 {
		t.Fatalf("全部回收后路由应清空: %v", srv.Routes)
	}
}

// 完整场景回归：固定种子跑到底，不变量零失败
func TestSelftestNoFails(t *testing.T) {
	e := buildScenario(7)
	e.stepTo(420)
	if len(e.Fails) != 0 {
		t.Fatalf("不变量失败: %v", e.Fails)
	}
	if e.Checks < 400 {
		t.Fatalf("校验次数异常: %d", e.Checks)
	}
}
