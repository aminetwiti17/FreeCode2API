// 各标签页的渲染函数（只负责 DOM，不发请求；状态由 app.js 传入）。
import {
  $, mk, clear, badge, fmtTime, fmtAgo, fmtMs, fmtUptime, fmtNum, menuButton,
} from "./dom.js";

// --- 概览 ---
export function renderKPIs(status, proxies) {
  const box = clear($("#kpis"));
  const accounts = status.accounts || [];
  const usable = accounts.filter((a) => !a.disabled && !a.blocked && !a.cooldownUntil).length;
  const cooling = accounts.filter((a) => a.cooldownUntil).length;
  const items = [
    { k: "账号", v: accounts.length, s: "上游 freecode 账号" },
    { k: "可用账号", v: usable, s: cooling ? cooling + " 个冷却中" : "全部可用" },
    { k: "模型", v: (status.models || []).length, s: "默认 " + (status.defaultModel || "-") },
    { k: "下游密钥", v: status.keys || 0, s: "未签发时仅回环可调用" },
    { k: "出口代理", v: proxies.poolSize || 0, s: proxies.configured ? (proxies.cooling + " 条冷却中") : "未配置代理池" },
    { k: "全局出口账号", v: proxies.globalEgress || 0, s: "未绑定代理的账号" },
    { k: "机器指纹", v: status.identityQuality || "-", s: "strong 才能通过设备校验" },
    { k: "运行时长", v: fmtUptime(status.uptime), s: "v" + status.version },
  ];
  items.forEach((it) => {
    const card = mk("div", "kpi");
    card.appendChild(mk("div", "k", it.k));
    card.appendChild(mk("div", "v", it.v));
    card.appendChild(mk("div", "k", it.s));
    box.appendChild(card);
  });
}

export function renderRuntime(status) {
  const box = clear($("#runtimeBody"));
  $("#runtimeMeta").textContent = "v" + status.version + " · 客户端 FreeCode/" + (status.clientVersion || "-");
  const items = [
    { k: "客户端标识", v: status.clientVersion || "-", s: "x-freecode-version / User-Agent" },
    { k: "机器指纹", v: status.identityQuality || "-", s: "x-freecode-machine-identity", warn: status.identityQuality !== "strong" },
    { k: "网关版本", v: status.version || "-", s: "进程内状态，重启清零" },
    { k: "运行时长", v: fmtUptime(status.uptime), s: "自上次启动" },
  ];
  items.forEach((it) => {
    const el = mk("div", "runtime-item" + (it.warn ? " warn" : ""));
    el.appendChild(mk("div", "k", it.k));
    el.appendChild(mk("div", "v", it.v));
    el.appendChild(mk("div", "s", it.s));
    box.appendChild(el);
  });
}

export function renderModels(models, defaultModel, fetchedAt) {
  $("#modelsMeta").textContent = "默认 " + (defaultModel || "-") + " · 更新于 " + fmtTime(fetchedAt);
  const body = clear($("#models"));
  (models || []).forEach((m) => {
    const tr = mk("tr");
    const td1 = mk("td", "mono", m.id);
    const td2 = mk("td", "", m.label || m.id);
    const td3 = mk("td", "muted", "OpenAI / Anthropic / Gemini");
    tr.append(td1, td2, td3);
    body.appendChild(tr);
  });
  if (!(models || []).length) {
    const tr = mk("tr");
    const td = mk("td", "muted", "还没有模型目录：先添加账号后刷新模型目录");
    td.colSpan = 3;
    tr.appendChild(td);
    body.appendChild(tr);
  }
}

// --- 账号池 ---
function accountState(a) {
  if (a.blocked) return { text: "已封禁", kind: "err" };
  if (a.disabled) return { text: "已停用", kind: "warn" };
  if (a.cooldownUntil) return { text: "冷却至 " + fmtTime(a.cooldownUntil), kind: "warn" };
  return { text: "可用", kind: "ok" };
}

