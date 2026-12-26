package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/proxy"
	"freecode2api/internal/store"
)

// fakeUpstream 模拟 freecode 上游（token / session / catalog / messages）。
type fakeUpstream struct {
	mu          sync.Mutex
	tokenCalls  int
	lastHeaders http.Header
	lastBody    map[string]any
	// failFirst 让前 N 次推理返回 500（测试失败换号）。
	failFirst int
	infCalls  int
	// forbidCode 非空时推理返回 403 且该错误码。
	forbidCode string
	// catalogFail 为 true 时模型目录返回 400（测试目录刷新的失败退避）。
	catalogFail  bool
	catalogCalls int
	// dailyBudgetExhausted 为 true 时 free 模型返回 429 model_user_daily_budget_exhausted；
	// ergoAvailable 为 true 时目录里带 ergo（模拟 Ergo 凭证）。
	dailyBudgetExhausted bool
	ergoAvailable        bool
	ergoExhausted        bool // ergo 也 429（模拟凭证到期）
	modelUnavailable     bool // 非 free 模型返回 403 unsupported_model_route（模拟账号没有该模型）
	// convIDs / convCreated 记录推理请求带的会话标识（测试会话亲和）。
	convIDs     []string
	convCreated []string
	// capacityFailFirst 让前 N 次推理返回 529 model_capacity_unavailable。
	capacityFailFirst int
	capacityCalls     int
	// concurrencyFailFirst 让前 N 次推理返回 429 model_account_concurrency_limited。
	concurrencyFailFirst int
	concurrencyCalls     int
}

func (f *fakeUpstream) forbid() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.forbidCode
}

// catalogModels 返回假上游的模型目录（ergoAvailable 时带 ergo）。
func (f *fakeUpstream) catalogModels() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	models := []map[string]any{
		{"id": "free", "label": "DeepSeek 4.1 Flash 12-14"},
		{"id": "gemini-neon", "label": "Gemini Helium"},
	}
	if f.ergoAvailable {
		models = append(models, map[string]any{"id": "ergo", "label": "Ergo"})
	}
	return models
}

// budgetExhausted 报告这个模型是否要返回 429 日额度用尽。
func (f *fakeUpstream) budgetExhausted(model any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dailyBudgetExhausted && model == "free" {
		return true
	}
	return f.ergoExhausted && model == "ergo"
}

// isModelUnavailable 报告非 free 模型是否返回 403 unsupported_model_route。
func (f *fakeUpstream) isModelUnavailable(model any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelUnavailable && model != "free"
}

func (f *fakeUpstream) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.tokenCalls++
		f.mu.Unlock()
		refresh := "rt-rotated"
		if strings.Contains(r.PostForm.Get("grant_type"), "device_code") {
			refresh = "rt-from-device"
		}
		writeJSON(w, 200, map[string]any{
			"access_token": "at-test", "refresh_token": refresh, "expires_in": 3600,
		})
	})
	mux.HandleFunc("/api/auth/device/code", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"device_code":               "dc-1",
			"user_code":                 "ABCD1234",
			"verification_uri":          "https://freecode.sh/activate",
			"verification_uri_complete": "https://freecode.sh/activate?user_code=ABCD1234",
			"expires_in":                900,
			"interval":                  5,
		})
	})
	mux.HandleFunc("/api/auth/get-session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"user": map[string]any{
			"id": "u-1", "name": "Lizi", "email": "lizi@example.com",
		}})
	})
	mux.HandleFunc("/api/workspace/funded-models", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.catalogCalls++
		fail := f.catalogFail
		f.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"model_gateway_rejected_request"}`))
			return
		}
		writeJSON(w, 200, map[string]any{
			"models":       f.catalogModels(),
			"defaultModel": "free",
			"ergoVoucher":  map[string]any{"nextClaimableVoucherId": "v-test"},
		})
	})
	mux.HandleFunc("/api/workspace/usage", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"usage": map[string]any{
			"today":  map[string]any{"usedRatio": 0.75, "resetsAt": "2026-12-27T00:00:00Z"},
			"totals": map[string]any{"messages": 12, "tokens": 3400},
		}})
	})
	mux.HandleFunc("/api/workspace/model-vouchers/claim", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["voucherId"] != "v-test" {
			w.WriteHeader(400)
			return
		}
		writeJSON(w, 200, map[string]any{"modelAvailable": true, "voucher": map[string]any{"status": "active", "expiresAt": "2026-12-27T00:00:00Z"}})
	})
	mux.HandleFunc("/api/workspace/inference/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		f.mu.Lock()
		f.infCalls++
		f.lastHeaders = r.Header.Clone()
		f.lastBody = payload
		f.convIDs = append(f.convIDs, r.Header.Get("x-freecode-conversation"))
		f.convCreated = append(f.convCreated, r.Header.Get("x-freecode-conversation-created-at"))
		fail := f.infCalls <= f.failFirst
		f.mu.Unlock()
		if fail {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"boom"}}`))
			return
		}
		if f.concurrencyFailFirst > 0 {
			f.mu.Lock()
			concFail := f.concurrencyCalls < f.concurrencyFailFirst
			if concFail {
				f.concurrencyCalls++
			}
			f.mu.Unlock()
			if concFail {
				w.Header().Set("content-type", "application/json")
				w.WriteHeader(429)
				_, _ = w.Write([]byte(`{"code":"model_account_concurrency_limited","message":"All runs are busy. Wait for a reply to finish or stop one to keep going."}`))
				return
			}
		}
		if f.capacityFailFirst > 0 {
			f.mu.Lock()
			capFail := f.capacityCalls < f.capacityFailFirst
			if capFail {
				f.capacityCalls++
			}
			f.mu.Unlock()
			if capFail {
				w.Header().Set("content-type", "application/json")
				w.WriteHeader(529)
				_, _ = w.Write([]byte(`{"code":"model_capacity_unavailable","message":"Free Code couldn't complete this request right now. Try again in 1 second."}`))
				return
			}
		}
		if f.budgetExhausted(payload["model"]) {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"code":"model_user_daily_budget_exhausted","message":"You've used your daily allowance. It resets in 9h 26m."}`))
			return
		}
		if f.isModelUnavailable(payload["model"]) {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"code":"unsupported_model_route","message":"model not served here"}`))
			return
		}
		if code := f.forbid(); code != "" {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"nope"},"code":"` + code + `"}`))
			return
		}
		stream, _ := payload["stream"].(bool)
		if !stream {
			writeJSON(w, 200, map[string]any{
				"id":          "msg_test",
				"type":        "message",
				"role":        "assistant",
				"model":       payload["model"],
				"stop_reason": "end_turn",
				"content":     []any{map[string]any{"type": "text", "text": "你好！"}},
				"usage":       map[string]any{"input_tokens": 10, "output_tokens": 3},
			})
			return
		}
		w.Header().Set("content-type", "text/event-stream; charset=utf-8")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s\",\"usage\":{\"input_tokens\":8,\"output_tokens\":0}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hel\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"lo\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	})
	mux.HandleFunc("/api/auth/freecode/time", func(w http.ResponseWriter, r *http.Request) {})
	return mux
}

type harness struct {
	upstream *fakeUpstream
	ts       *httptest.Server
	srv      *Server
	store    *store.Store
}

func newHarness(t *testing.T, accounts int) *harness {
	t.Helper()
	up := &fakeUpstream{}
	upTS := httptest.NewServer(up.handler())
	t.Cleanup(upTS.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("打开状态文件失败: %v", err)
	}
	jwk, err := freecode.GenerateJWK()
	if err != nil {
		t.Fatalf("生成 JWK 失败: %v", err)
	}
	for i := 0; i < accounts; i++ {
		if _, _, err := st.AddAccount(store.Account{
			Name:         "acc",
			RefreshToken: "rt-" + string(rune('a'+i)),
			DpopJWK:      jwk,
		}); err != nil {
			t.Fatalf("新增账号失败: %v", err)
		}
	}

	client := freecode.NewClient()
	client.AuthOrigin = upTS.URL
	client.APIOrigin = upTS.URL
	client.HTTP = upTS.Client()
	client.Identity = &freecode.Identity{Version: 1, Fingerprint: strings.Repeat("a", 43), Quality: "strong", Components: map[string]any{"hostname": "x"}}

	srv := New(Config{Store: st, Client: client, Version: "test"})
	gwTS := httptest.NewServer(srv.Handler())
	t.Cleanup(gwTS.Close)
	t.Cleanup(srv.Close)
	return &harness{upstream: up, ts: gwTS, srv: srv, store: st}
}

func (h *harness) do(t *testing.T, method, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, h.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if body != "" {
		req.Header.Set("content-type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应失败: %v", err)
	}
	return string(b)
}

func TestChatCompletionsNonStream(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"你好"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(readBody(t, resp)), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out["model"] != "free" || out["object"] != "chat.completion" {
		t.Fatalf("响应顶层字段不对: %v", out)
	}
	choice := out["choices"].([]any)[0].(map[string]any)
	if choice["message"].(map[string]any)["content"] != "你好！" {
		t.Fatalf("正文不对: %v", choice)
	}

	// 上游应该收到翻译后的 Anthropic 请求与桌面端协议头。
	h.upstream.mu.Lock()
	headers := h.upstream.lastHeaders
	body := h.upstream.lastBody
	h.upstream.mu.Unlock()
	if !strings.HasPrefix(headers.Get("Authorization"), "DPoP ") {
		t.Fatalf("Authorization 头不对: %q", headers.Get("Authorization"))
	}
	if headers.Get("dpop") == "" {
		t.Fatal("缺少 DPoP 自证头")
	}
	if headers.Get("x-freecode-surface") != "desktop" {
		t.Fatalf("x-freecode-surface 不对: %q", headers.Get("x-freecode-surface"))
	}
	if headers.Get("x-freecode-machine-identity") == "" {
		t.Fatal("缺少机器指纹头")
	}
	if headers.Get("x-freecode-conversation") == "" || headers.Get("x-freecode-conversation-created-at") == "" {
		t.Fatal("缺少会话头")
	}
	if body["model"] != "free" || body["max_tokens"] == nil {
		t.Fatalf("上游请求体不对: %v", body)
	}
}

func TestChatCompletionsStream(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	if ct := resp.Header.Get("content-type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type 不对: %q", ct)
	}
	body := readBody(t, resp)
	if !strings.Contains(body, `"content":"Hel"`) || !strings.Contains(body, `"content":"lo"`) {
		t.Fatalf("流式正文未翻译: %s", body)
	}
	if !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("缺少 finish_reason: %s", body)
	}
	if !strings.Contains(body, `"prompt_tokens":8`) {
		t.Fatalf("缺少 usage 分块: %s", body)
	}
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("流未以 [DONE] 结束: %s", body)
	}
}

func TestAnthropicMessagesPassthrough(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1/messages",
		`{"model":"freecode/gemini-neon","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	body := readBody(t, resp)
	if !strings.Contains(body, "event: content_block_delta") || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("SSE 未原样透传: %s", body)
	}
	h.upstream.mu.Lock()
	model := h.upstream.lastBody["model"]
	h.upstream.mu.Unlock()
	if model != "gemini-neon" {
		t.Fatalf("freecode/ 前缀应被剥离，得到 %v", model)
	}
}

