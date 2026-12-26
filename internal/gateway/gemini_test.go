package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGeminiToMessagesBasic(t *testing.T) {
	body := map[string]any{
		"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": "你是助手"}}},
		"generationConfig": map[string]any{
			"maxOutputTokens": float64(256),
			"temperature":     0.4,
			"topP":            0.9,
			"stopSequences":   []any{"END"},
		},
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "你好"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "在的"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "再来"}}},
		},
	}
	out, err := GeminiToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	if out["model"] != "free" || out["max_tokens"] != 256 || out["temperature"] != 0.4 || out["top_p"] != 0.9 {
		t.Fatalf("顶层字段不对: %v", out)
	}
	if stops, _ := out["stop_sequences"].([]string); len(stops) != 1 || stops[0] != "END" {
		t.Fatalf("stop_sequences 不对: %v", out["stop_sequences"])
	}
	system := out["system"].([]any)
	if len(system) != 1 || system[0].(map[string]any)["text"] != "你是助手" {
		t.Fatalf("system 不对: %v", out["system"])
	}
	messages := out["messages"].([]map[string]any)
	if len(messages) != 3 {
		t.Fatalf("消息条数不对: %d", len(messages))
	}
	// Gemini 的 role=model 映射成 Anthropic 的 assistant。
	if messages[1]["role"] != "assistant" {
		t.Fatalf("model 角色应映射为 assistant: %v", messages[1]["role"])
	}
	if messages[0]["role"] != "user" {
		t.Fatalf("user 角色不对: %v", messages[0]["role"])
	}
}

func TestGeminiToMessagesToolsAndCalls(t *testing.T) {
	body := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "查天气"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{
				"functionCall": map[string]any{"name": "get_weather", "args": map[string]any{"city": "上海"}},
			}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{
				"functionResponse": map[string]any{"name": "get_weather", "response": map[string]any{"temp": 22}},
			}}},
		},
		"tools": []any{map[string]any{"functionDeclarations": []any{map[string]any{
			"name":        "get_weather",
			"description": "查天气",
			"parameters":  map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
		}}}},
		"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY", "allowedFunctionNames": []any{"get_weather"}}},
	}
	out, err := GeminiToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	tools := out["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "get_weather" {
		t.Fatalf("tools 不对: %v", tools)
	}
	if _, ok := tools[0].(map[string]any)["input_schema"].(map[string]any); !ok {
		t.Fatalf("input_schema 缺失: %v", tools[0])
	}
	choice := out["tool_choice"].(map[string]any)
	if choice["type"] != "tool" || choice["name"] != "get_weather" {
		t.Fatalf("tool_choice 不对: %v", choice)
	}
	messages := out["messages"].([]map[string]any)
	assistant := messages[1]["content"].([]any)[0].(map[string]any)
	if assistant["type"] != "tool_use" || assistant["name"] != "get_weather" {
		t.Fatalf("functionCall 应映射成 tool_use: %v", assistant)
	}
	if input := assistant["input"].(map[string]any); input["city"] != "上海" {
		t.Fatalf("tool_use input 不对: %v", input)
	}
	result := messages[2]["content"].([]any)[0].(map[string]any)
	if result["type"] != "tool_result" || result["tool_use_id"] != assistant["id"] {
		t.Fatalf("functionResponse 应映射成 tool_result 且复用 tool_use id: %v", result)
	}
	if !strings.Contains(result["content"].(string), "22") {
		t.Fatalf("tool_result 内容不对: %v", result["content"])
	}
}

func TestGeminiToMessagesInlineImageAndErrors(t *testing.T) {
	body := map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": "看图"},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "AAAA"}},
			map[string]any{"fileData": map[string]any{"fileUri": "https://example.com/a.png"}},
		}}},
	}
	out, err := GeminiToMessages(body, "free", 0)
	if err != nil {
		t.Fatalf("翻译失败: %v", err)
	}
	blocks := out["messages"].([]map[string]any)[0]["content"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("应有 3 个块，得到 %d", len(blocks))
	}
	img := blocks[1].(map[string]any)["source"].(map[string]any)
	if img["type"] != "base64" || img["media_type"] != "image/png" || img["data"] != "AAAA" {
		t.Fatalf("inlineData 图片块不对: %v", img)
	}
	urlImg := blocks[2].(map[string]any)["source"].(map[string]any)
	if urlImg["type"] != "url" || urlImg["url"] != "https://example.com/a.png" {
		t.Fatalf("fileData 图片块不对: %v", urlImg)
	}
	if _, err := GeminiToMessages(map[string]any{}, "free", 0); err == nil {
		t.Fatal("contents 为空应报错")
	}
	// 默认 max_tokens 生效。
	out2, err := GeminiToMessages(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
	}, "free", 0)
	if err != nil || out2["max_tokens"] != DefaultMaxTokens {
		t.Fatalf("默认 max_tokens 不对: %v %v", out2["max_tokens"], err)
	}
}

