package gateway

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ChatToMessages 把 OpenAI Chat Completions 请求体翻译成 Anthropic Messages 请求体。
//
// upstreamModel 是上游接受的模型 ID（已剥离 freecode/ 前缀）。
func ChatToMessages(body map[string]any, upstreamModel string, defaultMaxTokens int) (map[string]any, error) {
	if upstreamModel == "" {
		upstreamModel = GetString(body, "model")
	}
	if defaultMaxTokens <= 0 {
		defaultMaxTokens = DefaultMaxTokens
	}
	out := map[string]any{"model": upstreamModel}

	maxTokens := defaultMaxTokens
	if v, ok := GetFloat(body, "max_completion_tokens"); ok && v > 0 {
		maxTokens = int(v)
	} else if v, ok := GetFloat(body, "max_tokens"); ok && v > 0 {
		maxTokens = int(v)
	}
	out["max_tokens"] = maxTokens

	if v, ok := GetFloat(body, "temperature"); ok {
		out["temperature"] = v
	}
	if v, ok := GetFloat(body, "top_p"); ok {
		out["top_p"] = v
	}
	if stops := stopSequences(body["stop"]); len(stops) > 0 {
		out["stop_sequences"] = stops
	}
	if stream, ok := body["stream"].(bool); ok && stream {
		out["stream"] = true
	}
	// thinking / reasoning_effort → Anthropic thinking 块。
	// Claude Code 之类会给 thinking:{type:enabled,budget_tokens}；OpenAI 侧只给 reasoning_effort。
	if mapped := anthropicThinking(body); mapped != nil {
		// Anthropic 要求 budget_tokens < max_tokens，不够就把 max_tokens 抬上去。
		if budget, ok := mapped["budget_tokens"].(int); ok && maxTokens <= budget {
			maxTokens = budget + 1024
			out["max_tokens"] = maxTokens
		}
		out["thinking"] = mapped
	}

	var systemBlocks []any
	var messages []map[string]any
	appendBlocks := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(messages); n > 0 && messages[n-1]["role"] == role {
			prev, _ := messages[n-1]["content"].([]any)
			messages[n-1]["content"] = append(prev, blocks...)
			return
		}
		messages = append(messages, map[string]any{"role": role, "content": blocks})
	}

	for _, rawMsg := range GetSlice(body, "messages") {
		msg, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		role := GetString(msg, "role")
		switch role {
		case "system", "developer":
			systemBlocks = append(systemBlocks, textBlocks(msg["content"])...)
		case "user":
			appendBlocks("user", userBlocks(msg["content"]))
		case "assistant":
			blocks := textBlocks(msg["content"])
			for _, rawCall := range GetSlice(msg, "tool_calls") {
				call, ok := rawCall.(map[string]any)
				if !ok {
					continue
				}
				fn := GetMap(call, "function")
				id := GetString(call, "id")
				if id == "" {
					id = "toolu_" + randomToken(12)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  GetString(fn, "name"),
					"input": parseArguments(GetString(fn, "arguments")),
				})
			}
			appendBlocks("assistant", blocks)
		case "tool":
			result, err := jsonString(msg["content"])
			if err != nil {
				return nil, fmt.Errorf("tool 消息内容无法序列化: %w", err)
			}
			appendBlocks("user", []any{map[string]any{
				"type":        "tool_result",
				"tool_use_id": GetString(msg, "tool_call_id"),
				"content":     result,
			}})
		default:
			return nil, fmt.Errorf("不支持的消息角色: %s", role)
		}
	}

	if len(systemBlocks) > 0 {
		out["system"] = systemBlocks
	}
	if len(messages) == 0 {
		return nil, errors.New("消息内容为空")
	}
	out["messages"] = messages

	// tool_choice=none 时 Anthropic 没有对应值，直接不带上 tools。
	if choice := body["tool_choice"]; choice != "none" {
		if tools := anthropicTools(body); len(tools) > 0 {
			out["tools"] = tools
			if mapped := anthropicToolChoice(choice); mapped != nil {
				out["tool_choice"] = mapped
			}
		} else if isToolChoiceRequired(choice) {
			return nil, errors.New("tool_choice 要求调用工具，但请求里没有 tools")
		}
	}
	return out, nil
}

func stopSequences(raw any) []string {
	switch v := raw.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// textBlocks 把 OpenAI 的 content（字符串或分段数组）转成 Anthropic 文本块。
func textBlocks(raw any) []any {
	switch v := raw.(type) {
	case string:
		if v == "" {
			return nil
		}
		return []any{map[string]any{"type": "text", "text": v}}
	case []any:
		out := make([]any, 0, len(v))
		for _, part := range v {
			m, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if t := GetString(m, "type"); t == "text" || t == "input_text" || t == "" {
				if text := GetString(m, "text"); text != "" {
					block := map[string]any{"type": "text", "text": text}
					if cc := m["cache_control"]; cc != nil {
						block["cache_control"] = cc // 透传：上游支持 prompt cache 断点
					}
					out = append(out, block)
				}
			}
		}
		return out
	}
	return nil
}

// userBlocks 处理 user 消息：文本 + 图片。
func userBlocks(raw any) []any {
	parts, ok := raw.([]any)
	if !ok {
		return textBlocks(raw)
	}
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		m, ok := part.(map[string]any)
		if !ok {
			continue
		}
		switch GetString(m, "type") {
		case "text", "input_text", "":
			if text := GetString(m, "text"); text != "" {
				block := map[string]any{"type": "text", "text": text}
				if cc := m["cache_control"]; cc != nil {
					block["cache_control"] = cc
				}
				out = append(out, block)
			}
		case "image_url":
			url := GetString(m, "image_url")
			if img := GetMap(m, "image_url"); img != nil {
				url = GetString(img, "url")
			}
			if block := imageBlock(url); block != nil {
				out = append(out, block)
			}
		}
	}
	return out
}

