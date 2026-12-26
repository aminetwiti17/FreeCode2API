package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/gateway"
	"freecode2api/internal/store"
)

// maxRequestBody 是客户端请求体上限（与桌面端 relay 一致，16 MiB）。
const maxRequestBody = 16 << 20

// handleAnthropicMessages 是 POST /v1/messages：Anthropic 协议直通上游。
func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	started := time.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "请求体读取失败", "invalid_request_error")
		return
	}
	if len(body) > maxRequestBody {
		writeAnthropicErr(w, http.StatusRequestEntityTooLarge, "请求体超过 16 MiB 上限", "invalid_request_error")
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "请求体不是合法 JSON："+err.Error(), "invalid_request_error")
		return
	}
	requestedModel := gatewayModel(payload)
	upstreamModel, err := s.resolveModel(requestedModel)
	if err != nil {
		writeAnthropicErr(w, http.StatusNotFound, err.Error(), "not_found_error")
		return
	}
	payload["model"] = upstreamModel
	stream, _ := payload["stream"].(bool)
	conv := s.conversationFor(r, payload, requestedModel)

	resp, acct, err := s.upstreamCall(r.Context(), conv, upstreamModel, func(a *store.Account, model string) (*http.Response, error) {
		payload["model"] = model
		body, merr := json.Marshal(payload)
		if merr != nil {
			return nil, merr
		}
		return s.Client.OpenMessages(r.Context(), a.Credential(), body, freecode.Conversation{ID: conv.ID, CreatedAt: conv.CreatedAt})
	})
	if err != nil {
		writeFallbackFailedHeaders(w, conv)
		s.logFailure(r, "/v1/messages", requestedModel, acct, err, started, stream)
		writeUpstreamError(w, err, true)
		return
	}
	writeModelHeaders(w, conv, upstreamModel)
	defer resp.Body.Close()

	writeUpstreamHeaders(w, resp)
	if stream {
		in, out, serr := copyStream(w, resp.Body)
		entry := LogEntry{
			Time: started.Unix(), Path: "/v1/messages", Model: requestedModel, KeyID: apiKeyID(r),
			Account: acct.ID, ServedModel: modelFallback(conv, upstreamModel), Status: resp.StatusCode,
			DurationMs: time.Since(started).Milliseconds(), Stream: true,
			PromptTokens: in, CompletionTokens: out,
		}
		if canceledError(serr) {
			entry.Status = statusClientClosedRequest
		} else if serr != nil {
			entry.Error = serr.Error()
		}
		s.record(entry)
		return
	}
	{
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if rerr != nil {
			logServerError("读取上游响应失败: " + rerr.Error())
			writeAnthropicErr(w, http.StatusBadGateway, "读取上游响应失败", "api_error")
			return
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		if usage := usageFromAnthropicJSON(raw); usage != nil {
			s.record(LogEntry{
				Time: started.Unix(), Path: "/v1/messages", Model: requestedModel, KeyID: apiKeyID(r), Account: acct.ID, ServedModel: modelFallback(conv, upstreamModel),
				Status: resp.StatusCode, DurationMs: time.Since(started).Milliseconds(), Stream: false,
				PromptTokens: usage["prompt_tokens"], CompletionTokens: usage["completion_tokens"],
			})
			return
		}
	}
	s.record(LogEntry{
		Time: started.Unix(), Path: "/v1/messages", Model: requestedModel, KeyID: apiKeyID(r),
		Account: acct.ID, ServedModel: modelFallback(conv, upstreamModel), Status: resp.StatusCode,
		DurationMs: time.Since(started).Milliseconds(), Stream: stream,
	})
}

func gatewayModel(payload map[string]any) string {
	if v, ok := payload["model"].(string); ok {
		return v
	}
	return ""
}

func writeUpstreamHeaders(w http.ResponseWriter, resp *http.Response) {
	if ct := resp.Header.Get("content-type"); ct != "" {
		w.Header().Set("content-type", ct)
	}
	for _, key := range []string{"x-freecode-request-id", "x-freecode-model-tier", "x-freecode-trace-id"} {
		if v := resp.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
}

// copyStream 把上游 SSE 原样转发并逐块 flush，同时嗅探本次流的 usage。
func copyStream(w http.ResponseWriter, r io.Reader) (in, out int, err error) {
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		w.Header().Set("cache-control", "no-cache")
		w.Header().Set("x-accel-buffering", "no")
	}
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	sniffer := &usageSniffer{}
	kw := gateway.NewKeepaliveWriter(w, func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	})
	defer kw.Close()
	buf := make([]byte, 32*1024)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			sniffer.Write(buf[:n])
			if _, werr := kw.Write(buf[:n]); werr != nil {
				return sniffer.in, sniffer.out, nil
			}
			kw.Flush()
		}
		if rerr != nil {
			if rerr == io.EOF {
				return sniffer.in, sniffer.out, nil
			}
			return sniffer.in, sniffer.out, rerr
		}
	}
}

