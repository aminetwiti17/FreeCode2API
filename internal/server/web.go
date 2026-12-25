package server

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// 控制台前端：与 DeepAICode2API 对齐的单页控制台（侧边栏 + 标签页 + 对话框 + toast），
// 资源全部随二进制内嵌（//go:embed），HTML 里不写内联脚本 / 内联样式（CSP 严格）。
//
//go:embed web
var webFS embed.FS

// consoleCSP 是控制台的 CSP：只允许同源脚本 / 样式 / 图片。
const consoleCSP = "default-src 'self'; script-src 'self'; style-src 'self'; " +
	"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// handleConsole 提供单页控制台（GET / 与 /admin）。
func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/admin" {
		http.NotFound(w, r)
		return
	}
	serveEmbedded(w, r, "index.html", "text/html; charset=utf-8")
}

// handleConsoleAsset 提供 /style.css 与 /js/*。
func (s *Server) handleConsoleAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case name == "style.css":
		serveEmbedded(w, r, name, "text/css; charset=utf-8")
	case strings.HasPrefix(name, "js/") && strings.HasSuffix(name, ".js"):
		serveEmbedded(w, r, name, "text/javascript; charset=utf-8")
	default:
		http.NotFound(w, r)
	}
}

func serveEmbedded(w http.ResponseWriter, r *http.Request, name, contentType string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := fs.ReadFile(webFS, "web/"+name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("content-type", contentType)
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("x-content-type-options", "nosniff")
	if contentType == "text/html; charset=utf-8" {
		w.Header().Set("content-security-policy", consoleCSP)
		w.Header().Set("referrer-policy", "no-referrer")
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(body)
}
