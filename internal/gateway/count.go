package gateway

import (
	"encoding/json"
	"unicode"
)

// EstimateTokens 粗估一份 Messages 请求的 input token 数。
//
// 上游没有 count_tokens 接口，Claude Code 的 /compact 之类需要这个数做决策，
// 给个数量级正确的值就够：CJK ~1.5 字符/token，其余 ~4 字符/token，每条消息加点开销。
func EstimateTokens(payload map[string]any) int {
	text := collectText(payload["system"]) + collectText(payload["messages"]) +
		collectText(payload["tools"]) + collectText(payload["instructions"]) +
		collectText(payload["input"])
	return estimateString(text)
}

func collectText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		out := ""
		for _, item := range t {
			out += collectText(item)
		}
		return out
	case map[string]any:
		out := ""
		for _, key := range []string{"text", "content", "system", "value", "input", "name", "description"} {
			if sub, ok := t[key]; ok {
				out += collectText(sub)
			}
		}
		return out
	default:
		if v == nil {
			return ""
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(raw)
	}
}

func estimateString(text string) int {
	if text == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			cjk++
		} else {
			other++
		}
	}
	tokens := cjk*2/3 + other/4 + 8
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}
