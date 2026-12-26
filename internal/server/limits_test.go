package server

import (
	"testing"
	"time"
)

func TestAccountLimiterConcurrency(t *testing.T) {
	l := newAccountLimiter(2, 0)
	r1, ok := l.acquire("a")
	if !ok {
		t.Fatal("第一个并发位应拿到")
	}
	r2, ok := l.acquire("a")
	if !ok {
		t.Fatal("第二个并发位应拿到")
	}
	if _, ok := l.acquire("a"); ok {
		t.Fatal("并发满时应拒绝")
	}
	if l.available("a") {
		t.Fatal("并发满时 available 应为 false")
	}
	r1()
	if !l.available("a") {
		t.Fatal("释放后应恢复可用")
	}
	r2()
	r2() // 重复释放不应把计数打到负数
	if l.inflightCount("a") != 0 {
		t.Fatalf("inflight = %d，期望 0", l.inflightCount("a"))
	}
	// 别的账号不受影响
	if _, ok := l.acquire("b"); !ok {
		t.Fatal("不同账号互不影响")
	}
}

func TestAccountLimiterRPM(t *testing.T) {
	l := newAccountLimiter(4, 2) // 2 次/分钟
	for i := 0; i < 2; i++ {
		rel, ok := l.acquire("a")
		if !ok {
			t.Fatalf("第 %d 次应在预算内", i+1)
		}
		rel()
	}
	if _, ok := l.acquire("a"); ok {
		t.Fatal("预算耗尽后应拒绝")
	}
	// 429 后把令牌清零到 retryAfter 之后才恢复
	l.drain("b", 30*time.Second)
	if l.available("b") {
		t.Fatal("drain 后应不可用")
	}
}

func TestCircuitBreakerOpensAndRecovers(t *testing.T) {
	b := newCircuitBreaker()
	now := time.Now()
	b.now = func() time.Time { return now }
	b.threshold = 3
	b.cooldown = 10 * time.Second

	if !b.allow() {
		t.Fatal("初始应放行")
	}
	for i := 0; i < 3; i++ {
		b.record(false)
	}
	if b.allow() {
		t.Fatal("连续失败达阈值后应打开（快速失败）")
	}
	now = now.Add(11 * time.Second)
	if !b.allow() {
		t.Fatal("冷却后应恢复放行")
	}
	b.record(false)
	b.record(false)
	b.record(true) // 一次成功清零计数
	if !b.allow() {
		t.Fatal("成功后不应处于打开状态")
	}
}
