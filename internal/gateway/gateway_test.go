package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChatToMessagesBasic(t *testing.T) {
	body := map[string]any{
		"model":       "free",
		"max_tokens":  float64(128),
		"temperature": 0.5,
		"stop":        "END",
		"stream":      true,
		"messages": []any{
			map[string]any{"role": "system", "content": "你是助手"},
			map[string]any{"role": "user", "content": "你好"},
			map[string]any{"role": "assistant", "content": "在的"},
			map[string]any{"role": "user", "content": "再来一句"},
		},
	}
	out, err := ChatToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if out["model"] != "free" {
		t.Fatalf("model 不对: %v", out["model"])
	}
	if out["max_tokens"] != 128 {
		t.Fatalf("max_tokens 不对: %v", out["max_tokens"])
	}
	if out["stream"] != true {
		t.Fatal("stream 未透传")
	}
	if out["temperature"] != 0.5 {
		t.Fatalf("temperature 不对: %v", out["temperature"])
	}
	stops, _ := out["stop_sequences"].([]string)
	if len(stops) != 1 || stops[0] != "END" {
		t.Fatalf("stop_sequences 不对: %v", out["stop_sequences"])
	}
	system, _ := out["system"].([]any)
	if len(system) != 1 || system[0].(map[string]any)["text"] != "你是助手" {
		t.Fatalf("system 不对: %v", out["system"])
	}
	messages, _ := out["messages"].([]map[string]any)
	if len(messages) != 3 {
		t.Fatalf("消息条数应为 3（user/assistant/user），得到 %d", len(messages))
	}
	if messages[0]["role"] != "user" || messages[1]["role"] != "assistant" {
		t.Fatalf("角色顺序不对: %v", messages)
	}
}

func TestChatToMessagesMergesConsecutiveRoles(t *testing.T) {
	body := map[string]any{
		"model": "free",
		"messages": []any{
			map[string]any{"role": "user", "content": "a"},
			map[string]any{"role": "user", "content": "b"},
		},
	}
	out, err := ChatToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	messages := out["messages"].([]map[string]any)
	if len(messages) != 1 {
		t.Fatalf("连续 user 应合并为 1 条，得到 %d", len(messages))
	}
	blocks := messages[0]["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("合并后应有 2 个文本块，得到 %d", len(blocks))
	}
}

func TestChatToMessagesToolsAndToolResult(t *testing.T) {
	body := map[string]any{
		"model": "free",
		"messages": []any{
			map[string]any{"role": "user", "content": "查天气"},
			map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{map[string]any{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "get_weather",
						"arguments": `{"city":"上海"}`,
					},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "晴 22°C"},
		},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "get_weather",
				"description": "查天气",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
			},
		}},
		"tool_choice": "required",
	}
	out, err := ChatToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	tools, _ := out["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools 数量不对: %d", len(tools))
	}
	tool := tools[0].(map[string]any)
	if tool["name"] != "get_weather" {
		t.Fatalf("tool name 不对: %v", tool["name"])
	}
	if _, ok := tool["input_schema"].(map[string]any); !ok {
		t.Fatalf("input_schema 缺失: %v", tool)
	}
	choice, _ := out["tool_choice"].(map[string]any)
	if choice["type"] != "any" {
		t.Fatalf("required 应映射成 any，得到 %v", choice)
	}
	messages := out["messages"].([]map[string]any)
	assistant := messages[1]["content"].([]any)
	if assistant[0].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("assistant 应包含 tool_use 块: %v", assistant)
	}
	if input := assistant[0].(map[string]any)["input"].(map[string]any); input["city"] != "上海" {
		t.Fatalf("tool_use input 解析不对: %v", input)
	}
	last := messages[2]["content"].([]any)[0].(map[string]any)
	if last["type"] != "tool_result" || last["tool_use_id"] != "call_1" {
		t.Fatalf("tool_result 块不对: %v", last)
	}
}

