package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/proxy"
	"freecode2api/internal/store"
)

// proxyManager 是网关的出口代理池运行时：
//   - 池（FREECODE2API_PROXIES / FREECODE2API_PROXIES_FILE 配置）
//   - 账号级出口绑定（store.Account.Proxy）
//   - 出口健康台账（冷却退避）与 CONNECT 预检（带缓存 / 去重）
//   - 按出口分桶复用 http.Client（同一条出口共用一个 Transport）
type proxyManager struct {
	pool   *proxy.Pool
	health *proxy.Health
	prober *proxy.Prober

	mu      sync.Mutex
	clients map[string]*http.Client
}

// newProxyManager 从环境变量读取代理池配置。
func newProxyManager() *proxyManager {
	raw := strings.TrimSpace(os.Getenv("FREECODE2API_PROXIES"))
	if raw == "" {
		if path := strings.TrimSpace(os.Getenv("FREECODE2API_PROXIES_FILE")); path != "" {
			if content, err := proxy.ReadFile(path); err == nil {
				raw = content
			} else {
				logServerError("读取代理池文件失败: " + err.Error())
			}
		}
	}
	pool, err := proxy.NewPool(raw)
	if err != nil {
		logServerError("代理池配置被忽略: " + err.Error())
		pool = nil
	}
	return &proxyManager{
		pool:    pool,
		health:  proxy.NewHealth(),
		prober:  proxy.NewProber(proxy.DefaultProbeTarget, 10*time.Minute),
		clients: map[string]*http.Client{},
	}
}

// configured 报告是否配置了代理池。
func (m *proxyManager) configured() bool { return m != nil && m.pool.Len() > 0 }

// clientFor 返回某条出口的 http.Client（nil 表示用默认出口 / 全局环境代理）。
//
// 同一条出口分桶复用：连接池（keep-alive）按出口聚合，不同账号的请求不会
// 混到同一条 TCP 连接上。
func (m *proxyManager) clientFor(raw string) *http.Client {
	if m == nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	key := proxy.EgressKey(raw)
	m.mu.Lock()
	if c, ok := m.clients[key]; ok {
		m.mu.Unlock()
		return c
	}
	m.mu.Unlock()
	c, err := proxy.NewClient(raw)
	if err != nil {
		logServerError("代理串不可用（" + proxy.Label(raw) + "）：" + err.Error())
		return nil
	}
	m.mu.Lock()
	if existing, ok := m.clients[key]; ok {
		m.mu.Unlock()
		return existing
	}
	m.clients[key] = c
	m.mu.Unlock()
	return c
}

// nextForNewAccount 为新入池账号挑一条出口：优先没被其他账号占用的（一条 IP 对一个账号），
// 全被占用时退回普通轮询（跳过死出口）。
func (s *Server) nextForNewAccount() string {
	m := s.proxies
	if m == nil || !m.configured() {
		return ""
	}
	bound := map[string]bool{}
	for _, a := range s.Store.Accounts() {
		if a.Proxy != "" {
			bound[proxy.EgressKey(a.Proxy)] = true
		}
	}
	n := m.pool.Len()
	for i := 0; i < n; i++ {
		entry := m.pool.Next()
		key := proxy.EgressKey(entry)
		if key == "" || bound[key] || m.health.Fails(key) > 0 {
			continue
		}
		return entry
	}
	return m.pickExit()
}

// pickExit 轮询取一条出口，跳过已经失败过的死出口（最多绕池一圈）。
//
// 池里那些被判过 vpn_blocked 的出口不该再分给新账号：控制台里它们常驻、
// 永远失败，只会把新账号也拖进冷却。绕满一圈时返回空串（宁可不分）。
func (m *proxyManager) pickExit() string {
	n := m.pool.Len()
	for i := 0; i < n; i++ {
		entry := m.pool.Next()
		if entry == "" {
			return ""
		}
		if m.health.Fails(proxy.EgressKey(entry)) == 0 {
			return entry
		}
	}
	return ""
}

// cooling 报告某条出口是否在冷却窗口内（冷却中的出口优先避开）。
func (m *proxyManager) cooling(raw string) bool {
	if m == nil || raw == "" {
		return false
	}
	return m.health.Cooling(proxy.EgressKey(raw))
}

