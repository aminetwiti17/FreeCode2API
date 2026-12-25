// DOM 构建助手 + toast + 对话框 + 行内菜单。
// 全程 createElement + textContent：账号名、错误串、模型名都是外部输入，不拼 HTML。

export const $ = (s) => document.querySelector(s);

export function mk(tag, cls, text) {
  const n = document.createElement(tag);
  if (cls) n.className = cls;
  if (text !== undefined && text !== null) n.textContent = String(text);
  return n;
}

export function clear(node) {
  while (node && node.firstChild) node.removeChild(node.firstChild);
  return node;
}

export function badge(text, kind) {
  const b = mk("span", "badge" + (kind ? " " + kind : ""));
  b.appendChild(mk("i", "dot"));
  b.appendChild(mk("span", "", text));
  return b;
}

// --- toast ---
let toastTimer = null;
export function toast(msg, kind) {
  const el = $("#toast");
  if (!el) return;
  el.textContent = String(msg);
  el.className = "toast show" + (kind ? " " + kind : "");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.className = "toast"; }, kind === "err" ? 6000 : 3200);
}

// --- 对话框（替代 window.confirm / prompt）---
export function openDialog(opts) {
  return new Promise((resolve) => {
    const dlg = $("#dlg");
    const input = $("#dlgInput");
    $("#dlgTitle").textContent = opts.title || "";
    $("#dlgMessage").textContent = opts.message || "";
    const withInput = opts.input !== undefined;
    $("#dlgField").classList.toggle("hidden", !withInput);
    $("#dlgLabel").textContent = opts.label || "";
    input.type = opts.password ? "password" : "text";
    input.value = withInput ? String(opts.input || "") : "";
    $("#dlgOk").textContent = opts.okText || "确定";
    $("#dlgCancel").textContent = opts.cancelText || "取消";

    const done = (value) => {
      dlg.removeEventListener("close", onClose);
      $("#dlgOk").removeEventListener("click", onOk);
      $("#dlgCancel").removeEventListener("click", onCancel);
      if (dlg.open) dlg.close();
      resolve(value);
    };
    const onOk = () => done(withInput ? input.value : true);
    const onCancel = () => done(withInput ? null : false);
    const onClose = () => done(withInput ? null : false);
    $("#dlgOk").addEventListener("click", onOk);
    $("#dlgCancel").addEventListener("click", onCancel);
    dlg.addEventListener("close", onClose);
    dlg.showModal();
    if (withInput) { input.focus(); input.select(); } else $("#dlgOk").focus();
  });
}

export async function confirmDialog(message, title, okText) {
  return !!(await openDialog({ title: title || "确认", message, okText: okText || "确定" }));
}

export async function promptDialog(title, label, value, password) {
  return await openDialog({ title, label, input: value || "", password: !!password, message: "" });
}

// --- 行内操作菜单 ---
let menuEl = null;
let menuAnchor = null;

export function closeMenu() {
  if (menuEl && menuEl.parentNode) menuEl.parentNode.removeChild(menuEl);
  menuEl = null;
  if (menuAnchor && menuAnchor.setAttribute) {
    menuAnchor.setAttribute("aria-expanded", "false");
    menuAnchor = null;
  }
}

export function menuButton(items) {
  const btn = mk("button", "menu-toggle", "⋯");
  btn.type = "button";
  btn.title = "操作";
  btn.setAttribute("aria-haspopup", "menu");
  btn.addEventListener("click", (ev) => {
    ev.stopPropagation();
    if (menuAnchor === btn) { closeMenu(); return; }
    openMenu(btn, items);
  });
  return btn;
}

export function openMenu(anchor, items) {
  closeMenu();
  const m = mk("div", "menu");
  m.setAttribute("role", "menu");
  items.forEach((it) => {
    if (it.sep) { m.appendChild(mk("div", "menu-sep")); return; }
    const b = mk("button", "menu-item" + (it.danger ? " danger" : ""), it.label);
    b.type = "button";
    b.setAttribute("role", "menuitem");
    b.addEventListener("click", (ev) => { ev.stopPropagation(); closeMenu(); it.fn(); });
    m.appendChild(b);
  });
  document.body.appendChild(m);
  const r = anchor.getBoundingClientRect();
  const mw = m.offsetWidth, mh = m.offsetHeight;
  let left = Math.max(8, Math.min(r.right - mw, window.innerWidth - mw - 8));
  let top = r.bottom + 6;
  if (top + mh > window.innerHeight - 8) top = Math.max(8, r.top - mh - 6);
  m.style.left = left + "px";
  m.style.top = top + "px";
  menuEl = m;
  menuAnchor = anchor;
  anchor.setAttribute("aria-expanded", "true");
}

// --- 格式化 ---
const pad = (n) => (n < 10 ? "0" + n : "" + n);

export function fmtTime(ts) {
  if (!ts) return "—";
  const d = new Date(ts * 1000);
  const now = new Date();
  const sameDay = d.toDateString() === now.toDateString();
  const hms = pad(d.getHours()) + ":" + pad(d.getMinutes()) + ":" + pad(d.getSeconds());
  return sameDay ? hms : (pad(d.getMonth() + 1) + "-" + pad(d.getDate()) + " " + hms);
}

export function fmtAgo(ts) {
  if (!ts) return "—";
  const sec = Math.max(0, Math.floor(Date.now() / 1000 - ts));
  if (sec < 60) return sec + "s 前";
  if (sec < 3600) return Math.floor(sec / 60) + "m 前";
  if (sec < 86400) return Math.floor(sec / 3600) + "h 前";
  return Math.floor(sec / 86400) + "d 前";
}

export function fmtMs(ms) {
  if (ms === undefined || ms === null) return "—";
  if (ms < 1000) return ms + "ms";
  return (ms / 1000).toFixed(ms < 10000 ? 2 : 1) + "s";
}

export function fmtUptime(sec) {
  if (!sec) return "0s";
  const d = Math.floor(sec / 86400), h = Math.floor((sec % 86400) / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60;
  if (d) return d + "d " + h + "h";
  if (h) return h + "h " + m + "m";
  if (m) return m + "m " + s + "s";
  return s + "s";
}

export function fmtNum(n) {
  if (!n) return "0";
  if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
  if (n >= 1e3) return (n / 1e3).toFixed(1) + "k";
  return String(n);
}
