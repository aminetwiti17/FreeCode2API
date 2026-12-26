package server

import (
	"context"
	"net/http"
	"strings"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/store"
)

// free 日额度用尽时的 ergo 回退（凭证额度）。
//
// 上游 429 model_user_daily_budget_exhausted 说明该账号今天 free 的额度用完了，
// 但它可能有一张 Ergo 凭证（账号目录里会出现 ergo 模型）。这种时候同一账号换
// ergo 重试同一请求，账号就还能继续服务，不用等额度重置。

// modelCapability 缓存一个账号的模型目录（id → label），以及有有效期的模型
// （Ergo 凭证带 expiresAt：过期后不该再把 ergo 当可用）。
type modelCapability struct {
	models       map[string]string
	modelExpires map[string]time.Time
	expires      time.Time
}

// has 报告当前该账号能不能用这个模型（目录缓存未过期 + 模型本身没过期）。
func (c *modelCapability) has(model string, now time.Time) bool {
	if c == nil || !now.Before(c.expires) {
		return false
	}
	if _, ok := c.models[model]; !ok {
		return false
	}
	if exp, ok := c.modelExpires[model]; ok && !now.Before(exp) {
		return false
	}
	return true
}

// capabilityFromCatalog 把上游目录转成缓存条目（含凭证过期时间）。
func capabilityFromCatalog(catalog *freecode.Catalog) *modelCapability {
	models := make(map[string]string, len(catalog.Models))
	for _, m := range catalog.Models {
		models[m.ID] = m.Label
	}
	c := &modelCapability{models: models, expires: time.Now().Add(capabilityCacheTTL)}
	if v := catalog.ErgoVoucher; v != nil && v.ActiveVoucher != nil && v.ActiveVoucher.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, v.ActiveVoucher.ExpiresAt); err == nil {
			c.modelExpires = map[string]time.Time{"ergo": t}
		}
	}
	return c
}

// capabilityCacheTTL 是模型目录缓存的时长（目录变化是分钟级的）。
const capabilityCacheTTL = 10 * time.Minute

// upstreamSuccess 是上游调用成功的收尾：记出口/账号健康、会话亲和与最后使用时间。
func (s *Server) upstreamSuccess(conv *conversation, acct *store.Account, resp *http.Response, release func(), model string) *http.Response {
	s.breaker.record(true)
	s.proxies.report(acct.Proxy, nil)
	s.Pool.OK(acct.ID)
	if conv != nil {
		conv.AccountID = acct.ID
		conv.ServedModel = model
		s.affinity.put(conv.Key, acct.ID, conv.ID, conv.CreatedAt)
	}
	s.Store.UpdateAccountDebounced(acct.ID, func(a *store.Account) bool {
		a.LastUsedAt = time.Now().Unix()
		a.LastError = ""
		return true
	})
	// 并发位持有到响应体关闭（流式请求可能跑很久）。
	resp.Body = &releaseBody{ReadCloser: resp.Body, release: release}
	return resp
}

// accountHasModel 报告该账号的模型目录里有没有目标模型（缓存 10 分钟）。
func (s *Server) accountHasModel(acct *store.Account, model string) bool {
	if acct == nil {
		return false
	}
	now := time.Now()
	s.capMu.Lock()
	if c := s.capabilities[acct.ID]; c != nil && now.Before(c.expires) {
		has := c.has(model, now)
		s.capMu.Unlock()
		return has
	}
	s.capMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	catalog, err := s.Client.FetchCatalog(ctx, acct.Credential())
	if err != nil {
		return false
	}
	c := capabilityFromCatalog(catalog)
	s.capMu.Lock()
	if s.capabilities == nil {
		s.capabilities = map[string]*modelCapability{}
	}
	s.capabilities[acct.ID] = c
	s.capMu.Unlock()
	return c.has(model, now)
}

// noteErgoFallback 记一次 ergo 回退（指标用）。
func (s *Server) noteErgoFallback(accountID string) {
	if s.metrics != nil {
		s.metrics.noteErgoFallback(accountID)
	}
}

// modelFallback 返回回退后的实际上游模型（没有回退时为空串）。
func modelFallback(conv *conversation, requested string) string {
	if conv == nil || conv.ServedModel == "" || conv.ServedModel == requested {
		return ""
	}
	return conv.ServedModel
}

