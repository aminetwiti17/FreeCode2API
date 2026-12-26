package freecode

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 上游常量（取自桌面端 local/runtime.mjs）。
const (
	DefaultAuthOrigin = "https://auth.freecode.sh"
	DefaultAPIOrigin  = "https://api.freecode.sh"

	clientID         = "freecode-cli"
	oauthScope       = "openid profile email offline_access freecode:inference"
	pathDeviceCode   = "/api/auth/device/code"
	pathToken        = "/api/auth/oauth2/token"
	pathSession      = "/api/auth/get-session"
	pathCatalog      = "/api/workspace/funded-models"
	pathMessages     = "/api/workspace/inference/v1/messages"
	pathUsage        = "/api/workspace/usage"
	pathVoucherClaim = "/api/workspace/model-vouchers/claim"

	grantDeviceCode = "urn:ietf:params:oauth:grant-type:device_code"
	grantRefresh    = "refresh_token"

	// DefaultClientVersion 是桌面端当前版本（resources/app/package.json 的 version）。
	// 来源：https://releases.freecode.sh/native/desktop/channels/rc.json（manifest 是 base64 JSON）。
	// 过旧时上游返 409 client_update_required，此时网关会在 /api/status 里标 clientUpdateRequired。
	// shortcut: 常量硬编码，上游发新版后需手动跟进（rc 渠道 2026-12-26: 0.1.0-rc.2037），
	// 需要自动跟进时改为启动时拉 channel manifest。
	DefaultClientVersion = "0.1.0-rc.2037"

	headerMachineIdentity = "x-freecode-machine-identity"
	headerInstallation    = "x-freecode-installation"
	headerVersion         = "x-freecode-version"
	headerSurface         = "x-freecode-surface"
	headerConversation    = "x-freecode-conversation"
	headerConvCreatedAt   = "x-freecode-conversation-created-at"
	headerFundedCatalog   = "x-freecode-desktop-funded-catalog"
)

// Credential 是一个上游账号的凭据：轮换 refresh token + 绑定的 DPoP 私钥。
type Credential struct {
	ID           string
	RefreshToken string
	JWK          *JWK
}

// Token 是 access token 与到期时间。
type Token struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// Client 是上游客户端：一个实例服务所有账号（按账号缓存 access token）。
type Client struct {
	AuthOrigin string
	APIOrigin  string
	HTTP       *http.Client

	Version     string
	Platform    string
	Arch        string
	Timezone    string
	DeviceLabel string

	Identity  *Identity
	InstallID string

	// OnRefresh 在 refresh token 轮换（或首次兑换）后被调用，用于回写状态文件。
	OnRefresh func(accountID, refreshToken, accessToken string, expiresAt time.Time)

	// HTTPFor 按账号返回专属出口的 http.Client（nil 表示走默认出口）。
	// 号池按账号绑代理，代理池在 server 层。
	HTTPFor func(accountID string) *http.Client

	// ProfileFor 返回账号的身份档案：非 nil 时该账号用档案里的盐/安装号/标签，
	// 上游看到的是一台独立设备；nil 表示用主机身份。由 server 层从 store 读取。
	ProfileFor func(accountID string) *Profile

	mu          sync.Mutex
	tokens      map[string]*Token
	refreshLock map[string]*sync.Mutex
	identities  map[string]*Identity
}

// NewClient 构造上游客户端，自动探测机器指纹与安装号。
func NewClient() *Client {
	id, _ := DetectIdentity()
	return &Client{
		AuthOrigin:  DefaultAuthOrigin,
		APIOrigin:   DefaultAPIOrigin,
		HTTP:        newHTTPClient(),
		Version:     DefaultClientVersion,
		Platform:    nodePlatform(),
		Arch:        nodeArch(),
		Timezone:    detectTimezone(),
		DeviceLabel: deviceLabel(nodePlatform()),
		Identity:    id,
		InstallID:   InstallID(),
		tokens:      map[string]*Token{},
	}
}