func TestMessagesToGemini(t *testing.T) {
	payload := map[string]any{
		"id":          "msg_1",
		"stop_reason": "end_turn",
		"content": []any{
			map[string]any{"type": "text", "text": "你好"},
		},
		"usage": map[string]any{"input_tokens": float64(12), "output_tokens": float64(5)},
	}
	out := MessagesToGemini(payload, "free")
	candidates := out["candidates"].([]any)
	cand := candidates[0].(map[string]any)
	if cand["finishReason"] != "STOP" {
		t.Fatalf("finishReason 不对: %v", cand["finishReason"])
	}
	parts := cand["content"].(map[string]any)["parts"].([]any)
	if len(parts) != 1 || parts[0].(map[string]any)["text"] != "你好" {
		t.Fatalf("parts 不对: %v", parts)
	}
	usage := out["usageMetadata"].(map[string]any)
	if usage["promptTokenCount"] != 12 || usage["candidatesTokenCount"] != 5 || usage["totalTokenCount"] != 17 {
		t.Fatalf("usageMetadata 不对: %v", usage)
	}
	if out["modelVersion"] != "free" {
		t.Fatalf("modelVersion 不对: %v", out["modelVersion"])
	}

	// 工具调用 → functionCall part；max_tokens → MAX_TOKENS。
	toolOut := MessagesToGemini(map[string]any{
		"stop_reason": "tool_use",
		"content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": map[string]any{"city": "上海"}},
		},
	}, "free")
	tc := toolOut["candidates"].([]any)[0].(map[string]any)
	if tc["finishReason"] != "STOP" {
		t.Fatalf("tool_use 的 finishReason 应为 STOP: %v", tc["finishReason"])
	}
	call := tc["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionCall"].(map[string]any)
	if call["name"] != "get_weather" || call["args"].(map[string]any)["city"] != "上海" {
		t.Fatalf("functionCall 不对: %v", call)
	}
	if GeminiFinishReason("max_tokens") != "MAX_TOKENS" || GeminiFinishReason("refusal") != "SAFETY" {
		t.Fatal("finishReason 映射不对")
	}
}

func TestStreamGeminiFromMessages(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":9,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")

	var out strings.Builder
	if _, err := StreamGeminiFromMessages(&out, nil, strings.NewReader(sse), "free"); err != nil {
		t.Fatalf("流翻译失败: %v", err)
	}
	var text strings.Builder
	finish := ""
	var usage map[string]any
	for _, line := range strings.Split(out.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk); err != nil {
			t.Fatalf("分块不是合法 JSON: %q", line)
		}
		for _, rawCand := range GetSlice(chunk, "candidates") {
			cand := rawCand.(map[string]any)
			content := GetMap(cand, "content")
			for _, rawPart := range GetSlice(content, "parts") {
				if s, ok := rawPart.(map[string]any)["text"].(string); ok {
					text.WriteString(s)
				}
			}
			if f, ok := cand["finishReason"].(string); ok && f != "" {
				finish = f
			}
		}
		if u := GetMap(chunk, "usageMetadata"); u != nil {
			usage = u
		}
	}
	if text.String() != "Hello" {
		t.Fatalf("拼出的文本不对: %q", text.String())
	}
	if finish != "STOP" {
		t.Fatalf("finishReason 不对: %q", finish)
	}
	if usage == nil || usage["promptTokenCount"] != float64(9) || usage["candidatesTokenCount"] != float64(4) {
		t.Fatalf("usageMetadata 不对: %v", usage)
	}
}
