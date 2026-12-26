package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/store"
)

// knownModels 是上游已知模型与展示名（桌面端 KNOWN_FUNDED_MODELS）。
var knownModels = []freecode.CatalogModel{
	{ID: "free", Label: "DeepSeek 4.1 Flash 12-14"},
	{ID: "muse-ember", Label: "Muse Ember 1.1"},
	{ID: "gpt-astra", Label: "GPT-6.3 Astra"},
	{ID: "ergo", Label: "Ergo"},
	{ID: "gemini-neon", Label: "Gemini Helium"},
}

const catalogTTL = 10 * time.Minute

var (
	errNoAccount       = errors.New("没有可用账号：请先在控制台添加账号（设备登录）")
	errAllAccountsBusy = errors.New("所有账号正在处理其他请求，请稍后重试")
	errAccountsCooling = errors.New("所有账号暂时冷却中，请稍后重试")
)

// resolveModel 把客户端请求的模型名解析成上游模型 ID。
//
// 接受 "free"、带前缀的 "freecode/free"，以及目录缓存里的任意 ID。
func (s *Server) resolveModel(requested string) (string, error) {
	name := strings.TrimSpace(requested)
	name = strings.TrimPrefix(name, "freecode/")
	if name == "" {
		if cache := s.Store.Models(); cache != nil && cache.DefaultModel != "" {
			return cache.DefaultModel, nil
		}
		return "free", nil
	}
	if cache := s.Store.Models(); cache != nil {
		for _, m := range cache.Models {
			if m.ID == name {
				return name, nil
			}
		}
		if cache.DefaultModel == name {
			return name, nil
		}
	}
	for _, m := range knownModels {
		if m.ID == name {
			return name, nil
		}
	}
	return "", fmt.Errorf("未知模型 %q（可用模型见 /v1/models）", requested)
}

// catalogModels 返回当前可用模型（缓存优先，缺失时给已知模型）。
func (s *Server) catalogModels() ([]freecode.CatalogModel, string) {
	if cache := s.Store.Models(); cache != nil && len(cache.Models) > 0 {
		return mergeAccountModels(cache.Models, s.modelsFromAccounts()), cache.DefaultModel
	}
	defaultID := "free"
	var out []freecode.CatalogModel
	for _, m := range knownModels {
		if m.ID == "free" || m.ID == "gemini-neon" {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		out = knownModels
	}
	return mergeAccountModels(out, s.modelsFromAccounts()), defaultID
}

// mergeAccountModels 把账号目录里额外的模型并进基础列表（按 id 去重，保持基础顺序）。
//
// 例：全局目录来自没 Ergo 凭证的账号（只有 free/gemini-neon），但池里某个账号有
// ergo 凭证——/v1/models 也要把 ergo 列出来。
func mergeAccountModels(base []freecode.CatalogModel, extra map[string]string) []freecode.CatalogModel {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base))
	out := make([]freecode.CatalogModel, 0, len(base)+len(extra))
	for _, m := range base {
		seen[m.ID] = true
		out = append(out, m)
	}
	for id, label := range extra {
		if seen[id] {
			continue
		}
		// 已知模型的展示名优先（上游只给 id 与 label，可能为空）。
		for _, k := range knownModels {
			if k.ID == id && label == "" {
				label = k.Label
			}
		}
		if label == "" {
			label = id
		}
		out = append(out, freecode.CatalogModel{ID: id, Label: label})
	}
	return out
}

// refreshCatalog 用号池里的一个账号刷新模型目录缓存。
func (s *Server) refreshCatalog(ctx context.Context) (*store.ModelsCache, error) {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		acct := s.Pool.Pick(nil)
		if acct == nil {
			break
		}
		catalog, err := s.Client.FetchCatalog(ctx, acct.Credential())
		if err != nil {
			lastErr = err
			s.Pool.Note(acct.ID, err.Error())
			continue
		}
		models := make([]freecode.CatalogModel, 0, len(catalog.Models))
		for _, m := range catalog.Models {
			if m.ID == "" {
				continue
			}
			if m.Label == "" {
				m.Label = m.ID
			}
			models = append(models, m)
		}
		cache := &store.ModelsCache{AccountID: acct.ID, Models: models, DefaultModel: catalog.DefaultModel}
		if err := s.Store.SaveModels(*cache); err != nil {
			return cache, err
		}
		cache.FetchedAt = time.Now().Unix()
		return cache, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errNoAccount
}

// catalogFailBackoff 是目录刷新失败后的退避：不要每次 /v1/models 都打一次上游。
const catalogFailBackoff = 60 * time.Second

// ensureCatalog 在缓存过期或为空时刷新（尽力而为，失败不阻塞请求）。
func (s *Server) ensureCatalog(ctx context.Context) {
	s.ensureGlobalCatalog(ctx)
	// 账号目录缓存（/v1/models 合并与 ergo 回退判断用）：无论全局目录是否新鲜都要补。
	s.ensureCapabilities(ctx)
}

// ensureGlobalCatalog 在缓存过期或为空时刷新全局模型目录（尽力而为，失败不阻塞请求）。
func (s *Server) ensureGlobalCatalog(ctx context.Context) {
	cache := s.Store.Models()
	if cache != nil && len(cache.Models) > 0 && time.Since(time.Unix(cache.FetchedAt, 0)) < catalogTTL {
		return
	}
	if len(s.Store.Accounts()) == 0 {
		return
	}
	s.catalogMu.Lock()
	stillFailing := time.Since(s.catalogFailAt) < catalogFailBackoff
	s.catalogMu.Unlock()
	if stillFailing {
		return
	}
	if _, err := s.refreshCatalog(ctx); err != nil {
		s.catalogMu.Lock()
		s.catalogFailAt = time.Now()
		s.catalogMu.Unlock()
	}
}

// ensureCapabilities 在任一启用账号的目录缓存缺失/过期时刷新一次。
func (s *Server) ensureCapabilities(ctx context.Context) {
	accounts := s.Store.Accounts()
	if len(accounts) == 0 {
		return
	}
	now := time.Now()
	need := false
	s.capMu.Lock()
	for _, a := range accounts {
		if a.Disabled || a.Blocked {
			continue
		}
		if c := s.capabilities[a.ID]; c == nil || !now.Before(c.expires) {
			need = true
			break
		}
	}
	s.capMu.Unlock()
	if !need {
		return
	}
	// 目录刚刷新失败过：退避期内不再打上游。
	s.catalogMu.Lock()
	stillFailing := time.Since(s.catalogFailAt) < catalogFailBackoff
	s.catalogMu.Unlock()
	if stillFailing {
		return
	}
	s.refreshCapabilities(ctx)
}

// handleModels 是 GET /v1/models。
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	s.ensureCatalog(r.Context())
	models, _ := s.catalogModels()
	data := make([]any, 0, len(models))
	for _, m := range models {
		data = append(data, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"created":  0,
			"owned_by": "freecode",
			"label":    m.Label,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// handleModelsRefresh 是 POST /api/models/refresh（管理接口）。
func (s *Server) handleModelsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	cache, err := s.refreshCatalog(r.Context())
	if err != nil {
		writeOpenAIErr(w, http.StatusBadGateway, err.Error(), "upstream_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accountId":    cache.AccountID,
		"defaultModel": cache.DefaultModel,
		"models":       cache.Models,
	})
}