// newHTTPClient 是默认出口的上游客户端（未绑代理账号用）。
//
// 不设总超时（流式响应可以跑很久），只限制响应头：上游/出口卡住时不能无限挂。
func newHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
		ForceAttemptHTTP2:     true,
	}}
}

func deviceLabel(platform string) string {
	switch platform {
	case "win32":
		return "Free Code on Windows"
	case "darwin":
		return "Free Code on macOS"
	case "linux":
		return "Free Code on Linux"
	}
	return "Free Code"
}

func detectTimezone() string {
	if tz := strings.TrimSpace(loadLocalTimezone()); tz != "" {
		return tz
	}
	return "UTC"
}

// clientHeaders 是桌面端 freeCodeClientHeaders 的同款客户端标识头。
//
// accountID 带上身份档案时，整份设备信息（指纹 / 安装号 / 时区 / 平台标签）
// 都来自档案 —— 同一个安装号配多台“设备”比不伪装更显眼。
func (c *Client) clientHeaders(accountID string) map[string]string {
	p := c.profileFor(accountID)
	platform, arch, label, tz, install := c.Platform, c.Arch, c.DeviceLabel, c.Timezone, c.InstallID
	if p != nil {
		if p.Platform != "" {
			platform = p.Platform
		}
		if p.Arch != "" {
			arch = p.Arch
		}
		if p.DeviceLabel != "" {
			label = p.DeviceLabel
		}
		if p.Timezone != "" {
			tz = p.Timezone
		}
		if p.InstallID != "" {
			install = p.InstallID
		}
	}
	h := map[string]string{
		"user-agent":  "FreeCode/" + c.Version,
		headerVersion: c.Version,
		"accept":      "application/json",
	}
	if platform != "" {
		h["x-freecode-platform"] = platform
	}
	if arch != "" {
		h["x-freecode-architecture"] = arch
	}
	if label != "" {
		h["x-freecode-device-label"] = label
	}
	if tz != "" {
		h["x-freecode-timezone"] = tz
	}
	if install != "" {
		h[headerInstallation] = install
	}
	if id := c.identityFor(accountID); id != nil {
		if enc, err := id.Encoded(); err == nil {
			h[headerMachineIdentity] = enc
		}
	}
	return h
}

// profileFor 返回该账号的身份档案（无档案 / 没配回调时为 nil）。
func (c *Client) profileFor(accountID string) *Profile {
	if c.ProfileFor == nil || accountID == "" {
		return nil
	}
	p := c.ProfileFor(accountID)
	if p == nil || p.DeviceSalt == "" {
		return nil
	}
	return p
}

// identityFor 返回该账号应使用的设备指纹（带缓存）。
func (c *Client) identityFor(accountID string) *Identity {
	p := c.profileFor(accountID)
	if p == nil {
		return c.Identity
	}
	key := accountID + "\x00" + p.DeviceSalt
	c.mu.Lock()
	if id := c.identities[key]; id != nil {
		c.mu.Unlock()
		return id
	}
	c.mu.Unlock()
	id, err := DetectIdentityFor(p.DeviceSalt)
	if err != nil || id == nil {
		return c.Identity
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.identities == nil {
		c.identities = map[string]*Identity{}
	}
	c.identities[key] = id
	return id
}

// IdentityQuality 报告本机指纹质量（strong 才能过设备校验）。
func (c *Client) IdentityQuality() string {
	if c.Identity == nil {
		return "weak"
	}
	return c.Identity.Quality
}

// --- token 缓存与刷新 ---

func (c *Client) cachedToken(accountID string) *Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens[accountID]
}

func (c *Client) storeToken(accountID string, t *Token) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == nil {
		c.tokens = map[string]*Token{}
	}
	c.tokens[accountID] = t
}

func (c *Client) invalidateToken(accountID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.tokens[accountID]; t != nil {
		t.AccessToken = ""
		t.ExpiresAt = time.Time{}
	}
}

