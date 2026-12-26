package gateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// ChatStreamWriter 把上游 Anthropic SSE 事件流转换成 OpenAI chat.completion.chunk 流。
type ChatStreamWriter struct {
	W            io.Writer
	Flush        func()
	Model        string
	IncludeUsage bool
	created      int64
	id           string
	started      bool
	finished     bool
	sentFinish   bool
	// toolIndex 把 Anthropic 的 content block index 映射到 OpenAI 的 tool_calls index。
	toolIndex map[int]int
	nextTool  int
	usageIn   int
	usageOut  int
}

func NewChatStreamWriter(w io.Writer, flush func(), model string, includeUsage bool) *ChatStreamWriter {
	return &ChatStreamWriter{
		W:            w,
		Flush:        flush,
		Model:        model,
		IncludeUsage: includeUsage,
		created:      time.Now().Unix(),
		id:           "chatcmpl-" + randomToken(16),
		toolIndex:    map[int]int{},
	}
}

// StreamChatFromMessages 消费 Anthropic SSE 并写出 OpenAI 流；结束后写 [DONE]。
// 返回的 writer 里有本次流的 usage（Usage）。
func StreamChatFromMessages(w io.Writer, flush func(), r io.Reader, model string, includeUsage bool) (*ChatStreamWriter, error) {
	// 空闲保活：长流（思考/工具停顿）期间不补行的话中间代理会判空闲断连。
	kw := NewKeepaliveWriter(w, flush)
	defer kw.Close()
	sw := NewChatStreamWriter(kw, kw.Flush, model, includeUsage)
	reader := bufio.NewReaderSize(r, 64*1024)
	sse := newSSEReader(func() (string, error) { return reader.ReadString('\n') })
	for {
		ev, err := sse.next()
		if err != nil {
			if err == io.EOF {
				break
			}
			return sw, err
		}
		if ev == nil {
			break
		}
		if ev.Data == "" {
			continue
		}
		if ev.Data == "[DONE]" {
			break
		}
		payload, perr := parseEventData(ev)
		if perr != nil {
			// 非 JSON 事件（保活 / 注释）忽略。
			continue
		}
		if err := sw.Handle(payload); err != nil {
			return sw, err
		}
	}
	return sw, sw.Finish()
}

// Usage 返回本次流的 input / output token 用量（日志用）。
func (s *ChatStreamWriter) Usage() (in, out int) { return s.usageIn, s.usageOut }

// Handle 处理一个 Anthropic 流事件。
func (s *ChatStreamWriter) Handle(payload map[string]any) error {
	kind := GetString(payload, "type")
	switch kind {
	case "message_start":
		if msg := GetMap(payload, "message"); msg != nil {
			if id := GetString(msg, "id"); id != "" {
				s.id = "chatcmpl-" + strings.TrimPrefix(id, "msg_")
			}
			if usage := GetMap(msg, "usage"); usage != nil {
				s.usageIn = intOf(usage, "input_tokens") + intOf(usage, "cache_read_input_tokens") + intOf(usage, "cache_creation_input_tokens")
				s.usageOut = intOf(usage, "output_tokens")
			}
		}
		if !s.started {
			s.started = true
			return s.writeChunk(map[string]any{"role": "assistant", "content": ""}, nil)
		}
	case "content_block_start":
		block := GetMap(payload, "content_block")
		if block == nil {
			return nil
		}
		index := intOf(payload, "index")
		switch GetString(block, "type") {
		case "tool_use":
			toolIdx := s.nextTool
			s.nextTool++
			s.toolIndex[index] = toolIdx
			id := GetString(block, "id")
			if id == "" {
				id = "call_" + randomToken(12)
			}
			call := map[string]any{
				"index": toolIdx,
				"id":    id,
				"type":  "function",
				"function": map[string]any{
					"name":      GetString(block, "name"),
					"arguments": "",
				},
			}
			return s.writeChunk(map[string]any{"tool_calls": []any{call}}, nil)
		case "text":
			if text := GetString(block, "text"); text != "" {
				return s.writeChunk(map[string]any{"content": text}, nil)
			}
		}
	case "content_block_delta":
		index := intOf(payload, "index")
		delta := GetMap(payload, "delta")
		if delta == nil {
			return nil
		}
		switch GetString(delta, "type") {
		case "text_delta":
			if text := GetString(delta, "text"); text != "" {
				return s.writeChunk(map[string]any{"content": text}, nil)
			}
		case "input_json_delta":
			toolIdx, ok := s.toolIndex[index]
			if !ok {
				return nil
			}
			partial := GetString(delta, "partial_json")
			if partial == "" {
				return nil
			}
			call := map[string]any{
				"index":    toolIdx,
				"function": map[string]any{"arguments": partial},
			}
			return s.writeChunk(map[string]any{"tool_calls": []any{call}}, nil)
		}
	case "message_delta":
		if delta := GetMap(payload, "delta"); delta != nil {
			if reason := GetString(delta, "stop_reason"); reason != "" {
				if err := s.writeChunk(map[string]any{}, StopReasonToFinish(reason)); err != nil {
					return err
				}
				s.sentFinish = true
			}
		}
		if usage := GetMap(payload, "usage"); usage != nil {
			if out := intOf(usage, "output_tokens"); out > 0 {
				s.usageOut = out
			}
			if in := intOf(usage, "input_tokens"); in > 0 {
				s.usageIn = in
			}
		}
	case "message_stop":
		s.finished = true
	case "error":
		msg := "上游流式响应报错"
		if em := GetMap(payload, "error"); em != nil {
			if m := GetString(em, "message"); m != "" {
				msg = m
			}
		}
		chunk := ErrorPayload(msg, "api_error", GetString(GetMap(payload, "error"), "code"))
		return s.writeRaw(chunk)
	}
	return nil
}

// Finish 写出收尾 chunk（finish_reason / usage）与 [DONE]。
func (s *ChatStreamWriter) Finish() error {
	if !s.started {
		if err := s.writeChunk(map[string]any{"role": "assistant", "content": ""}, nil); err != nil {
			return err
		}
	}
	if !s.sentFinish {
		finish := "stop"
		if s.nextTool > 0 {
			finish = "tool_calls"
		}
		if err := s.writeChunk(map[string]any{}, finish); err != nil {
			return err
		}
	}
	if s.IncludeUsage {
		usage := map[string]any{
			"prompt_tokens":     s.usageIn,
			"completion_tokens": s.usageOut,
			"total_tokens":      s.usageIn + s.usageOut,
		}
		if err := s.writeRaw(map[string]any{
			"id":      s.id,
			"object":  "chat.completion.chunk",
			"created": s.created,
			"model":   s.Model,
			"choices": []any{},
			"usage":   usage,
		}); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(s.W, "data: [DONE]\n\n"); err != nil {
		return err
	}
	return s.flush()
}

func (s *ChatStreamWriter) writeChunk(delta map[string]any, finish any) error {
	chunk := map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
	return s.writeRaw(chunk)
}

func (s *ChatStreamWriter) writeRaw(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("分块序列化失败: %w", err)
	}
	if _, err := fmt.Fprintf(s.W, "data: %s\n\n", body); err != nil {
		return err
	}
	return s.flush()
}

func (s *ChatStreamWriter) flush() error {
	if s.Flush != nil {
		s.Flush()
	}
	return nil
}

func intOf(m map[string]any, key string) int {
	if v, ok := GetFloat(m, key); ok {
		return int(v)
	}
	return 0
}
