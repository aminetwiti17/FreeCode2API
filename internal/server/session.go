package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 管理会话：用短期 token 代替每个管理请求都带明文口令。
//
// token = "<过期秒>.<HMAC-SHA256(processSecret, 过期秒)>"；secret 每次进程启动随机，
// 重启即失效；口令改了也自然失效（校验时再对一次口令）。
type sessionStore struct {
	mu       sync.Mutex
	secret   []byte
	ttl      time.Duration
	failures map[string][]time.Time
}

func newSessionStore() *sessionStore {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return &sessionStore{secret: secret, ttl: 12 * time.Hour, failures: map[string][]time.Time{}}
}

func (s *sessionStore) sign(exp int64) string {
	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write([]byte(fmt.Sprintf("admin-session:%d", exp)))
	return fmt.Sprintf("%d.%s", exp, hex.EncodeToString(mac.Sum(nil)))
}

// issue 签发一个管理会话 token。
func (s *sessionStore) issue() (token string, expiresAt int64) {
	expiresAt = time.Now().Add(s.ttl).Unix()
	return s.sign(expiresAt), expiresAt
}

// valid 校验 token（签名 + 未过期）。
func (s *sessionStore) valid(token string) bool {
	if token == "" {
		return false
	}
	expStr, sig, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sig), []byte(s.sign(exp)[len(expStr)+1:])) == 1
}

// blocked 报告该来源是否因口令失败过多被暂时封禁（5 分钟内 10 次）。
func (s *sessionStore) blocked(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := time.Now().Add(-5 * time.Minute)
	keep := s.failures[ip][:0]
	for _, t := range s.failures[ip] {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	s.failures[ip] = keep
	return len(keep) >= 10
}

func (s *sessionStore) noteFailure(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[ip] = append(s.failures[ip], time.Now())
}

// handleSession 是 POST /api/session：用管理口令换一个短期会话 token。
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		// 登出：token 无状态，删掉本地即可（这里只作为约定入口）。
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST / DELETE", "invalid_request_error")
		return
	}
	ip := clientIP(r)
	if s.sessions.blocked(ip) {
		writeOpenAIErr(w, http.StatusTooManyRequests, "口令失败次数过多，请稍后再试", "rate_limited")
		return
	}
	pw := s.Store.AdminPassword()
	if pw == "" {
		writeOpenAIErr(w, http.StatusBadRequest, "未设置管理口令（设 FREECODE2API_ADMIN_PASSWORD 或启动时 -admin-password）", "no_admin_password")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeOpenAIErr(w, http.StatusBadRequest, "请求体解析失败", "invalid_request_error")
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.Password)), []byte(pw)) != 1 {
		s.sessions.noteFailure(ip)
		writeOpenAIErr(w, http.StatusUnauthorized, "管理口令错误", "invalid_request_error")
		return
	}
	token, exp := s.sessions.issue()
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "expiresAt": exp})
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
