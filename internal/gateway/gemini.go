package gateway

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Gemini（/v1beta）协议翻译。
//
// 背景：本上游（freecode）只有 Anthropic Messages 一种协议，没有 gemini /
// antigravity 平台账号，也不存在 /v1beta 上游。所以 Gemini 客户端（SDK 默认打
// /v1beta/models/<model>:generateContent）在这里翻译成本网关的上游协议，
// 而不是去按 platform 选号或猜一个 /v1beta 上游地址。

// GeminiToMessages 把 Gemini generateContent 请求翻译成 Anthropic Messages 请求。
func GeminiToMessages(body map[string]any, upstreamModel string, defaultMaxTokens int) (map[string]any, error) {
	if defaultMaxTokens <= 0 {
		defaultMaxTokens = DefaultMaxTokens
	}
	out := map[string]any{"model": upstreamModel}

	gen := GetMap(body, "generationConfig")
	maxTokens := defaultMaxTokens
	if v, ok := GetFloat(gen, "maxOutputTokens"); ok && v > 0 {
		maxTokens = int(v)
	}
	out["max_tokens"] = maxTokens
	if v, ok := GetFloat(gen, "temperature"); ok {
		out["temperature"] = v
	}
	if v, ok := GetFloat(gen, "topP"); ok {
		out["top_p"] = v
	}
	if stops := stringList(gen["stopSequences"]); len(stops) > 0 {
		out["stop_sequences"] = stops
	}

	var systemBlocks []any
	if sys := GetMap(body, "systemInstruction"); sys != nil {
		systemBlocks = append(systemBlocks, geminiParts(sys["parts"])...)
	}
	if sys := GetString(body, "systemInstruction"); sys != "" {
		systemBlocks = append(systemBlocks, map[string]any{"type": "text", "text": sys})
	}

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
	// toolUseIDs 记住按名字分配的 tool_use id，供 functionResponse 回填 tool_use_id。
	toolUseIDs := map[string][]string{}

	for _, rawContent := range GetSlice(body, "contents") {
		content, ok := rawContent.(map[string]any)
		if !ok {
			continue
		}
		role := "user"
		if r := strings.ToLower(GetString(content, "role")); r == "model" || r == "assistant" {
			role = "assistant"
		}
		var blocks []any
		for _, rawPart := range GetSlice(content, "parts") {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if text := GetString(part, "text"); text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
				continue
			}
			if inline := GetMap(part, "inlineData"); inline != nil {
				mime := firstNonEmpty(GetString(inline, "mimeType"), GetString(inline, "mime_type"))
				data := GetString(inline, "data")
				if mime != "" && data != "" {
					blocks = append(blocks, map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "base64", "media_type": mime, "data": data},
					})
				}
				continue
			}
			if file := GetMap(part, "fileData"); file != nil {
				uri := firstNonEmpty(GetString(file, "fileUri"), GetString(file, "file_uri"))
				if uri != "" {
					blocks = append(blocks, map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "url", "url": uri},
					})
				}
				continue
			}
			if call := GetMap(part, "functionCall"); call != nil {
				name := GetString(call, "name")
				input := GetMap(call, "args")
				if input == nil {
					input = map[string]any{}
				}
				id := "toolu_" + randomToken(12)
				toolUseIDs[name] = append(toolUseIDs[name], id)
				blocks = append(blocks, map[string]any{
					"type": "tool_use", "id": id, "name": name, "input": input,
				})
				continue
			}
			if resp := GetMap(part, "functionResponse"); resp != nil {
				name := GetString(resp, "name")
				var id string
				if ids := toolUseIDs[name]; len(ids) > 0 {
					id = ids[0]
					toolUseIDs[name] = ids[1:]
				}
				result, err := jsonString(resp["response"])
				if err != nil {
					return nil, fmt.Errorf("functionResponse 无法序列化: %w", err)
				}
				blocks = append(blocks, map[string]any{
					"type": "tool_result", "tool_use_id": id, "content": result,
				})
				continue
			}
		}
		appendBlocks(role, blocks)
	}
	if len(messages) == 0 {
		return nil, errors.New("contents 为空")
	}
	if len(systemBlocks) > 0 {
		out["system"] = systemBlocks
	}
	out["messages"] = messages

	if tools := geminiTools(body); len(tools) > 0 {
		out["tools"] = tools
		if mode := geminiToolMode(body); mode != nil {
			out["tool_choice"] = mode
		}
	}
	return out, nil
}

// geminiParts 把 Gemini parts 转成文本块（systemInstruction 用）。
func geminiParts(raw any) []any {
	var out []any
	for _, rawPart := range toSlice(raw) {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		if text := GetString(part, "text"); text != "" {
			out = append(out, map[string]any{"type": "text", "text": text})
		}
	}
	return out
}

