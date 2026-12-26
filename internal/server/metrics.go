package server

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// latencyBuckets 是延迟直方图的桶上界（秒）。
var latencyBuckets = []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120}

// metrics 是进程内指标，喂 /metrics（Prometheus 文本格式，零依赖）。
type metrics struct {
	mu            sync.Mutex
	started       time.Time
	requests      map[string]int64 // "path|status" → 次数
	codes         map[string]int64 // 上游错误码 → 次数
	ergoFallbacks map[string]int64 // 账号 → free 额度用尽后改用 ergo 的次数
	tokensIn      map[string]int64 // 模型 → prompt tokens
	tokOut        map[string]int64 // 模型 → completion tokens
	byAcct        map[string]int64 // 账号 → 上游调用次数
	lat           map[string][]int64

	// 面板统计用（/api/stats）：总量 / 按模型 / 按账号 / 按路径 / 24 小时分桶。
	totalReq      int64
	totalErr      int64
	totalIn       int64
	totalOut      int64
	totalDuration int64
	byModel       map[string]*usageStat
	acctDetail    map[string]*usageStat
	byPath        map[string]*usageStat
	byKey         map[string]*usageStat
	hourly        [24]*hourBucket
}

// usageStat 是一个维度的用量汇总。
type usageStat struct {
	Requests   int64 `json:"requests"`
	Errors     int64 `json:"errors"`
	Prompt     int64 `json:"promptTokens"`
	Completion int64 `json:"completionTokens"`
	DurationMs int64 `json:"durationMs"`
}

// hourBucket 是 24 小时里某个小时的用量桶。
type hourBucket struct {
	Hour       int64 `json:"hour"`
	Requests   int64 `json:"requests"`
	Errors     int64 `json:"errors"`
	Prompt     int64 `json:"promptTokens"`
	Completion int64 `json:"completionTokens"`
}

func newMetrics() *metrics {
	return &metrics{
		started:       time.Now(),
		byModel:       map[string]*usageStat{},
		acctDetail:    map[string]*usageStat{},
		byPath:        map[string]*usageStat{},
		byKey:         map[string]*usageStat{},
		requests:      map[string]int64{},
		codes:         map[string]int64{},
		ergoFallbacks: map[string]int64{},
		tokensIn:      map[string]int64{},
		tokOut:        map[string]int64{},
		byAcct:        map[string]int64{},
		lat:           map[string][]int64{},
	}
}

// observe 记一条请求日志（logs.Add 与 JSONL sink 都从这里分发）。
func (m *metrics) observe(e LogEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := e.Status
	m.requests[fmt.Sprintf("%s|%d", e.Path, status)]++
	if e.Account != "" {
		m.byAcct[e.Account]++
	}
	// 统计按实际服务的模型计（回退 ergo 时计在 ergo 名下）：
	// 否则 free 用尽的账号的 token 仍算在 free 里，看不出额度花在哪了。
	served := e.Model
	if e.ServedModel != "" {
		served = e.ServedModel
	}
	if served != "" {
		m.tokensIn[served] += int64(e.PromptTokens)
		m.tokOut[served] += int64(e.CompletionTokens)
	}
	buckets := m.lat[e.Path]
	if buckets == nil {
		buckets = make([]int64, len(latencyBuckets))
		m.lat[e.Path] = buckets
	}
	secs := float64(e.DurationMs) / 1000
	for i, bound := range latencyBuckets {
		if secs <= bound {
			buckets[i]++
		}
	}
	bump := func(m2 map[string]*usageStat, key string) {
		if key == "" {
			return
		}
		st := m2[key]
		if st == nil {
			st = &usageStat{}
			m2[key] = st
		}
		st.Requests++
		if status >= 400 {
			st.Errors++
		}
		st.Prompt += int64(e.PromptTokens)
		st.Completion += int64(e.CompletionTokens)
		st.DurationMs += e.DurationMs
	}
	bump(m.byModel, served)
	bump(m.acctDetail, e.Account)
	bump(m.byPath, e.Path)
	bump(m.byKey, e.KeyID)
	m.totalReq++
	if status >= 400 {
		m.totalErr++
	}
	m.totalIn += int64(e.PromptTokens)
	m.totalOut += int64(e.CompletionTokens)
	m.totalDuration += e.DurationMs
	hour := time.Now().Truncate(time.Hour).Unix()
	idx := int(hour/3600) % 24
	b := m.hourly[idx]
	if b == nil || b.Hour != hour {
		b = &hourBucket{Hour: hour}
		m.hourly[idx] = b
	}
	b.Requests++
	if status >= 400 {
		b.Errors++
	}
	b.Prompt += int64(e.PromptTokens)
	b.Completion += int64(e.CompletionTokens)
}