func TestChatToMessagesToolChoiceNoneDropsTools(t *testing.T) {
	body := map[string]any{
		"model":       "free",
		"tool_choice": "none",
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "f", "parameters": map[string]any{"type": "object"},
		}}},
	}
	out, err := ChatToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if _, ok := out["tools"]; ok {
		t.Fatalf("tool_choice=none 不应携带 tools: %v", out["tools"])
	}
}

func TestChatToMessagesImages(t *testing.T) {
	body := map[string]any{
		"model": "free",
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
		}}},
	}
	out, err := ChatToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	blocks := out["messages"].([]map[string]any)[0]["content"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("应有 3 个块，得到 %d", len(blocks))
	}
	img := blocks[1].(map[string]any)
	src := img["source"].(map[string]any)
	if img["type"] != "image" || src["type"] != "base64" || src["media_type"] != "image/png" || src["data"] != "AAAA" {
		t.Fatalf("base64 图片块不对: %v", img)
	}
	urlImg := blocks[2].(map[string]any)["source"].(map[string]any)
	if urlImg["type"] != "url" || urlImg["url"] != "https://example.com/a.png" {
		t.Fatalf("URL 图片块不对: %v", urlImg)
	}
}

func TestChatToMessagesEmptyMessages(t *testing.T) {
	if _, err := ChatToMessages(map[string]any{"model": "free"}, "free", 0); err == nil {
		t.Fatal("空消息应报错")
	}
}

