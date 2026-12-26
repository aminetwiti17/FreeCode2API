package server

import (
	"context"
	"net/http"
	"time"

	"freecode2api/internal/store"
)

// free 日额度用尽时的 ergo 回退（凭证额度）。
//
// 上游 429 model_user_daily_budget_exhausted 说明该账号今天 free 的额度用完了，
// 但它可能有一张 Ergo 凭证（账号目录里会出现 ergo 模型）。这种时候同一账号换
// ergo 重试同一请求，账号就还能继续服务，不用等额度重置。

// modelCapability 缓存一个账号的模型目录（只用于问"有没有某个模型"）。
type modelCapability struct {
	models  map[string]bool
	expires time.Time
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
		has := c.models[model]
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
	models := make(map[string]bool, len(catalog.Models))
	for _, m := range catalog.Models {
		models[m.ID] = true
	}
	s.capMu.Lock()
	if s.capabilities == nil {
		s.capabilities = map[string]*modelCapability{}
	}
	s.capabilities[acct.ID] = &modelCapability{models: models, expires: now.Add(capabilityCacheTTL)}
	s.capMu.Unlock()
	return models[model]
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
