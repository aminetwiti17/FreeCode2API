package server

import (
	"errors"
	"io"
	"net/http"

	"freecode2api/internal/freecode"
)

// knownUpstreamCodes 是已被策略识别（有明确归类）的上游错误码。
// 不在表里的 code 会被记进 errorLedger，控制台能直接看到 —— 上游改协议时不用猜。
var knownUpstreamCodes = map[string]bool{
	"client_update_required":            true,
	"device_verification_required":      true,
	"social_login_required":             true,
	"account_blocked":                   true,
	"account_suspended":                 true,
	"account_disabled":                  true,
	"email_not_verified":                true,
	"authentication_required":           true,
	"vpn_blocked":                       true,
	"proxy_blocked":                     true,
	"ip_blocked":                        true,
	"region_blocked":                    true,
	"unsupported_region":                true,
	"unsupported_model_route":           true,
	"session_busy":                      true,
	"model_device_rate_limited":         true,
	"model_user_daily_budget_exhausted": true,
	"model_account_concurrency_limited": true,
	"model_capacity_unavailable":        true,
	"invalid_grant":                     true,
	"authorization_pending":             true,
	"slow_down":                         true,
}

var errBreakerOpen = errors.New("上游正在熔断：近期错误过多，稍后自动恢复")

// record 是请求落账的唯一入口：内存环形日志 + 指标 + JSONL 落盘。
func (s *Server) record(e LogEntry) {
	s.logs.Add(e)
	if s.metrics != nil {
		s.metrics.observe(e)
	}
	if s.sink != nil {
		s.sink.Write(e)
	}
}

// handleMetrics 是 GET /metrics（Prometheus 文本格式）。
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	w.Header().Set("content-type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = io.WriteString(w, s.metrics.render())
}

// noteUpstreamError 记一次上游错误：错误码计数 + 未知码台账。
func (s *Server) noteUpstreamError(acctID string, httpErr *freecode.HTTPError) {
	if httpErr == nil {
		return
	}
	if s.metrics != nil {
		s.metrics.noteCode(httpErr.Code)
	}
	if !knownUpstreamCodes[httpErr.Code] && s.ledger != nil {
		s.ledger.note(httpErr.Code, httpErr.Status, httpErr.Message, "", acctID)
	}
}

// releaseBody 在响应体关闭时释放该账号的并发位（流式请求可以跑很久）。
type releaseBody struct {
	io.ReadCloser
	release func()
}

func (b *releaseBody) Close() error {
	err := b.ReadCloser.Close()
	if b.release != nil {
		b.release()
		b.release = nil
	}
	return err
}
