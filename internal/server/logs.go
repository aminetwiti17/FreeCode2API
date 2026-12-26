package server

import "sync"

// LogEntry 是一条请求日志。
type LogEntry struct {
	Time             int64  `json:"time"`
	Path             string `json:"path"`
	Model            string `json:"model"`
	Account          string `json:"account"`
	Status           int    `json:"status"`
	DurationMs       int64  `json:"durationMs"`
	PromptTokens     int    `json:"promptTokens"`
	CompletionTokens int    `json:"completionTokens"`
	Stream           bool   `json:"stream"`
	KeyID            string `json:"keyId,omitempty"`
	// ServedModel 是实际发给上游的模型（回退 ergo 时与 Model 不同；没回退为空）。
	ServedModel string `json:"servedModel,omitempty"`
	Error       string `json:"error,omitempty"`
}

// logRing 是固定容量的请求日志环形缓冲（只保留最近 N 条）。
type logRing struct {
	mu      sync.Mutex
	entries []LogEntry
	max     int
}

func newLogRing(max int) *logRing {
	if max <= 0 {
		max = 200
	}
	return &logRing{max: max}
}

func (l *logRing) Add(e LogEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) >= l.max {
		l.entries = append(l.entries[:0], l.entries[1:]...)
	}
	l.entries = append(l.entries, e)
}

// Recent 返回最近的日志（新的在前）。
func (l *logRing) Recent(limit int) []LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.entries)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]LogEntry, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, l.entries[i])
	}
	return out
}