func (m *metrics) noteErgoFallback(accountID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ergoFallbacks == nil {
		m.ergoFallbacks = map[string]int64{}
	}
	if accountID == "" {
		accountID = "-"
	}
	m.ergoFallbacks[accountID]++
}

func (m *metrics) noteCode(code string) {
	if code == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codes[code]++
}

// render 输出 Prometheus 文本格式。
func (m *metrics) render() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	write := func(name, kind, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	}
	write("freecode2api_requests_total", "counter", "请求数（按路径与状态码）")
	for _, k := range sortedKeys(m.requests) {
		path, status, _ := strings.Cut(k, "|")
		fmt.Fprintf(&b, "freecode2api_requests_total{path=%q,status=%q} %d\n", path, status, m.requests[k])
	}
	write("freecode2api_ergo_fallbacks_total", "counter", "free 日额度用尽后改用 ergo 的次数")
	for _, k := range sortedKeys(m.ergoFallbacks) {
		fmt.Fprintf(&b, "freecode2api_ergo_fallbacks_total{account=%q} %d\n", k, m.ergoFallbacks[k])
	}
	write("freecode2api_upstream_error_codes_total", "counter", "上游错误码计数")
	for _, k := range sortedKeys(m.codes) {
		fmt.Fprintf(&b, "freecode2api_upstream_error_codes_total{code=%q} %d\n", k, m.codes[k])
	}
	write("freecode2api_tokens_total", "counter", "token 用量（按模型与方向）")
	for _, k := range sortedKeys(m.tokensIn) {
		fmt.Fprintf(&b, "freecode2api_tokens_total{model=%q,direction=%q} %d\n", k, "prompt", m.tokensIn[k])
	}
	for _, k := range sortedKeys(m.tokOut) {
		fmt.Fprintf(&b, "freecode2api_tokens_total{model=%q,direction=%q} %d\n", k, "completion", m.tokOut[k])
	}
	write("freecode2api_account_requests_total", "counter", "账号被选用次数")
	for _, k := range sortedKeys(m.byAcct) {
		fmt.Fprintf(&b, "freecode2api_account_requests_total{account=%q} %d\n", k, m.byAcct[k])
	}
	write("freecode2api_request_duration_seconds", "histogram", "请求耗时")
	for _, path := range sortedKeys2(m.lat) {
		buckets := m.lat[path]
		for i, bound := range latencyBuckets {
			fmt.Fprintf(&b, "freecode2api_request_duration_seconds_bucket{path=%q,le=%q} %d\n", path, trimFloat(bound), buckets[i])
		}
	}
	return b.String()
}

func trimFloat(v float64) string {
	s := fmt.Sprintf("%g", v)
	return s
}

func sortedKeys(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeys2(m map[string][]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ledgerEntry 是一条未知上游错误码的现场。
type ledgerEntry struct {
	Code     string `json:"code"`
	Status   int    `json:"status"`
	Message  string `json:"message,omitempty"`
	Path     string `json:"path,omitempty"`
	Account  string `json:"account,omitempty"`
	Count    int64  `json:"count"`
	LastSeen int64  `json:"lastSeen"`
}

// errorLedger 记录没被任何策略识别的上游错误码。
//
// 上游改协议/加新拒绝理由时，我们不必猜：没归类过的 code 自动进这张表，
// 控制台与 /api/status 直接能看到（否则只能靠翻进程日志）。
type errorLedger struct {
	mu      sync.Mutex
	entries map[string]*ledgerEntry
}

func newErrorLedger() *errorLedger {
	return &errorLedger{entries: map[string]*ledgerEntry{}}
}

func (l *errorLedger) note(code string, status int, message, path, account string) {
	if code == "" {
		code = fmt.Sprintf("http_%d", status)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[code]
	if e == nil {
		e = &ledgerEntry{Code: code}
		l.entries[code] = e
	}
	e.Status = status
	e.Message = message
	e.Path = path
	e.Account = account
	e.Count++
	e.LastSeen = time.Now().Unix()
}

// list 返回按次数降序的未知错误码。
func (l *errorLedger) list() []ledgerEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ledgerEntry, 0, len(l.entries))
	for _, e := range l.entries {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}