func TestModelsEndpoint(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodGet, "/v1/models", "")
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	var out struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(readBody(t, resp)), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out.Object != "list" || len(out.Data) != 2 || out.Data[0].ID != "free" {
		t.Fatalf("/v1/models 不对: %+v", out)
	}
}

func TestUnknownModelRejected(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知模型应 404，得到 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	if !strings.Contains(readBody(t, resp), "model_not_found") {
		t.Fatal("错误码应为 model_not_found")
	}
	resp2 := h.do(t, http.MethodPost, "/v1/messages",
		`{"model":"nope","messages":[{"role":"user","content":"hi"}]}`)
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("Anthropic 面未知模型应 404，得到 %d", resp2.StatusCode)
	}
}

func TestAPIKeyEnforced(t *testing.T) {
	h := newHarness(t, 1)
	// 未签发密钥时回环放行。
	if resp := h.do(t, http.MethodGet, "/v1/models", ""); resp.StatusCode != 200 {
		t.Fatalf("回环无密钥应放行，得到 %d", resp.StatusCode)
	}
	key, err := h.store.CreateKey("t")
	if err != nil {
		t.Fatalf("签发密钥失败: %v", err)
	}
	resp := h.do(t, http.MethodGet, "/v1/models", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("签发密钥后无密钥请求应 401，得到 %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key.Key)
	okResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("带密钥请求失败: %v", err)
	}
	defer okResp.Body.Close()
	if okResp.StatusCode != 200 {
		t.Fatalf("带密钥请求应 200，得到 %d", okResp.StatusCode)
	}
}

func TestNoAccountsReturns502(t *testing.T) {
	h := newHarness(t, 0)
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("无账号应 502，得到 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	if !strings.Contains(readBody(t, resp), "没有可用账号") {
		t.Fatalf("错误提示不对: %s", readBody(t, resp))
	}
}

func TestFailoverToSecondAccount(t *testing.T) {
	h := newHarness(t, 2)
	h.upstream.failFirst = 1 // 第一次推理 500 → 换号重试成功
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("换号后应成功，得到 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	if !strings.Contains(readBody(t, resp), "你好") {
		t.Fatal("换号响应内容不对")
	}
	h.upstream.mu.Lock()
	calls := h.upstream.infCalls
	h.upstream.mu.Unlock()
	if calls != 2 {
		t.Fatalf("应调用上游 2 次（失败 + 换号），得到 %d", calls)
	}
	// 第一个账号应进入冷却。
	accounts := h.store.Accounts()
	until, reason := h.srv.Pool.Status(accounts[0].ID)
	if until.IsZero() || reason == "" {
		t.Fatalf("失败账号应冷却: until=%v reason=%q", until, reason)
	}
}

func TestRefreshTokenRotatesIntoStore(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1/messages",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	accounts := h.store.Accounts()
	if len(accounts) != 1 || accounts[0].RefreshToken != "rt-rotated" {
		t.Fatalf("轮换后的 refresh token 未回写: %+v", accounts)
	}
	h.upstream.mu.Lock()
	tokenCalls := h.upstream.tokenCalls
	h.upstream.mu.Unlock()
	if tokenCalls != 1 {
		t.Fatalf("access token 应只兑换一次（之后走缓存），得到 %d", tokenCalls)
	}
}

func TestAdminAuthAndDeviceFlowStart(t *testing.T) {
	h := newHarness(t, 1)
	// 未设口令：回环可用。
	if resp := h.do(t, http.MethodGet, "/api/status", ""); resp.StatusCode != 200 {
		t.Fatalf("回环访问管理接口应放行，得到 %d", resp.StatusCode)
	}
	body := readBody(t, h.do(t, http.MethodGet, "/api/status", ""))
	if !strings.Contains(body, `"identityQuality":"strong"`) {
		t.Fatalf("状态里缺少指纹质量: %s", body)
	}

	if err := h.store.SetAdminPassword("pw"); err != nil {
		t.Fatalf("设置口令失败: %v", err)
	}
	if resp := h.do(t, http.MethodGet, "/api/status", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("设口令后无口令请求应 401，得到 %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/status", nil)
	req.Header.Set("X-Admin-Password", "pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("带口令请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("带口令请求应 200，得到 %d", resp.StatusCode)
	}
}

func TestConsoleServed(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodGet, "/", "")
	if resp.StatusCode != 200 {
		t.Fatalf("控制台应可访问，得到 %d", resp.StatusCode)
	}
	body := readBody(t, resp)
	if !strings.Contains(body, "FreeCode2API") || !strings.Contains(body, "设备登录") {
		t.Fatalf("控制台内容不对: %.200s", body)
	}
}

func TestDeviceLoginFlow(t *testing.T) {
	h := newHarness(t, 0)
	resp := h.do(t, http.MethodPost, "/api/accounts/device", "")
	if resp.StatusCode != 200 {
		t.Fatalf("开始设备登录失败: %d %s", resp.StatusCode, readBody(t, resp))
	}
	var start struct {
		ID                      string `json:"id"`
		UserCode                string `json:"userCode"`
		VerificationURIComplete string `json:"verificationUriComplete"`
	}
	if err := json.Unmarshal([]byte(readBody(t, resp)), &start); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if start.ID == "" || start.UserCode != "ABCD1234" || !strings.Contains(start.VerificationURIComplete, "ABCD1234") {
		t.Fatalf("设备码响应不对: %+v", start)
	}

	poll := h.do(t, http.MethodGet, "/api/accounts/device/"+start.ID, "")
	if poll.StatusCode != 200 {
		t.Fatalf("轮询失败: %d %s", poll.StatusCode, readBody(t, poll))
	}
	var result struct {
		Status  string `json:"status"`
		Account struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"account"`
	}
	if err := json.Unmarshal([]byte(readBody(t, poll)), &result); err != nil {
		t.Fatalf("轮询响应解析失败: %v", err)
	}
	if result.Status != "ok" || result.Account.Email != "lizi@example.com" {
		t.Fatalf("设备登录结果不对: %+v", result)
	}
	accounts := h.store.Accounts()
	if len(accounts) != 1 || accounts[0].RefreshToken != "rt-rotated" {
		// 兑换后立刻调用 get-session 会触发一次 refresh 轮换，因此是 rt-rotated。
		t.Fatalf("账号未入库或凭据不对: %+v", accounts)
	}
	if accounts[0].DpopJWK == nil || !accounts[0].DpopJWK.Valid() {
		t.Fatal("账号未保存 DPoP 私钥")
	}
	if cache := h.store.Models(); cache == nil || len(cache.Models) == 0 {
		t.Fatal("登录成功后应刷新模型目录")
	}
}

func TestAccountDisableAndDelete(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	req, _ := http.NewRequest(http.MethodPatch, h.ts.URL+"/api/accounts/"+acct.ID, strings.NewReader(`{"disabled":true}`))
	req.Header.Set("content-type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("停用请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("停用失败: %d", resp.StatusCode)
	}
	if got, _ := h.store.Account(acct.ID); !got.Disabled {
		t.Fatal("账号未停用")
	}
	// 停用后调度器不应再选到它。
	if picked := h.srv.Pool.Pick(nil); picked != nil {
		t.Fatalf("停用账号仍被选中: %+v", picked)
	}

	del, err := http.NewRequest(http.MethodDelete, h.ts.URL+"/api/accounts/"+acct.ID, nil)
	if err != nil {
		t.Fatalf("构造删除请求失败: %v", err)
	}
	delResp, err := http.DefaultClient.Do(del)
	if err != nil {
		t.Fatalf("删除请求失败: %v", err)
	}
	defer delResp.Body.Close()
	if delResp.StatusCode != 200 {
		t.Fatalf("删除失败: %d", delResp.StatusCode)
	}
	if len(h.store.Accounts()) != 0 {
		t.Fatal("账号未被删除")
	}
}

func TestKeyAdminEndpoints(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/api/keys", `{"name":"ci"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("签发密钥失败: %d %s", resp.StatusCode, readBody(t, resp))
	}
	var created struct {
		Key struct {
			ID  string `json:"id"`
			Key string `json:"key"`
		} `json:"key"`
	}
	if err := json.Unmarshal([]byte(readBody(t, resp)), &created); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if created.Key.Key == "" {
		t.Fatal("未返回密钥")
	}
	req, err := http.NewRequest(http.MethodDelete, h.ts.URL+"/api/keys/"+created.Key.ID, nil)
	if err != nil {
		t.Fatalf("构造删除请求失败: %v", err)
	}
	delResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("删除密钥失败: %v", err)
	}
	defer delResp.Body.Close()
	if delResp.StatusCode != 200 {
		t.Fatalf("删除密钥应 200，得到 %d", delResp.StatusCode)
	}
	if h.store.HasKeys() {
		t.Fatal("密钥未删除")
	}
}

func TestLogsRecorded(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("请求失败: %d", resp.StatusCode)
	}
	logs := h.srv.logs.Recent(10)
	if len(logs) != 1 || logs[0].Path != "/v1/chat/completions" || logs[0].Model != "free" {
		t.Fatalf("请求日志不对: %+v", logs)
	}
	if logs[0].PromptTokens != 10 || logs[0].CompletionTokens != 3 {
		t.Fatalf("日志 tokens 不对: %+v", logs[0])
	}
}

