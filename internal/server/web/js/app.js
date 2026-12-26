// 控制台入口：状态、导航、主题、轮询与各标签页动作。
import { $, mk, clear, closeMenu, toast, confirmDialog, promptDialog } from "./dom.js";
import { api, run, askPw, copyText } from "./api.js";
import {
  renderKPIs, renderRuntime, renderModels, renderAccounts, renderProxies, renderKeys, renderLogs, renderSettings, renderUsage, renderAccountQuota,
} from "./views.js";

const state = {
  status: null,
  proxies: { configured: false, poolSize: 0, cooling: 0, globalEgress: 0, exits: [] },
  accounts: [],
  keys: [],
  logs: [],
  tab: "overview",
  live: false,
  device: null,
  devicePoll: null,
  logLive: false,
};

const baseURL = () => location.origin;

// --- 数据加载 ---

async function refreshStatus() {
  try {
    const status = await api.get("/api/status");
    state.status = status;
    state.accounts = status.accounts || [];
    renderKPIs(status, state.proxies);
    renderRuntime(status);
    renderModels(status.models || [], status.defaultModel, status.modelsFetchedAt);
    renderSettings(status, baseURL());
    setHealth(true);
  } catch (err) {
    setHealth(false, err && err.message);
  }
}

async function refreshProxies() {
  try {
    const data = await api.get("/api/proxies");
    state.proxies = data;
    renderProxies(data);
    if (state.status) renderKPIs(state.status, data);
  } catch { /* 401 等已被 api 层处理 */ }
}

function renderAccountsTabMeta() {
  const total = state.accounts.length;
  const usable = state.accounts.filter((a) => !a.disabled && !a.blocked && !a.cooldownUntil).length;
  $("#acctMeta").textContent = usable + " 可用 / " + total + " 个账号";
}

async function refreshKeys() {
  try {
    const data = await api.get("/api/keys");
    state.keys = data.keys || [];
    renderKeys(state.keys, { copy: copyText, remove: removeKey });
  } catch { /* 忽略 */ }
}

async function refreshUsage() {
  try {
    const stats = await api.get("/api/stats");
    renderUsage(stats, state.accounts);
  } catch { /* 忽略 */ }
}

async function refreshAccountQuota() {
  try {
    const accts = state.accounts || [];
    const results = await Promise.all(accts.map(async (a) => {
      try {
        const d = await api.get("/api/accounts/" + encodeURIComponent(a.id) + "/usage");
        const u = d.usage || {};
        const today = u.today || {};
        const totals = u.totals || {};
        const v = d.ergoVoucher || {};
        return {
          account: a,
          usedRatio: today.usedRatio,
          resetsAt: today.resetsAt,
          tokens: totals.tokens,
          messages: totals.messages,
          models: (d.models || []).map((m) => m.id),
          voucherActive: !!(v.activeVoucher),
          voucherExpires: v.activeVoucher ? v.activeVoucher.expiresAt : "",
          voucherClaimable: !v.activeVoucher && !!v.nextClaimableVoucherId,
          error: d.usageError || d.catalogError || "",
        };
      } catch (err) {
        return { account: a, error: err && err.message ? err.message : String(err) };
      }
    }));
    state.quota = results;
    renderAccountQuota(results, quotaActions);
  } catch { /* 忽略 */ }
}

async function refreshLogs() {
  try {
    const data = await api.get("/api/logs");
    state.logs = data.logs || [];
    renderLogs(state.logs);
  } catch { /* 忽略 */ }
}

function setHealth(ok, detail) {
  const el = $("#health");
  const text = ok ? "运行正常" : "连接失败";
  el.className = "badge " + (ok ? "ok" : "err");
  clear(el);
  el.appendChild(mk("i", "dot"));
  el.appendChild(mk("span", "", text));
  el.title = detail || "";
  if (state.status) {
    $("#sideMeta").textContent = "v" + state.status.version + " · 账号 " + state.accounts.length
      + " · 出口 " + (state.proxies.poolSize || 0);
  }
}

// --- 账号动作 ---

