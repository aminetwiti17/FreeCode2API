package server

import "testing"

func TestUsageSnifferAnthropicSSE(t *testing.T) {
	sse := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":12,"output_tokens":0}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	// 分片喂（含一行被切成两半），模拟真实 TCP 分块。
	u := &usageSniffer{}
	for i := 0; i < len(sse); i += 7 {
		end := i + 7
		if end > len(sse) {
			end = len(sse)
		}
		u.Write([]byte(sse[i:end]))
	}
	if u.in != 12 || u.out != 7 {
		t.Fatalf("usage = (%d, %d)，期望 (12, 7)", u.in, u.out)
	}
}

func TestUsageSnifferIgnoresGarbage(t *testing.T) {
	u := &usageSniffer{}
	u.Write([]byte("data: not-json\n\n: keep-alive\n\ndata: {\"type\":\"ping\"}\n\n"))
	if u.in != 0 || u.out != 0 {
		t.Fatalf("usage = (%d, %d)，期望 (0, 0)", u.in, u.out)
	}
}