export function renderAccounts(accounts, actions) {
  const query = ($("#acctQuery").value || "").trim().toLowerCase();
  const status = $("#acctStatus").value;
  const list = (accounts || []).filter((a) => {
    if (status) {
      if (status === "ok" && (a.blocked || a.disabled || a.cooldownUntil)) return false;
      if (status === "blocked" && !a.blocked) return false;
      if (status === "disabled" && !a.disabled) return false;
      if (status === "cooling" && !a.cooldownUntil) return false;
    }
    if (!query) return true;
    return ((a.name || "") + " " + (a.email || "")).toLowerCase().includes(query);
  });
  $("#acctMeta").textContent = list.length + " / " + (accounts || []).length + " 个账号";

  const body = clear($("#accounts"));
  list.forEach((a) => {
    const tr = mk("tr");

    const nameTd = mk("td");
    nameTd.appendChild(mk("div", "", a.name || a.id));
    if (a.email) nameTd.appendChild(mk("div", "muted fs-11", a.email));
    nameTd.appendChild(mk("div", "muted mono fs-11", a.id));

    const st = accountState(a);
    const stTd = mk("td");
    stTd.appendChild(badge(st.text, st.kind));

    const proxyTd = mk("td", "mono", a.proxy || "全局出口");
    const usedTd = mk("td", "muted", a.lastUsedAt ? fmtAgo(a.lastUsedAt) : "—");
    const errTd = mk("td", "muted trunc", a.blockReason || a.lastError || a.reason || "");

    const opsTd = mk("td");
    const items = [];
    if (a.blocked) items.push({ label: "解封", fn: () => actions.unblock(a) });
    items.push({ label: a.disabled ? "启用" : "停用", fn: () => actions.toggle(a) });
    items.push({ label: "换出口…", fn: () => actions.setProxy(a) });
    items.push({ sep: true });
    items.push({ label: "删除账号", danger: true, fn: () => actions.remove(a) });
    opsTd.appendChild(menuButton(items));

    tr.append(nameTd, stTd, proxyTd, usedTd, errTd, opsTd);
    body.appendChild(tr);
  });
  if (!list.length) {
    const tr = mk("tr");
    const td = mk("td", "muted", "还没有符合条件的账号：点上方「设备登录」，用浏览器确认一次即可入池。");
    td.colSpan = 6;
    tr.appendChild(td);
    body.appendChild(tr);
  }
}

// --- 出口代理 ---
export function renderProxies(data) {
  $("#proxyMeta").textContent = data.configured
    ? "池 " + data.poolSize + " 条 · 冷却 " + data.cooling + " · 走全局出口的账号 " + data.globalEgress
    : "未配置代理池（FREECODE2API_PROXIES / FREECODE2API_PROXIES_FILE）";

  const kpis = clear($("#proxyKpis"));
  const bound = (data.exits || []).reduce((n, e) => n + ((e.accounts || []).length), 0);
  [
    { k: "池大小", v: data.poolSize || 0, s: data.configured ? "轮询分配" : "未配置" },
    { k: "冷却中", v: data.cooling || 0, s: "连续失败退避" },
    { k: "已绑定账号", v: bound, s: (data.exits || []).length + " 条出口" },
    { k: "走全局出口", v: data.globalEgress || 0, s: "未绑定代理的账号" },
  ].forEach((it) => {
    const card = mk("div", "kpi");
    card.appendChild(mk("div", "k", it.k));
    card.appendChild(mk("div", "v", it.v));
    card.appendChild(mk("div", "k", it.s));
    kpis.appendChild(card);
  });

  const body = clear($("#proxies"));
  (data.exits || []).forEach((e) => {
    const tr = mk("tr");
    const labelTd = mk("td");
    labelTd.appendChild(mk("code", "", e.label));
    const stTd = mk("td");
    if (e.coolingUntil) stTd.appendChild(badge("冷却至 " + fmtTime(e.coolingUntil), "warn"));
    else stTd.appendChild(badge("可用", "ok"));
    const failsTd = mk("td", "mono", e.fails || 0);
    const acctTd = mk("td", "", (e.accounts || []).join(", ") || "（未绑定）");
    const reasonTd = mk("td", "muted trunc", e.reason || "");
    tr.append(labelTd, stTd, failsTd, acctTd, reasonTd);
    body.appendChild(tr);
  });
  if (!(data.exits || []).length) {
    const tr = mk("tr");
    const td = mk("td", "muted", "还没有出口：设置 FREECODE2API_PROXIES 或 FREECODE2API_PROXIES_FILE 后重启网关。");
    td.colSpan = 5;
    tr.appendChild(td);
    body.appendChild(tr);
  }
}

