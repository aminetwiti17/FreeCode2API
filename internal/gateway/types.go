// Package gateway 负责 OpenAI Chat Completions 与上游 Anthropic Messages
// 之间的协议翻译（请求 / 响应 / SSE 流）。
//
// 上游本身就是 Anthropic 协议（/api/workspace/inference/v1/messages），
// 所以 /v1/messages 是直通，只有 /v1/chat/completions 需要翻译。
package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
)

// 默认 max_tokens（上游 funded 模型上限 32768；Anthropic 协议要求必填）。
const DefaultMaxTokens = 8192

// GetString 读取字符串字段。
func GetString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// GetFloat 读取数值字段。
func GetFloat(m map[string]any, key string) (float64, bool) {
	if v, ok := m[key].(float64); ok {
		return v, true
	}
	return 0, false
}

// GetMap 读取子对象。
func GetMap(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

// GetSlice 读取数组。
func GetSlice(m map[string]any, key string) []any {
	if v, ok := m[key].([]any); ok {
		return v
	}
	return nil
}

// StopReasonToFinish 把 Anthropic 的 stop_reason 映射成 OpenAI 的 finish_reason。
func StopReasonToFinish(reason string) string {
	switch reason {
	case "end_turn", "stop_sequence", "pause_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	}
	if reason == "" {
		return "stop"
	}
	return "stop"
}

// ContentText 提取 Anthropic 响应里 content 的纯文本。
func ContentText(content []any) string {
	var sb strings.Builder
	for _, item := range content {
		block, ok := item.(map[string]any)
		if !ok || GetString(block, "type") != "text" {
			continue
		}
		sb.WriteString(GetString(block, "text"))
	}
	return sb.String()
}

// UsageFromAnthropic 把 Anthropic 的 usage 转成 OpenAI 的 usage。
func UsageFromAnthropic(usage map[string]any) map[string]any {
	in, _ := GetFloat(usage, "input_tokens")
	out, _ := GetFloat(usage, "output_tokens")
	cacheRead, _ := GetFloat(usage, "cache_read_input_tokens")
	cacheWrite, _ := GetFloat(usage, "cache_creation_input_tokens")
	prompt := in + cacheRead + cacheWrite
	return map[string]any{
		"prompt_tokens":     int(prompt),
		"completion_tokens": int(out),
		"total_tokens":      int(prompt + out),
	}
}

// messagesFromAnthropic 解析上游非流式响应体。
func MessagesFromAnthropic(raw []byte) (map[string]any, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("上游响应解析失败: %w", err)
	}
	return payload, nil
}
