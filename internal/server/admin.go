package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/proxy"
	"freecode2api/internal/store"
)

// deviceFlow 是一次进行中的设备登录会话（内存态）。
type deviceFlow struct {
	ID              string
	JWK             *freecode.JWK
	DeviceCode      string
	UserCode        string
	VerificationURI string
	CompleteURI     string
	Interval        int
	ExpiresAt       time.Time
	Status          string
	Error           string
	Account         *store.Account
}

// handleStatus 是 GET /api/status。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	models, defaultModel := s.catalogModels()
	cache := s.Store.Models()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":         s.Version,
		"uptime":          int64(time.Since(s.startAt).Seconds()),
		"identityQuality": s.Client.IdentityQuality(),
		"clientVersion":   s.Client.Version,
		"accounts":        s.accountViews(),
		"models":          models,
		"defaultModel":    defaultModel,
		"modelsFetchedAt": modelsFetchedAt(cache),
		"keys":            len(s.Store.Keys()),
		// clientUpdateRequired = 上游回过 409 client_update_required，该升客户端版本号了。
		"clientUpdateRequired": s.clientOutdated.Load(),
		"identityDrift":        s.identityDrift(),
		"unknownUpstreamCodes": s.ledger.list(),
		"breakerOpen":          s.breaker.open(),
		"affinitySessions":     s.affinity.size(),
	})
}

func modelsFetchedAt(cache *store.ModelsCache) int64 {
	if cache == nil {
		return 0
	}
	return cache.FetchedAt
}

// accountViews 给控制台用的账号视图（含号池运行时状态）。
func (s *Server) accountViews() []map[string]any {
	accounts := s.Store.Accounts()
	drift := s.identityDrift()
	out := make([]map[string]any, 0, len(accounts))
	for _, a := range accounts {
		cooldownUntil, reason := s.Pool.Status(a.ID)
		view := map[string]any{
			"id":          a.ID,
			"name":        a.Name,
			"email":       a.Email,
			"disabled":    a.Disabled,
			"blocked":     a.Blocked,
			"blockReason": a.BlockReason,
			"lastError":   a.LastError,
			"createdAt":   a.CreatedAt,
			"lastUsedAt":  a.LastUsedAt,
			"reason":      reason,
			"proxy":       proxy.Label(a.Proxy),
			"deviceSalt":  a.Profile != nil,
			"identity":    identityView(a, drift),
		}
		if !cooldownUntil.IsZero() && cooldownUntil.After(time.Now()) {
			view["cooldownUntil"] = cooldownUntil.Unix()
		}
		out = append(out, view)
	}
	return out
}

// handleAccounts 是 GET /api/accounts（POST 不走这里，走 /api/accounts/device）。
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": s.accountViews()})
}

