// 管理接口调用层：统一鉴权头（X-Admin-Password）、错误归一、401 时弹口令框。
import { openDialog, toast } from "./dom.js";

const PW_KEY = "freecode2api_pw";

export function getPw() {
  try { return (sessionStorage.getItem(PW_KEY) || "").trim(); } catch { return ""; }
}

export function setPw(v) {
  try {
    if (v) sessionStorage.setItem(PW_KEY, String(v));
    else sessionStorage.removeItem(PW_KEY);
  } catch { /* 隐私模式忽略 */ }
}

// askPw 弹对话框要管理口令；取消返回 null。
export async function askPw(message) {
  const v = await openDialog({
    title: "管理口令",
    message: message || "控制台接口需要管理口令（FREECODE2API_ADMIN_PASSWORD）。",
    label: "口令",
    input: getPw(),
    password: true,
  });
  if (v === null) return null;
  setPw(v.trim());
  return v.trim();
}

async function rawRequest(method, path, body, retryAfterPw) {
  const headers = {};
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const pw = getPw();
  if (pw) headers["X-Admin-Password"] = pw;

  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), method === "GET" ? 20000 : 120000);
  let res;
  try {
    res = await fetch(path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: controller.signal,
    });
  } catch (err) {
    clearTimeout(timeout);
    throw new Error(err && err.name === "AbortError" ? "请求超时" : "网络不可用：" + String(err && err.message || err));
  }
  clearTimeout(timeout);

  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : {}; } catch { data = null; }

  if (res.status === 401 && retryAfterPw) {
    const next = await askPw("口令缺失或错误，请重新输入。");
    if (next === null) throw new Error("需要管理口令");
    return rawRequest(method, path, body, false);
  }
  if (!res.ok) {
    const msg = (data && data.error && data.error.message) || (data && data.message) || text || ("HTTP " + res.status);
    const err = new Error(msg);
    err.status = res.status;
    throw err;
  }
  return data;
}

// api 统一入口：GET/POST/PATCH/DELETE 包装。
export const api = {
  get: (p) => rawRequest("GET", p, undefined, true),
  post: (p, b) => rawRequest("POST", p, b === undefined ? {} : b, true),
  patch: (p, b) => rawRequest("PATCH", p, b, true),
  del: (p) => rawRequest("DELETE", p, undefined, true),
};

// run 包一层动作：失败弹 toast，成功弹 ok。
export async function run(fn, okMsg) {
  try {
    const result = await fn();
    if (okMsg) toast(okMsg, "ok");
    return result;
  } catch (err) {
    toast(err && err.message ? err.message : String(err), "err");
    return null;
  }
}

export async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    toast("已复制", "ok");
  } catch {
    toast("复制失败（浏览器不允许访问剪贴板）", "err");
  }
}