func TestLogoEndpoints(t *testing.T) {
	h := newHarness(t, 0)
	logo := h.do(t, http.MethodGet, "/logo.svg", "")
	if logo.StatusCode != 200 {
		t.Fatalf("logo 应可访问，得到 %d", logo.StatusCode)
	}
	if ct := logo.Header.Get("content-type"); !strings.Contains(ct, "svg") {
		t.Fatalf("logo content-type 不对: %q", ct)
	}
	if body := readBody(t, logo); !strings.Contains(body, "<svg") {
		t.Fatalf("logo 内容不对: %.80s", body)
	}
	ico := h.do(t, http.MethodGet, "/favicon.ico", "")
	if ico.StatusCode != 200 || ico.Header.Get("content-type") != "image/x-icon" {
		t.Fatalf("favicon 不对: %d %q", ico.StatusCode, ico.Header.Get("content-type"))
	}
	resp := h.do(t, http.MethodGet, "/", "")
	if body := readBody(t, resp); !strings.Contains(body, `src="/logo.svg"`) {
		t.Fatal("控制台未引用 logo")
	}
}

// newRecordingProxy 起一个能真实转发的普通 HTTP 代理（记录是否被用到）。
func newRecordingProxy(t *testing.T) (string, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if !r.URL.IsAbs() {
			http.Error(w, "not a proxy request", http.StatusBadRequest)
			return
		}
		out := r.Clone(r.Context())
		out.RequestURI = ""
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

func TestAccountProxyIsUsedForUpstream(t *testing.T) {
	h := newHarness(t, 1)
	proxyURL, hits := newRecordingProxy(t)
	acct := h.store.Accounts()[0]
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool {
		a.Proxy = proxyURL
		return true
	}); err != nil {
		t.Fatalf("绑定出口失败: %v", err)
	}

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		body := readBody(t, resp)
		t.Fatalf("走代理后请求应成功，得到 %d: %s", resp.StatusCode, body)
	}
	if atomic.LoadInt32(hits) == 0 {
		t.Fatal("账号绑定了出口，但上游请求没有走该出口")
	}
	// 出口健康台账应记为成功（连续失败 0）。
	if fails := h.srv.proxies.health.Fails(proxy.EgressKey(proxyURL)); fails != 0 {
		t.Fatalf("成功调用后出口失败计数应为 0，得到 %d", fails)
	}
}

func TestProxyPoolEndpoints(t *testing.T) {
	t.Setenv("FREECODE2API_PROXIES", "http://127.0.0.1:18080\nhttp://127.0.0.1:18081")
	h := newHarness(t, 2)

	// 建号时已按池轮询分配出口。
	accounts := h.store.Accounts()
	if len(accounts) != 2 {
		t.Fatalf("账号数不对: %d", len(accounts))
	}
	for _, a := range accounts {
		if a.Proxy == "" {
			t.Fatalf("新账号应自动分到出口: %+v", a)
		}
	}
	if accounts[0].Proxy == accounts[1].Proxy {
		t.Fatalf("两条账号应分到不同出口（轮询），得到 %s / %s", accounts[0].Proxy, accounts[1].Proxy)
	}

	body := readBody(t, h.do(t, http.MethodGet, "/api/proxies", ""))
	if !strings.Contains(body, `"configured":true`) || !strings.Contains(body, `"poolSize":2`) {
		t.Fatalf("/api/proxies 响应不对: %s", body)
	}
	if strings.Contains(body, "18080") == false {
		t.Fatalf("/api/proxies 未列出口: %s", body)
	}

	// 清掉一条账号的出口后 assign 应补回来。
	if err := h.store.UpdateAccount(accounts[0].ID, func(a *store.Account) bool { a.Proxy = ""; return true }); err != nil {
		t.Fatalf("清出口失败: %v", err)
	}
	assign := readBody(t, h.do(t, http.MethodPost, "/api/proxies/assign", `{}`))
	if !strings.Contains(assign, `"assigned":1`) {
		t.Fatalf("assign 应补 1 条出口: %s", assign)
	}
}

func TestAssignWithoutPoolRejected(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/api/proxies/assign", `{}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("未配置代理池应 400，得到 %d: %s", resp.StatusCode, readBody(t, resp))
	}
}

func TestAccountProxyPatchValidates(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	req, _ := http.NewRequest(http.MethodPatch, h.ts.URL+"/api/accounts/"+acct.ID,
		strings.NewReader(`{"proxy":"socks5://user:pw@127.0.0.1:1080"}`))
	req.Header.Set("content-type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("绑定出口请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("绑定合法出口应 200，得到 %d", resp.StatusCode)
	}
	if got, _ := h.store.Account(acct.ID); got.Proxy != "socks5://user:pw@127.0.0.1:1080" {
		t.Fatalf("出口未写入账号: %+v", got)
	}

	badReq, _ := http.NewRequest(http.MethodPatch, h.ts.URL+"/api/accounts/"+acct.ID, strings.NewReader(`{"proxy":"ftp://x:1"}`))
	badReq.Header.Set("content-type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("非法出口请求失败: %v", err)
	}
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法出口应 400，得到 %d", badResp.StatusCode)
	}
	if got, _ := h.store.Account(acct.ID); got.Proxy != "socks5://user:pw@127.0.0.1:1080" {
		t.Fatalf("非法出口不应覆盖原绑定: %+v", got)
	}
}

