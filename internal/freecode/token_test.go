package freecode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 同一账号并发刷新只能打一次 token 端点：refresh token 每次轮换，并发会互相作废。
func TestTokenRefreshSingleFlight(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != pathToken {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&hits, 1)
		time.Sleep(10 * time.Millisecond) // 拉宽窗口，没做单飞时并发刷新会打进来
		_, _ = w.Write([]byte(`{"access_token":"at_1","refresh_token":"rt_2","expires_in":3600}`))
	}))
	defer srv.Close()

	jwk, err := GenerateJWK()
	if err != nil {
		t.Fatalf("生成 JWK 失败: %v", err)
	}
	c := &Client{AuthOrigin: srv.URL, HTTP: srv.Client()}
	cred := &Credential{ID: "acc_test", RefreshToken: "rt_1", JWK: jwk}

	const n = 8
	type result struct {
		tok *Token
		err error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tok, err := c.Token(context.Background(), cred)
			results <- result{tok, err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	count := 0
	for r := range results {
		if r.err != nil {
			t.Fatalf("并发刷新失败: %v", r.err)
		}
		if r.tok.AccessToken != "at_1" {
			t.Fatalf("拿到的 token = %q", r.tok.AccessToken)
		}
		count++
	}
	if count != n {
		t.Fatalf("收到 %d 个结果，期望 %d", count, n)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("刷新 token 端点被调用 %d 次，期望 1 次", got)
	}
}
