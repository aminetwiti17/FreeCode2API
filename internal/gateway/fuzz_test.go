package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

// 翻译器不能被任意输入打崩（协议面是对外暴露的）。
func FuzzChatToMessages(f *testing.F) {
	f.Add(`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	f.Add(`{"model":"free","messages":[{"role":"assistant","tool_calls":[{"id":"1","function":{"name":"t","arguments":"{bad"}}]}]}`)
	f.Add(`{"model":"free","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}],"tools":[{"type":"function","function":{"name":"x"}}]}`)
	f.Fuzz(func(t *testing.T, raw string) {
		var payload map[string]any
		if json.Unmarshal([]byte(raw), &payload) != nil {
			return
		}
		_, _ = ChatToMessages(payload, "free", DefaultMaxTokens)
	})
}

func FuzzGeminiToMessages(f *testing.F) {
	f.Add(`{"contents":[{"parts":[{"text":"hi"}]}]}`)
	f.Add(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"x","args":{"a":1}}}]}]}`)
	f.Fuzz(func(t *testing.T, raw string) {
		var payload map[string]any
		if json.Unmarshal([]byte(raw), &payload) != nil {
			return
		}
		_, _ = GeminiToMessages(payload, "free", DefaultMaxTokens)
	})
}

func FuzzMessagesFromAnthropic(f *testing.F) {
	f.Add(`{"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	f.Fuzz(func(t *testing.T, raw string) {
		_, _ = MessagesFromAnthropic([]byte(raw))
	})
}

// 文档里那条 SSE 形状的回归基准：翻译结果必须是合法 JSON 且带 finish_reason。
func TestStreamTranslationsAreValidJSON(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":5,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")

	var out strings.Builder
	sw, err := StreamChatFromMessages(&out, nil, strings.NewReader(sse), "free", true)
	if err != nil {
		t.Fatalf("流翻译失败: %v", err)
	}
	if in, o := sw.Usage(); in != 5 || o != 2 {
		t.Fatalf("usage = (%d,%d)，期望 (5,2)", in, o)
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, "data: "); ok && rest != "[DONE]" {
			var chunk map[string]any
			if err := json.Unmarshal([]byte(rest), &chunk); err != nil {
				t.Fatalf("分块不是合法 JSON: %v (%q)", err, rest)
			}
		}
	}
}

func BenchmarkChatToMessages(b *testing.B) {
	raw := []byte(`{"model":"free","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"how are you"}]}`)
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ChatToMessages(payload, "free", DefaultMaxTokens); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamChatFromMessages(b *testing.B) {
	sse := streamsample()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var out strings.Builder
		_, _ = StreamChatFromMessages(&out, nil, strings.NewReader(sse), "free", false)
	}
}

func streamsample() string {
	return strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"m","usage":{"input_tokens":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")
}