func TestPoolSkipsAccountWithCoolingProxy(t *testing.T) {
	proxyA, _ := newRecordingProxy(t)
	proxyB, _ := newRecordingProxy(t)
	t.Setenv("FREECODE2API_PROXIES", proxyA+"\n"+proxyB)
	h := newHarness(t, 2)
	accounts := h.store.Accounts()

	// 让第一个账号的出口进入冷却：调度应优先另一个账号。
	h.srv.proxies.report(accounts[0].Proxy, errors.New("出口断了"))
	if !h.srv.proxies.cooling(accounts[0].Proxy) {
		t.Fatal("出口应处于冷却")
	}
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("请求应成功，得到 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	logs := h.srv.logs.Recent(1)
	if len(logs) != 1 || logs[0].Account != accounts[1].ID {
		t.Fatalf("应优先使用出口未冷却的账号 %s，实际 %+v", accounts[1].ID, logs)
	}
	// 冷却清除后两个账号都能用。
	h.srv.proxies.report(accounts[0].Proxy, nil)
	if h.srv.proxies.cooling(accounts[0].Proxy) {
		t.Fatal("出口成功后应解除冷却")
	}
}

func TestExitLevelForbiddenKeepsAccount(t *testing.T) {
	proxyURL, _ := newRecordingProxy(t)
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool { a.Proxy = proxyURL; return true }); err != nil {
		t.Fatalf("绑定出口失败: %v", err)
	}
	h.upstream.forbidCode = "vpn_blocked"

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("上游 403 应透传 403，得到 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	got, _ := h.store.Account(acct.ID)
	if got.Blocked {
		t.Fatal("出口被判 VPN 不应把账号标为封禁")
	}
	if !h.srv.proxies.cooling(proxyURL) {
		t.Fatal("被判 VPN 的出口应进入冷却")
	}
}

func TestAccountLevelForbiddenBlocksAccount(t *testing.T) {
	h := newHarness(t, 1)
	h.upstream.forbidCode = "social_login_required"
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("应透传 403，得到 %d", resp.StatusCode)
	}
	acct := h.store.Accounts()[0]
	if !acct.Blocked {
		t.Fatal("账号级 403 应把账号标为封禁")
	}
	if acct.BlockReason == "" {
		t.Fatal("封禁原因未记录")
	}
}

func TestGeminiModelsList(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodGet, "/v1beta/models", "")
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	body := readBody(t, resp)
	if !strings.Contains(body, "models/free") || !strings.Contains(body, "generateContent") {
		t.Fatalf("/v1beta/models 响应不对: %s", body)
	}
}

