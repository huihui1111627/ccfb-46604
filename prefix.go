package main

import (
	"math"
	"net/netip"
	"sort"
)

// addrSetBit 把地址从左数第 bit 位（0 起）置 1，用于取前缀的另一半。
func addrSetBit(a netip.Addr, bit int) netip.Addr {
	b := a.As16()
	b[bit/8] |= 1 << (7 - uint(bit%8))
	return netip.AddrFrom16(b)
}

// subOne 计算 a \ b（a、b 均已掩码化），返回覆盖差集的 CIDR 列表。
func subOne(a, b netip.Prefix) []netip.Prefix {
	if !a.Overlaps(b) {
		return []netip.Prefix{a}
	}
	if b.Bits() <= a.Bits() { // b 完全覆盖 a
		return nil
	}
	nb := a.Bits() + 1
	first := netip.PrefixFrom(a.Addr(), nb)
	second := netip.PrefixFrom(addrSetBit(a.Addr(), a.Bits()), nb)
	out := subOne(first, b)
	return append(out, subOne(second, b)...)
}

// subtractAll 从 blocks 中依次挖掉 bs 里的每一段。
func subtractAll(blocks []netip.Prefix, bs ...netip.Prefix) []netip.Prefix {
	for _, b := range bs {
		b = b.Masked()
		var next []netip.Prefix
		for _, bl := range blocks {
			next = append(next, subOne(bl, b)...)
		}
		blocks = next
	}
	return blocks
}

func sortPrefixes(ps []netip.Prefix) {
	sort.Slice(ps, func(i, j int) bool {
		if c := ps[i].Addr().Compare(ps[j].Addr()); c != 0 {
			return c < 0
		}
		return ps[i].Bits() < ps[j].Bits()
	})
}

// mergeCIDRs 把相邻可汇总的前缀两两合并（用于路由聚合与空闲块规整）。
func mergeCIDRs(ps []netip.Prefix) []netip.Prefix {
	if len(ps) == 0 {
		return nil
	}
	cp := make([]netip.Prefix, len(ps))
	copy(cp, ps)
	sortPrefixes(cp)
	var stack []netip.Prefix
	for _, p := range cp {
		p = p.Masked()
		for len(stack) > 0 {
			top := stack[len(stack)-1]
			if top.Bits() == p.Bits() && top.Bits() > 0 &&
				netip.PrefixFrom(top.Addr(), top.Bits()-1).Masked() ==
					netip.PrefixFrom(p.Addr(), p.Bits()-1).Masked() {
				stack = stack[:len(stack)-1]
				p = netip.PrefixFrom(top.Addr(), top.Bits()-1).Masked()
				continue
			}
			break
		}
		stack = append(stack, p)
	}
	return stack
}

// covers 判断 a 是否完整包含 b。
func covers(a, b netip.Prefix) bool {
	return a.Contains(b.Addr()) && b.Bits() >= a.Bits()
}

// units 以 /64 为单位衡量前缀大小（/56 = 256 个单位）。
func units(p netip.Prefix) float64 { return math.Ldexp(1, 64-p.Bits()) }

// Allocator 是某个节点手里的地址池：根段减去排除段、减去已分出去的，就是空闲块。
type Allocator struct {
	Root     netip.Prefix
	Excluded []netip.Prefix
	Allocs   map[string]netip.Prefix // 租约ID(或 res:客户端) -> 前缀
}

func NewAllocator(root netip.Prefix) *Allocator {
	return &Allocator{Root: root.Masked(), Allocs: map[string]netip.Prefix{}}
}

func (a *Allocator) freeBlocks() []netip.Prefix {
	blocks := []netip.Prefix{a.Root}
	blocks = subtractAll(blocks, a.Excluded...)
	for _, p := range a.Allocs {
		blocks = subtractAll(blocks, p)
	}
	return mergeCIDRs(blocks)
}

// Allocate 按最佳匹配（能满足需求的最小空闲块、同尺寸取低地址）分出一段。
func (a *Allocator) Allocate(id string, plen int) (netip.Prefix, bool) {
	if plen < a.Root.Bits() || plen > 128 {
		return netip.Prefix{}, false
	}
	blocks := a.freeBlocks()
	best := -1
	for i, b := range blocks {
		if b.Bits() <= plen && (best == -1 || b.Bits() > blocks[best].Bits()) {
			best = i
		}
	}
	if best == -1 {
		return netip.Prefix{}, false
	}
	p := netip.PrefixFrom(blocks[best].Addr(), plen)
	a.Allocs[id] = p
	return p, true
}

func (a *Allocator) Release(id string) { delete(a.Allocs, id) }

func (a *Allocator) Rename(old, new string) {
	if p, ok := a.Allocs[old]; ok {
		delete(a.Allocs, old)
		a.Allocs[new] = p
	}
}

// MaxAvailable 返回当前最大连续空闲块的前缀长度，没有空闲返回 -1。
func (a *Allocator) MaxAvailable() int {
	best := -1
	for _, b := range a.freeBlocks() {
		if best == -1 || b.Bits() < best {
			best = b.Bits()
		}
	}
	return best
}

func (a *Allocator) ExcludedHit(p netip.Prefix) bool {
	for _, ex := range a.Excluded {
		if ex.Overlaps(p) {
			return true
		}
	}
	return false
}