func imageBlock(url string) map[string]any {
	if url == "" {
		return nil
	}
	if strings.HasPrefix(url, "data:") {
		// data:<media_type>;base64,<data>
		meta := strings.TrimPrefix(url, "data:")
		semi := strings.Index(meta, ";base64,")
		if semi < 0 {
			return nil
		}
		mediaType := meta[:semi]
		data := meta[semi+len(";base64,"):]
		return map[string]any{
			"type":   "image",
			"source": map[string]any{"type": "base64", "media_type": mediaType, "data": data},
		}
	}
	return map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": url}}
}

func anthropicTools(body map[string]any) []any {
	out := make([]any, 0, len(GetSlice(body, "tools")))
	for _, rawTool := range GetSlice(body, "tools") {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		if t := GetString(tool, "type"); t != "" && t != "function" && t != "custom" {
			continue
		}
		fn := GetMap(tool, "function")
		if fn == nil {
			fn = tool
		}
		name := GetString(fn, "name")
		if name == "" {
			continue
		}
		entry := map[string]any{"name": name}
		if desc := GetString(fn, "description"); desc != "" {
			entry["description"] = desc
		}
		if params := GetMap(fn, "parameters"); params != nil {
			entry["input_schema"] = params
		} else if paramsRaw := fn["parameters"]; paramsRaw != nil {
			entry["input_schema"] = paramsRaw
		} else {
			entry["input_schema"] = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, entry)
	}
	return out
}

// anthropicToolChoice 把 OpenAI 的 tool_choice 映射成 Anthropic 的 tool_choice。
func anthropicToolChoice(raw any) map[string]any {
	switch v := raw.(type) {
	case string:
		switch v {
		case "auto":
			return map[string]any{"type": "auto"}
		case "required", "any":
			return map[string]any{"type": "any"}
		case "none":
			// Anthropic 没有 none：这里把 tools 全部去掉（见调用方处理）。
			return nil
		}
	case map[string]any:
		if GetString(v, "type") == "function" {
			name := GetString(GetMap(v, "function"), "name")
			if name == "" {
				name = GetString(v, "name")
			}
			if name != "" {
				return map[string]any{"type": "tool", "name": name}
			}
		}
	}
	return nil
}

func isToolChoiceRequired(raw any) bool {
	switch v := raw.(type) {
	case string:
		return v == "required" || v == "any"
	case map[string]any:
		if GetString(v, "type") == "function" {
			name := GetString(GetMap(v, "function"), "name")
			return name != ""
		}
	}
	return false
}

// parseArguments 把 OpenAI 的 JSON 字符串参数变成 Anthropic 的 input 对象。
func parseArguments(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// jsonString 把任意内容序列化成字符串（tool_result 的 content）。
func jsonString(raw any) (string, error) {
	switch v := raw.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func randomToken(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand 不可用时退回时间戳，仅用于占位 ID（toolu_ / call_）。
		seed := time.Now().UnixNano()
		for i := range raw {
			seed = seed*6364136223846793005 + 1442695040888963407
			raw[i] = byte(seed >> 33)
		}
	}
	for i, c := range raw {
		raw[i] = alphabet[int(c)%len(alphabet)]
	}
	return string(raw)
}

// anthropicThinking 把客户端的 thinking / reasoning_effort 映射成 Anthropic thinking 配置。
//
//   - 客户端直接给 thinking:{budget_tokens} 或 Anthropic 形状 → 原样用；
//   - OpenAI 的 reasoning_effort: minimal|low|medium|high|xhigh → 预算 1024/2048/4096/8192/16384；
//   - 预算必须小于 max_tokens（Anthropic 要求），超了就把 max_tokens 抬上去。
func anthropicThinking(body map[string]any) map[string]any {
	if raw, ok := body["thinking"].(map[string]any); ok && raw != nil {
		if t := GetString(raw, "type"); t == "enabled" || t == "disabled" {
			if t == "disabled" {
				return nil
			}
			if budget, ok := GetFloat(raw, "budget_tokens"); ok && budget > 0 {
				return map[string]any{"type": "enabled", "budget_tokens": int(budget)}
			}
			return map[string]any{"type": "enabled", "budget_tokens": 4096}
		}
	}
	effort := strings.ToLower(strings.TrimSpace(GetString(body, "reasoning_effort")))
	if effort == "" {
		return nil
	}
	if effort == "none" {
		return nil
	}
	budgets := map[string]int{
		"minimal": 1024, "low": 2048, "medium": 4096, "high": 8192, "xhigh": 16384,
	}
	budget, ok := budgets[effort]
	if !ok {
		return nil
	}
	return map[string]any{"type": "enabled", "budget_tokens": budget}
}