// report 记录一次出口使用结果。
func (m *proxyManager) report(raw string, err error) {
	if m == nil || raw == "" {
		return
	}
	key := proxy.EgressKey(raw)
	if err == nil {
		m.health.Report(key, true)
		return
	}
	m.health.ReportError(key, err)
}

// prune 回收不再被任何账号使用的出口客户端（关闭空闲连接）。
func (m *proxyManager) prune(accounts []store.Account) {
	if m == nil {
		return
	}
	active := map[string]bool{}
	for _, a := range accounts {
		if a.Proxy != "" {
			active[proxy.EgressKey(a.Proxy)] = true
		}
	}
	m.mu.Lock()
	for key, c := range m.clients {
		if active[key] {
			continue
		}
		if tr, ok := c.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
		delete(m.clients, key)
	}
	m.mu.Unlock()
}

// views 汇总代理池与账号绑定情况（控制台 / 管理接口）。
func (m *proxyManager) views(accounts []store.Account) []map[string]any {
	if m == nil {
		return nil
	}
	bindings := map[string][]string{}
	for _, a := range accounts {
		if a.Proxy == "" {
			continue
		}
		key := proxy.EgressKey(a.Proxy)
		bindings[key] = append(bindings[key], a.Name)
	}
	seen := map[string]bool{}
	var out []map[string]any
	add := func(raw string) {
		if raw == "" {
			return
		}
		key := proxy.EgressKey(raw)
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		fails, coolingUntil, reason := m.health.State(key)
		view := map[string]any{
			"label":    proxy.Label(raw),
			"tag":      proxy.Tag(raw),
			"key":      key,
			"fails":    fails,
			"accounts": bindings[key],
		}
		// retired = 失败过且没有账号绑着：池里不再分配给新账号。
		if fails > 0 && len(bindings[key]) == 0 {
			view["retired"] = true
		}
		if !coolingUntil.IsZero() {
			view["coolingUntil"] = coolingUntil.Unix()
		}
		if reason != "" {
			view["reason"] = reason
		}
		out = append(out, view)
	}
	for _, entry := range m.pool.Entries() {
		add(entry)
	}
	for _, a := range accounts {
		add(a.Proxy)
	}
	return out
}

// checkAll 对池内 + 账号绑定的全部出口做一次预检（并行，带 10 分钟缓存）。
func (m *proxyManager) checkAll(ctx context.Context, accounts []store.Account, force bool) []map[string]any {
	if m == nil {
		return nil
	}
	entries := m.pool.Entries()
	for _, a := range accounts {
		if a.Proxy != "" {
			entries = append(entries, a.Proxy)
		}
	}
	seen := map[string]bool{}
	var list []string
	for _, e := range entries {
		key := proxy.EgressKey(e)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		list = append(list, e)
	}
	rows := make([]map[string]any, 0, len(list))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, entry := range list {
		wg.Add(1)
		go func(entry string) {
			defer wg.Done()
			err := m.prober.Check(ctx, entry, force)
			row := map[string]any{"label": proxy.Label(entry), "ok": err == nil}
			if err != nil {
				row["error"] = err.Error()
				m.health.ReportError(proxy.EgressKey(entry), err)
			} else {
				m.health.Report(proxy.EgressKey(entry), true)
			}
			mu.Lock()
			rows = append(rows, row)
			mu.Unlock()
		}(entry)
	}
	wg.Wait()
	return rows
}

// pickReplacementExit 给绑在失败出口上的账号挑一条新出口（"" = 找不到）。
//
// 优先换到没被其他账号占用的出口（一条 IP 对一个账号），没有空位就退回任意非死出口；
// 全是死出口时返回空串（宁可不换，也不把账号绑到另一条同样会 403 的出口上）。
func (m *proxyManager) pickReplacementExit(st *store.Store, accountID string) string {
	if !m.configured() {
		return ""
	}
	acct, ok := st.Account(accountID)
	if !ok || acct.Proxy == "" {
		return ""
	}
	deadKey := proxy.EgressKey(acct.Proxy)
	if m.health.Fails(deadKey) == 0 {
		return ""
	}
	bound := map[string]bool{}
	for _, a := range st.Accounts() {
		if a.ID != accountID && a.Proxy != "" {
			bound[proxy.EgressKey(a.Proxy)] = true
		}
	}
	var fallback string
	for i := 0; i < m.pool.Len(); i++ {
		entry := m.pool.Next()
		key := proxy.EgressKey(entry)
		if key == "" || key == deadKey || m.health.Fails(key) > 0 {
			continue
		}
		if !bound[key] {
			return entry
		}
		if fallback == "" {
			fallback = entry
		}
	}
	return fallback
}

