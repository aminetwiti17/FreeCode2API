package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"freecode2api/internal/freecode"
)

// 会话亲和：同一个对话固定同一个账号 + 同一个上游会话 id / created-at。
//
// 不这样做的话每个请求都会开一个新会话，上游每条都要重算 700+ token 的固定前置
// （日志里每条都是 promptTokens≈745），既慢又费额度；而且多轮对话被轮询打散到
// 不同账号上，上下文连续性也丢了。

const (
	affinityTTL = 30 * time.Minute
	affinityMax = 4096
)

type affinityEntry struct {
	AccountID string
	ConvID    string
	CreatedAt int64
	expiresAt time.Time
}

type affinityTable struct {
	mu      sync.Mutex
	entries map[string]*affinityEntry
}

func newAffinityTable() *affinityTable {
	return &affinityTable{entries: map[string]*affinityEntry{}}
}

func (t *affinityTable) get(key string) (affinityEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[key]
	if e == nil {
		return affinityEntry{}, false
	}
	if time.Now().After(e.expiresAt) {
		delete(t.entries, key)
		return affinityEntry{}, false
	}
	return *e, true
}

func (t *affinityTable) put(key, accountID, convID string, createdAt int64) {
	if key == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) >= affinityMax {
		// 满了先清过期的；还满就清空（亲和是性能优化，丢了只是回到轮询）。
		now := time.Now()
		for k, e := range t.entries {
			if now.After(e.expiresAt) {
				delete(t.entries, k)
			}
		}
		if len(t.entries) >= affinityMax {
			t.entries = map[string]*affinityEntry{}
		}
	}
	t.entries[key] = &affinityEntry{
		AccountID: accountID,
		ConvID:    convID,
		CreatedAt: createdAt,
		expiresAt: time.Now().Add(affinityTTL),
	}
}

func (t *affinityTable) drop(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, key)
}

func (t *affinityTable) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

// conversation 是一次请求的会话上下文（粘性账号 + 上游会话标识）。
type conversation struct {
	Key       string
	ID        string
	CreatedAt int64
	AccountID string
	// ServedModel 是本次实际发送给上游的模型（免费额度用尽回退 ergo 时与请求模型不同）。
	ServedModel string
	// Fallback 是本次回退的 "free->ergo"；FallbackFailed 表示回退也失败了。
	Fallback       string
	FallbackFailed bool
}

// conversationFor 解析本次请求的会话：先看亲和表，没有再按请求内容推导键并新开一个。
func (s *Server) conversationFor(r *http.Request, payload map[string]any, model string) *conversation {
	key := conversationKey(r, payload, model, apiKeyID(r))
	conv := &conversation{Key: key}
	if e, ok := s.affinity.get(key); ok {
		conv.AccountID, conv.ID, conv.CreatedAt = e.AccountID, e.ConvID, e.CreatedAt
	}
	// 调试/运维用：客户端可用 X-Freecode-Account 指定本次请求优先用哪个账号
	// （和会话亲和一样只是优先，账号不可用时仍会换号）。
	if h := strings.TrimSpace(r.Header.Get("x-freecode-account")); h != "" {
		conv.AccountID = h
	}
	if h := strings.TrimSpace(r.Header.Get("x-freecode-conversation")); h != "" {
		conv.ID = h
	}
	if conv.ID == "" {
		conv.ID = freecode.NewConversationID()
	}
	if conv.CreatedAt == 0 {
		conv.CreatedAt = time.Now().UnixMilli()
	}
	return conv
}

// conversationKey 推导会话键：客户端显式给的 x-freecode-conversation 优先；
// 否则用「下游密钥 + 模型 + system + 第一条消息」的哈希（多轮对话前缀稳定）。
func conversationKey(r *http.Request, payload map[string]any, model, keyID string) string {
	if h := strings.TrimSpace(r.Header.Get("x-freecode-conversation")); h != "" {
		return "h:" + h
	}
	var first any
	switch {
	case payload["messages"] != nil:
		first = firstItem(payload["messages"])
	case payload["contents"] != nil:
		first = firstItem(payload["contents"])
	default:
		first = payload
	}
	raw, err := json.Marshal([]any{keyID, model, payload["system"], payload["systemInstruction"], first})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "p:" + hex.EncodeToString(sum[:16])
}

func firstItem(v any) any {
	if list, ok := v.([]any); ok && len(list) > 0 {
		return list[0]
	}
	return v
}
