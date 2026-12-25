package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// MessagesToChat 把上游的 Anthropic message 响应翻译成 OpenAI chat.completion。
//
// model 是回显给客户端的模型名（请求里写什么就回什么）。
func MessagesToChat(payload map[string]any, model string) map[string]any {
	content := GetSlice(payload, "content")
	text := ContentText(content)

	var toolCalls []any
	for _, item := range content {
		block, ok := item.(map[string]any)
		if !ok || GetString(block, "type") != "tool_use" {
			continue
		}
		args, err := json.Marshal(block["input"])
		if err != nil || block["input"] == nil {
			args = []byte("{}")
		}
		id := GetString(block, "id")
		if id == "" {
			id = "call_" + randomToken(12)
		}
		toolCalls = append(toolCalls, map[string]any{
			"id":   id,
			"type": "function",
			"function": map[string]any{
				"name":      GetString(block, "name"),
				"arguments": string(args),
			},
		})
	}

	message := map[string]any{"role": "assistant", "content": text}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
		if text == "" {
			message["content"] = nil
		}
	}
	usage := map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	if raw := GetMap(payload, "usage"); raw != nil {
		usage = UsageFromAnthropic(raw)
	}
	id := GetString(payload, "id")
	if id == "" {
		id = "msg_" + randomToken(16)
	}
	return map[string]any{
		"id":      "chatcmpl-" + strings.TrimPrefix(id, "msg_"),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": StopReasonToFinish(GetString(payload, "stop_reason")),
		}},
		"usage": usage,
	}
}

// ErrorPayload 构造 OpenAI 风格的错误响应体。
func ErrorPayload(message, errType, code string) map[string]any {
	return map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
		},
	}
}

// AnthropicErrorPayload 构造 Anthropic 风格的错误响应体。
func AnthropicErrorPayload(message, errType string) map[string]any {
	if errType == "" {
		errType = "api_error"
	}
	return map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": message},
	}
}

// sseEvent 是一个解析出来的 SSE 事件。
type sseEvent struct {
	Event string
	Data  string
}

// sseReader 按行解析 SSE（event: / data: / 空行分隔）。
type sseReader struct {
	lines func() (string, error)
}

func newSSEReader(readLine func() (string, error)) *sseReader {
	return &sseReader{lines: readLine}
}

// next 读取下一个完整事件；流结束时返回 nil。
func (s *sseReader) next() (*sseEvent, error) {
	var ev sseEvent
	hasData := false
	for {
		line, err := s.lines()
		if err != nil {
			if hasData || ev.Event != "" {
				return &ev, nil
			}
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if hasData || ev.Event != "" {
				return &ev, nil
			}
		case strings.HasPrefix(line, "event:"):
			ev.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if hasData {
				ev.Data += "\n" + data
			} else {
				ev.Data = data
				hasData = true
			}
		}
	}
}

// parseEventData 解析 data JSON。
func parseEventData(ev *sseEvent) (map[string]any, error) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
		return nil, fmt.Errorf("SSE 事件解析失败: %w", err)
	}
	return payload, nil
}
