package server

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// accountLimiter 管每账号的并发与预算（上游按账号+设备限流，本地先自我约束）。
//
//   - 并发：同时在飞的请求数上限（一个账号上并发过多本身就是机器人特征）；
//   - 预算：每分钟请求数上限（rpm<=0 表示不限），超了就在选号时避开它。
type accountLimiter struct {
	mu          sync.Mutex
	concurrency int
	rpm         float64
	inflight    map[string]int
	tokens      map[string]float64
	lastRefill  map[string]time.Time
}

func newAccountLimiter(concurrency int, rpm float64) *accountLimiter {
	if concurrency <= 0 {
		concurrency = 3
	}
	return &accountLimiter{
		concurrency: concurrency,
		rpm:         rpm,
		inflight:    map[string]int{},
		tokens:      map[string]float64{},
		lastRefill:  map[string]time.Time{},
	}
}

// refillLocked 按时间补充令牌（调用方持锁）。
func (l *accountLimiter) refillLocked(id string, now time.Time) {
	if l.rpm <= 0 {
		return
	}
	last, ok := l.lastRefill[id]
	if !ok {
		l.lastRefill[id] = now
		l.tokens[id] = l.rpm
		return
	}
	elapsed := now.Sub(last).Seconds()
	if elapsed > 0 {
		l.tokens[id] += elapsed * (l.rpm / 60)
		if l.tokens[id] > l.rpm {
			l.tokens[id] = l.rpm
		}
		l.lastRefill[id] = now
	}
}

// available 报告该账号现在能不能接新请求（并发未满且预算未空）。
func (l *accountLimiter) available(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight[id] >= l.concurrency {
		return false
	}
	if l.rpm > 0 {
		l.refillLocked(id, time.Now())
		if l.tokens[id] < 1 {
			return false
		}
	}
	return true
}

// acquire 占用一个并发位并扣 1 个令牌；ok=false 表示该换号了。
// 调用方必须在拿到 release 后调用它（流式请求在响应体关闭时调用）。
func (l *accountLimiter) acquire(id string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight[id] >= l.concurrency {
		return nil, false
	}
	if l.rpm > 0 {
		l.refillLocked(id, time.Now())
		if l.tokens[id] < 1 {
			return nil, false
		}
		l.tokens[id]--
	}
	l.inflight[id]++
	released := false
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if released {
			return
		}
		released = true
		if l.inflight[id] > 0 {
			l.inflight[id]--
		}
	}, true
}

// drain 把账号令牌清零到至少过 retryAfter 才恢复（上游 429 后别急着再打）。
func (l *accountLimiter) drain(id string, retryAfter time.Duration) {
	if l.rpm <= 0 || retryAfter <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lastRefill[id] = time.Now().Add(retryAfter)
	l.tokens[id] = 0
}

func (l *accountLimiter) inflightCount(id string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inflight[id]
}

// --- 断路器 ---

// circuitBreaker 是上游级断路器：上游连续失败（5xx / 传输层）时快速失败，
// 不再逐个账号冷却把整池打满。
type circuitBreaker struct {
	mu          sync.Mutex
	failures    []time.Time
	openedUntil time.Time

	threshold int           // 窗口内失败数阈值
	window    time.Duration // 统计窗口
	cooldown  time.Duration // 打开后的冷却
	now       func() time.Time
}

func newCircuitBreaker() *circuitBreaker {
	return &circuitBreaker{
		threshold: 8,
		window:    30 * time.Second,
		cooldown:  15 * time.Second,
		now:       time.Now,
	}
}

func (b *circuitBreaker) nowFunc() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// allow 报告现在是否放行上游请求。
func (b *circuitBreaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFunc()
	if !b.openedUntil.IsZero() && now.Before(b.openedUntil) {
		return false
	}
	// 窗口滑动：丢掉过期失败
	cut := now.Add(-b.window)
	keep := b.failures[:0]
	for _, t := range b.failures {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	b.failures = keep
	if !b.openedUntil.IsZero() {
		b.openedUntil = time.Time{}
	}
	return true
}

// record 记一次上游结果；ok=false 表示上游级失败（5xx / 传输层）。
func (b *circuitBreaker) record(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		b.failures = nil
		return
	}
	now := b.nowFunc()
	b.failures = append(b.failures, now)
	if len(b.failures) >= b.threshold {
		b.openedUntil = now.Add(b.cooldown)
		b.failures = nil
	}
}

func (b *circuitBreaker) open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.openedUntil.IsZero() && b.nowFunc().Before(b.openedUntil)
}

// --- 环境变量小工具 ---

func envIntOr(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func envFloatOr(key string, fallback float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}

// keyLimiter 是按下游密钥限速（每分钟请求数，取自 APIKey.RPM；0 = 不限）。
type keyLimiter struct {
	mu      sync.Mutex
	buckets map[string]*keyBucket
}

type keyBucket struct {
	tokens float64
	last   time.Time
	rpm    float64
}

func newKeyLimiter() *keyLimiter { return &keyLimiter{buckets: map[string]*keyBucket{}} }

// allow 返回该密钥现在是否还有预算（消耗 1 个）。
func (l *keyLimiter) allow(keyID string, rpm float64) bool {
	if rpm <= 0 || keyID == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[keyID]
	now := time.Now()
	if b == nil || b.rpm != rpm {
		b = &keyBucket{tokens: rpm, last: now, rpm: rpm}
		l.buckets[keyID] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * (rpm / 60)
		if b.tokens > rpm {
			b.tokens = rpm
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
