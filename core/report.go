package core

import (
	"fmt"
	"strings"
)

// BuildReport renders the headless self-test result as a set of plain-text
// tables suitable for both terminal output and markdown embedding.
func BuildReport(s *Sim, cfg ScenarioConfig) string {
	var b strings.Builder
	stats := s.StatsSnapshot()

	fmt.Fprintf(&b, "================ 1. 场景概览 ================\n")
	fmt.Fprintf(&b, "| 项目 | 取值 |\n|---|---|\n")
	fmt.Fprintf(&b, "| 随机种子 | %d |\n", cfg.Seed)
	fmt.Fprintf(&b, "| 模拟时长 | %d tick |\n", cfg.Duration)
	fmt.Fprintf(&b, "| 初始/上限民宿 | %d / %d |\n", cfg.InitialHouses, cfg.MaxHouses)
	fmt.Fprintf(&b, "| 转发设备层数 | %d |\n", cfg.Forwarders)
	fmt.Fprintf(&b, "| 基础丢包率 | %d%% |\n", cfg.LossPct)
	fmt.Fprintf(&b, "| 实际结束时刻 | t=%d |\n\n", s.Now())

	fmt.Fprintf(&b, "================ 2. 报文与事件统计 ================\n")
	fmt.Fprintf(&b, "| 指标 | 计数 |\n|---|---|\n")
	fmt.Fprintf(&b, "| 发出报文总数 | %d |\n", stats.PacketsSent)
	fmt.Fprintf(&b, "| 链路丢包 | %d |\n", stats.PacketsDropped)
	fmt.Fprintf(&b, "| 超时重传 | %d |\n", stats.Retransmits)
	fmt.Fprintf(&b, "| 前缀分配(含rapid) | %d |\n", stats.Allocations)
	fmt.Fprintf(&b, "| 续租成功 | %d |\n", stats.Renewals)
	fmt.Fprintf(&b, "| 主动释放 | %d |\n", stats.Releases)
	fmt.Fprintf(&b, "| 重编号完成 | %d |\n", stats.Renumbers)
	fmt.Fprintf(&b, "| 运营商禁用标记 | %d |\n", stats.Exclusions)
	fmt.Fprintf(&b, "| 路由新增/撤销 | %d / %d |\n", stats.RIBAdds, stats.RIBWithdraws)
	fmt.Fprintf(&b, "| 不变量失败 | %d |\n\n", stats.InvariantFails)

	fmt.Fprintf(&b, "================ 3. 不变量校验时间点 ================\n")
	fmt.Fprintf(&b, "| 时刻 | 结果 | 失败数 | 说明 |\n|---|---|---|---|\n")
	if len(s.checkpoints) == 0 {
		b.WriteString("| - | 无校验点 | 0 | 场景未触发检查 |\n")
	}
	for _, c := range s.checkpoints {
		result := "通过"
		note := "无重叠/无越界/无悬挂引用"
		if len(c.Failures) > 0 {
			result = "失败"
			note = c.Failures[0].Rule + ": " + c.Failures[0].Detail
		}
		fmt.Fprintf(&b, "| t=%d | %s | %d | %s |\n", c.At, result, len(c.Failures), note)
	}
	b.WriteString("\n")

	fmt.Fprintf(&b, "================ 4. 地址利用率（精确整数统计） ================\n")
	fmt.Fprintf(&b, "| 设备 | 地址池 | 总量 | 已租 | 预留 | 禁用 | 空闲 | 利用率 | 禁用率 |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|---|---|---|---|\n")
	for _, u := range s.Utilization() {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %.2f%% | %.2f%% |\n",
			u.Device, u.Pool, u.Total.String(), u.Leased.String(), u.Held.String(),
			u.Excluded.String(), u.Free.String(), u.UsedPct, u.ExcludedPct)
	}
	b.WriteString("\n")

	fmt.Fprintf(&b, "================ 5. 各设备当前租约明细 ================\n")
	fmt.Fprintf(&b, "| 设备 | 角色 | 状态 | 上游授予前缀 | 到期剩余(tick) | 客房网段数 | 终端数 |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|---|---|\n")
	for _, d := range s.Devices() {
		pfx, ttl, subnets, hosts := "-", "-", 0, 0
		if d.Uplink != nil {
			pfx = d.Uplink.Prefix.String()
			ttl = fmt.Sprintf("%d", d.Uplink.ExpiresAt-s.Now())
		}
		subnets = len(d.Subnets)
		for _, sn := range d.Subnets {
			hosts += len(sn.Hosts)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %d | %d |\n",
			d.ID, d.Role, d.State, pfx, ttl, subnets, hosts)
	}
	b.WriteString("\n")

	fmt.Fprintf(&b, "================ 6. 池内叶子段分布 ================\n")
	for _, d := range s.Devices() {
		if d.Pool == nil {
			continue
		}
		fmt.Fprintf(&b, "-- %s (%s) --\n", d.ID, d.Pool.Root())
		fmt.Fprintf(&b, "| 前缀 | 状态 | 持有者/标记 | 大小(2^n) |\n|---|---|---|---|\n")
		for _, r := range d.Pool.Snapshot() {
			holder := r.Holder
			if r.ExclMark != "" {
				holder = r.ExclMark
			}
			if holder == "" {
				holder = "-"
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %d |\n",
				r.Prefix, r.State, holder, r.Prefix.SizeLog2())
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "================ 7. 路由表（聚合后） ================\n")
	anyRIB := false
	for _, d := range s.Devices() {
		if len(d.RIB) == 0 {
			continue
		}
		anyRIB = true
		fmt.Fprintf(&b, "-- %s --\n| 前缀 | 下一跳 |\n|---|---|\n", d.ID)
		for _, e := range d.RIB {
			fmt.Fprintf(&b, "| %s | %s |\n", e.Prefix, e.NextHop)
		}
		b.WriteString("\n")
	}
	if !anyRIB {
		b.WriteString("（当前无路由条目）\n\n")
	}

	// Final verdict.
	final := s.CheckInvariants()
	fmt.Fprintf(&b, "================ 结论 ================\n")
	if len(final.Failures) == 0 {
		b.WriteString("✔ 结束时刻全部七项不变量通过：无重叠、无越界、无禁用区分配、无悬挂租约、路由全覆盖、无失效中继会话、终端地址均在网段内。\n")
	} else {
		fmt.Fprintf(&b, "✗ 结束时刻存在 %d 项失败:\n%s", len(final.Failures), FormatFailures(final.Failures))
	}
	return b.String()
}