func TestGeminiGenerateContent(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1beta/models/free:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"你好"}]}],"generationConfig":{"maxOutputTokens":64}}`)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(readBody(t, resp)), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	cand := out["candidates"].([]any)[0].(map[string]any)
	if cand["finishReason"] != "STOP" {
		t.Fatalf("finishReason 不对: %v", cand["finishReason"])
	}
	parts := cand["content"].(map[string]any)["parts"].([]any)
	if parts[0].(map[string]any)["text"] != "你好！" {
		t.Fatalf("正文不对: %v", parts)
	}
	if out["modelVersion"] != "free" {
		t.Fatalf("modelVersion 不对: %v", out["modelVersion"])
	}
	usage := out["usageMetadata"].(map[string]any)
	if usage["promptTokenCount"] != float64(10) || usage["candidatesTokenCount"] != float64(3) {
		t.Fatalf("usageMetadata 不对: %v", usage)
	}

	// 上游收到的仍是 Anthropic 协议请求（不是 /v1beta 上游）。
	h.upstream.mu.Lock()
	body := h.upstream.lastBody
	headers := h.upstream.lastHeaders
	h.upstream.mu.Unlock()
	if body["model"] != "free" || body["max_tokens"] != float64(64) {
		t.Fatalf("上游请求体不对: %v", body)
	}
	if msgs, _ := body["messages"].([]any); len(msgs) != 1 {
		t.Fatalf("上游 messages 不对: %v", body["messages"])
	}
	if headers.Get("x-freecode-surface") != "desktop" {
		t.Fatalf("缺少桌面端协议头: %q", headers.Get("x-freecode-surface"))
	}
}

func TestGeminiStreamGenerateContent(t *testing.T) {
	h := newHarness(t, 1)
	resp := h.do(t, http.MethodPost, "/v1beta/models/free:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 %d: %s", resp.StatusCode, readBody(t, resp))
	}
	if ct := resp.Header.Get("content-type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type 不对: %q", ct)
	}
	body := readBody(t, resp)
	if !strings.Contains(body, `"text":"Hel"`) || !strings.Contains(body, `"text":"lo"`) {
		t.Fatalf("流式正文未翻译: %s", body)
	}
	if !strings.Contains(body, `"finishReason":"STOP"`) {
		t.Fatalf("缺少 finishReason: %s", body)
	}
	if !strings.Contains(body, `"usageMetadata"`) {
		t.Fatalf("缺少 usageMetadata: %s", body)
	}
}

func TestGeminiAuthViaQueryAndHeader(t *testing.T) {
	h := newHarness(t, 1)
	key, err := h.store.CreateKey("gem")
	if err != nil {
		t.Fatalf("签发密钥失败: %v", err)
	}
	// 无密钥 → 401（Gemini 风格错误体）。
	unauth := h.do(t, http.MethodPost, "/v1beta/models/free:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无密钥应 401，得到 %d", unauth.StatusCode)
	}
	if !strings.Contains(readBody(t, unauth), "UNAUTHENTICATED") {
		t.Fatal("应返回 Gemini 风格错误状态")
	}
	// ?key= 放行。
	ok := h.do(t, http.MethodPost, "/v1beta/models/free:generateContent?key="+key.Key,
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if ok.StatusCode != 200 {
		t.Fatalf("?key= 应放行，得到 %d: %s", ok.StatusCode, readBody(t, ok))
	}
	// x-goog-api-key 放行。
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/v1beta/models", nil)
	req.Header.Set("x-goog-api-key", key.Key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("x-goog-api-key 应放行，得到 %d", resp.StatusCode)
	}
}

func TestGeminiUnknownModelAndMethod(t *testing.T) {
	h := newHarness(t, 1)
	bad := h.do(t, http.MethodPost, "/v1beta/models/nope:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if bad.StatusCode != http.StatusNotFound {
		t.Fatalf("未知模型应 404，得到 %d", bad.StatusCode)
	}
	if !strings.Contains(readBody(t, bad), "NOT_FOUND") {
		t.Fatal("应返回 NOT_FOUND 错误状态")
	}
	badAction := h.do(t, http.MethodPost, "/v1beta/models/free:embedContent", `{}`)
	if badAction.StatusCode != http.StatusNotFound {
		t.Fatalf("未知方法应 404，得到 %d", badAction.StatusCode)
	}
}

func TestConsoleAssetsAndCSP(t *testing.T) {
	h := newHarness(t, 1)
	page := h.do(t, http.MethodGet, "/", "")
	if page.StatusCode != 200 {
		t.Fatalf("控制台应可访问，得到 %d", page.StatusCode)
	}
	csp := page.Header.Get("content-security-policy")
	if !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("缺少 CSP 头: %q", csp)
	}
	body := readBody(t, page)
	// 不能有内联脚本 / 内联事件处理器（CSP 会拦）。
	if strings.Contains(body, "onclick=") || strings.Contains(body, "<script>") {
		t.Fatal("控制台 HTML 不应包含内联脚本或内联事件处理器")
	}
	if !strings.Contains(body, `src="/js/app.js"`) || !strings.Contains(body, `href="/style.css"`) {
		t.Fatal("控制台应引用外置 app.js 与 style.css")
	}
	// 六个标签页都在。
	for _, tab := range []string{"概览", "账号池", "出口代理", "密钥", "日志", "设置"} {
		if !strings.Contains(body, tab) {
			t.Fatalf("控制台缺少标签页：%s", tab)
		}
	}

	css := h.do(t, http.MethodGet, "/style.css", "")
	if css.StatusCode != 200 || !strings.Contains(css.Header.Get("content-type"), "text/css") {
		t.Fatalf("style.css 不对: %d %q", css.StatusCode, css.Header.Get("content-type"))
	}
	if !strings.Contains(readBody(t, css), "data-theme") {
		t.Fatal("style.css 缺少主题令牌")
	}
	for _, js := range []string{"/js/app.js", "/js/api.js", "/js/dom.js", "/js/views.js", "/js/theme-boot.js"} {
		resp := h.do(t, http.MethodGet, js, "")
		if resp.StatusCode != 200 {
			t.Fatalf("%s 应可访问，得到 %d", js, resp.StatusCode)
		}
		if ct := resp.Header.Get("content-type"); !strings.Contains(ct, "javascript") {
			t.Fatalf("%s content-type 不对: %q", js, ct)
		}
		_ = readBody(t, resp)
	}
	if resp := h.do(t, http.MethodGet, "/js/not-exist.js", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("不存在的脚本应 404，得到 %d", resp.StatusCode)
	}
	if resp := h.do(t, http.MethodGet, "/admin", ""); resp.StatusCode != 200 {
		t.Fatalf("/admin 也应提供控制台，得到 %d", resp.StatusCode)
	}
}

func TestAccountViewsIncludeProxyLabel(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool {
		a.Proxy = "socks5://user:secret@127.0.0.1:1080"
		return true
	}); err != nil {
		t.Fatalf("绑定出口失败: %v", err)
	}
	body := readBody(t, h.do(t, http.MethodGet, "/api/accounts", ""))
	if !strings.Contains(body, "127.0.0.1:1080") {
		t.Fatalf("账号视图应带出口标签: %s", body)
	}
	if strings.Contains(body, "secret") {
		t.Fatal("账号视图不能泄漏代理凭据")
	}
}

func TestPickExitSkipsDeadExit(t *testing.T) {
	proxyA, _ := newRecordingProxy(t)
	proxyB, _ := newRecordingProxy(t)
	t.Setenv("FREECODE2API_PROXIES", proxyA+"\n"+proxyB)
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool { a.Proxy = proxyB; return true }); err != nil {
		t.Fatalf("绑定出口失败: %v", err)
	}

	// proxyA 判过 vpn_blocked：不该再分给新账号，池里只剩 proxyB。
	h.srv.proxies.report(proxyA, errors.New("上游请求: HTTP 403 (vpn_blocked)"))
	for i := 0; i < 4; i++ {
		if got := h.srv.proxies.pickExit(); got != proxyB {
			t.Fatalf("pickExit = %q，期望 %q（应跳过已失败的出口）", got, proxyB)
		}
	}

	// 控制台视图把这条件标成 retired。
	views := h.srv.proxies.views(h.store.Accounts())
	seen := false
	for _, v := range views {
		if v["label"] == proxy.Label(proxyA) {
			seen = true
			if v["retired"] != true {
				t.Fatalf("失败且无账号的出口应标 retired: %+v", v)
			}
		}
	}
	if !seen {
		t.Fatal("视图里找不到 proxyA")
	}
}

// 目录刷新失败后 60s 内不再打上游（否则每个 /v1/models 都打一次）。
func TestCatalogRefreshBacksOffAfterFailure(t *testing.T) {
	h := newHarness(t, 1)
	h.upstream.mu.Lock()
	h.upstream.catalogFail = true
	h.upstream.mu.Unlock()

	resp := h.do(t, http.MethodGet, "/v1/models", "")
	resp.Body.Close()
	h.upstream.mu.Lock()
	first := h.upstream.catalogCalls
	h.upstream.mu.Unlock()
	if first == 0 {
		t.Fatal("第一次应真的试过刷目录")
	}
	for i := 0; i < 2; i++ {
		resp := h.do(t, http.MethodGet, "/v1/models", "")
		resp.Body.Close()
	}
	h.upstream.mu.Lock()
	after := h.upstream.catalogCalls
	h.upstream.mu.Unlock()
	if after != first {
		t.Fatalf("退避期内又打了上游：%d → %d 次", first, after)
	}
}

// 被判 vpn_blocked 的出口要落盘，重启（重建 Server）后仍不再分配给新账号。
func TestDeadExitRetiredAcrossRestart(t *testing.T) {
	proxyA, _ := newRecordingProxy(t)
	proxyB, _ := newRecordingProxy(t)
	t.Setenv("FREECODE2API_PROXIES", proxyA+"\n"+proxyB)
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool { a.Proxy = proxyA; return true }); err != nil {
		t.Fatalf("绑定出口失败: %v", err)
	}
	h.upstream.forbidCode = "vpn_blocked"

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()

	if got := h.store.RetiredExits(); len(got) != 1 || got[0] != proxy.EgressKey(proxyA) {
		t.Fatalf("死出口未落盘: %v", got)
	}

	// 重建 Server（等价于重启进程）：健康台账是空的，但死出口名单从状态文件恢复。
	restarted := New(Config{Store: h.store, Client: h.srv.Client, Version: "test"})
	t.Cleanup(restarted.Close)
	if got := restarted.proxies.pickExit(); got != proxyB {
		t.Fatalf("重启后 pickExit = %q，期望 %q", got, proxyB)
	}
}

// 绑在死出口上的账号要自动换到可用出口：优先换成没人用的那条。
func TestRebindOffDeadExit(t *testing.T) {
	proxyA, _ := newRecordingProxy(t)
	proxyB, _ := newRecordingProxy(t)
	proxyC, _ := newRecordingProxy(t)
	t.Setenv("FREECODE2API_PROXIES", proxyA+"\n"+proxyB+"\n"+proxyC)
	h := newHarness(t, 2)
	accounts := h.store.Accounts()
	// acc0 绑死出口 A，acc1 占着 B，C 是空位。
	if err := h.store.UpdateAccount(accounts[0].ID, func(a *store.Account) bool { a.Proxy = proxyA; return true }); err != nil {
		t.Fatalf("绑定失败: %v", err)
	}
	if err := h.store.UpdateAccount(accounts[1].ID, func(a *store.Account) bool { a.Proxy = proxyB; return true }); err != nil {
		t.Fatalf("绑定失败: %v", err)
	}
	h.srv.proxies.report(proxyA, errors.New("上游请求: HTTP 403 (vpn_blocked)"))

	if !h.srv.rebindOffDeadExit(accounts[0].ID) {
		t.Fatal("绑在死出口上的账号应被换出口")
	}
	got, _ := h.store.Account(accounts[0].ID)
	if got.Proxy != proxyC {
		t.Fatalf("应换到空位 %q，实际 %q", proxyC, got.Proxy)
	}
	// 非死出口上的账号不该被换。
	if h.srv.rebindOffDeadExit(accounts[1].ID) {
		t.Fatal("健康出口上的账号不应被换出口")
	}
}

// 重启后仍绑在死出口上的存量账号会在启动时被换走。
func TestDeadExitRebindsAccountOnStartup(t *testing.T) {
	proxyA, _ := newRecordingProxy(t)
	proxyB, _ := newRecordingProxy(t)
	t.Setenv("FREECODE2API_PROXIES", proxyA+"\n"+proxyB)
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool { a.Proxy = proxyA; return true }); err != nil {
		t.Fatalf("绑定失败: %v", err)
	}
	h.upstream.forbidCode = "vpn_blocked"
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()

	// 模拟重启：重建 Server（状态文件里留着死出口记录与旧绑定）。
	restarted := New(Config{Store: h.store, Client: h.srv.Client, Version: "test"})
	t.Cleanup(restarted.Close)
	got, _ := h.store.Account(acct.ID)
	if got.Proxy != proxyB {
		t.Fatalf("重启后账号应已换到 %q，实际 %q", proxyB, got.Proxy)
	}
}

// 身份档案：换一代身份 = 新指纹 + 新安装号，整份头都跟着变；
// 绑了档案的账号不能静默改出口；指纹与档案不一致时报漂移。
func TestIdentityProfileBinding(t *testing.T) {
	proxyA, _ := newRecordingProxy(t)
	proxyB, _ := newRecordingProxy(t)
	t.Setenv("FREECODE2API_PROXIES", proxyA+"\n"+proxyB)
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]

	rot := func() map[string]any {
		resp := h.do(t, http.MethodPost, "/api/accounts/"+acct.ID+"/rotate-identity", "")
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("换身份应 200，得到 %d: %s", resp.StatusCode, readBody(t, resp))
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	first := rot()
	p1, _ := h.store.Account(acct.ID)
	if p1.Profile == nil || p1.Profile.Epoch != 1 {
		t.Fatalf("档案未建立: %+v", p1)
	}

	// 发一次请求：安装号与设备指纹都必须来自档案（不是主机的）。
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()
	h.upstream.mu.Lock()
	hdrs := h.upstream.lastHeaders
	h.upstream.mu.Unlock()
	if got := hdrs.Get("x-freecode-installation"); got != p1.Profile.InstallID {
		t.Fatalf("安装号应来自档案 %q，实际 %q", p1.Profile.InstallID, got)
	}
	if hdrs.Get("x-freecode-machine-identity") == "" {
		t.Fatal("缺 x-freecode-machine-identity")
	}

	// 绑了档案的账号不能静默改出口。
	bad := h.do(t, http.MethodPatch, "/api/accounts/"+acct.ID, `{"proxy":"`+proxy.Label(proxyB)+`"}`)
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("改出口应被拒（identity_bound），得到 %d", bad.StatusCode)
	}

	// 再换一代：epoch 递增，指纹/安装号都变。
	second := rot()
	p2, _ := h.store.Account(acct.ID)
	if p2.Profile.Epoch != 2 || p2.Profile.DeviceSalt == p1.Profile.DeviceSalt {
		t.Fatalf("epoch/盐未变: %+v", p2.Profile)
	}
	if first["fingerprint"] == second["fingerprint"] || first["installId"] == second["installId"] {
		t.Fatalf("换身份后指纹与安装号应变化: %v / %v", first, second)
	}

	// 指纹被改过（环境漂移/人工篡改）→ 漂移告警。
	tampered := *p2.Profile
	tampered.Fingerprint = strings.Repeat("b", 43)
	if err := h.store.SetProfile(acct.ID, &tampered); err != nil {
		t.Fatalf("写档案失败: %v", err)
	}
	if drift := h.srv.identityDrift(); drift[acct.ID] == "" {
		t.Fatalf("指纹不一致应报漂移: %v", drift)
	}
}

// 同一会话两次请求：落同一账号，且上游看到的会话 id / created-at 复用（吃前缀缓存）。
func TestConversationAffinitySticky(t *testing.T) {
	h := newHarness(t, 3)
	body := `{"model":"free","messages":[{"role":"user","content":"hi"}]}`
	for i := 0; i < 2; i++ {
		resp := h.do(t, http.MethodPost, "/v1/chat/completions", body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("请求应成功，得到 %d", resp.StatusCode)
		}
	}
	logs := h.srv.logs.Recent(2)
	if len(logs) != 2 || logs[0].Account != logs[1].Account {
		t.Fatalf("同一会话应落同一账号，实际 %+v", logs)
	}
	h.upstream.mu.Lock()
	ids, created := append([]string(nil), h.upstream.convIDs...), append([]string(nil), h.upstream.convCreated...)
	h.upstream.mu.Unlock()
	if len(ids) != 2 || ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("上游会话 id 应复用: %v", ids)
	}
	if created[0] != created[1] {
		t.Fatalf("created-at 应复用: %v", created)
	}

	// 不同会话 → 会话 id 不同（轮询到别的账号）。
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"another"}]}`)
	resp.Body.Close()
	h.upstream.mu.Lock()
	last := h.upstream.convIDs[len(h.upstream.convIDs)-1]
	h.upstream.mu.Unlock()
	if last == ids[0] {
		t.Fatal("不同会话不应复用同一个上游会话 id")
	}

	// 账号不可用后亲和解除，会话由其它账号接管。
	acctID := logs[0].Account
	if err := h.store.UpdateAccount(acctID, func(a *store.Account) bool { a.Disabled = true; return true }); err != nil {
		t.Fatal(err)
	}
	resp = h.do(t, http.MethodPost, "/v1/chat/completions", body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("换号接管应成功，得到 %d", resp.StatusCode)
	}
	logs = h.srv.logs.Recent(1)
	if logs[0].Account == acctID {
		t.Fatalf("停用的账号不应被选中: %+v", logs)
	}
}

