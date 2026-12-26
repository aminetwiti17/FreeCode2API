package server

import (
	"bytes"
	"encoding/json"
)

// usageSniffer 从上游 Anthropic SSE 字节流里嗅探 usage（/v1/messages 透传路径用）。
//
// 只关心 message_start.message.usage.input_tokens 与 message_delta.usage.output_tokens；
// 按行攒够再解析，解析失败的块直接忽略（不影响透传）。
type usageSniffer struct {
	in  int
	out int
	rem []byte
}

func (u *usageSniffer) Write(p []byte) {
	u.rem = append(u.rem, p...)
	for {
		i := bytes.IndexByte(u.rem, '\n')
		if i < 0 {
			break
		}
		line := u.rem[:i]
		u.rem = u.rem[i+1:]
		u.line(line)
	}
	if len(u.rem) > 1<<20 {
		u.rem = nil
	}
}

func (u *usageSniffer) line(line []byte) {
	line = bytes.TrimSpace(line)
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if !bytes.Contains(data, []byte(`"usage"`)) {
		return
	}
	var payload struct {
		Type    string `json:"type"`
		Message struct {
			Usage struct {
				InputTokens int `json:"input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return
	}
	if payload.Type == "message_start" && payload.Message.Usage.InputTokens > 0 {
		u.in = payload.Message.Usage.InputTokens
	}
	if payload.Usage.OutputTokens > 0 {
		u.out = payload.Usage.OutputTokens
	}
	if payload.Usage.InputTokens > 0 {
		u.in = payload.Usage.InputTokens
	}
}
