// Dashboard front-end: polls the simulation snapshot and renders the
// allocation tree, utilization cards, packet timeline and invariant checks.
// Vanilla JS on purpose — no build step, works offline behind any static host.

const $ = (id) => document.getElementById(id);
let filter = "all";
let autoTimer = null;
let lastPktCount = 0;
const collapsed = new Set();

async function getJSON(url, opts) {
  const r = await fetch(url, opts);
  if (!r.ok) throw new Error(await r.text());
  return r.json();
}

function fmtTTL(ticks) {
  if (ticks <= 0) return "已到期";
  const m = Math.floor(ticks / 60);
  const s = ticks % 60;
  return `剩 ${m}分${s.toString().padStart(2, "0")}秒`;
}

function fmtBig(n) {
  // Abbreviate huge address counts with Chinese units.
  const v = BigInt(n);
  const units = ["", "万", "亿", "兆"];
  let i = 0;
  let cur = v;
  const WAN = 10000n;
  while (cur >= WAN && i < units.length - 1) {
    cur = cur / WAN;
    i++;
  }
  return cur.toString() + units[i];
}

function renderTree(node) {
  if (!node) return "<div>等待拓扑生成…</div>";
  const key = node.id;
  const isCollapsed = collapsed.has(key);
  let html = `<div class="node ${isCollapsed ? "collapsed" : ""}" data-id="${key}">`;
  html += `<div class="node-head ${node.online ? "" : "offline"}" data-toggle="${key}">`;
  html += `<span class="caret">▼</span>`;
  html += `<span class="role-badge role-${node.role}">${roleLabel(node.role)}</span>`;
  html += `<span class="dev-name">${node.name}</span>`;
  html += `<span class="dev-id">${node.id}</span>`;
  html += `<span class="state-pill state-${node.state}">${node.state}</span>`;
  html += `</div><div class="node-body">`;

  if (node.pool) {
    html += `<div class="uplink-box">地址池 <b>${node.pool}</b> · ${node.leaves.length} 个叶子段</div>`;
    if (node.utilization) renderUtilBar(node);
    html += node.leaves.map((l) => `
      <div class="leaf-row leaf-${l.state}">
        <span>${l.prefix}</span>
        <span class="leaf-state state-${l.state}">${l.state}${l.holder ? " · " + l.holder : ""}${l.exclMark ? " · " + l.exclMark : ""}</span>
        <span class="ttl">${l.expiresIn > 0 ? fmtTTL(l.expiresIn) : sizeLabel(l.sizeLog2)}</span>
      </div>`).join("");
    if (node.rib && node.rib.length) {
      html += `<div class="section-title">路由表（已聚合 ${node.rib.length} 条）</div><table>
        <tr><th>前缀</th><th>下一跳</th></tr>` +
        node.rib.map((r) => `<tr><td>${r.prefix}</td><td>${r.nextHop}</td></tr>`).join("") +
        `</table>`;
    }
    if (node.excluded && node.excluded.length) {
      html += `<div class="pending-job">运营商禁用: ${node.excluded.join(", ")}</div>`;
    }
  }
  if (node.uplink) {
    html += `<div class="uplink-box">上游授予 <b>${node.uplink.prefix}</b>（来自 ${node.uplink.serverId}）
      <div class="ttl">${fmtTTL(node.uplink.expiresIn)} · 租期 ${node.uplink.leaseTime} tick</div></div>`;
  }
  if (node.pendingRenumbers && node.pendingRenumbers.length) {
    html += node.pendingRenumbers.map((j) => `<div class="pending-job">🔄 重编号中: ${j}</div>`).join("");
  }
  if (node.subnets && node.subnets.length) {
    html += `<div class="section-title">客房网段（自动再划分）</div>`;
    html += node.subnets.map((sn) => `
      <div class="subnet-box">
        <b>${sn.name}</b> · ${sn.prefix} · ${sn.hosts.length} 台终端
        ${sn.hosts.map((h) => `<div><span class="host-tag host-${h.kind}">${h.kind}</span>
          ${h.id} <span class="dev-id">${h.addr}</span> <span class="ttl">${fmtTTL(h.ttl)}</span></div>`).join("")}
      </div>`).join("");
  }
  if (node.children) {
    html += node.children.map(renderTree).join("");
  }
  html += `</div></div>`;
  return html;
}

function renderUtilBar(node) {
  const u = node.utilization;
  return `<div class="util-card" style="grid-column:1/-1">
    <h4>${node.id} 利用率</h4>
    <div>已分配 ${u.usedPct.toFixed(2)}% · 禁用 ${u.excludedPct.toFixed(2)}% · ${u.leaseCount} 条租约</div>
    <div class="bar-wrap"><div class="bar used" style="width:${Math.min(u.usedPct, 100)}%"></div></div>
    <div class="bar-wrap"><div class="bar excl" style="width:${Math.min(u.excludedPct, 100)}%"></div></div>
    <div class="dev-id">总量 ${fmtBig(u.total)} · 空闲 ${fmtBig(u.free)} · 已租 ${fmtBig(u.leased)} ·
      预留 ${fmtBig(u.held)} · 禁用 ${fmtBig(u.excluded)}</div>
  </div>`;
}

function roleLabel(r) {
  return { isp: "运营商", "root-router": "总路由", forwarder: "转发器", router: "民宿路由" }[r] || r;
}

function sizeLabel(log2) {
  return `2^${log2} 地址`;
}