func TestChatToMessagesDefaultMaxTokens(t *testing.T) {
	out, err := ChatToMessages(map[string]any{
		"model":    "free",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if out["max_tokens"] != DefaultMaxTokens {
		t.Fatalf("默认 max_tokens 应为 %d，得到 %v", DefaultMaxTokens, out["max_tokens"])
	}
	// max_completion_tokens 优先于 max_tokens。
	out, err = ChatToMessages(map[string]any{
		"model":                 "free",
		"max_tokens":            float64(10),
		"max_completion_tokens": float64(99),
		"messages":              []any{map[string]any{"role": "user", "content": "hi"}},
	}, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if out["max_tokens"] != 99 {
		t.Fatalf("max_completion_tokens 未生效: %v", out["max_tokens"])
	}
}

func TestMessagesToChat(t *testing.T) {
	payload := map[string]any{
		"id":          "msg_abc123",
		"type":        "message",
		"role":        "assistant",
		"stop_reason": "end_turn",
		"content": []any{
			map[string]any{"type": "text", "text": "你好"},
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": map[string]any{"city": "上海"}},
		},
		"usage": map[string]any{"input_tokens": float64(12), "output_tokens": float64(7)},
	}
	out := MessagesToChat(payload, "free")
	if out["id"] != "chatcmpl-abc123" || out["object"] != "chat.completion" || out["model"] != "free" {
		t.Fatalf("顶层字段不对: %v", out)
	}
	choices := out["choices"].([]any)
	choice := choices[0].(map[string]any)
	if choice["finish_reason"] != "stop" {
		t.Fatalf("finish_reason 不对: %v", choice["finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	if msg["content"] != "你好" {
		t.Fatalf("content 不对: %v", msg["content"])
	}
	calls := msg["tool_calls"].([]any)
	call := calls[0].(map[string]any)
	if call["id"] != "toolu_1" {
		t.Fatalf("tool call id 不对: %v", call["id"])
	}
	args := call["function"].(map[string]any)["arguments"].(string)
	if !strings.Contains(args, `"上海"`) {
		t.Fatalf("arguments 不对: %s", args)
	}
	usage := out["usage"].(map[string]any)
	if usage["prompt_tokens"] != 12 || usage["completion_tokens"] != 7 || usage["total_tokens"] != 19 {
		t.Fatalf("usage 不对: %v", usage)
	}
}

func TestMessagesToChatToolOnlyHasNullContent(t *testing.T) {
	payload := map[string]any{
		"id":          "msg_x",
		"stop_reason": "tool_use",
		"content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_2", "name": "x", "input": map[string]any{}},
		},
	}
	out := MessagesToChat(payload, "free")
	choice := out["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason 应为 tool_calls: %v", choice["finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	if msg["content"] != nil {
		t.Fatalf("只有工具调用时 content 应为 null: %v", msg["content"])
	}
}

func TestStreamChatFromMessagesText(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":11,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"1,"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" 2, 3"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")

	var out strings.Builder
	if _, err := StreamChatFromMessages(&out, nil, strings.NewReader(sse), "free", true); err != nil {
		t.Fatalf("流翻译失败: %v", err)
	}
	chunks := parseChunks(t, out.String())
	if len(chunks) < 4 {
		t.Fatalf("分块太少: %d\n%s", len(chunks), out.String())
	}
	if chunks[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["role"] != "assistant" {
		t.Fatalf("首块应以 role=assistant 开头: %v", chunks[0])
	}
	var text strings.Builder
	finish := ""
	for _, c := range chunks {
		choices, _ := c["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		ch := choices[0].(map[string]any)
		if delta, ok := ch["delta"].(map[string]any); ok {
			if s, ok := delta["content"].(string); ok {
				text.WriteString(s)
			}
		}
		if f, ok := ch["finish_reason"].(string); ok && f != "" {
			finish = f
		}
	}
	if text.String() != "1, 2, 3" {
		t.Fatalf("拼出的文本不对: %q", text.String())
	}
	if finish != "stop" {
		t.Fatalf("finish_reason 不对: %q", finish)
	}
	if !strings.HasSuffix(out.String(), "data: [DONE]\n\n") {
		t.Fatal("流未以 [DONE] 结束")
	}
	usageChunk := chunks[len(chunks)-1]
	usage, _ := usageChunk["usage"].(map[string]any)
	if usage == nil || usage["prompt_tokens"] != float64(11) || usage["completion_tokens"] != float64(5) {
		t.Fatalf("usage 分块不对: %v", usageChunk)
	}
}

func TestStreamChatFromMessagesToolCall(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_2","usage":{"input_tokens":9,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_9","name":"get_weather"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"上海\"}"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":6}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")

	var out strings.Builder
	if _, err := StreamChatFromMessages(&out, nil, strings.NewReader(sse), "free", false); err != nil {
		t.Fatalf("流翻译失败: %v", err)
	}
	chunks := parseChunks(t, out.String())
	var name, args, finish string
	id := ""
	for _, c := range chunks {
		choices, _ := c["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		ch := choices[0].(map[string]any)
		delta, _ := ch["delta"].(map[string]any)
		if calls, ok := delta["tool_calls"].([]any); ok {
			for _, rawCall := range calls {
				call := rawCall.(map[string]any)
				if v, ok := call["id"].(string); ok {
					id = v
				}
				if fn, ok := call["function"].(map[string]any); ok {
					if v, ok := fn["name"].(string); ok && v != "" {
						name = v
					}
					if v, ok := fn["arguments"].(string); ok {
						args += v
					}
				}
			}
		}
		if f, ok := ch["finish_reason"].(string); ok && f != "" {
			finish = f
		}
	}
	if id != "toolu_9" || name != "get_weather" {
		t.Fatalf("工具调用标识不对: id=%q name=%q", id, name)
	}
	if args != `{"city":"上海"}` {
		t.Fatalf("工具参数拼接不对: %q", args)
	}
	if finish != "tool_calls" {
		t.Fatalf("finish_reason 应为 tool_calls: %q", finish)
	}
}

func TestStopReasonToFinish(t *testing.T) {
	cases := map[string]string{
		"end_turn":      "stop",
		"max_tokens":    "length",
		"tool_use":      "tool_calls",
		"stop_sequence": "stop",
		"refusal":       "content_filter",
		"":              "stop",
	}
	for in, want := range cases {
		if got := StopReasonToFinish(in); got != want {
			t.Errorf("StopReasonToFinish(%q) = %q, want %q", in, got, want)
		}
	}
}

func parseChunks(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("分块不是合法 JSON: %q", data)
		}
		out = append(out, chunk)
	}
	return out
}