// Token 返回可用的 access token，过期则先刷新。
//
// 同一账号的刷新串行化：refresh token 每次刷新都会轮换，并发刷新会让输的
// 请求拿到 invalid_grant（还会被当成传输层失败记到出口账上）。
func (c *Client) Token(ctx context.Context, cred *Credential) (*Token, error) {
	if cred == nil || cred.RefreshToken == "" || !cred.JWK.Valid() {
		return nil, errors.New("账号凭据不完整")
	}
	if t := c.freshToken(cred.ID); t != nil {
		return t, nil
	}
	lock := c.refreshMutex(cred.ID)
	lock.Lock()
	defer lock.Unlock()
	// 拿锁后重查：等锁期间可能已经被别的请求刷好了。
	if t := c.freshToken(cred.ID); t != nil {
		return t, nil
	}
	return c.refreshToken(ctx, cred)
}

func (c *Client) freshToken(accountID string) *Token {
	t := c.cachedToken(accountID)
	if t != nil && t.AccessToken != "" && time.Until(t.ExpiresAt) > 30*time.Second {
		return t
	}
	return nil
}

func (c *Client) refreshMutex(accountID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshLock == nil {
		c.refreshLock = map[string]*sync.Mutex{}
	}
	l := c.refreshLock[accountID]
	if l == nil {
		l = &sync.Mutex{}
		c.refreshLock[accountID] = l
	}
	return l
}

func (c *Client) refreshToken(ctx context.Context, cred *Credential) (*Token, error) {
	tok, err := c.exchange(ctx, cred, map[string]string{
		"grant_type":    grantRefresh,
		"refresh_token": cred.RefreshToken,
		"client_id":     clientID,
	}, cred.JWK)
	if err != nil {
		return nil, err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = cred.RefreshToken
	}
	c.storeToken(cred.ID, tok)
	if c.OnRefresh != nil {
		c.OnRefresh(cred.ID, tok.RefreshToken, tok.AccessToken, tok.ExpiresAt)
	}
	return tok, nil
}