// usageFromAnthropicJSON 从 Anthropic 响应体里取 usage（OpenAI 计数字段名）。
func usageFromAnthropicJSON(raw []byte) map[string]int {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	usage, ok := payload["usage"].(map[string]any)
	if !ok {
		return nil
	}
	num := func(key string) int {
		if v, ok := usage[key].(float64); ok {
			return int(v)
		}
		return 0
	}
	in := num("input_tokens") + num("cache_read_input_tokens") + num("cache_creation_input_tokens")
	out := num("output_tokens")
	return map[string]int{"prompt_tokens": in, "completion_tokens": out}
}

// writeUpstreamError 把上游错误映射成对应协议的错误响应。
//
// anthropic=true 时写 Anthropic 错误体，否则写 OpenAI 错误体。
func writeUpstreamError(w http.ResponseWriter, err error, anthropic bool) {
	status := http.StatusBadGateway
	message := err.Error()
	code := "upstream_error"
	if errors.Is(err, errBreakerOpen) {
		status = http.StatusServiceUnavailable
		code = "upstream_unavailable"
	} else if errors.Is(err, errAllAccountsBusy) || errors.Is(err, errAccountsCooling) {
		w.Header().Set("Retry-After", "5")
		status = http.StatusTooManyRequests
		code = "rate_limited"
	} else {
		var httpErr *freecode.HTTPError
		if errors.As(err, &httpErr) {
			status = httpErr.Status
			code = httpErr.Code
			if httpErr.Message != "" {
				message = httpErr.Message
			} else if len(httpErr.Body) > 0 && len(httpErr.Body) < 2048 {
				message = strings.TrimSpace(string(httpErr.Body))
			}
			// 上游本身就是 Anthropic 协议：错误体已经是 Anthropic 形状时原样回传。
			if anthropic {
				var payload map[string]any
				if json.Unmarshal(httpErr.Body, &payload) == nil && payload["type"] == "error" {
					writeJSON(w, status, payload)
					return
				}
			}
		}
	}
	if anthropic {
		writeAnthropicErr(w, status, message, anthropicErrType(status))
		return
	}
	writeOpenAIErr(w, status, message, code)
}

func (s *Server) logFailure(r *http.Request, path, model string, acct *store.Account, err error, started time.Time, stream bool) {
	entry := LogEntry{
		Time: started.Unix(), Path: path, Model: model, KeyID: apiKeyID(r), Stream: stream,
		Status: http.StatusBadGateway, DurationMs: time.Since(started).Milliseconds(), Error: err.Error(),
	}
	if acct != nil {
		entry.Account = acct.ID
	}
	if canceledError(err) {
		// 下游客户端自己断开：不是上游故障，不记 error、不刷日志。
		entry.Status = statusClientClosedRequest
		entry.Error = ""
		s.record(entry)
		return
	}
	if errors.Is(err, errAllAccountsBusy) || errors.Is(err, errAccountsCooling) {
		entry.Status = http.StatusTooManyRequests
		s.record(entry)
		return
	}
	var httpErr *freecode.HTTPError
	if errors.As(err, &httpErr) {
		entry.Status = httpErr.Status
		if httpErr.Code == "client_update_required" {
			s.clientOutdated.Store(true)
		}
	}
	s.record(entry)
	logServerError(path + " 请求失败: " + err.Error())
}

// handleCountTokens 是 POST /v1/messages/count_tokens。
// 上游没有 count 接口：本地按字符粗估（Claude Code 的 /compact 等需要这个数）。
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "请求体读取失败", "invalid_request_error")
		return
	}
	if len(body) > maxRequestBody {
		writeAnthropicErr(w, http.StatusRequestEntityTooLarge, "请求体超过 16 MiB 上限", "invalid_request_error")
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "请求体不是合法 JSON："+err.Error(), "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": gateway.EstimateTokens(payload)})
}