function renderUtils(utils) {
  $("utils").innerHTML = utils.map((u) => `
    <div class="util-card">
      <h4>${u.device} <span class="dev-id">${u.pool}</span></h4>
      <div>利用率 <b style="color:var(--green)">${u.usedPct.toFixed(2)}%</b> · 禁用 ${u.excludedPct.toFixed(2)}%</div>
      <div class="bar-wrap"><div class="bar used" style="width:${Math.min(u.usedPct, 100)}%"></div></div>
      <div class="dev-id">租约 ${u.leaseCount} 条<br>
        空闲 ${fmtBig(u.free)} / 总量 ${fmtBig(u.total)}</div>
    </div>`).join("");
}

function matchFilter(p) {
  if (filter === "all") return true;
  if (filter === "drop") return p.dropped;
  if (filter === "INVARIANT") return p.kind === "INVARIANT";
  if (filter === "RELAY") return p.kind && p.kind.startsWith("RELAY");
  if (filter === "PD") return p.kind && !p.kind.startsWith("RELAY") && p.kind !== "INVARIANT";
  return true;
}

function renderPackets(packets) {
  const shown = packets.filter(matchFilter).slice(-400);
  const el = $("pkts");
  el.innerHTML = shown.map((p) => `
    <div class="pkt-row ${p.dropped ? "dropped" : ""}">
      <span class="pkt-time">t=${p.at}</span>
      <span><span class="msg-kind kind-${p.kind}">${p.kind}</span>
        ${p.depth > 0 ? "[" + p.depth + "层封装] " : ""}
        ${p.from} → ${p.to}
        <span class="dev-id">${p.summary || ""}</span>
        ${p.note ? ' <span style="color:var(--red)">⚠ ' + p.note + "</span>" : ""}
      </span>
    </div>`).join("");
  if (shown.length !== lastPktCount) {
    el.scrollTop = el.scrollHeight;
    lastPktCount = shown.length;
  }
}

function renderRIBLog(events) {
  $("rib-log").innerHTML = `<table><tr><th>时刻</th><th>动作</th><th>前缀</th><th>下一跳</th><th>原因</th></tr>` +
    events.slice(0, 40).map((e) => `
      <tr><td>${e.at}</td>
        <td style="color:${e.action === "ADD" ? "var(--green)" : "var(--red)"}">${e.action}</td>
        <td>${e.prefix}</td><td>${e.nextHop}</td><td class="dev-id">${e.reason}</td></tr>`).join("") +
    "</table>";
}

function renderChecks(checks) {
  if (!checks || !checks.length) {
    $("checks").innerHTML = `<div class="dev-id">尚未运行校验（场景每 300 tick 自动校验一次）</div>`;
    return;
  }
  const latest = checks[checks.length - 1];
  let html = `<div class="${latest.failures.length ? "check-fail" : "check-ok"}">
    最近校验 t=${latest.at}: ${latest.failures.length ? latest.failures.length + " 项失败" : "✔ 全部不变量通过"}</div>`;
  if (latest.failures.length) {
    html += "<table><tr><th>规则</th><th>设备</th><th>详情</th></tr>" +
      latest.failures.map((f) => `<tr><td>${f.rule}</td><td>${f.device}</td><td>${f.detail}</td></tr>`).join("") +
      "</table>";
  }
  html += `<div class="dev-id">历史校验 ${checks.length} 次 · ` +
    checks.map((c) => (c.failures.length ? "✗" : "✔")).join(" ") + "</div>";
  $("checks").innerHTML = html;
}

async function refresh() {
  try {
    const db = await getJSON("/api/snapshot");
    $("s-now").textContent = db.now;
    $("s-sent").textContent = db.stats.packetsSent;
    $("s-drop").textContent = db.stats.packetsDropped + " / 重传" + db.stats.retransmits;
    $("s-alloc").textContent = db.stats.allocations;
    $("s-renum").textContent = db.stats.renumbers;
    $("s-fail").textContent = db.stats.invariantFails;
    $("tree").innerHTML = renderTree(db.tree);
    renderUtils(db.utils);
    renderPackets(db.packets);
    renderRIBLog(db.ribEvents);
    renderChecks(db.checks);
    bindTreeToggles();
  } catch (e) {
    console.error(e);
  }
}

function bindTreeToggles() {
  document.querySelectorAll("[data-toggle]").forEach((el) => {
    el.onclick = () => {
      const id = el.getAttribute("data-toggle");
      collapsed.has(id) ? collapsed.delete(id) : collapsed.add(id);
      const node = el.closest(".node");
      node.classList.toggle("collapsed");
    };
  });
}

async function control(action, extra) {
  await fetch("/api/control", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ action, ...(extra || {}) }),
  });
  refresh();
}

$("btn-run").onclick = () => {
  if (autoTimer) return;
  autoTimer = setInterval(() => control("run"), 400);
};
$("btn-pause").onclick = () => {
  clearInterval(autoTimer);
  autoTimer = null;
};
$("btn-step").onclick = () => control("step", { ticks: 10 });
$("btn-reset").onclick = () => control("reset");
$("btn-check").onclick = async () => {
  const r = await getJSON("/api/check");
  alert(r.failures.length ? "发现 " + r.failures.length + " 项不变量失败（详见右下方面板）" : "✔ 全部不变量通过");
  refresh();
};
document.querySelectorAll("#filters button").forEach((b) => {
  b.onclick = () => {
    document.querySelectorAll("#filters button").forEach((x) => x.classList.remove("active"));
    b.classList.add("active");
    filter = b.getAttribute("data-f");
    refresh();
  };
});

refresh();
setInterval(refresh, 1000);
