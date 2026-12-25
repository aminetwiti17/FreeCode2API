package server

import (
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

// withAuth 校验下游 API 密钥（Authorization: Bearer / x-api-key）。
//
// 尚未签发任何密钥时：回环来源放行（自举方便），非回环一律 503 setup_required。
// 一旦签发过密钥，所有来源都强制校验。
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Store.HasKeys() {
			if isLoopback(r.RemoteAddr) {
				next(w, r)
				return
			}
			writeOpenAIErr(w, http.StatusServiceUnavailable,
				"网关尚未签发 API 密钥，请先在本机控制台创建密钥", "setup_required")
			return
		}
		key := extractAPIKey(r)
		if key == "" {
			writeOpenAIErr(w, http.StatusUnauthorized, "缺少 API 密钥", "invalid_request_error")
			return
		}
		if !s.Store.ValidKey(key) {
			writeOpenAIErr(w, http.StatusUnauthorized, "API 密钥无效或已停用", "invalid_request_error")
			return
		}
		next(w, r)
	}
}

func extractAPIKey(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		if rest, ok := strings.CutPrefix(auth, "Bearer "); ok {
			return strings.TrimSpace(rest)
		}
		return strings.TrimSpace(auth)
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// withAdminAuth 保护控制台接口：设置了管理口令就必须带上；未设置时仅回环可用。
// 另外对写操作（非 GET/HEAD/OPTIONS）做同源校验，阻断跨站请求伪造。
func (s *Server) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if pw := s.Store.AdminPassword(); pw != "" {
			supplied := strings.TrimSpace(r.Header.Get("x-admin-password"))
			if supplied == "" {
				supplied = extractAPIKey(r)
			}
			if subtle.ConstantTimeCompare([]byte(supplied), []byte(pw)) != 1 {
				writeOpenAIErr(w, http.StatusUnauthorized, "管理口令缺失或错误", "invalid_request_error")
				return
			}
		} else if !isLoopback(r.RemoteAddr) {
			writeOpenAIErr(w, http.StatusForbidden, "未设置管理口令，管理接口仅允许本机访问", "invalid_request_error")
			return
		}

		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if origin := r.Header.Get("Origin"); origin != "" {
				host := strings.TrimPrefix(strings.TrimPrefix(origin, "http://"), "https://")
				if host != r.Host {
					writeOpenAIErr(w, http.StatusForbidden, "跨站请求被拒绝", "invalid_request_error")
					return
				}
			}
		}
		next(w, r)
	}
}

// isLoopback 判断 RemoteAddr 是否来自本机回环。
func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