func geminiTools(body map[string]any) []any {
	var out []any
	for _, rawTool := range GetSlice(body, "tools") {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		for _, rawDecl := range GetSlice(tool, "functionDeclarations") {
			decl, ok := rawDecl.(map[string]any)
			if !ok {
				continue
			}
			name := GetString(decl, "name")
			if name == "" {
				continue
			}
			entry := map[string]any{"name": name}
			if desc := GetString(decl, "description"); desc != "" {
				entry["description"] = desc
			}
			if params, ok := decl["parameters"].(map[string]any); ok {
				entry["input_schema"] = params
			} else {
				entry["input_schema"] = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			out = append(out, entry)
		}
	}
	return out
}

// geminiToolMode 把 toolConfig.functionCallingConfig.mode 映射成 Anthropic tool_choice。
func geminiToolMode(body map[string]any) map[string]any {
	cfg := GetMap(body, "toolConfig")
	if cfg == nil {
		return nil
	}
	call := GetMap(cfg, "functionCallingConfig")
	if call == nil {
		return nil
	}
	switch strings.ToUpper(GetString(call, "mode")) {
	case "ANY":
		if names := stringList(call["allowedFunctionNames"]); len(names) == 1 {
			return map[string]any{"type": "tool", "name": names[0]}
		}
		return map[string]any{"type": "any"}
	case "NONE":
		return nil
	case "AUTO":
		return map[string]any{"type": "auto"}
	}
	return nil
}

func toSlice(raw any) []any {
	if v, ok := raw.([]any); ok {
		return v
	}
	return nil
}

func stringList(raw any) []string {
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

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// MessagesToGemini 把上游 Anthropic message 响应翻译成 Gemini generateContent 响应。
func MessagesToGemini(payload map[string]any, model string) map[string]any {
	parts := make([]any, 0, 2)
	for _, item := range GetSlice(payload, "content") {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch GetString(block, "type") {
		case "text":
			if text := GetString(block, "text"); text != "" {
				parts = append(parts, map[string]any{"text": text})
			}
		case "tool_use":
			args := block["input"]
			if args == nil {
				args = map[string]any{}
			}
			parts = append(parts, map[string]any{
				"functionCall": map[string]any{"name": GetString(block, "name"), "args": args},
			})
		}
	}
	if len(parts) == 0 {
		parts = append(parts, map[string]any{"text": ""})
	}
	usage := map[string]any{"promptTokenCount": 0, "candidatesTokenCount": 0, "totalTokenCount": 0}
	if raw := GetMap(payload, "usage"); raw != nil {
		in, _ := GetFloat(raw, "input_tokens")
		cacheRead, _ := GetFloat(raw, "cache_read_input_tokens")
		cacheWrite, _ := GetFloat(raw, "cache_creation_input_tokens")
		out, _ := GetFloat(raw, "output_tokens")
		prompt := int(in + cacheRead + cacheWrite)
		usage = map[string]any{
			"promptTokenCount":     prompt,
			"candidatesTokenCount": int(out),
			"totalTokenCount":      prompt + int(out),
		}
	}
	return map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"parts": parts, "role": "model"},
			"finishReason": GeminiFinishReason(GetString(payload, "stop_reason")),
			"index":        0,
		}},
		"usageMetadata": usage,
		"modelVersion":  model,
	}
}

// GeminiFinishReason 把 Anthropic stop_reason 映射成 Gemini finishReason。
func GeminiFinishReason(reason string) string {
	switch reason {
	case "max_tokens":
		return "MAX_TOKENS"
	case "refusal":
		return "SAFETY"
	case "tool_use", "end_turn", "stop_sequence", "pause_turn":
		return "STOP"
	}
	if reason == "" {
		return "STOP"
	}
	return "STOP"
}

// GeminiStreamWriter 把上游 Anthropic SSE 翻译成 Gemini streamGenerateContent 流。
type GeminiStreamWriter struct {
	W       io.Writer
	Flush   func()
	Model   string
	started bool
	toolIdx map[int]int
	prompt  int
	cand    int
	finish  string
	// 流式 functionCall 的 name 与参数缓冲（input_json_delta 攒齐了再发一个完整对象）。
	toolName map[int]string
	toolArgs map[int]*strings.Builder
}

// StreamGeminiFromMessages 消费 Anthropic SSE 并写出 Gemini SSE 事件。
// 返回的 writer 里有本次流的 usage（Usage）。
func StreamGeminiFromMessages(w io.Writer, flush func(), r io.Reader, model string) (*GeminiStreamWriter, error) {
	kw := NewKeepaliveWriter(w, flush)
	defer kw.Close()
	sw := &GeminiStreamWriter{W: kw, Flush: kw.Flush, Model: model, toolIdx: map[int]int{}, toolName: map[int]string{}, toolArgs: map[int]*strings.Builder{}}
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
		if ev == nil || ev.Data == "" || ev.Data == "[DONE]" {
			continue
		}
		payload, perr := parseEventData(ev)
		if perr != nil {
			continue
		}
		if herr := sw.Handle(payload); herr != nil {
			return sw, herr
		}
	}
	return sw, sw.Finish()
}

// Usage 返回本次流的 prompt / candidates token 用量（日志用）。
func (s *GeminiStreamWriter) Usage() (in, out int) { return s.prompt, s.cand }