// writeModelHeaders 让客户端知道这次实际用的上游模型：回退时响应会与请求的模型不同，
// 客户端必须能看到（否则会以为拿到的还是 free）。
func writeModelHeaders(w http.ResponseWriter, conv *conversation, requested string) {
	if conv == nil || conv.ServedModel == "" {
		return
	}
	w.Header().Set("x-freecode-upstream-model", conv.ServedModel)
	if fb := modelFallback(conv, requested); fb != "" {
		w.Header().Set("x-freecode-model-fallback", requested+"->"+fb)
	}
}

// refreshCapabilities 刷新各启用账号的模型目录缓存（尽力而为，供 /v1/models 汇总与 ergo 回退判断）。
//
// 只在缓存过期时拉；单账号 8 秒超时，并发上限 4，失败不影响其它账号。
func (s *Server) refreshCapabilities(ctx context.Context) {
	accounts := s.Store.Accounts()
	now := time.Now()
	pending := make([]store.Account, 0, len(accounts))
	for _, a := range accounts {
		if a.Disabled || a.Blocked {
			continue
		}
		s.capMu.Lock()
		c := s.capabilities[a.ID]
		s.capMu.Unlock()
		if c != nil && now.Before(c.expires) {
			continue
		}
		pending = append(pending, a)
	}
	type fetched struct {
		id  string
		cap *modelCapability
	}
	results := make(chan fetched, len(pending))
	sem := make(chan struct{}, 4)
	for _, a := range pending {
		go func(acct store.Account) {
			sem <- struct{}{}
			defer func() { <-sem }()
			sct, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			catalog, err := s.Client.FetchCatalog(sct, acct.Credential())
			if err != nil {
				results <- fetched{}
				return
			}
			results <- fetched{id: acct.ID, cap: capabilityFromCatalog(catalog)}
		}(a)
	}
	// 只在主 goroutine 写缓存。
	for i := 0; i < len(pending); i++ {
		select {
		case r := <-results:
			if r.id == "" {
				continue
			}
			s.capMu.Lock()
			if s.capabilities == nil {
				s.capabilities = map[string]*modelCapability{}
			}
			s.capabilities[r.id] = r.cap
			s.capMu.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

// modelsFromAccounts 汇总所有账号目录里出现过的模型（id → label）。
func (s *Server) modelsFromAccounts() map[string]string {
	out := map[string]string{}
	now := time.Now()
	s.capMu.Lock()
	defer s.capMu.Unlock()
	for _, c := range s.capabilities {
		if c == nil || !now.Before(c.expires) {
			continue
		}
		for id, label := range c.models {
			if exp, ok := c.modelExpires[id]; ok && !now.Before(exp) {
				continue
			}
			if _, seen := out[id]; !seen || out[id] == "" {
				out[id] = label
			}
		}
	}
	return out
}

// writeFallbackFailedHeaders 在回退也失败时也告诉客户端：这次请求试过 free->ergo 并失败了。
func writeFallbackFailedHeaders(w http.ResponseWriter, conv *conversation) {
	if conv == nil || !conv.FallbackFailed {
		return
	}
	w.Header().Set("x-freecode-model-fallback", conv.Fallback+" (failed)")
	if to := conv.Fallback; to != "" {
		if i := strings.LastIndex(to, "->"); i >= 0 {
			w.Header().Set("x-freecode-upstream-model", to[i+2:])
		}
	}
}

// modelIsGlobal 报告模型是否在全局目录里（所有账号都能用）。
// 没有全局目录时保守地当“全局”（不做模型过滤）。
func (s *Server) modelIsGlobal(model string) bool {
	cache := s.Store.Models()
	if cache == nil || len(cache.Models) == 0 {
		return true
	}
	for _, m := range cache.Models {
		if m.ID == model {
			return true
		}
	}
	return false
}

// accountServesModel 报告缓存里该账号的模型目录是否包含 model（缓存过期视为没有）。
func (s *Server) accountServesModel(accountID, model string) bool {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	return s.capabilities[accountID].has(model, time.Now())
}

// forgetAccountModel 把某个模型从该账号的目录缓存里去掉（上游说该账号没这个模型 /
// 凭证已过期时调用）。下次目录缓存过期（10 分钟）重新拉上游会再带回来。
func (s *Server) forgetAccountModel(accountID, model string) {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	if c := s.capabilities[accountID]; c != nil {
		delete(c.models, model)
	}
}