// exchange 兑换 token（设备码 / refresh token 共用）。
func (c *Client) exchange(ctx context.Context, cred *Credential, form map[string]string, jwk *JWK) (*Token, error) {
	url := c.AuthOrigin + pathToken
	proof, err := jwk.Proof(http.MethodPost, url, "", time.Now())
	if err != nil {
		return nil, err
	}
	values := make([]string, 0, len(form)*2)
	for k, v := range form {
		values = append(values, k+"="+urlQueryEscape(v))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(strings.Join(values, "&")))
	if err != nil {
		return nil, err
	}
	for k, v := range c.clientHeaders(cred.ID) {
		req.Header.Set(k, v)
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("dpop", proof)
	resp, err := c.httpClientFor(ctx, cred.ID).Do(req)
	if err != nil {
		return nil, fmt.Errorf("token 请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		herr := newHTTPError("token 兑换", resp.StatusCode, body)
		herr.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, herr
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("token 响应解析失败: %w", err)
	}
	if out.AccessToken == "" {
		return nil, errors.New("上游未返回 access token")
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &Token{
		AccessToken:  out.AccessToken,
		RefreshToken: out.RefreshToken,
		ExpiresAt:    time.Now().Add(ttl),
	}, nil
}

func (c *Client) httpClient() *http.Client {
	return c.httpClientFor(context.Background(), "")
}

// httpClientFor 选择某个账号的出口客户端：账号专属代理优先，其次默认客户端。
//
// ctx 里带了显式出口（WithHTTPClient，预检探活用）时优先用它。
func (c *Client) httpClientFor(ctx context.Context, accountID string) *http.Client {
	if hc := httpClientFromContext(ctx); hc != nil {
		return hc
	}
	if c.HTTPFor != nil && accountID != "" {
		if hc := c.HTTPFor(accountID); hc != nil {
			return hc
		}
	}
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

type httpClientCtxKey struct{}

// WithHTTPClient 在 ctx 里指定本次请求使用的 http.Client（出口能力预检用）。
func WithHTTPClient(ctx context.Context, hc *http.Client) context.Context {
	return context.WithValue(ctx, httpClientCtxKey{}, hc)
}

func httpClientFromContext(ctx context.Context) *http.Client {
	if ctx == nil {
		return nil
	}
	if hc, ok := ctx.Value(httpClientCtxKey{}).(*http.Client); ok {
		return hc
	}
	return nil
}

// --- 带 DPoP 自证的请求 ---

// transientAttempts 是传输层抖动（代理 EOF / 连接重置）的重试次数。
const transientAttempts = 3

// send 发起一次带 DPoP 自证与机器指纹头的请求。
//
// 传输层瞬时错误自动重试；401 刷新 token 重试一次；
// 403 device_verification_required 先登记设备（/api/auth/get-session）再重试一次。
func (c *Client) send(ctx context.Context, cred *Credential, method, origin, path string, body []byte, extra map[string]string) (*http.Response, error) {
	if origin == "" {
		origin = c.APIOrigin
	}
	resp, err := c.roundTrip(ctx, cred, method, origin, path, body, extra)
	if err == nil {
		return resp, nil
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return nil, err
	}
	if httpErr.Status == http.StatusUnauthorized {
		c.invalidateToken(cred.ID)
		if retried, rerr := c.roundTrip(ctx, cred, method, origin, path, body, extra); rerr == nil {
			return retried, nil
		}
	}
	if httpErr.Code == "device_verification_required" {
		if _, serr := c.Session(ctx, cred); serr == nil {
			if retried, rerr := c.roundTrip(ctx, cred, method, origin, path, body, extra); rerr == nil {
				return retried, nil
			}
		}
	}
	return nil, err
}

// roundTrip 执行一次 HTTP 往返（含瞬时传输错误重试），非 2xx 返回 *HTTPError。
func (c *Client) roundTrip(ctx context.Context, cred *Credential, method, origin, path string, body []byte, extra map[string]string) (*http.Response, error) {
	url := origin + path
	var lastErr error
	for attempt := 0; attempt < transientAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
			}
		}
		tok, err := c.Token(ctx, cred)
		if err != nil {
			return nil, err
		}
		proof, err := cred.JWK.Proof(method, url, tok.AccessToken, time.Now())
		if err != nil {
			return nil, err
		}
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, reader)
		if err != nil {
			return nil, err
		}
		for k, v := range c.clientHeaders(cred.ID) {
			req.Header.Set(k, v)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		req.Header.Set("authorization", "DPoP "+tok.AccessToken)
		req.Header.Set("dpop", proof)
		if body != nil {
			req.Header.Set("content-type", "application/json")
		}
		resp, err := c.httpClientFor(ctx, cred.ID).Do(req)
		if err != nil {
			// 推理是 POST：只有「连接都没建起来」才能安全重试，
			// 否则可能把已经受理的请求重发一遍（重复生成）。
			if ctx.Err() != nil || !isTransient(err) || (method != http.MethodGet && !isDialError(err)) {
				return nil, err
			}
			lastErr = err
			continue
		}
		if resp.StatusCode/100 == 2 {
			return resp, nil
		}
		raw, _ := readAllLimited(resp.Body, 1<<20)
		resp.Body.Close()
		herr := newHTTPError("上游请求", resp.StatusCode, raw)
		herr.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, herr
	}
	return nil, fmt.Errorf("上游连接失败: %w", lastErr)
}

// isDialError 判定错误是否发生在建连阶段（DNS / TCP / 代理握手）。
//
// 只有建连阶段失败才能确定请求体没送到上游，非幂等 POST 才能安全重试。
func isDialError(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		switch opErr.Op {
		case "dial", "proxyconnect":
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{"dial tcp", "dial unix", "proxyconnect", "connection refused", "no such host", "network is unreachable"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// isTransient 判定传输层瞬时错误（本地代理/上游偶发 EOF、连接重置）。
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{"eof", "connection reset", "broken pipe", "timeout", "connection refused", "tls handshake"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