const accountActions = {
  async toggle(a) {
    await run(() => api.patch("/api/accounts/" + encodeURIComponent(a.id), { disabled: !a.disabled }),
      a.disabled ? "已启用" : "已停用").then(refreshAll);
  },
  async unblock(a) {
    await run(() => api.patch("/api/accounts/" + encodeURIComponent(a.id), { unblock: true }), "已解封").then(refreshAll);
  },
  async setProxy(a) {
    const v = await promptDialog("绑定出口代理", "代理地址（留空 = 走全局出口）", a.proxy || "");
    if (v === null) return;
    const proxy = v.trim();
    if (proxy) await run(() => api.patch("/api/accounts/" + encodeURIComponent(a.id), { proxy }), "已更新出口").then(refreshAll);
    else await run(() => api.patch("/api/accounts/" + encodeURIComponent(a.id), { proxy: "" }), "已改为全局出口").then(refreshAll);
  },
  async remove(a) {
    if (!(await confirmDialog("删除账号「" + (a.name || a.id) + "」？它的上游凭据也会从状态文件里移除。", "删除账号", "删除"))) return;
    await run(() => api.del("/api/accounts/" + encodeURIComponent(a.id)), "已删除").then(refreshAll);
  },
};

const quotaActions = {
  async claimVoucher(a) {
    const data = await run(() => api.post("/api/accounts/" + encodeURIComponent(a.id) + "/claim-voucher"));
    if (!data) return;
    toast(data.claimed ? "已领取 Ergo 凭证" : (data.message || "没有可领的凭证"), data.claimed ? "ok" : "warn");
    refreshAccountQuota();
  },
};

// --- 密钥动作 ---

async function addKey() {
  const name = ($("#keyName").value || "").trim();
  const data = await run(() => api.post("/api/keys", { name }));
  if (!data) return;
  $("#keyName").value = "";
  toast("已创建密钥：" + data.key.key, "ok");
  refreshAll();
}

async function removeKey(k) {
  if (!(await confirmDialog("删除密钥「" + (k.name || k.id) + "」？使用它的客户端会立即失效。", "删除密钥", "删除"))) return;
  await run(() => api.del("/api/keys/" + encodeURIComponent(k.id)), "已删除").then(refreshAll);
}

// --- 设备登录 ---

function stopDevice() {
  if (state.devicePoll) clearTimeout(state.devicePoll);
  state.devicePoll = null;
  state.device = null;
}

async function startDevice() {
  const data = await run(() => api.post("/api/accounts/device"));
  if (!data) return;
  state.device = data;
  const panel = $("#devicePanel");
  panel.classList.remove("hidden");
  const link = $("#deviceLink");
  link.href = data.verificationUriComplete || data.verificationUri || "#";
  link.textContent = data.verificationUriComplete || data.verificationUri || "";
  $("#deviceCode").textContent = data.userCode || "";
  setDeviceStatus("等待确认", "");
  pollDevice();
}

function setDeviceStatus(text, kind) {
  const el = $("#deviceStatus");
  el.className = "badge" + (kind ? " " + kind : "");
  clear(el);
  el.appendChild(mk("i", "dot"));
  el.appendChild(mk("span", "", text));
}

async function pollDevice() {
  if (!state.device) return;
  try {
    const st = await api.get("/api/accounts/device/" + encodeURIComponent(state.device.id));
    if (st.status === "pending") {
      state.devicePoll = setTimeout(pollDevice, Math.max(2, state.device.interval || 5) * 1000);
      return;
    }
    if (st.status === "ok") {
      setDeviceStatus("登录成功", "ok");
      toast("已入池：" + (st.account && (st.account.email || st.account.name) || ""), "ok");
      stopDevice();
      setTimeout(() => $("#devicePanel").classList.add("hidden"), 1500);
      refreshAll();
      return;
    }
    setDeviceStatus("登录失败", "err");
    toast(st.error || "设备登录失败", "err");
    stopDevice();
  } catch (err) {
    setDeviceStatus("轮询失败", "err");
    toast(err && err.message ? err.message : String(err), "err");
    stopDevice();
  }
}

// --- 代理动作 ---

