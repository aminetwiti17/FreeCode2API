package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/gateway"
	"freecode2api/internal/store"
)

// handleChatCompletions 是 POST /v1/chat/completions：
// 把 OpenAI 请求翻译成上游 Anthropic Messages，再把响应/流翻译回来。
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	started := time.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		writeOpenAIErr(w, http.StatusBadRequest, "请求体读取失败", "invalid_request_error")
		return
	}
	if len(body) > maxRequestBody {
		writeOpenAIErr(w, http.StatusRequestEntityTooLarge, "请求体超过 16 MiB 上限", "invalid_request_error")
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		writeOpenAIErr(w, http.StatusBadRequest, "请求体不是合法 JSON："+err.Error(), "invalid_request_error")
		return
	}
	requestedModel := gatewayModel(payload)
	upstreamModel, err := s.resolveModel(requestedModel)
	if err != nil {
		writeOpenAIErr(w, http.StatusNotFound, err.Error(), "model_not_found")
		return
	}
	translated, err := gateway.ChatToMessages(payload, upstreamModel, gateway.DefaultMaxTokens)
	if err != nil {
		writeOpenAIErr(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	if _, err := json.Marshal(translated); err != nil {
		writeOpenAIErr(w, http.StatusBadRequest, "请求体序列化失败", "invalid_request_error")
		return
	}
	stream, _ := payload["stream"].(bool)
	includeUsage := false
	if opts, ok := payload["stream_options"].(map[string]any); ok {
		if v, ok := opts["include_usage"].(bool); ok {
			includeUsage = v
		}
	}
	conv := s.conversationFor(r, payload, requestedModel)

	resp, acct, err := s.upstreamCall(r.Context(), conv, upstreamModel, func(a *store.Account, model string) (*http.Response, error) {
		translated["model"] = model
		body, merr := json.Marshal(translated)
		if merr != nil {
			return nil, merr
		}
		return s.Client.OpenMessages(r.Context(), a.Credential(), body, freecode.Conversation{ID: conv.ID, CreatedAt: conv.CreatedAt})
	})
	if err != nil {
		writeFallbackFailedHeaders(w, conv)
		s.logFailure(r, "/v1/chat/completions", requestedModel, acct, err, started, stream)
		writeUpstreamError(w, err, false)
		return
	}
	writeModelHeaders(w, conv, upstreamModel)
	defer resp.Body.Close()

	if stream {
		w.Header().Set("content-type", "text/event-stream; charset=utf-8")
		w.Header().Set("cache-control", "no-cache")
		w.Header().Set("x-accel-buffering", "no")
		flusher, _ := w.(http.Flusher)
		flush := func() {
			if flusher != nil {
				flusher.Flush()
			}
		}
		w.WriteHeader(http.StatusOK)
		flush()
		sw, serr := gateway.StreamChatFromMessages(w, flush, resp.Body, requestedModel, includeUsage)
		in, out := sw.Usage()
		entry := LogEntry{
			Time: started.Unix(), Path: "/v1/chat/completions", Model: requestedModel, KeyID: apiKeyID(r), Account: acct.ID, ServedModel: modelFallback(conv, upstreamModel),
			Status: http.StatusOK, DurationMs: time.Since(started).Milliseconds(), Stream: true,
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

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		writeOpenAIErr(w, http.StatusBadGateway, "读取上游响应失败", "upstream_error")
		return
	}
	anthropic, err := gateway.MessagesFromAnthropic(raw)
	if err != nil {
		// 上游返回 200 但不是 JSON（例如纯文本错误），原样包装成错误。
		writeOpenAIErr(w, http.StatusBadGateway, "上游响应无法解析："+strings.TrimSpace(string(raw)), "upstream_error")
		return
	}
	out := gateway.MessagesToChat(anthropic, requestedModel)
	writeJSON(w, http.StatusOK, out)
	usage, _ := out["usage"].(map[string]any)
	s.record(LogEntry{
		Time: started.Unix(), Path: "/v1/chat/completions", Model: requestedModel, KeyID: apiKeyID(r), Account: acct.ID, ServedModel: modelFallback(conv, upstreamModel),
		Status: http.StatusOK, DurationMs: time.Since(started).Milliseconds(),
		PromptTokens:     intField(usage, "prompt_tokens"),
		CompletionTokens: intField(usage, "completion_tokens"),
	})
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	if v, ok := m[key].(int); ok {
		return v
	}
	return 0
}