// 未知上游错误码进台账、指标有计数、请求日志落 JSONL 文件。
func TestUnknownCodeLedgerMetricsAndLogSink(t *testing.T) {
	h := newHarness(t, 1)
	h.upstream.forbidCode = "mystery_code"
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()

	codes := h.srv.ledger.list()
	if len(codes) != 1 || codes[0].Code != "mystery_code" || codes[0].Count != 1 {
		t.Fatalf("未知错误码应进台账: %+v", codes)
	}

	mresp := h.do(t, http.MethodGet, "/metrics", "")
	defer mresp.Body.Close()
	body := readBody(t, mresp)
	if mresp.StatusCode != 200 || !strings.Contains(body, "freecode2api_requests_total") ||
		!strings.Contains(body, `code="mystery_code"`) {
		t.Fatalf("/metrics 内容不符合预期: %s", body)
	}

	raw, err := os.ReadFile(filepath.Join(filepath.Dir(h.store.Path()), "requests.jsonl"))
	if err != nil {
		t.Fatalf("请求日志未落盘: %v", err)
	}
	if !strings.Contains(string(raw), `"path":"/v1/chat/completions"`) {
		t.Fatalf("JSONL 内容不符合预期: %s", raw)
	}
}

// 管理会话：口令换短期 token；签发密钥后列表只回前缀不回明文；排空拒新请求。
func TestAdminSessionKeysMaskingAndDrain(t *testing.T) {
	h := newHarness(t, 1)
	if err := h.store.SetAdminPassword("pw-secret"); err != nil {
		t.Fatal(err)
	}
	// 没凭证 → 401
	if resp := h.do(t, http.MethodGet, "/api/status", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无凭证应 401，得到 %d", resp.StatusCode)
	}
	// 错口令 → 401
	if resp := h.do(t, http.MethodPost, "/api/session", `{"password":"wrong"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("错口令应 401，得到 %d", resp.StatusCode)
	}
	// 对口令 → token
	sresp := h.do(t, http.MethodPost, "/api/session", `{"password":"pw-secret"}`)
	defer sresp.Body.Close()
	var sess struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(sresp.Body).Decode(&sess)
	if sess.Token == "" {
		t.Fatalf("未签发会话 token: %d", sresp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/status", nil)
	req.Header.Set("X-Admin-Token", sess.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("带 token 请求失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("有效 token 应放行，得到 %d", resp.StatusCode)
	}

	// 签发密钥：明文只在创建响应里；列表只有前缀
	adminDo := func(method, path, body string) *http.Response {
		req, _ := http.NewRequest(method, h.ts.URL+path, strings.NewReader(body))
		req.Header.Set("X-Admin-Token", sess.Token)
		req.Header.Set("content-type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("管理请求失败: %v", err)
		}
		return resp
	}
	kresp := adminDo(http.MethodPost, "/api/keys", `{"name":"k1"}`)
	defer kresp.Body.Close()
	var created struct {
		Key struct {
			Key    string `json:"key"`
			Prefix string `json:"prefix"`
		} `json:"key"`
	}
	_ = json.NewDecoder(kresp.Body).Decode(&created)
	if created.Key.Key == "" {
		t.Fatal("签发应返回一次明文")
	}
	lresp := adminDo(http.MethodGet, "/api/keys", "")
	defer lresp.Body.Close()
	body := readBody(t, lresp)
	if strings.Contains(body, created.Key.Key) {
		t.Fatalf("列表不应回明文密钥: %s", body)
	}

	// 排空后除 /healthz 外一律 503
	h.srv.Drain()
	dresp := h.do(t, http.MethodPost, "/v1/chat/completions", `{"model":"free","messages":[]}`)
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("排空中应 503，得到 %d", dresp.StatusCode)
	}
	hresp := h.do(t, http.MethodGet, "/healthz", "")
	hresp.Body.Close()
	if hresp.StatusCode != 200 {
		t.Fatalf("健康检查在排空中仍应 200，得到 %d", hresp.StatusCode)
	}
}

// /api/stats 聚合请求数 / token / 按模型 / 24h 分桶。
func TestStatsEndpoint(t *testing.T) {
	h := newHarness(t, 1)
	for i := 0; i < 2; i++ {
		resp := h.do(t, http.MethodPost, "/v1/chat/completions",
			`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
		resp.Body.Close()
	}
	resp := h.do(t, http.MethodGet, "/api/stats", "")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/api/stats 应 200，得到 %d", resp.StatusCode)
	}
	var out struct {
		Totals struct {
			Requests   int64 `json:"requests"`
			Prompt     int64 `json:"promptTokens"`
			Completion int64 `json:"completionTokens"`
		} `json:"totals"`
		ByModel []struct {
			Key      string `json:"key"`
			Requests int64  `json:"requests"`
		} `json:"byModel"`
		Hourly []struct {
			Requests int64 `json:"requests"`
		} `json:"hourly"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if out.Totals.Requests != 2 || out.Totals.Prompt == 0 {
		t.Fatalf("总量不对: %+v", out.Totals)
	}
	if len(out.ByModel) != 1 || out.ByModel[0].Key != "free" || out.ByModel[0].Requests != 2 {
		t.Fatalf("按模型统计不对: %+v", out.ByModel)
	}
	if len(out.Hourly) == 0 || out.Hourly[0].Requests != 2 {
		t.Fatalf("24h 分桶不对: %+v", out.Hourly)
	}
}

// 密钥级用量归属 + 每密钥每分钟配额。
func TestKeyUsageAndRPM(t *testing.T) {
	h := newHarness(t, 1)
	k, err := h.store.CreateKey("k1")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetKeyRPM(k.ID, 2); err != nil {
		t.Fatal(err)
	}
	do := func() int {
		req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"free","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+k.Key)
		req.Header.Set("content-type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if got := do(); got != 200 {
		t.Fatalf("第一次应 200，得到 %d", got)
	}
	// 用量记到这把密钥上
	resp := h.do(t, http.MethodGet, "/api/stats", "")
	var stats struct {
		ByKey []struct {
			Key      string `json:"key"`
			Requests int64  `json:"requests"`
		} `json:"byKey"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&stats)
	resp.Body.Close()
	if len(stats.ByKey) != 1 || stats.ByKey[0].Key != k.ID || stats.ByKey[0].Requests != 1 {
		t.Fatalf("密钥用量归属不对: %+v", stats.ByKey)
	}
	// 每分钟 2 次的配额：第 3 次应 429
	do()
	if got := do(); got != http.StatusTooManyRequests {
		t.Fatalf("超出 RPM 配额应 429，得到 %d", got)
	}
}