// assignMissing 给还没有绑定出口的账号按池轮询分配（半径 = 池长度）。
func (s *Server) assignMissing(override bool) int {
	if !s.proxies.configured() {
		return 0
	}
	assigned := 0
	for _, a := range s.Store.Accounts() {
		if a.Proxy != "" && !override {
			continue
		}
		entry := s.proxies.pickExit()
		if entry == "" {
			break
		}
		if err := s.bindExit(a, entry, freecode.ProfileReasonInit); err != nil {
			logServerError("分配出口失败: " + err.Error())
			continue
		}
		assigned++
	}
	return assigned
}

// --- 管理接口 ---

// handleProxies 是 GET /api/proxies（池 + 健康 + 账号绑定）。
func (s *Server) handleProxies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	accounts := s.Store.Accounts()
	views := s.proxies.views(accounts)
	global := 0
	for _, a := range accounts {
		if a.Proxy == "" {
			global++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured":   s.proxies.configured(),
		"poolSize":     s.proxies.pool.Len(),
		"cooling":      s.proxies.health.CoolingCount(),
		"globalEgress": global,
		"exits":        views,
	})
}

// handleProxyAssign 是 POST /api/proxies/assign（给账号按池轮询分配出口）。
func (s *Server) handleProxyAssign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	if !s.proxies.configured() {
		writeOpenAIErr(w, http.StatusBadRequest, "未配置代理池（设 FREECODE2API_PROXIES 或 FREECODE2API_PROXIES_FILE）", "no_proxy_pool")
		return
	}
	var body struct {
		Override bool `json:"override"`
	}
	_ = jsonDecodeBody(r, &body)
	assigned := s.assignMissing(body.Override)
	s.proxies.prune(s.Store.Accounts())
	writeJSON(w, http.StatusOK, map[string]any{"assigned": assigned, "accounts": s.accountViews()})
}

// deepCheckExit 用一条出口真的调一次上游 get-session：CONNECT 通不等于上游不封。
// （线上那 4 条死出口就是 CONNECT 全通、但被判 vpn_blocked。）
func (s *Server) deepCheckExit(ctx context.Context, entry string) error {
	acct := s.Pool.Pick(nil)
	if acct == nil {
		return errors.New("没有可用账号，无法做上游探活")
	}
	hc := s.proxies.clientFor(entry)
	if hc == nil {
		return errors.New("出口客户端不可用")
	}
	ctx, cancel := context.WithTimeout(freecode.WithHTTPClient(ctx, hc), 20*time.Second)
	defer cancel()
	_, err := s.Client.Session(ctx, acct.Credential())
	return err
}

// handleProxyCheck 是 POST /api/proxies/check（预检全部出口）。
func (s *Server) handleProxyCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	var body struct {
		Force bool `json:"force"`
		Deep  bool `json:"deep"`
	}
	_ = jsonDecodeBody(r, &body)
	results := s.proxies.checkAll(r.Context(), s.Store.Accounts(), body.Force)
	if body.Deep {
		for _, row := range results {
			if ok, _ := row["ok"].(bool); !ok {
				continue
			}
			entry, _ := row["entry"].(string)
			if entry == "" {
				continue
			}
			err := s.deepCheckExit(r.Context(), entry)
			row["upstreamOk"] = err == nil
			if err != nil {
				row["upstreamError"] = err.Error()
				if he, isHTTP := err.(*freecode.HTTPError); isHTTP && isDeadExit(he) {
					_ = s.Store.RetireExit(proxy.EgressKey(entry))
					row["retired"] = true
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
