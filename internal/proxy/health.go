package proxy

import (
	"sync"
	"time"
)

// Health 是出口代理的健康台账：连续失败按指数退避进入冷却窗口，一次成功清零。
//
// 进程内状态（重启即清空）：代理好坏是分钟级的运行时事实，落盘只会用旧结论误伤。
// 用途：调度时优先避开冷却中的出口（换出口优先、弃号其次），而不是把账号标黑。
type Health struct {
	mu      sync.Mutex
	entries map[string]*healthEntry

	// Base / Max / Now 可注入（测试用）；零值用默认。
	Base time.Duration
	Max  time.Duration
	Now  func() time.Time
}

type healthEntry struct {
	fails int
	until time.Time
	last  string
}

const (
	defaultHealthBase = 30 * time.Second
	defaultHealthMax  = 10 * time.Minute
)

// NewHealth 返回空的健康台账。
func NewHealth() *Health { return &Health{entries: map[string]*healthEntry{}} }

func (h *Health) now() time.Time {
	if h != nil && h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Health) base() time.Duration {
	if h != nil && h.Base > 0 {
		return h.Base
	}
	return defaultHealthBase
}

func (h *Health) max() time.Duration {
	if h != nil && h.Max > 0 {
		return h.Max
	}
	return defaultHealthMax
}

// Report 记录一次出口结果：ok=false 累加失败并延长冷却，ok=true 清零。
//
// key 用原始代理串（含凭据），保证「同主机不同凭据」不会互相污染。
func (h *Health) Report(key string, ok bool) {
	if h == nil || key == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string]*healthEntry{}
	}
	e := h.entries[key]
	if e == nil {
		e = &healthEntry{}
		h.entries[key] = e
	}
	if ok {
		e.fails = 0
		e.until = time.Time{}
		e.last = ""
		return
	}
	e.fails++
	d := h.base() << (e.fails - 1)
	if d > h.max() || d <= 0 {
		d = h.max()
	}
	e.until = h.now().Add(d)
	if e.last == "" {
		e.last = "出口失败"
	}
}

// ReportError 记录一次出口失败并附带原因。
func (h *Health) ReportError(key string, err error) {
	h.Report(key, false)
	if err == nil || h == nil || key == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.entries[key]; e != nil {
		e.last = err.Error()
	}
}

// Cooling 报告出口是否还在冷却窗口内。
func (h *Health) Cooling(key string) bool {
	if h == nil || key == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entries[key]
	if e == nil || e.until.IsZero() {
		return false
	}
	return h.now().Before(e.until)
}

// Fails 返回出口当前的连续失败次数。
func (h *Health) Fails(key string) int {
	if h == nil || key == "" {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.entries[key]; e != nil {
		return e.fails
	}
	return 0
}

// State 返回出口的健康快照（控制台展示用）。
func (h *Health) State(key string) (fails int, coolingUntil time.Time, reason string) {
	if h == nil || key == "" {
		return 0, time.Time{}, ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entries[key]
	if e == nil {
		return 0, time.Time{}, ""
	}
	until := e.until
	if until.IsZero() || !h.now().Before(until) {
		until = time.Time{}
	}
	return e.fails, until, e.last
}

// CoolingCount 返回当前处于冷却中的出口数。
func (h *Health) CoolingCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	n := 0
	for _, e := range h.entries {
		if !e.until.IsZero() && now.Before(e.until) {
			n++
		}
	}
	return n
}
