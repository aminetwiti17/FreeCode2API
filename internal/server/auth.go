package server

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

// ctxKeyIDKey 是下游密钥 ID 在请求 context 里的键（conversation 归属与 key 级用量用）。
type ctxKey string

const ctxKeyID ctxKey = "apiKeyID"

// apiKeyID 取当前请求的下游密钥 ID（未鉴权/回环自举时为空）。
func apiKeyID(r *http.Request) string {
	if v, ok := r.Context().Value(ctxKeyID).(string); ok {
		return v
	}
	return ""
}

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
			writeDataErr(w, r, http.StatusServiceUnavailable,
				"网关尚未签发 API 密钥，请先在本机控制台创建密钥", "setup_required")
			return
		}
		key := extractAPIKey(r)
		if key == "" {
			writeDataErr(w, r, http.StatusUnauthorized, "缺少 API 密钥", "invalid_request_error")
			return
		}
		k, ok := s.Store.MatchKey(key)
		if !ok {
			writeDataErr(w, r, http.StatusUnauthorized, "API 密钥无效或已停用", "invalid_request_error")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyID, k.ID)))
	}
}

// writeDataErr 按客户端协议面写错误：/v1beta（Gemini）用 Gemini 形状，其余用 OpenAI 形状。
func writeDataErr(w http.ResponseWriter, r *http.Request, status int, message, code string) {
	if strings.HasPrefix(r.URL.Path, "/v1beta/") {
		writeGeminiErr(w, status, message, "")
		return
	}
	writeOpenAIErr(w, status, message, code)
}

func extractAPIKey(r *http.Request) string {
	// Gemini SDK 默认把密钥放在 x-goog-api-key 头或 ?key= 查询参数。
	if key := strings.TrimSpace(r.Header.Get("x-goog-api-key")); key != "" {
		return key
	}
	if key := strings.TrimSpace(r.URL.Query().Get("key")); key != "" {
		return key
	}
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
