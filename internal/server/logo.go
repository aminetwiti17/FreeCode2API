package server

import (
	_ "embed"
	"net/http"
)

// 项目 logo 取自 freecode 桌面端自带的品牌素材（resources/app/dist/brand/mark.svg
// 与 resources/freecode.ico），随包内嵌。
//
//go:embed web/logo.svg
var logoBytes []byte

//go:embed web/favicon.ico
var faviconBytes []byte

// handleLogo 提供 /logo.svg 与 /favicon.ico（静态、无需鉴权）。
func (s *Server) handleLogo(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/favicon.ico":
		w.Header().Set("content-type", "image/x-icon")
		w.Header().Set("cache-control", "public, max-age=86400")
		_, _ = w.Write(faviconBytes)
	default:
		w.Header().Set("content-type", "image/svg+xml")
		w.Header().Set("cache-control", "public, max-age=86400")
		_, _ = w.Write(logoBytes)
	}
}