// 没有绑出口（全局出口）的多个账号也能各自换身份：ExitKey 空不算冲突。
func TestRotateIdentityWithoutProxyMultipleAccounts(t *testing.T) {
	h := newHarness(t, 2) // harness 默认不配代理池 → 账号 Proxy 为空
	for _, a := range h.store.Accounts() {
		resp := h.do(t, http.MethodPost, "/api/accounts/"+a.ID+"/rotate-identity", "")
		body := readBody(t, resp)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s 换身份失败: %d %s", a.ID, resp.StatusCode, body)
		}
		got, _ := h.store.Account(a.ID)
		if got.Profile == nil || got.Profile.ExitKey != "" {
			t.Fatalf("无出口账号的档案 ExitKey 应为空: %+v", got.Profile)
		}
	}
}

// 当日额度用尽（429 model_user_daily_budget_exhausted）要冷却到重置时间，不是 45s。
func TestDailyBudgetCooldownParsing(t *testing.T) {
	cases := []struct {
		msg  string
		want time.Duration
	}{
		{"You've used your daily allowance. It resets in 9h 26m.", 9*time.Hour + 27*time.Minute},
		{"resets in 30m", 31 * time.Minute},
		{"resets in 2h", 2*time.Hour + time.Minute},
		{"no time here", time.Hour},
	}
	for _, c := range cases {
		if got := dailyBudgetCooldown(c.msg); got != c.want {
			t.Fatalf("dailyBudgetCooldown(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
}

// 账号额度与模型凭证管理接口。
func TestAccountUsageAndVoucher(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]

	resp := h.do(t, http.MethodGet, "/api/accounts/"+acct.ID+"/usage", "")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("usage 应 200，得到 %d", resp.StatusCode)
	}
	var out struct {
		Usage   map[string]any `json:"usage"`
		Voucher struct {
			NextClaimableVoucherID string `json:"nextClaimableVoucherId"`
		} `json:"ergoVoucher"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	totals, _ := out.Usage["totals"].(map[string]any)
	if totals == nil || totals["tokens"].(float64) != 3400 {
		t.Fatalf("usage 不对: %+v", out.Usage)
	}
	if out.Voucher.NextClaimableVoucherID != "v-test" {
		t.Fatalf("凭证信息不对: %+v", out.Voucher)
	}

	cresp := h.do(t, http.MethodPost, "/api/accounts/"+acct.ID+"/claim-voucher", "")
	cresp.Body.Close()
	if cresp.StatusCode != 200 {
		t.Fatalf("领取凭证应 200，得到 %d", cresp.StatusCode)
	}
}

// X-Freecode-Account 头：优先用指定账号（运维/调试用），账号不可用时仍换号。
func TestAccountPinHeader(t *testing.T) {
	h := newHarness(t, 2)
	accounts := h.store.Accounts()
	want := accounts[1].ID
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"free","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("X-Freecode-Account", want)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("应 200，得到 %d", resp.StatusCode)
	}
	logs := h.srv.logs.Recent(1)
	if len(logs) != 1 || logs[0].Account != want {
		t.Fatalf("应命中指定账号 %s，实际 %+v", want, logs)
	}
}

// free 日额度用尽（429 model_user_daily_budget_exhausted）且账号目录有 ergo：
// 同一账号换 ergo 重试同一请求，账号不进冷却。
func TestFreeBudgetExhaustedFallsBackToErgo(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	h.upstream.mu.Lock()
	h.upstream.dailyBudgetExhausted = true
	h.upstream.ergoAvailable = true
	h.upstream.mu.Unlock()

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	body := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("应回退 ergo 后 200，得到 %d: %s", resp.StatusCode, body)
	}
	h.upstream.mu.Lock()
	sentModel, _ := h.upstream.lastBody["model"].(string)
	h.upstream.mu.Unlock()
	if sentModel != "ergo" {
		t.Fatalf("上游收到的模型应为 ergo，实际 %q", sentModel)
	}
	// 客户端能看到回退：响应头 + 日志里 servedModel。
	if resp.Header.Get("x-freecode-upstream-model") != "ergo" || resp.Header.Get("x-freecode-model-fallback") != "free->ergo" {
		t.Fatalf("回退响应头不对: %v", resp.Header)
	}
	logs := h.srv.logs.Recent(1)
	if len(logs) != 1 || logs[0].Status != 200 || logs[0].Account != acct.ID {
		t.Fatalf("日志不对: %+v", logs)
	}
	if logs[0].Model != "free" || logs[0].ServedModel != "ergo" {
		t.Fatalf("日志应记请求模型 free + servedModel ergo，实际 %+v", logs[0])
	}
	if until, reason := h.srv.Pool.Status(acct.ID); !until.IsZero() {
		t.Fatalf("回退成功的账号不应进冷却: %v %s", until, reason)
	}
}

// 没有 ergo 凭证的账号：429 走原路（透传/冷却换号），不会去试 ergo。
func TestFreeBudgetExhaustedWithoutErgoDoesNotFallback(t *testing.T) {
	h := newHarness(t, 1)
	h.upstream.mu.Lock()
	h.upstream.dailyBudgetExhausted = true
	h.upstream.mu.Unlock()

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("应透传 429，得到 %d", resp.StatusCode)
	}
	h.upstream.mu.Lock()
	sentModel, _ := h.upstream.lastBody["model"].(string)
	h.upstream.mu.Unlock()
	if sentModel != "free" {
		t.Fatalf("无 ergo 时不应改写模型，实际 %q", sentModel)
	}
}

// 回退也失败时：错误响应也带 fallback 头，客户端知道试过 ergo。
func TestErgoFallbackFailedStillReportsHeader(t *testing.T) {
	h := newHarness(t, 1)
	h.upstream.mu.Lock()
	h.upstream.dailyBudgetExhausted = true
	h.upstream.ergoAvailable = true
	h.upstream.ergoExhausted = true
	h.upstream.mu.Unlock()

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("应透传 429，得到 %d", resp.StatusCode)
	}
	if got := resp.Header.Get("x-freecode-model-fallback"); got != "free->ergo (failed)" {
		t.Fatalf("回退失败头不对: %q", got)
	}
	if got := resp.Header.Get("x-freecode-upstream-model"); got != "ergo" {
		t.Fatalf("回退失败时上游模型头应为 ergo，得到 %q", got)
	}
}

// /v1/models 合并账号目录里才有的模型（例如只有某个账号有 ergo 凭证）。
func TestModelsIncludeAccountOnlyModels(t *testing.T) {
	h := newHarness(t, 1)
	if err := h.store.SaveModels(store.ModelsCache{
		Models:       []freecode.CatalogModel{{ID: "free", Label: "DeepSeek"}},
		DefaultModel: "free",
	}); err != nil {
		t.Fatal(err)
	}
	acct := h.store.Accounts()[0]
	h.srv.capMu.Lock()
	h.srv.capabilities = map[string]*modelCapability{
		acct.ID: {models: map[string]string{"ergo": "Ergo"}, expires: time.Now().Add(time.Hour)},
	}
	h.srv.capMu.Unlock()

	resp := h.do(t, http.MethodGet, "/v1/models", "")
	body := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("应 200，得到 %d", resp.StatusCode)
	}
	if !strings.Contains(body, `"id":"ergo"`) {
		t.Fatalf("/v1/models 应包含账号目录里的 ergo: %s", body)
	}
	if !strings.Contains(body, `"id":"free"`) {
		t.Fatalf("/v1/models 丢了 free: %s", body)
	}
}

// 只在部分账号有的模型（ergo）：只从有该模型的账号里选。
func TestRestrictedModelRoutesToCapableAccount(t *testing.T) {
	h := newHarness(t, 2)
	accounts := h.store.Accounts()
	// 全局目录只有 free（ergo 不是全局模型）。
	if err := h.store.SaveModels(store.ModelsCache{
		Models:       []freecode.CatalogModel{{ID: "free", Label: "DeepSeek"}},
		DefaultModel: "free",
	}); err != nil {
		t.Fatal(err)
	}
	// 只有 accounts[1] 有 ergo 凭证。
	h.srv.capMu.Lock()
	h.srv.capabilities = map[string]*modelCapability{
		accounts[0].ID: {models: map[string]string{"free": "DeepSeek"}, expires: time.Now().Add(time.Hour)},
		accounts[1].ID: {models: map[string]string{"free": "DeepSeek", "ergo": "Ergo"}, expires: time.Now().Add(time.Hour)},
	}
	h.srv.capMu.Unlock()

	for i := 0; i < 3; i++ {
		resp := h.do(t, http.MethodPost, "/v1/chat/completions",
			`{"model":"ergo","messages":[{"role":"user","content":"hi"}]}`)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("应路由到有 ergo 的账号，得到 %d", resp.StatusCode)
		}
		logs := h.srv.logs.Recent(1)
		if logs[0].Account != accounts[1].ID {
			t.Fatalf("ergo 请求应落在有凭证的账号 %s，实际 %s", accounts[1].ID, logs[0].Account)
		}
	}
}

// 账号没有该模型（403 unsupported_model_route）：换号但不冷却、不封号。
func TestModelUnavailableSwitchesAccountWithoutCooldown(t *testing.T) {
	if !isModelUnavailable(&freecode.HTTPError{Status: http.StatusForbidden, Code: "unsupported_model_route"}) {
		t.Fatal("unsupported_model_route 应判为模型不可用")
	}
	if isExitLevelForbidden(&freecode.HTTPError{Status: http.StatusForbidden, Code: "unsupported_model_route"}) {
		t.Fatal("模型不可用不应再按出口问题处理（不能冷却出口）")
	}
}

// 模型不可用（403 unsupported_model_route）不消耗换号次数：5 个账号都会试到，不是 4 个就停。
func TestModelUnavailableDoesNotConsumeAttempts(t *testing.T) {
	h := newHarness(t, 5)
	h.upstream.mu.Lock()
	h.upstream.modelUnavailable = true
	h.upstream.mu.Unlock()

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"ergo","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Fatal("应失败（所有账号都没 ergo）")
	}
	h.upstream.mu.Lock()
	calls := h.upstream.infCalls
	h.upstream.mu.Unlock()
	if calls != 5 {
		t.Fatalf("模型不可用不应消耗换号次数：应尝试 5 个账号，实际 %d 次", calls)
	}
}

// 上游说账号没有 ergo（403）→ 从该账号的能力缓存里去掉 ergo，/v1/models 不再列出。
func TestModelUnavailableForgetsErgoFromModels(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.SaveModels(store.ModelsCache{
		Models:       []freecode.CatalogModel{{ID: "free", Label: "DeepSeek"}},
		DefaultModel: "free",
	}); err != nil {
		t.Fatal(err)
	}
	h.srv.capMu.Lock()
	h.srv.capabilities = map[string]*modelCapability{
		acct.ID: {models: map[string]string{"free": "DeepSeek", "ergo": "Ergo"}, expires: time.Now().Add(time.Hour)},
	}
	h.srv.capMu.Unlock()
	h.upstream.mu.Lock()
	h.upstream.modelUnavailable = true
	h.upstream.mu.Unlock()

	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"ergo","messages":[{"role":"user","content":"hi"}]}`)
	resp.Body.Close()

	if !h.srv.accountServesModel(acct.ID, "free") {
		t.Fatal("不该把 free 也删掉")
	}
	if h.srv.accountServesModel(acct.ID, "ergo") {
		t.Fatal("模型不可用后应把 ergo 从该账号缓存去掉")
	}
	mresp := h.do(t, http.MethodGet, "/v1/models", "")
	body := readBody(t, mresp)
	mresp.Body.Close()
	if strings.Contains(body, `"id":"ergo"`) {
		t.Fatalf("凭证过期后 /v1/models 不应再列出 ergo: %s", body)
	}
}

// Ergo 凭证过期后：该账号不再算有 ergo，/v1/models 也不再列出它。
func TestErgoVoucherExpiryHidesModel(t *testing.T) {
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.SaveModels(store.ModelsCache{
		Models:       []freecode.CatalogModel{{ID: "free", Label: "DeepSeek"}},
		DefaultModel: "free",
	}); err != nil {
		t.Fatal(err)
	}
	// 直接注入一个「ergo 凭证已过期」的账号目录缓存
	h.srv.capMu.Lock()
	h.srv.capabilities = map[string]*modelCapability{
		acct.ID: {
			models:       map[string]string{"free": "DeepSeek", "ergo": "Ergo"},
			modelExpires: map[string]time.Time{"ergo": time.Now().Add(-time.Minute)},
			expires:      time.Now().Add(time.Hour),
		},
	}
	h.srv.capMu.Unlock()

	if h.srv.accountServesModel(acct.ID, "ergo") {
		t.Fatal("凭证已过期的 ergo 不应算账号可用模型")
	}
	if !h.srv.accountServesModel(acct.ID, "free") {
		t.Fatal("free 不受凭证过期影响")
	}
	mresp := h.do(t, http.MethodGet, "/v1/models", "")
	body := readBody(t, mresp)
	mresp.Body.Close()
	if strings.Contains(body, `"id":"ergo"`) {
		t.Fatalf("凭证过期后 /v1/models 不应列出 ergo: %s", body)
	}
}

// 新账号分配出口：优先挑没被其他账号绑定的出口（一条 IP 对一个账号）。
func TestNextForNewAccountPrefersUnboundExit(t *testing.T) {
	proxyA, _ := newRecordingProxy(t)
	proxyB, _ := newRecordingProxy(t)
	t.Setenv("FREECODE2API_PROXIES", proxyA+"\n"+proxyB)
	h := newHarness(t, 1)
	acct := h.store.Accounts()[0]
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool { a.Proxy = proxyA; return true }); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.nextForNewAccount(); got != proxyB {
		t.Fatalf("nextForNewAccount = %q，期望未绑定的 %q", got, proxyB)
	}
	// 两条都被占用时退回轮询，不能返回空。
	if err := h.store.UpdateAccount(acct.ID, func(a *store.Account) bool { a.Proxy = proxyB; return true }); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.nextForNewAccount(); got == "" {
		t.Fatal("池子都被占用时应退回轮询，不应返回空")
	}
}

