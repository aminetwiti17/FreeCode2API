package freecode

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HTTPError 是上游非 2xx 响应。
//
// RetryAfter 来自 Retry-After 头（秒或 HTTP-date），未给出时为 0。
// 错误在传输层被构造成 *HTTPError 时就抓下来，上层拿不到 *http.Response。
type HTTPError struct {
	Op         string
	Status     int
	Body       []byte
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: HTTP %d (%s)", e.Op, e.Status, e.Code)
	}
	return fmt.Sprintf("%s: HTTP %d", e.Op, e.Status)
}

// newHTTPError 解析上游错误体（{code} / {error:{code,message}} / {message}）。
func newHTTPError(op string, status int, body []byte) *HTTPError {
	e := &HTTPError{Op: op, Status: status, Body: body}
	var payload map[string]any
	if err := jsonUnmarshal(body, &payload); err != nil {
		return e
	}
	if s, ok := payload["code"].(string); ok {
		e.Code = s
	}
	if s, ok := payload["message"].(string); ok {
		e.Message = s
	}
	if em, ok := payload["error"].(map[string]any); ok {
		if e.Code == "" {
			if s, ok := em["code"].(string); ok {
				e.Code = s
			}
		}
		if e.Message == "" {
			if s, ok := em["message"].(string); ok {
				e.Message = s
			}
		}
		if t, ok := em["type"].(string); ok && e.Code == "" {
			e.Code = t
		}
	}
	if s, ok := payload["error"].(string); ok && e.Code == "" {
		e.Code = s
	}
	return e
}

// Retryable 报告该错误是否值得换号重试（容量 / 限流 / 上游抖动）。
func (e *HTTPError) Retryable() bool {
	switch e.Status {
	case 401, 403, 400, 404, 413, 422:
		// 403 里只有容量与设备类错误值得重试。
		if e.Status == 403 {
			return e.Code == "device_verification_required" || e.Code == "session_busy"
		}
		return false
	}
	return e.Status == 408 || e.Status == 425 || e.Status == 429 || e.Status >= 500
}

func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}

// parseRetryAfter 解析 Retry-After（秒数或 HTTP-date），夹到 5 分钟；无法解析返回 0。
func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.Atoi(raw); err == nil {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(raw); err == nil {
		d = time.Until(t)
	} else {
		return 0
	}
	if d <= 0 {
		return 0
	}
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteString(fmt.Sprintf("%%%02X", c))
		}
	}
	return b.String()
}