// handleAccountItem 是 /api/accounts/{id}（DELETE 删除 / PATCH 启停）。
func (s *Server) handleAccountItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/accounts/")
	if id == "" {
		writeOpenAIErr(w, http.StatusBadRequest, "缺少账号 ID", "invalid_request_error")
		return
	}
	if strings.HasSuffix(id, "/rotate-identity") {
		s.handleIdentityRotate(w, r, strings.TrimSuffix(id, "/rotate-identity"))
		return
	}
	if strings.HasSuffix(id, "/usage") {
		s.handleAccountUsage(w, r, strings.TrimSuffix(id, "/usage"))
		return
	}
	if strings.HasSuffix(id, "/claim-voucher") {
		s.handleAccountClaimVoucher(w, r, strings.TrimSuffix(id, "/claim-voucher"))
		return
	}
	switch r.Method {
	case http.MethodDelete:
		found, err := s.Store.DeleteAccount(id)
		if err != nil {
			writeOpenAIErr(w, http.StatusInternalServerError, err.Error(), "internal_error")
			return
		}
		if !found {
			writeOpenAIErr(w, http.StatusNotFound, "账号不存在", "not_found")
			return
		}
		s.Pool.Reset(id)
		writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
	case http.MethodPatch:
		var body struct {
			Disabled       *bool   `json:"disabled"`
			Unblock        bool    `json:"unblock"`
			Proxy          *string `json:"proxy"`
			RotateIdentity bool    `json:"rotateIdentity"`
			ClearIdentity  bool    `json:"clearIdentity"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeOpenAIErr(w, http.StatusBadRequest, "请求体解析失败", "invalid_request_error")
			return
		}
		if body.Proxy != nil && strings.TrimSpace(*body.Proxy) != "" {
			if _, perr := proxy.Parse(*body.Proxy); perr != nil {
				writeOpenAIErr(w, http.StatusBadRequest, "代理串非法："+perr.Error(), "invalid_request_error")
				return
			}
		}
		acct, ok := s.Store.Account(id)
		if !ok {
			writeOpenAIErr(w, http.StatusNotFound, "账号不存在", "not_found")
			return
		}
		// 强绑定：账号有身份档案时出口不能静默改（换出口 = 换一代身份）。
		if body.Proxy != nil && acct.Profile != nil && acct.Profile.ExitKey != "" {
			np := strings.TrimSpace(*body.Proxy)
			if np == "" || proxy.EgressKey(np) != acct.Profile.ExitKey {
				writeOpenAIErr(w, http.StatusBadRequest,
					"账号绑定了身份档案，换出口请用 POST /api/accounts/{id}/rotate-identity（或 rotateIdentity）", "identity_bound")
				return
			}
		}
		if body.RotateIdentity {
			entry := ""
			if body.Proxy != nil {
				entry = strings.TrimSpace(*body.Proxy)
			}
			if _, err := s.rotateIdentity(acct, entry, freecode.ProfileReasonManual); err != nil {
				writeOpenAIErr(w, http.StatusConflict, err.Error(), "identity_conflict")
				return
			}
			s.proxies.prune(s.Store.Accounts())
			// 其余字段（启停/解封）还能继续改，所以不直接返回。
		}
		if body.ClearIdentity {
			if err := s.Store.ClearProfile(id); err != nil {
				writeOpenAIErr(w, http.StatusNotFound, err.Error(), "not_found")
				return
			}
		}
		err := s.Store.UpdateAccount(id, func(a *store.Account) bool {
			changed := false
			if body.Disabled != nil && a.Disabled != *body.Disabled {
				a.Disabled = *body.Disabled
				changed = true
			}
			if body.Proxy != nil && !body.RotateIdentity && a.Proxy != strings.TrimSpace(*body.Proxy) {
				a.Proxy = strings.TrimSpace(*body.Proxy)
				changed = true
			}
			if body.Unblock && (a.Blocked || a.BlockReason != "") {
				a.Blocked = false
				a.BlockReason = ""
				a.LastError = ""
				changed = true
			}
			return changed
		})
		if err != nil {
			writeOpenAIErr(w, http.StatusNotFound, err.Error(), "not_found")
			return
		}
		if body.Unblock {
			s.Pool.Reset(id)
		}
		if body.Proxy != nil {
			s.proxies.prune(s.Store.Accounts())
		}
		writeJSON(w, http.StatusOK, map[string]any{"updated": id})
	default:
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 DELETE / PATCH", "invalid_request_error")
		return
	}
}

// handleDeviceStart 是 POST /api/accounts/device：申请设备码，开始一次登录。
func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	jwk, err := freecode.GenerateJWK()
	if err != nil {
		writeOpenAIErr(w, http.StatusInternalServerError, "生成 DPoP 密钥失败: "+err.Error(), "internal_error")
		return
	}
	code, err := s.Client.StartDeviceFlow(r.Context())
	if err != nil {
		writeOpenAIErr(w, http.StatusBadGateway, "申请设备码失败: "+err.Error(), "upstream_error")
		return
	}
	flow := &deviceFlow{
		ID:              "flow_" + randomID(6),
		JWK:             jwk,
		DeviceCode:      code.DeviceCode,
		UserCode:        code.UserCode,
		VerificationURI: code.VerificationURI,
		CompleteURI:     code.VerificationURIComplete,
		Interval:        code.Interval,
		ExpiresAt:       time.Now().Add(time.Duration(code.ExpiresIn) * time.Second),
		Status:          "pending",
	}
	s.mu.Lock()
	s.gcFlowsLocked()
	s.flows[flow.ID] = flow
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"id":                      flow.ID,
		"userCode":                flow.UserCode,
		"verificationUri":         flow.VerificationURI,
		"verificationUriComplete": flow.CompleteURI,
		"interval":                flow.Interval,
		"expiresIn":               int(time.Until(flow.ExpiresAt).Seconds()),
	})
}

// handleDevicePoll 是 GET /api/accounts/device/{id}：前端轮询设备码兑换进度。
func (s *Server) handleDevicePoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/accounts/device/")
	s.mu.Lock()
	flow := s.flows[id]
	s.mu.Unlock()
	if flow == nil {
		writeOpenAIErr(w, http.StatusNotFound, "登录会话不存在或已过期", "not_found")
		return
	}
	if flow.Status == "ok" || flow.Status == "error" {
		s.writeFlowResult(w, flow)
		return
	}
	if time.Now().After(flow.ExpiresAt) {
		s.mu.Lock()
		flow.Status = "error"
		flow.Error = "设备码已过期，请重新开始设备登录"
		s.mu.Unlock()
		s.writeFlowResult(w, flow)
		return
	}
	tok, err := s.Client.PollDeviceToken(r.Context(), flow.DeviceCode, flow.JWK)
	if err != nil {
		s.mu.Lock()
		flow.Status = "error"
		flow.Error = err.Error()
		s.mu.Unlock()
		s.writeFlowResult(w, flow)
		return
	}
	if tok == nil {
		writeJSON(w, http.StatusOK, map[string]any{"id": flow.ID, "status": "pending"})
		return
	}
	acct, err := s.enrollAccount(r.Context(), tok.RefreshToken, flow.JWK)
	if err != nil {
		s.mu.Lock()
		flow.Status = "error"
		flow.Error = err.Error()
		s.mu.Unlock()
		s.writeFlowResult(w, flow)
		return
	}
	s.mu.Lock()
	flow.Status = "ok"
	flow.Account = acct
	s.mu.Unlock()
	// 登录成功后立即刷新一次模型目录（失败不影响登录结果）。
	_, _ = s.refreshCatalog(r.Context())
	s.writeFlowResult(w, flow)
}

func (s *Server) writeFlowResult(w http.ResponseWriter, flow *deviceFlow) {
	resp := map[string]any{"id": flow.ID, "status": flow.Status}
	if flow.Error != "" {
		resp["error"] = flow.Error
	}
	if flow.Account != nil {
		resp["account"] = map[string]any{
			"id": flow.Account.ID, "name": flow.Account.Name, "email": flow.Account.Email,
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// enrollAccount 用 refresh token + DPoP 密钥登记账号：先校验会话/登记设备，再入库。
func (s *Server) enrollAccount(ctx context.Context, refreshToken string, jwk *freecode.JWK) (*store.Account, error) {
	cred := &freecode.Credential{ID: "pending", RefreshToken: refreshToken, JWK: jwk}
	session, err := s.Client.Session(ctx, cred)
	if err != nil {
		return nil, fmt.Errorf("校验会话失败: %w", err)
	}
	acct, created, err := s.Store.AddAccount(store.Account{
		Name:         firstNonEmpty(session.Name, session.Email, "freecode 账号"),
		Email:        session.Email,
		UserID:       session.UserID,
		RefreshToken: refreshToken,
		DpopJWK:      jwk,
		Proxy:        s.proxies.nextForNewAccount(),
	})
	if err != nil {
		return nil, err
	}
	if created {
		// 账号入库后刷新其会话（此时用真实账号 ID 缓存 token）。
		if _, serr := s.Client.Session(ctx, acct.Credential()); serr != nil {
			return &acct, nil
		}
	}
	return &acct, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (s *Server) gcFlowsLocked() {
	now := time.Now()
	for id, f := range s.flows {
		if now.After(f.ExpiresAt.Add(5*time.Minute)) || (f.Status != "pending" && f.Status != "") {
			if now.After(f.ExpiresAt) || f.Status == "ok" || f.Status == "error" {
				delete(s.flows, id)
			}
		}
	}
}

// handleDesktopImport 是 POST /api/accounts/desktop-import：
// 导入桌面端已登录的 session.json（明文 fcv3: 记录）。
//
// shortcut: Windows 上桌面端用 DPAPI / electron-safe-storage 加密（version 2/3），
// 这里暂不解密，遇到时提示改用设备登录；非 Windows 或开发档位（明文）直接可导。
func (s *Server) handleDesktopImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 POST", "invalid_request_error")
		return
	}
	refreshToken, jwk, err := readDesktopCredential()
	if err != nil {
		writeOpenAIErr(w, http.StatusBadRequest, err.Error(), "desktop_import_failed")
		return
	}
	acct, err := s.enrollAccount(r.Context(), refreshToken, jwk)
	if err != nil {
		writeOpenAIErr(w, http.StatusBadGateway, err.Error(), "upstream_error")
		return
	}
	_, _ = s.refreshCatalog(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"account": map[string]any{"id": acct.ID, "name": acct.Name, "email": acct.Email},
	})
}

// readDesktopCredential 读取桌面端凭据文件（%LOCALAPPDATA%\freecode\session.json 等）。
func readDesktopCredential() (string, *freecode.JWK, error) {
	candidates := desktopCredentialPaths()
	for _, path := range candidates {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var wrapper struct {
			Version   int    `json:"version"`
			Encrypted string `json:"protectedSessionToken"`
		}
		if json.Unmarshal(raw, &wrapper) == nil && wrapper.Encrypted != "" {
			return "", nil, fmt.Errorf("桌面端凭据已加密（DPAPI / safeStorage），暂不支持导入；请用设备登录")
		}
		text := strings.TrimSpace(string(raw))
		text = strings.TrimPrefix(text, `"`)
		text = strings.TrimSuffix(text, `"`)
		if !strings.HasPrefix(text, "fcv3:") {
			continue
		}
		var record struct {
			RefreshToken string        `json:"refreshToken"`
			DpopJWK      *freecode.JWK `json:"dpopPrivateJwk"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(text, "fcv3:")), &record); err != nil {
			continue
		}
		if record.RefreshToken == "" || !record.DpopJWK.Valid() {
			continue
		}
		return record.RefreshToken, record.DpopJWK, nil
	}
	return "", nil, fmt.Errorf("未找到可导入的桌面端凭据（%s）；请用设备登录", strings.Join(candidates, " / "))
}

func desktopCredentialPaths() []string {
	root := os.Getenv("LOCALAPPDATA")
	if root == "" {
		root = os.Getenv("APPDATA")
	}
	if root == "" {
		home, _ := os.UserHomeDir()
		root = filepath.Join(home, ".config")
	}
	dir := filepath.Join(root, "freecode")
	return []string{
		filepath.Join(dir, "session.json"),
		filepath.Join(dir, "profiles", "production", "session.json"),
		filepath.Join(dir, "profiles", "development", "session.json"),
	}
}

// handleKeys 是 /api/keys（GET 列表 / POST 签发）。
func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// 只给哈希/前缀，不回明文（明文只在签发那一刻出现一次）。
		views := make([]map[string]any, 0)
		for _, k := range s.Store.Keys() {
			views = append(views, map[string]any{
				"id": k.ID, "name": k.Name, "prefix": k.Prefix, "createdAt": k.CreatedAt, "rpm": k.RPM,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"keys": views})
	case http.MethodPost:
		var body struct {
			Name string  `json:"name"`
			RPM  float64 `json:"rpm"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		key, err := s.Store.CreateKey(strings.TrimSpace(body.Name))
		if err != nil {
			writeOpenAIErr(w, http.StatusInternalServerError, err.Error(), "internal_error")
			return
		}
		if body.RPM > 0 {
			if err := s.Store.SetKeyRPM(key.ID, body.RPM); err != nil {
				writeOpenAIErr(w, http.StatusInternalServerError, err.Error(), "internal_error")
				return
			}
			key.RPM = body.RPM
		}
		writeJSON(w, http.StatusOK, map[string]any{"key": key})
	default:
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET / POST", "invalid_request_error")
	}
}

// handleKeyItem 是 /api/keys/{id}（DELETE）。
func (s *Server) handleKeyItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 DELETE", "invalid_request_error")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/keys/")
	found, err := s.Store.DeleteKey(id)
	if err != nil {
		writeOpenAIErr(w, http.StatusInternalServerError, err.Error(), "internal_error")
		return
	}
	if !found {
		writeOpenAIErr(w, http.StatusNotFound, "密钥不存在", "not_found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

// handleLogs 是 GET /api/logs。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIErr(w, http.StatusMethodNotAllowed, "仅支持 GET", "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": s.logs.Recent(200)})
}

// jsonDecodeBody 解析可选的 JSON 请求体（空体不算错）。
func jsonDecodeBody(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, v)
}

func randomID(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)[:n]
}