// Handle 处理一个 Anthropic 流事件。
func (s *GeminiStreamWriter) Handle(payload map[string]any) error {
	switch GetString(payload, "type") {
	case "message_start":
		if msg := GetMap(payload, "message"); msg != nil {
			if usage := GetMap(msg, "usage"); usage != nil {
				s.prompt = intOf(usage, "input_tokens") + intOf(usage, "cache_read_input_tokens") + intOf(usage, "cache_creation_input_tokens")
			}
		}
		if !s.started {
			s.started = true
			return s.writeGemini(map[string]any{"role": "model", "parts": []any{map[string]any{"text": ""}}}, "")
		}
	case "content_block_delta":
		delta := GetMap(payload, "delta")
		if delta == nil {
			return nil
		}
		switch GetString(delta, "type") {
		case "text_delta":
			if text := GetString(delta, "text"); text != "" {
				return s.writeGemini(map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}}, "")
			}
		case "input_json_delta":
			// 攒参数：content_block_stop 时一次性发出完整 functionCall。
			index := intOf(payload, "index")
			if buf := s.toolArgs[index]; buf != nil {
				buf.WriteString(GetString(delta, "partial_json"))
			}
			return nil
		}
	case "content_block_start":
		block := GetMap(payload, "content_block")
		if block != nil && GetString(block, "type") == "tool_use" {
			// 先记下名字，等 input_json_delta 攒齐后在 content_block_stop 发一个完整 functionCall。
			index := intOf(payload, "index")
			s.toolName[index] = GetString(block, "name")
			s.toolArgs[index] = &strings.Builder{}
			if args, ok := block["input"].(map[string]any); ok && len(args) > 0 {
				if raw, err := json.Marshal(args); err == nil {
					s.toolArgs[index].Write(raw)
				}
			}
		}
	case "content_block_stop":
		index := intOf(payload, "index")
		name, ok := s.toolName[index]
		if !ok {
			return nil
		}
		args := map[string]any{}
		if buf := s.toolArgs[index]; buf != nil && buf.Len() > 0 {
			if err := json.Unmarshal([]byte(buf.String()), &args); err != nil {
				args = map[string]any{}
			}
		}
		delete(s.toolName, index)
		delete(s.toolArgs, index)
		return s.writeGemini(map[string]any{"role": "model", "parts": []any{map[string]any{
			"functionCall": map[string]any{"name": name, "args": args},
		}}}, "")
	case "message_delta":
		if delta := GetMap(payload, "delta"); delta != nil {
			if reason := GetString(delta, "stop_reason"); reason != "" {
				s.finish = GeminiFinishReason(reason)
			}
		}
		if usage := GetMap(payload, "usage"); usage != nil {
			if out := intOf(usage, "output_tokens"); out > 0 {
				s.cand = out
			}
			if in := intOf(usage, "input_tokens"); in > 0 {
				s.prompt = in
			}
		}
	case "error":
		msg := "上游流式响应报错"
		if em := GetMap(payload, "error"); em != nil {
			if m := GetString(em, "message"); m != "" {
				msg = m
			}
		}
		return s.writeRaw(map[string]any{"error": map[string]any{"code": 502, "message": msg, "status": "UNAVAILABLE"}})
	}
	return nil
}

// Finish 写出收尾 chunk（finishReason + usageMetadata）。
func (s *GeminiStreamWriter) Finish() error {
	finish := s.finish
	if finish == "" {
		finish = "STOP"
	}
	candidate := map[string]any{
		"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": ""}}},
		"finishReason": finish,
		"index":        0,
	}
	chunk := map[string]any{
		"candidates": []any{candidate},
		"usageMetadata": map[string]any{
			"promptTokenCount":     s.prompt,
			"candidatesTokenCount": s.cand,
			"totalTokenCount":      s.prompt + s.cand,
		},
		"modelVersion": s.Model,
	}
	return s.writeRaw(chunk)
}

func (s *GeminiStreamWriter) writeGemini(content map[string]any, finish string) error {
	candidate := map[string]any{"content": content, "index": 0}
	if finish != "" {
		candidate["finishReason"] = finish
	}
	return s.writeRaw(map[string]any{
		"candidates":   []any{candidate},
		"modelVersion": s.Model,
	})
}

func (s *GeminiStreamWriter) writeRaw(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("分块序列化失败: %w", err)
	}
	if _, err := fmt.Fprintf(s.W, "data: %s\n\n", body); err != nil {
		return err
	}
	if s.Flush != nil {
		s.Flush()
	}
	return nil
}

// GeminiModels 生成 /v1beta/models 的响应体。
func GeminiModels(models []struct{ ID, Label string }) map[string]any {
	list := make([]any, 0, len(models))
	for _, m := range models {
		list = append(list, map[string]any{
			"name":                       "models/" + m.ID,
			"displayName":                m.Label,
			"supportedGenerationMethods": []string{"generateContent", "streamGenerateContent"},
		})
	}
	return map[string]any{"models": list}
}
