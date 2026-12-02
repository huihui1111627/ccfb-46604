# 民宿集群层级前缀自动分配模拟

用 Go 在**单进程**内模拟运营商 → 集群总路由器 → 转发设备（可多层嵌套）→ 各家民宿路由器 → 客房网段/终端的完整 IPv6 前缀委派（DHCPv6-PD 风格）过程，并提供网页实时展示整棵地址分配树、租期、报文过程和路由表。

## 快速开始

```bash
# 无头自测：固定种子跑完整场景，输出七张表格，退出码 0 表示全部不变量通过
go run ./cmd/homestay-pd selftest --seed 20261203 --duration 6000 --houses 12

# 启动仪表盘（默认 :8080）
go run ./cmd/homestay-pd serve --addr :8080
# 浏览器打开 http://localhost:8080
```

可选参数：`--max-houses`（民宿上限，默认 42）、`--loss`（链路丢包率，默认 8%）。

## 目录结构

```
ipnet/   128 位无符号整数与 IPv6 前缀数学（掩码、包含、切分、合并）
core/    模拟内核
  pool.go       前缀二叉树（FREE/LEASED/HELD/EXCLUDED/SPLIT 五态）
  protocol.go   PD 报文与 RELAY-FORW/RELAY-REPL 中继封装
  fsm_client.go 路由器客户端状态机（SOLICIT→…→BOUND→续租/重绑定/释放）
  fsm_server.go 委派服务端（分配策略、rapid-commit、过期回收）
  transport.go  逐跳投递、丢包、嵌套中继的原路返回
  rib.go        路由表派生与同下一跳相邻段聚合
  renumber.go   运营商禁用标记驱动的重编号（RECONFIGURE + HELD 替换块）
  scenario.go   固定种子随机时间线（增删民宿/重启/标记/改丢包率）
  check.go      七项不变量校验 + 精确大整数利用率
  report.go     自测表格生成
web/     HTTP API 与嵌入式静态页面（无构建步骤，原生 JS）
cmd/     CLI 入口
```

## 七条需求的实现位置

| # | 需求 | 实现 |
|---|---|---|
| 1 | 下级启动自申请、最近匹配、互不重叠 | `pool.go AllocateBest/findFree`，二叉树保证叶子互斥 |
| 2 | 提示前缀长度、上级可改、拿到更小段自动重划 | `fsm_client.go rebuildSubnets` 按授予长度重算网段长度 |
| 3 | 转发设备可嵌套，应答原路返回 | `transport.go` 每跳 RELAY 胶囊 + 会话表记录入接口 |
| 4 | 运营商禁用标记、变更后通知换段 | `pool.go Exclude` + `renumber.go` RECONFIGURE 流程 |
| 5 | 两报文 rapid-commit，不同意则回退四次 | `fsm_server.go serverSolicit` 按 `RapidPolicy` 决策 |
| 6 | 分一段加一条路由、相邻可合并、收回撤路由 | `rib.go ribFromPool/refreshRIB` 递归同跳聚合 + 差异事件 |
| 7 | 给不出时告知最大可给，不悄悄缩小 | `AllocateResult.MaxAvailLen`，`largestFree` 给上限 |

## 七项不变量（每个检查点自动核对）

1. 同池叶子无重叠、无越出地址池
2. 客户端在用前缀必须有归属一致的服务端租约
3. 禁用区不分配（重编号在途的短暂重叠被显式跟踪）
4. 释放的前缀无任何在线设备引用
5. 每条委托都有覆盖它的路由，下一跳真实存在
6. 中继会话无泄漏/无悬挂
7. 客房网段包含于上级授予，终端地址包含于网段

## 关键设计

- **单虚拟时钟 + 事件堆**：所有报文、重传、T1/T2、过期、脚本动作进同一优先级队列，无 goroutine 竞争，同种子两次运行逐报文一致（`TestDeterminism` 守护）。
- **HELD 态**：重编号时先预留替换块，客户端确认移动后才释放旧块，避免两段都不可用的断档。
- **排除映射权威化**：即使 trie 因释放/合并改变形状，`excluded` 映射仍是硬约束，分配器 (`allocatable`) 和释放路径双重拦截，标记空间绝不会被再次切出。
- **服务端租约清扫**：民宿崩溃且 RELEASE 丢失时，租约到期后被 `reapExpiredLeases` 回收，地址不泄漏。

## 测试

```bash
go test ./... -cover --timeout=120s
```

14 个测试覆盖：地址数学、前缀树分配/合并/排除、rapid-commit 两/四报文、嵌套中继原路返回、丢包重传恢复、重编号全流程、耗尽时最大可给长度、端到端不变量、可复现性。
