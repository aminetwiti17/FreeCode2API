package server

import (
	"net/http"
	"strings"
)

// handleConsole 提供内嵌的单页控制台（GET / 与 /admin）。
//
// 页面本身不带敏感信息：所有管理接口都要带 X-Admin-Password（若有）。
func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/admin" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.Header().Set("cache-control", "no-store")
	_, _ = w.Write([]byte(strings.Replace(consoleHTML, "__VERSION__", s.Version, 1)))
}

const consoleHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>FreeCode2API 控制台</title>
<link rel="icon" href="/favicon.ico" sizes="any">
<style>
  :root { color-scheme: dark; }
  body { margin: 0; font: 14px/1.5 -apple-system, "Segoe UI", "PingFang SC", sans-serif; background: #101418; color: #d8e0e8; }
  header { padding: 14px 20px; border-bottom: 1px solid #223; display: flex; gap: 14px; align-items: center; }
  header img.logo { width: 30px; height: 30px; border-radius: 7px; }
  header h1 { font-size: 16px; margin: 0; font-weight: 600; }
  header span { color: #789; font-size: 12px; }
  main { padding: 20px; max-width: 1100px; margin: 0 auto; }
  section { margin-bottom: 28px; }
  h2 { font-size: 14px; margin: 0 0 10px; color: #9ab; text-transform: uppercase; letter-spacing: .08em; }
  table { width: 100%; border-collapse: collapse; }
  th, td { text-align: left; padding: 7px 10px; border-bottom: 1px solid #223; font-size: 13px; }
  th { color: #789; font-weight: 500; }
  code, pre { background: #1a2027; border-radius: 4px; padding: 2px 6px; font-family: ui-monospace, Consolas, monospace; }
  pre { padding: 10px; overflow: auto; }
  button { background: #2b6cb0; color: #fff; border: 0; border-radius: 4px; padding: 6px 12px; cursor: pointer; font-size: 13px; }
  button.ghost { background: #263040; }
  button.danger { background: #9b2c2c; }
  input { background: #1a2027; color: #d8e0e8; border: 1px solid #2c3644; border-radius: 4px; padding: 6px 8px; font-size: 13px; }
  .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .tag { font-size: 11px; padding: 1px 6px; border-radius: 10px; background: #263040; }
  .ok { background: #1f4d2b; } .warn { background: #4d3b1f; } .bad { background: #4d1f1f; }
  .muted { color: #789; }
</style>
</head>
<body>
<header>
  <img class="logo" src="/logo.svg" alt="FreeCode2API">
  <h1>FreeCode2API</h1>
  <span>__VERSION__</span>
  <span id="summary" class="muted"></span>
</header>
<main>
  <section>
    <h2>管理口令</h2>
    <div class="row">
      <input id="adminPw" type="password" placeholder="未设置口令时留空（仅本机可用）" size="36">
      <button class="ghost" onclick="savePw()">保存到本标签页</button>
    </div>
  </section>

  <section>
    <h2>账号</h2>
    <div class="row" style="margin-bottom:10px">
      <button onclick="startDevice()">设备登录（浏览器输码）</button>
      <button class="ghost" onclick="importDesktop()">导入本机桌面端</button>
    </div>
    <div id="deviceBox" style="display:none;margin-bottom:10px"></div>
    <table>
      <thead><tr><th>名称</th><th>邮箱</th><th>状态</th><th>最近使用</th><th>错误</th><th></th></tr></thead>
      <tbody id="accounts"></tbody>
    </table>
  </section>

  <section>
    <h2>出口代理池</h2>
    <div class="row" style="margin-bottom:8px">
      <button class="ghost" onclick="assignProxies()">按池分配出口</button>
      <button class="ghost" onclick="checkProxies()">探测出口</button>
      <span id="proxyMeta" class="muted"></span>
    </div>
    <table>
      <thead><tr><th>出口</th><th>状态</th><th>绑定账号</th><th>最近失败</th></tr></thead>
      <tbody id="proxies"></tbody>
    </table>
  </section>

  <section>
    <h2>模型</h2>
    <div class="row" style="margin-bottom:8px">
      <button class="ghost" onclick="refreshModels()">刷新模型目录</button>
      <span id="modelMeta" class="muted"></span>
    </div>
    <div id="models"></div>
  </section>

  <section>
    <h2>下游密钥</h2>
    <div class="row" style="margin-bottom:8px">
      <input id="keyName" placeholder="密钥名称">
      <button onclick="createKey()">签发密钥</button>
    </div>
    <table>
      <thead><tr><th>名称</th><th>密钥</th><th>创建时间</th><th></th></tr></thead>
      <tbody id="keys"></tbody>
    </table>
  </section>

  <section>
    <h2>最近请求</h2>
    <table>
      <thead><tr><th>时间</th><th>路径</th><th>模型</th><th>账号</th><th>状态</th><th>耗时</th><th>tokens</th><th>错误</th></tr></thead>
      <tbody id="logs"></tbody>
    </table>
  </section>
</main>
<script>
let pw = localStorage.getItem('fc2api_admin_pw') || '';
document.getElementById('adminPw').value = pw;
function savePw() { pw = document.getElementById('adminPw').value.trim(); localStorage.setItem('fc2api_admin_pw', pw); refresh(); }
function headers(extra) { const h = Object.assign({}, extra || {}); if (pw) h['X-Admin-Password'] = pw; return h; }
async function api(path, options) {
  options = options || {};
  options.headers = headers(options.headers);
  const res = await fetch(path, options);
  const text = await res.text();
  let data; try { data = JSON.parse(text); } catch { data = { raw: text }; }
  if (!res.ok) throw new Error((data.error && data.error.message) || data.message || ('HTTP ' + res.status));
  return data;
}
function tm(ts) { return ts ? new Date(ts * 1000).toLocaleString() : '—'; }
function esc(v) { return String(v == null ? '' : v).replace(/[<>&]/g, c => ({'<':'&lt;','>':'&gt;','&':'&amp;'}[c])); }

async function refresh() {
  try {
    const st = await api('/api/status');
    document.getElementById('summary').textContent =
      st.version + ' · 指纹 ' + st.identityQuality + ' · 账号 ' + st.accounts.length + ' · 密钥 ' + st.keys + ' · 模型 ' + st.models.length;
    renderAccounts(st.accounts);
    renderModels(st.models, st.defaultModel, st.modelsFetchedAt);
    refreshProxies();
  } catch (e) { document.getElementById('summary').textContent = '需要管理口令：' + e.message; }
  refreshKeys(); refreshLogs();
  refreshDevice();
}

function renderAccounts(list) {
  document.getElementById('accounts').innerHTML = list.map(a => {
    const tags = [];
    if (a.disabled) tags.push('<span class="tag warn">已停用</span>');
    if (a.blocked) tags.push('<span class="tag bad">已封禁</span>');
    if (a.cooldownUntil) tags.push('<span class="tag warn">冷却至 ' + tm(a.cooldownUntil) + '</span>');
    if (!a.disabled && !a.blocked && !a.cooldownUntil) tags.push('<span class="tag ok">可用</span>');
    return '<tr><td>' + esc(a.name) + '</td><td>' + esc(a.email) + '</td><td>' + tags.join(' ') + '</td><td>' + tm(a.lastUsedAt) + '</td><td class="muted">' + esc(a.blockReason || a.lastError || a.reason || '') + '</td><td>' +
      '<button class="ghost" onclick="toggleAccount(' + JSON.stringify(a.id) + ',' + (!a.disabled) + ')">' + (a.disabled ? '启用' : '停用') + '</button> ' +
      (a.blocked ? '<button class="ghost" onclick="unblock(' + JSON.stringify(a.id) + ')">解封</button> ' : '') +
      '<button class="danger" onclick="delAccount(' + JSON.stringify(a.id) + ')">删除</button></td></tr>';
  }).join('') || '<tr><td colspan="6" class="muted">还没有账号，点上面的「设备登录」开始。</td></tr>';
}
async function refreshProxies() {
  try {
    const data = await api('/api/proxies');
    document.getElementById('proxyMeta').textContent = data.configured
      ? '池 ' + data.poolSize + ' 条 · 冷却 ' + data.cooling + ' · 走全局出口的账号 ' + data.globalEgress
      : '未配置代理池（FREECODE2API_PROXIES / FREECODE2API_PROXIES_FILE）';
    document.getElementById('proxies').innerHTML = (data.exits || []).map(e => {
      const tags = [];
      if (e.coolingUntil) tags.push('<span class="tag warn">冷却至 ' + tm(e.coolingUntil) + '</span>');
      else tags.push('<span class="tag ok">可用</span>');
      if (e.fails) tags.push('<span class="tag warn">连续失败 ' + e.fails + '</span>');
      return '<tr><td><code>' + esc(e.label) + '</code></td><td>' + tags.join(' ') + '</td><td>' +
        esc((e.accounts || []).join(', ') || '（未绑定）') + '</td><td class="muted">' + esc(e.reason || '') + '</td></tr>';
    }).join('') || '<tr><td colspan="4" class="muted">还没有出口。</td></tr>';
  } catch (e) {}
}
async function assignProxies() {
  try { const r = await api('/api/proxies/assign', { method: 'POST', headers: {'Content-Type':'application/json'}, body: '{}' }); alert('已分配 ' + r.assigned + ' 个账号'); refresh(); }
  catch (e) { alert(e.message); }
}
async function checkProxies() {
  try {
    const r = await api('/api/proxies/check', { method: 'POST', headers: {'Content-Type':'application/json'}, body: '{"force":true}' });
    alert((r.results || []).map(x => (x.ok ? '✓ ' : '✗ ') + x.label + (x.error ? ' — ' + x.error : '')).join('\n') || '池里没有出口');
    refreshProxies();
  } catch (e) { alert(e.message); }
}

function renderModels(models, def, fetchedAt) {
  document.getElementById('modelMeta').textContent = '默认 ' + def + ' · 更新于 ' + tm(fetchedAt);
  document.getElementById('models').innerHTML = models.map(m => '<code>' + esc(m.id) + '</code> ' + esc(m.label || '')).join(' · ');
}

async function toggleAccount(id, disabled) { try { await api('/api/accounts/' + id, { method: 'PATCH', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ disabled } ) }); refresh(); } catch (e) { alert(e.message); } }
async function unblock(id) { try { await api('/api/accounts/' + id, { method: 'PATCH', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ unblock: true } ) }); refresh(); } catch (e) { alert(e.message); } }
async function delAccount(id) { if (!confirm('删除该账号？')) return; try { await api('/api/accounts/' + id, { method: 'DELETE' }); refresh(); } catch (e) { alert(e.message); } }
async function importDesktop() { try { await api('/api/accounts/desktop-import', { method: 'POST' }); refresh(); } catch (e) { alert(e.message); } }
async function refreshModels() { try { await api('/api/models/refresh', { method: 'POST' }); refresh(); } catch (e) { alert(e.message); } }

let flowId = null;
async function startDevice() {
  try {
    const f = await api('/api/accounts/device', { method: 'POST' });
    flowId = f.id;
    const box = document.getElementById('deviceBox');
    box.style.display = 'block';
    box.innerHTML = '<div class="row"><span>在浏览器打开 <a href="' + f.verificationUriComplete + '" target="_blank" rel="noopener">' + f.verificationUriComplete + '</a> 并确认，或输入代码 <code>' + f.userCode + '</code>（' + Math.round(f.expiresIn / 60) + ' 分钟内有效）</span></div>';
    refreshDevice();
  } catch (e) { alert(e.message); }
}
let pollTimer = null;
async function refreshDevice() {
  if (!flowId) return;
  try {
    const st = await api('/api/accounts/device/' + flowId);
    const box = document.getElementById('deviceBox');
    if (st.status === 'pending') {
      clearTimeout(pollTimer); pollTimer = setTimeout(refreshDevice, 4000);
      if (box.style.display === 'none') { box.style.display = 'block'; box.innerHTML = '<span class="muted">等待确认…</span>'; }
    } else if (st.status === 'ok') {
      box.innerHTML = '<span class="tag ok">登录成功</span> ' + esc(st.account && st.account.email) + ' · 已刷新模型目录';
      flowId = null; refresh();
    } else {
      box.innerHTML = '<span class="tag bad">登录失败</span> ' + esc(st.error || '');
      flowId = null;
    }
  } catch (e) { /* 会话已过期 */ flowId = null; }
}

async function refreshKeys() {
  try {
    const data = await api('/api/keys');
    document.getElementById('keys').innerHTML = data.keys.map(k =>
      '<tr><td>' + esc(k.name) + '</td><td><code>' + esc(k.key) + '</code></td><td>' + tm(k.createdAt) + '</td><td><button class="danger" onclick="delKey(' + JSON.stringify(k.id) + ')">删除</button></td></tr>'
    ).join('') || '<tr><td colspan="4" class="muted">还没有密钥（无密钥时仅本机回环可调用 /v1）。</td></tr>';
  } catch (e) {}
}
async function createKey() {
  try {
    await api('/api/keys', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ name: document.getElementById('keyName').value }) });
    document.getElementById('keyName').value = '';
    refreshKeys(); refresh();
  } catch (e) { alert(e.message); }
}
async function delKey(id) { try { await api('/api/keys/' + id, { method: 'DELETE' }); refreshKeys(); } catch (e) { alert(e.message); } }

async function refreshLogs() {
  try {
    const data = await api('/api/logs');
    document.getElementById('logs').innerHTML = data.logs.map(l =>
      '<tr><td>' + new Date(l.time * 1000).toLocaleTimeString() + '</td><td>' + esc(l.path) + '</td><td>' + esc(l.model) + '</td><td>' + esc(l.account) + '</td><td>' + l.status + '</td><td>' + l.durationMs + 'ms</td><td>' + (l.promptTokens + l.completionTokens) + '</td><td class="muted">' + esc(l.error || '') + '</td></tr>'
    ).join('') || '<tr><td colspan="8" class="muted">暂无请求。</td></tr>';
  } catch (e) {}
}
refresh();
setInterval(() => { refreshLogs(); }, 5000);
setInterval(refresh, 15000);
</script>
</body>
</html>
`
