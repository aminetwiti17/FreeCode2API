// 主题启动脚本（经典脚本，非 module）：在首帧绘制前把 data-theme 落到 <html>，
// 避免浅色用户每次刷新先闪一下深色（FOUC）。
(function () {
  try {
    var mode = localStorage.getItem("freecode2api_theme");
    if (mode !== "light" && mode !== "dark") {
      mode = (window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches) ? "light" : "dark";
    }
    document.documentElement.setAttribute("data-theme", mode);
  } catch { /* 隐私模式下 localStorage 不可用：保留 HTML 默认值 */ }
})();