async function assignProxies() {
  const override = state.proxies.configured && (state.accounts.length > 0)
    && await confirmDialog("按池轮询重新分配出口会覆盖现有绑定（含手工指定的出口），继续？", "按池分配出口", "分配");
  if (override === false) return;
  const data = await run(() => api.post("/api/proxies/assign", { override: !!override }));
  if (!data) return;
  toast("已分配 " + data.assigned + " 个账号", "ok");
  refreshAll();
}

async function checkProxies() {
  toast("正在探测出口…（最长 15 秒）", "ok");
  const data = await run(() => api.post("/api/proxies/check", { force: true }));
  if (!data) return;
  const rows = data.results || [];
  const ok = rows.filter((r) => r.ok).length;
  toast("探测完成：" + ok + " / " + rows.length + " 条可用", ok === rows.length ? "ok" : "err");
  refreshProxies();
}

async function refreshModels() {
  const data = await run(() => api.post("/api/models/refresh"), "模型目录已刷新");
  if (data) refreshAll();
}

async function importDesktop() {
  const data = await run(() => api.post("/api/accounts/desktop-import"), "已导入本机桌面端账号");
  if (data) refreshAll();
}

// --- 刷新循环 ---

async function refreshAll() {
  await refreshStatus();
  renderAccounts(state.accounts, accountActions);
  renderAccountsTabMeta();
  await Promise.all([refreshProxies(), refreshKeys(), refreshLogs(), refreshUsage()]);
  if (state.tab === "accounts") refreshAccountQuota();
}

function pollTick() {
  if (!document.hidden) {
    if (state.tab === "logs" && state.logLive) refreshLogs();
    else if (state.tab !== "logs") refreshLogs();
  }
}

// --- 导航 / 主题 / 侧边栏 ---

function showTab(name, skipHash) {
  state.tab = name;
  if (!skipHash && location.hash.replace("#", "") !== name) {
    history.replaceState(null, "", "#" + name);
  }
  document.querySelectorAll("nav.nav button").forEach((b) => {
    const on = b.dataset.tab === name;
    b.classList.toggle("on", on);
    if (on) b.setAttribute("aria-current", "page");
    else b.removeAttribute("aria-current");
  });
  document.querySelectorAll("section.tab").forEach((s) => {
    s.classList.toggle("on", s.id === "tab-" + name);
  });
  closeMenu();
  document.body.classList.remove("nav-open");
  $("#sidebar").classList.remove("open");
  $("#scrim").classList.remove("on");
  if (name === "logs") refreshLogs();
  if (name === "keys") refreshKeys();
  if (name === "proxies") refreshProxies();
  if (name === "accounts") refreshAccountQuota();
  if (name === "usage") refreshUsage();
  if (name === "overview" || name === "settings") refreshAll();
}

function initTheme() {
  const root = document.documentElement;
  const apply = (mode) => {
    root.setAttribute("data-theme", mode);
    const light = mode === "light";
    $("#themeLabel").textContent = light ? "浅色" : "深色";
    $("#themeIconMoon").classList.toggle("hidden", light);
    $("#themeIconSun").classList.toggle("hidden", !light);
    try { localStorage.setItem("freecode2api_theme", mode); } catch { /* 忽略 */ }
  };
  apply(root.getAttribute("data-theme") === "light" ? "light" : "dark");
  $("#theme").addEventListener("click", () => {
    apply(root.getAttribute("data-theme") === "light" ? "dark" : "light");
  });
}

function initSidebar() {
  const saved = (() => { try { return localStorage.getItem("freecode2api_side"); } catch { return null; } })();
  if (saved === "collapsed") document.body.classList.add("side-collapsed");
  $("#sideToggle").addEventListener("click", () => {
    const collapsed = document.body.classList.toggle("side-collapsed");
    $("#sideToggle").setAttribute("aria-expanded", collapsed ? "false" : "true");
    try { localStorage.setItem("freecode2api_side", collapsed ? "collapsed" : "open"); } catch { /* 忽略 */ }
  });
  const openDrawer = () => {
    $("#sidebar").classList.add("open");
    $("#scrim").classList.add("on");
  };
  const closeDrawer = () => {
    $("#sidebar").classList.remove("open");
    $("#scrim").classList.remove("on");
  };
  $("#navToggle").addEventListener("click", openDrawer);
  $("#scrim").addEventListener("click", closeDrawer);
}

