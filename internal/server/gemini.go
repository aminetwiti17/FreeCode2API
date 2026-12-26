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

// Gemini（/v1beta）协议面。
//
// 上游（freecode）只有 Anthropic Messages 一种协议，没有 gemini / antigravity
// 平台账号，也没有 /v1beta 上游：所以这里把 Gemini 请求翻译成上游协议、
// 走同一个号池（不按 platform 选号），而不是去找 platform=gemini/antigravity 的账号。

// handleGeminiModels 是 GET /v1beta/models。
func (s *Server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeGeminiErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "INVALID_ARGUMENT")
		return
	}
	s.ensureCatalog(r.Context())
	models, _ := s.catalogModels()
	list := make([]struct{ ID, Label string }, 0, len(models))
	for _, m := range models {
		list = append(list, struct{ ID, Label string }{m.ID, m.Label})
	}
	writeJSON(w, http.StatusOK, gateway.GeminiModels(list))
}

// handleGeminiModel 是 POST /v1beta/models/{model}:generateContent
// 与 :streamGenerateContent。
func (s *Server) handleGeminiModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeGeminiErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "INVALID_ARGUMENT")
		return
	}
	started := time.Now()
	rest := strings.TrimPrefix(r.URL.Path, "/v1beta/models/")
	colon := strings.LastIndex(rest, ":")
	if colon <= 0 {
		writeGeminiErr(w, http.StatusNotFound, "路径应为 /v1beta/models/<model>:generateContent", "NOT_FOUND")
		return
	}
	model := strings.TrimPrefix(strings.Trim(rest[:colon], "/"), "models/")
	action := rest[colon+1:]

	switch action {
	case "generateContent", "streamGenerateContent":
	default:
		writeGeminiErr(w, http.StatusNotFound, "不支持的方法："+action, "NOT_FOUND")
		return
	}
	requestedModel := model
	upstreamModel, err := s.resolveModel(requestedModel)
	if err != nil {
		writeGeminiErr(w, http.StatusNotFound, err.Error(), "NOT_FOUND")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		writeGeminiErr(w, http.StatusBadRequest, "请求体读取失败", "INVALID_ARGUMENT")
		return
	}
	if len(body) > maxRequestBody {
		writeGeminiErr(w, http.StatusRequestEntityTooLarge, "请求体超过 16 MiB 上限", "INVALID_ARGUMENT")
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		writeGeminiErr(w, http.StatusBadRequest, "请求体不是合法 JSON："+err.Error(), "INVALID_ARGUMENT")
		return
	}
	translated, err := gateway.GeminiToMessages(payload, upstreamModel, gateway.DefaultMaxTokens)
	if err != nil {
		writeGeminiErr(w, http.StatusBadRequest, err.Error(), "INVALID_ARGUMENT")
		return
	}
	stream := action == "streamGenerateContent"
	if stream {
		translated["stream"] = true
	}
	if _, err := json.Marshal(translated); err != nil {
		writeGeminiErr(w, http.StatusBadRequest, "请求体序列化失败", "INVALID_ARGUMENT")
		return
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
		s.logFailure(r, "/v1beta/models", requestedModel, acct, err, started, stream)
		writeGeminiUpstreamError(w, err)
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
		sw, serr := gateway.StreamGeminiFromMessages(w, flush, resp.Body, requestedModel)
		in, out := sw.Usage()
		entry := LogEntry{
			Time: started.Unix(), Path: "/v1beta:streamGenerateContent", Model: requestedModel, KeyID: apiKeyID(r),
			Account: acct.ID, ServedModel: modelFallback(conv, upstreamModel), Status: http.StatusOK,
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

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		writeGeminiErr(w, http.StatusBadGateway, "读取上游响应失败", "UNAVAILABLE")
		return
	}
	anthropic, err := gateway.MessagesFromAnthropic(raw)
	if err != nil {
		writeGeminiErr(w, http.StatusBadGateway, "上游响应无法解析："+strings.TrimSpace(string(raw)), "UNAVAILABLE")
		return
	}
	out := gateway.MessagesToGemini(anthropic, requestedModel)
	writeJSON(w, http.StatusOK, out)
	usage, _ := out["usageMetadata"].(map[string]any)
	s.record(LogEntry{
		Time: started.Unix(), Path: "/v1beta:generateContent", Model: requestedModel, KeyID: apiKeyID(r), Account: acct.ID, ServedModel: modelFallback(conv, upstreamModel),
		Status: http.StatusOK, DurationMs: time.Since(started).Milliseconds(),
		PromptTokens:     intField(usage, "promptTokenCount"),
		CompletionTokens: intField(usage, "candidatesTokenCount"),
	})
}

// writeGeminiErr 写出 Gemini 风格的错误响应（{"error":{"code","message","status"}}）。
func writeGeminiErr(w http.ResponseWriter, status int, message, googleStatus string) {
	if googleStatus == "" {
		googleStatus = geminiStatus(status)
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"code": status, "message": message, "status": googleStatus},
	})
}

func geminiStatus(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case status == http.StatusForbidden:
		return "PERMISSION_DENIED"
	case status == http.StatusNotFound:
		return "NOT_FOUND"
	case status == http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case status == http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case status >= 500:
		return "UNAVAILABLE"
	}
	return "UNKNOWN"
}

// writeGeminiUpstreamError 把上游错误映射成 Gemini 错误体。
func writeGeminiUpstreamError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	message := err.Error()
	if errors.Is(err, errBreakerOpen) {
		status = http.StatusServiceUnavailable
	} else if errors.Is(err, errAllAccountsBusy) || errors.Is(err, errAccountsCooling) {
		w.Header().Set("Retry-After", "5")
		status = http.StatusTooManyRequests
	} else if httpErr, ok := upstreamHTTPError(err); ok {
		status = httpErr.Status
		if httpErr.Message != "" {
			message = httpErr.Message
		}
	}
	writeGeminiErr(w, status, message, geminiStatus(status))
}