// --- 密钥 ---
export function renderKeys(keys, actions) {
  const body = clear($("#keys"));
  (keys || []).forEach((k) => {
    const tr = mk("tr");
    const keyTd = mk("td");
    const wrap = mk("span", "key-cell");
    const val = mk("code", "key-val", maskKey(k.key));
    val.dataset.revealed = "0";
    const toggle = mk("button", "btn-mini", "显示");
    toggle.type = "button";
    toggle.addEventListener("click", () => {
      const shown = val.dataset.revealed === "1";
      val.textContent = shown ? maskKey(k.key) : k.key;
      val.dataset.revealed = shown ? "0" : "1";
      toggle.textContent = shown ? "显示" : "隐藏";
    });
    const copy = mk("button", "btn-mini", "复制");
    copy.type = "button";
    copy.addEventListener("click", () => actions.copy(k.key));
    wrap.append(val, toggle, copy);
    keyTd.appendChild(wrap);

    const nameTd = mk("td", "", k.name || "—");
    const createdTd = mk("td", "muted", fmtTime(k.createdAt));
    const opsTd = mk("td");
    opsTd.appendChild(menuButton([{ label: "删除密钥", danger: true, fn: () => actions.remove(k) }]));
    tr.append(keyTd, nameTd, createdTd, opsTd);
    body.appendChild(tr);
  });
  if (!(keys || []).length) {
    const tr = mk("tr");
    const td = mk("td", "muted", "还没有密钥（无密钥时仅本机回环可调用 /v1）。");
    td.colSpan = 4;
    tr.appendChild(td);
    body.appendChild(tr);
  }
}

function maskKey(key) {
  if (!key) return "";
  if (key.length <= 10) return "•".repeat(key.length);
  return key.slice(0, 6) + "…" + key.slice(-4);
}

// --- 日志 ---
export function renderLogs(logs) {
  const wantPath = $("#logPath").value;
  const wantAccount = ($("#logAccount").value || "").trim().toLowerCase();
  const minStatus = parseInt($("#logMinStatus").value, 10);
  const keyword = ($("#logKeyword").value || "").trim().toLowerCase();
  const errorsOnly = $("#logErrorsOnly").checked;
  const limit = parseInt($("#logLimit").value, 10) || 50;

  const list = (logs || []).filter((l) => {
    if (wantPath && l.path !== wantPath) return false;
    if (wantAccount && !(l.account || "").toLowerCase().includes(wantAccount)) return false;
    if (!Number.isNaN(minStatus) && (l.status || 0) < minStatus) return false;
    if (errorsOnly && !(l.error || (l.status || 0) >= 400)) return false;
    if (keyword) {
      const hay = ((l.model || "") + " " + (l.error || "") + " " + (l.account || "")).toLowerCase();
      if (!hay.includes(keyword)) return false;
    }
    return true;
  }).slice(0, limit);

  const body = clear($("#logs"));
  list.forEach((l) => {
    const tr = mk("tr");
    tr.appendChild(mk("td", "muted", fmtTime(l.time)));
    tr.appendChild(mk("td", "mono", l.path || ""));
    tr.appendChild(mk("td", "", l.model || "—"));
    const streamTd = mk("td", "col-stream");
    if (l.stream) streamTd.appendChild(badge("stream", "ok"));
    tr.appendChild(streamTd);
    const statusTd = mk("td", "mono", l.status || "");
    statusTd.className = "mono " + ((l.status || 0) >= 500 ? "status-err" : (l.status || 0) >= 400 ? "status-warn" : "status-ok");
    tr.appendChild(statusTd);
    tr.appendChild(mk("td", "mono", fmtMs(l.durationMs)));
    tr.appendChild(mk("td", "mono", fmtNum((l.promptTokens || 0) + (l.completionTokens || 0))));
    tr.appendChild(mk("td", "mono", l.account || "—"));
    tr.appendChild(mk("td", "muted trunc", l.error || ""));
    body.appendChild(tr);
  });
  if (!list.length) {
    const tr = mk("tr");
    const td = mk("td", "muted", "暂无匹配的请求。");
    td.colSpan = 9;
    tr.appendChild(td);
    body.appendChild(tr);
  }
}