function initEvents() {
  document.querySelectorAll("nav.nav button").forEach((b) => {
    b.addEventListener("click", () => showTab(b.dataset.tab));
  });
  $("#refresh").addEventListener("click", () => { refreshAll().then(() => toast("已刷新", "ok")); });
  $("#refreshModels").addEventListener("click", refreshModels);
  $("#deviceLogin").addEventListener("click", startDevice);
  $("#deviceCancel").addEventListener("click", () => {
    stopDevice();
    $("#devicePanel").classList.add("hidden");
  });
  $("#importDesktop").addEventListener("click", importDesktop);
  $("#acctFilterApply").addEventListener("click", () => renderAccounts(state.accounts, accountActions));
  $("#acctFilterClear").addEventListener("click", () => {
    $("#acctQuery").value = "";
    $("#acctStatus").value = "";
    renderAccounts(state.accounts, accountActions);
  });
  $("#acctQuery").addEventListener("input", () => renderAccounts(state.accounts, accountActions));
  $("#acctStatus").addEventListener("change", () => renderAccounts(state.accounts, accountActions));
  $("#proxyAssign").addEventListener("click", assignProxies);
  $("#proxyCheck").addEventListener("click", checkProxies);
  $("#addKey").addEventListener("click", addKey);
  $("#keyName").addEventListener("keydown", (ev) => { if (ev.key === "Enter") addKey(); });
  $("#reloadLogs").addEventListener("click", () => refreshLogs().then(() => toast("日志已刷新", "ok")));
  $("#reloadUsage").addEventListener("click", () => refreshUsage().then(() => toast("用量已刷新", "ok")));
  $("#reloadQuota").addEventListener("click", () => refreshAccountQuota().then(() => toast("账号额度已刷新", "ok")));
  $("#logLive").addEventListener("click", () => {
    state.logLive = !state.logLive;
    const btn = $("#logLive");
    btn.setAttribute("aria-pressed", state.logLive ? "true" : "false");
    btn.classList.toggle("on", state.logLive);
  });
  ["logPath", "logAccount", "logMinStatus", "logKeyword", "logErrorsOnly", "logLimit"].forEach((id) => {
    const el = $("#" + id);
    el.addEventListener("change", () => { if (id === "logLimit") refreshLogs(); else renderLogs(state.logs); });
    if (el.tagName === "INPUT") el.addEventListener("input", () => renderLogs(state.logs));
  });
  $("#logFilterApply").addEventListener("click", () => renderLogs(state.logs));
  $("#logFilterClear").addEventListener("click", () => {
    $("#logPath").value = "";
    $("#logAccount").value = "";
    $("#logMinStatus").value = "";
    $("#logKeyword").value = "";
    $("#logErrorsOnly").checked = false;
    renderLogs(state.logs);
  });
  $("#pwBtn").addEventListener("click", async () => {
    const v = await askPw("口令只存在本标签页（sessionStorage）；留空表示清除。");
    if (v === null) return;
    toast(v ? "口令已更新" : "口令已清除", "ok");
    refreshAll();
  });
  $("#changePw").addEventListener("click", () => $("#pwBtn").click());
  document.addEventListener("click", closeMenu);
  document.addEventListener("keydown", (ev) => { if (ev.key === "Escape") closeMenu(); });
  window.addEventListener("resize", closeMenu);
}

async function boot() {
  initTheme();
  initSidebar();
  initEvents();
  const initial = location.hash.replace("#", "");
  if (initial && document.getElementById("tab-" + initial)) showTab(initial, true);
  // 首次加载：如果本标签页没记口令且网关要求口令，api 层会自动弹框。
  refreshAll().then(() => {
    $("#version").textContent = "v" + (state.status ? state.status.version : "?");
  });
  setInterval(() => { if (!document.hidden) refreshAll(); }, 15000);
  setInterval(pollTick, 5000);
}

boot();