// 单账号（并发=1）下两个同时到达的请求应排队完成，不直接 429/502。
func TestConcurrentRequestsSingleAccountQueued(t *testing.T) {
	h := newHarness(t, 1)
	// 模拟上游耗时 200ms，保证第二个请求在第一个占用并发位期间到达。
	orig := h.upstream.handler()
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "inference/v1/messages") {
			time.Sleep(200 * time.Millisecond)
		}
		orig.ServeHTTP(w, r)
	})
	slowTS := httptest.NewServer(slow)
	t.Cleanup(slowTS.Close)
	h.srv.Client.APIOrigin = slowTS.URL
	h.srv.Client.AuthOrigin = slowTS.URL

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := `{"model":"free","messages":[{"role":"user","content":"hi"}]}`
			req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("content-type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses[idx] = -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			statuses[idx] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	for i, st := range statuses {
		if st != 200 {
			t.Fatalf("并发请求 %d 应排队成功 200，得到 %d", i, st)
		}
	}
}

// 上游 429 model_account_concurrency_limited 时不应把账号打入长冷却，应在 queueWait 内重试成功。
func TestConcurrencyLimitedRetriesInsteadOfFailing(t *testing.T) {
	h := newHarness(t, 1)
	h.srv.queueWait = 10 * time.Second
	h.upstream.mu.Lock()
	h.upstream.concurrencyFailFirst = 1
	h.upstream.mu.Unlock()

	start := time.Now()
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	body := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("重试后应 200，得到 %d: %s", resp.StatusCode, body)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("应在 429 后等待约 1s 再重试，实际耗时 %v", elapsed)
	}
	h.upstream.mu.Lock()
	conc := h.upstream.concurrencyCalls
	inf := h.upstream.infCalls
	h.upstream.mu.Unlock()
	if conc != 1 || inf != 2 {
		t.Fatalf("应命中 1 次 429 并发限流并重试成功，concurrencyCalls=%d infCalls=%d", conc, inf)
	}
	// 账号不应处于长冷却。
	acct := h.store.Accounts()[0]
	if until, _ := h.srv.Pool.Status(acct.ID); !until.IsZero() && until.After(time.Now()) {
		t.Fatalf("并发限流后账号不应进长冷却: %v", until)
	}
}

// 上游 529 model_capacity_unavailable 时应短退避（解析 Try again in N seconds）并重试一轮。
func TestCapacity529RetriesOnce(t *testing.T) {
	h := newHarness(t, 1)
	h.upstream.mu.Lock()
	h.upstream.capacityFailFirst = 1
	h.upstream.mu.Unlock()

	start := time.Now()
	resp := h.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"free","messages":[{"role":"user","content":"hi"}]}`)
	body := readBody(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("529 重试后应 200，得到 %d: %s", resp.StatusCode, body)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("应在 529 后等待约 1s 再重试，实际耗时 %v", elapsed)
	}
	h.upstream.mu.Lock()
	calls := h.upstream.capacityCalls
	h.upstream.mu.Unlock()
	if calls != 1 {
		t.Fatalf("应命中一次 529 后成功，capacityCalls=%d", calls)
	}
}

func TestCapacityCooldownParsing(t *testing.T) {
	cases := []struct {
		msg  string
		want time.Duration
	}{
		{"Free Code couldn't complete this request right now. Try again in 5 seconds.", 5 * time.Second},
		{"Try again in 2s", 2 * time.Second},
		{"Try again in 12 second", 12 * time.Second},
		{"no delay info", 5 * time.Second},
	}
	for _, c := range cases {
		if got := capacityCooldown(c.msg); got != c.want {
			t.Fatalf("capacityCooldown(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
}