// --- 设置 ---
export function renderSettings(status, baseURL) {
  const box = clear($("#settingsInfo"));
  const rows = [
    ["网关版本", status.version || "-"],
    ["客户端标识", "FreeCode/" + (status.clientVersion || "-")],
    ["机器指纹质量", status.identityQuality || "-"],
    ["运行时长", fmtUptime(status.uptime)],
    ["账号数 / 密钥数", (status.accounts || []).length + " / " + (status.keys || 0)],
    ["默认模型", status.defaultModel || "-"],
    ["Base URL", baseURL],
    ["协议面", "/v1/chat/completions · /v1/messages · /v1/models · /v1beta/models/{model}:generateContent"],
  ];
  rows.forEach(([k, v]) => {
    const cell = mk("div");
    cell.appendChild(mk("label", "", k));
    cell.appendChild(mk("div", "mono fs-11", v));
    box.appendChild(cell);
  });

  const keyPlaceholder = "fc-your-key";
  $("#snippetOpenAI").textContent =
    "curl " + baseURL + "/v1/chat/completions \\\n" +
    "  -H 'Authorization: Bearer " + keyPlaceholder + "' \\\n" +
    "  -H 'Content-Type: application/json' \\\n" +
    "  -d '{\"model\":\"free\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}'";
  $("#snippetAnthropic").textContent =
    "curl " + baseURL + "/v1/messages \\\n" +
    "  -H 'x-api-key: " + keyPlaceholder + "' \\\n" +
    "  -H 'Content-Type: application/json' \\\n" +
    "  -d '{\"model\":\"free\",\"max_tokens\":64,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}'";
  $("#snippetGemini").textContent =
    "curl -X POST '" + baseURL + "/v1beta/models/free:generateContent?key=" + keyPlaceholder + "' \\\n" +
    "  -H 'Content-Type: application/json' \\\n" +
    "  -d '{\"contents\":[{\"role\":\"user\",\"parts\":[{\"text\":\"hi\"}]}]}'";
}

// --- 用量统计 ---
export function renderUsage(stats, accounts) {
  const t = stats.totals || {};
  const names = {};
  (accounts || []).forEach((a) => { names[a.id] = a.name || a.email || a.id; });

  const box = clear($("#usageKpis"));
  const total = t.requests || 0;
  const errRate = total ? ((t.errors || 0) / total * 100).toFixed(1) : "0.0";
  const items = [
    { k: "请求数", v: fmtNum(total), s: "启动以来" },
    { k: "错误数", v: fmtNum(t.errors || 0), s: errRate + "% 失败" },
    { k: "Prompt tokens", v: fmtNum(t.promptTokens || 0), s: "输入（含上游固定前置）" },
    { k: "Completion tokens", v: fmtNum(t.completionTokens || 0), s: "输出" },
    { k: "总 tokens", v: fmtNum(t.totalTokens || 0), s: "prompt + completion" },
    { k: "平均耗时", v: fmtMs(t.avgDurationMs || 0), s: "全部请求" },
    { k: "运行时长", v: fmtUptime(stats.uptime || 0), s: "统计窗口" },
    { k: "Ergo 回退", v: fmtNum((stats.ergoFallbacks || []).reduce((n, f) => n + (f.count || 0), 0)), s: "free 用尽改走 ergo" },
    { k: "聚合会话", v: fmtNum(stats.affinitySessions || 0), s: "会话亲和表" },
  ];
  items.forEach((it) => {
    const card = mk("div", "kpi");
    card.appendChild(mk("div", "k", it.k));
    card.appendChild(mk("div", "v", it.v));
    card.appendChild(mk("div", "k", it.s));
    box.appendChild(card);
  });

  // 最近 24 小时柱状图（缺的小时补 0）
  const hourly = stats.hourly || [];
  const byHour = new Map(hourly.map((h) => [h.hour, h]));
  const nowHour = Math.floor(Date.now() / 3600000) * 3600;
  const slots = [];
  for (let i = 23; i >= 0; i--) {
    const hour = nowHour - i * 3600;
    slots.push(byHour.get(hour) || { hour, requests: 0, errors: 0, promptTokens: 0, completionTokens: 0 });
  }
  const maxReq = Math.max(1, ...slots.map((s) => s.requests));
  const bars = clear($("#usageBars"));
  let total24 = 0;
  slots.forEach((s) => {
    total24 += s.requests;
    const wrap = mk("div", "bar-slot");
    const bar = mk("div", "bar");
    bar.style.height = Math.round((s.requests / maxReq) * 100) + "%";
    if (s.errors > 0) bar.classList.add("has-err");
    const d = new Date(s.hour * 1000);
    const label = String(d.getHours()).padStart(2, "0") + ":00";
    bar.title = label + " · 请求 " + s.requests + " · prompt " + fmtNum(s.promptTokens)
      + " · completion " + fmtNum(s.completionTokens) + (s.errors ? " · 错误 " + s.errors : "");
    wrap.appendChild(bar);
    wrap.appendChild(mk("div", "bar-label", label.slice(0, 2)));
    bars.appendChild(wrap);
  });
  $("#usageHourMeta").textContent = "24h 共 " + fmtNum(total24) + " 次请求";

  const modelBody = clear($("#usageModels"));
  (stats.byModel || []).forEach((m) => {
    const tr = mk("tr");
    tr.append(
      mk("td", "mono", m.key),
      mk("td", "", fmtNum(m.requests)),
      mk("td", m.errors ? "err" : "muted", fmtNum(m.errors)),
      mk("td", "", fmtNum(m.promptTokens)),
      mk("td", "", fmtNum(m.completionTokens)),
      mk("td", "muted", fmtMs(m.avgDurationMs || 0)),
    );
    modelBody.appendChild(tr);
  });
  if (!(stats.byModel || []).length) {
    const tr = mk("tr");
    const td = mk("td", "muted", "还没有请求");
    td.colSpan = 6;
    tr.appendChild(td);
    modelBody.appendChild(tr);
  }

  const bd = clear($("#usageBreakdown"));
  const addRows = (dim, rows) => {
    (rows || []).forEach((row) => {
      const tr = mk("tr");
      tr.append(
        mk("td", "muted", dim),
        mk("td", "mono", dim === "账号" ? (names[row.key] || row.key) : row.key),
        mk("td", "", fmtNum(row.requests)),
        mk("td", row.errors ? "err" : "muted", fmtNum(row.errors)),
        mk("td", "", fmtNum(row.promptTokens)),
        mk("td", "", fmtNum(row.completionTokens)),
      );
      bd.appendChild(tr);
    });
  };
  addRows("账号", stats.byAccount);
  addRows("密钥", stats.byKey);
  addRows("端点", stats.byPath);
}

// --- 账号额度（/api/accounts/{id}/usage） ---
export function renderAccountQuota(rows, actions) {
  const body = clear($("#acctQuota"));
  const list = rows || [];
  let exhausted = 0;
  list.forEach((r) => {
    const a = r.account || {};
    if (r.usedRatio >= 1) exhausted++;
    const tr = mk("tr");

    const nameTd = mk("td");
    nameTd.appendChild(mk("div", "", a.name || a.id));
    if (a.email) nameTd.appendChild(mk("div", "muted fs-11", a.email));

    // 今日 free 用量（usedRatio → 百分比；1 就是用尽）
    const usedTd = mk("td");
    if (r.error) {
      usedTd.appendChild(mk("span", "muted", "—"));
    } else if (typeof r.usedRatio === "number") {
      const pct = Math.round(r.usedRatio * 100);
      usedTd.appendChild(badge(pct + "%", pct >= 100 ? "err" : pct >= 80 ? "warn" : "ok"));
    } else {
      usedTd.appendChild(mk("span", "muted", "未知"));
    }

    const resetTd = mk("td", "muted", r.resetsAt ? fmtTime(Math.floor(Date.parse(r.resetsAt) / 1000)) : "—");
    const totalTd = mk("td", "muted",
      r.tokens != null ? fmtNum(r.tokens) + " tokens · " + fmtNum(r.messages || 0) + " 条" : "—");
    const modelsTd = mk("td", "mono", (r.models || []).join(", ") || "—");

    const voucherTd = mk("td");
    if (r.error) {
      voucherTd.appendChild(mk("span", "muted trunc", r.error));
    } else if (r.voucherActive) {
      voucherTd.appendChild(badge("已领" + (r.voucherExpires ? " · 至 " + fmtTime(Math.floor(Date.parse(r.voucherExpires) / 1000)) : ""), "ok"));
    } else if (r.voucherClaimable && actions && actions.claimVoucher) {
      const btn = mk("button", "btn", "领取 Ergo 凭证");
      btn.addEventListener("click", () => actions.claimVoucher(a));
      voucherTd.appendChild(btn);
    } else {
      voucherTd.appendChild(mk("span", "muted", "无"));
    }

    tr.append(nameTd, usedTd, resetTd, totalTd, modelsTd, voucherTd);
    body.appendChild(tr);
  });
  if (!list.length) {
    const tr = mk("tr");
    const td = mk("td", "muted", "还没有账号：添加账号后这里会显示每个账号的今日额度与 Ergo 凭证。");
    td.colSpan = 6;
    tr.appendChild(td);
    body.appendChild(tr);
  }
  const meta = $("#quotaMeta");
  if (meta) meta.textContent = list.length ? (list.length + " 个账号 · " + exhausted + " 个 free 已用尽") : "";
}
