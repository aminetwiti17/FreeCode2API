// Package server 暴露 OpenAI / Anthropic 双协议 HTTP 接口、管理接口与控制台。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/pool"
	"freecode2api/internal/proxy"
	"freecode2api/internal/store"
)

// Server 是网关 HTTP 服务。
type Server struct {
	Store   *store.Store
	Client  *freecode.Client
	Pool    *pool.Pool
	Version string

	startAt  time.Time
	logs     *logRing
	metrics  *metrics
	ledger   *errorLedger
	sink     *logSink
	limiter  *accountLimiter
	breaker  *circuitBreaker
	sessions *sessionStore

	// capabilities 缓存各账号的模型目录（ergo 回退时判断账号有没有该模型）。
	capMu        sync.Mutex
	capabilities map[string]*modelCapability
	keyLim       *keyLimiter
	draining     atomic.Bool

	// proxies 是出口代理池运行时（账号级出口绑定 / 健康台账 / 预检）。
	proxies *proxyManager

	// affinity 是会话亲和表（会话 → 账号 + 上游会话 id）。
	affinity *affinityTable

	mu    sync.Mutex
	flows map[string]*deviceFlow

	// catalogMu 串行化模型目录刷新（避免并发打上游）。
	catalogMu     sync.Mutex
	catalogFailAt time.Time

	// clientOutdated 为 true 表示上游报过 409 client_update_required（版本得升）。
	clientOutdated atomic.Bool

	// queueWait 是所有账号并发位已满时，新请求排队等待空位的最长时间。
	queueWait time.Duration
}

// Config 是构造 Server 的参数。
type Config struct {
	Store   *store.Store
	Client  *freecode.Client
	Version string
}

// New 构造网关服务，并把 refresh token 轮换回写到状态文件。
func New(cfg Config) *Server {
	s := &Server{
		Store:     cfg.Store,
		Client:    cfg.Client,
		Pool:      pool.New(cfg.Store),
		Version:   cfg.Version,
		startAt:   time.Now(),
		logs:      newLogRing(300),
		metrics:   newMetrics(),
		ledger:    newErrorLedger(),
		sink:      openLogSink(strings.TrimSpace(os.Getenv("FREECODE2API_LOG_FILE")), cfg.Store.Path()),
		limiter:   newAccountLimiter(envIntOr("FREECODE2API_ACCOUNT_CONCURRENCY", 1), envFloatOr("FREECODE2API_ACCOUNT_RPM", 0)),
		breaker:   newCircuitBreaker(),
		sessions:  newSessionStore(),
		keyLim:    newKeyLimiter(),
		flows:     map[string]*deviceFlow{},
		proxies:   newProxyManager(),
		affinity:  newAffinityTable(),
		queueWait: time.Duration(envIntOr("FREECODE2API_QUEUE_WAIT_SECONDS", 60)) * time.Second,
	}
	if s.queueWait <= 0 {
		s.queueWait = 60 * time.Second
	}
	// 按账号绑出口：账号有 Proxy 就走该出口，否则走默认（或环境变量全局代理）。
	s.Client.HTTPFor = func(accountID string) *http.Client {
		acct, ok := s.Store.Account(accountID)
		if !ok || acct.Proxy == "" {
			return nil
		}
		return s.proxies.clientFor(acct.Proxy)
	}
	// 按账号的身份档案：有档案的账号在上游是一台独立设备（指纹/安装号/标签都来自档案）。
	s.Client.ProfileFor = func(accountID string) *freecode.Profile {
		acct, ok := s.Store.Account(accountID)
		if !ok {
			return nil
		}
		return acct.Profile
	}
	// 已判定为死出口的代理（vpn_blocked 类）重启后继续不分配：先回灌到健康台账，
	// 后面的 assignMissing / rebind 才会跳过它们。
	retired := s.Store.RetiredExits()
	for _, key := range retired {
		s.proxies.health.ReportError(key, errors.New("死出口（已判定）"))
	}
	if s.proxies.configured() {
		log.Printf("代理池已配置：%d 条出口（按账号绑定，未绑定的走默认出口）", s.proxies.pool.Len())
		if n := s.assignMissing(false); n > 0 {
			log.Printf("为 %d 个存量账号分配了出口", n)
		}
	}
	// 还绑在死出口上的存量账号换到可用出口。
	if len(retired) > 0 {
		n := 0
		for _, a := range s.Store.Accounts() {
			if s.rebindOffDeadExit(a.ID) {
				n++
			}
		}
		if n > 0 {
			log.Printf("为 %d 个绑在死出口上的账号换了出口", n)
			s.proxies.prune(s.Store.Accounts())
		}
	}
	// 身份档案漂移：启动时用档案重建指纹比对，不一致就告警（只告，不自动改）。
	if drift := s.identityDrift(); len(drift) > 0 {
		for id, msg := range drift {
			log.Printf("⚠ 身份漂移 %s: %s", id, msg)
		}
	}
	s.Client.OnRefresh = func(accountID, refreshToken, _ string, _ time.Time) {
		_ = s.Store.UpdateAccount(accountID, func(a *store.Account) bool {
			if a.RefreshToken == refreshToken {
				return false
			}
			a.RefreshToken = refreshToken
			return true
		})
	}
	return s
}

// Handler 返回带全部路由的 http.Handler。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	_ = mux

	// 数据面
	mux.HandleFunc("/v1/models", s.withAuth(s.handleModels))
	mux.HandleFunc("/v1/messages", s.withAuth(s.handleAnthropicMessages))
	mux.HandleFunc("/v1/messages/count_tokens", s.withAuth(s.handleCountTokens))
	mux.HandleFunc("/v1/chat/completions", s.withAuth(s.handleChatCompletions))
	mux.HandleFunc("/v1beta/models", s.withAuth(s.handleGeminiModels))
	mux.HandleFunc("/v1beta/models/", s.withAuth(s.handleGeminiModel))
	mux.HandleFunc("/healthz", s.handleHealth)

	// 控制台与管理接口
	mux.HandleFunc("/logo.svg", s.handleLogo)
	mux.HandleFunc("/favicon.ico", s.handleLogo)
	mux.HandleFunc("/", s.handleConsole)
	mux.HandleFunc("/admin", s.handleConsole)
	mux.HandleFunc("/style.css", s.handleConsoleAsset)
	mux.HandleFunc("/js/", s.handleConsoleAsset)
	mux.HandleFunc("/api/status", s.withAdminAuth(s.handleStatus))
	mux.HandleFunc("/api/accounts", s.withAdminAuth(s.handleAccounts))
	mux.HandleFunc("/api/accounts/device", s.withAdminAuth(s.handleDeviceStart))
	mux.HandleFunc("/api/accounts/device/", s.withAdminAuth(s.handleDevicePoll))
	mux.HandleFunc("/api/accounts/desktop-import", s.withAdminAuth(s.handleDesktopImport))
	mux.HandleFunc("/api/accounts/", s.withAdminAuth(s.handleAccountItem))
	mux.HandleFunc("/api/keys", s.withAdminAuth(s.handleKeys))
	mux.HandleFunc("/api/keys/", s.withAdminAuth(s.handleKeyItem))
	mux.HandleFunc("/api/models/refresh", s.withAdminAuth(s.handleModelsRefresh))
	mux.HandleFunc("/api/proxies", s.withAdminAuth(s.handleProxies))
	mux.HandleFunc("/api/proxies/assign", s.withAdminAuth(s.handleProxyAssign))
	mux.HandleFunc("/api/proxies/check", s.withAdminAuth(s.handleProxyCheck))
	mux.HandleFunc("/api/logs", s.withAdminAuth(s.handleLogs))
	mux.HandleFunc("/api/stats", s.withAdminAuth(s.handleStats))
	mux.HandleFunc("/api/session", s.handleSession)
	mux.HandleFunc("/metrics", s.withAdminAuth(s.handleMetrics))
	// 排空中的网关：停止接收新请求（已经在飞的流让它跑完）。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() && r.URL.Path != "/healthz" {
			w.Header().Set("Retry-After", "5")
			writeOpenAIErr(w, http.StatusServiceUnavailable, "网关正在重启，请稍后重试", "draining")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Close 释放后台资源（日志文件句柄等）。
func (s *Server) Close() {
	if s.sink != nil {
		s.sink.Close()
	}
	_ = s.Store.Flush()
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	accounts := s.Store.Accounts()
	active := 0
	for _, a := range accounts {
		if !a.Disabled && !a.Blocked {
			active++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"version":  s.Version,
		"accounts": active,
		"uptime":   int64(time.Since(s.startAt).Seconds()),
	})
}

// --- 账号选择与上游调用 ---

// maxAccountAttempts 是一次请求最多换几个账号。
const maxAccountAttempts = 4

// upstreamCall 用号池里的账号发起一次上游调用，失败按策略换号。
//
// fn 拿到账号与本次使用的模型名后发请求：失败时返回的 *HTTPError 决定是冷却换号、
// 封禁换号还是直接终止（客户端请求本身不合法）。model 是上游模型名（如 "free"），
// 遇免费日额度用尽且账号有 ergo 凭证时会用它重试（见 tryErgoFallback）。
//
// conv 非 nil 时做会话亲和：优先用会话绑定的账号，成功后记住绑定，换号则解除。
func (s *Server) upstreamCall(ctx context.Context, conv *conversation, model string, fn func(acct *store.Account, model string) (*http.Response, error)) (*http.Response, *store.Account, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.breaker.allow() {
		return nil, nil, errBreakerOpen
	}
	excluded := map[string]bool{}
	var lastErr error
	preferred := ""
	if conv != nil {
		preferred = conv.AccountID
	}
	// 只在部分账号上有的模型（如 ergo 凭证）：先刷新账号目录，再只从有该模型的账号里选。
	restricted := model != "" && !s.modelIsGlobal(model)
	if restricted {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		s.refreshCapabilities(rctx)
		cancel()
	}
	// skipBase 只检查出口冷却与账号模型能力（不检查并发位，并发位在 pickSlot 原子抢占）。
	skipBase := func(a *store.Account) bool {
		if s.proxies.cooling(a.Proxy) {
			return true
		}
		return restricted && !s.accountServesModel(a.ID, model)
	}
	eligible := func(a *store.Account) bool { return !skipBase(a) }
	waitUntil := time.Time{}
	for round := 0; round < 2; round++ {
		if round > 0 {
			// 上一轮全部命中 529 容量抖动：等待片刻后清空排除表再试一轮。
			he, isHTTP := lastErr.(*freecode.HTTPError)
			if !isHTTP || he.Code != "model_capacity_unavailable" || !s.hasEnabledAccount() {
				break
			}
			wait := capacityCooldown(he.Message)
			if he.RetryAfter > 0 {
				wait = he.RetryAfter
			}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(wait):
			}
			excluded = map[string]bool{}
			lastErr = nil
		}
		concurrencyBackoff := time.Duration(0)
		for attempt := 0; attempt < maxAccountAttempts; {
			acct, release := s.pickSlot(ctx, &preferred, excluded, eligible, &waitUntil)
			if acct == nil {
				break
			}
			if ctx.Err() != nil {
				release()
				return nil, nil, ctx.Err()
			}
			resp, err := fn(acct, model)
			if err == nil {
				return s.upstreamSuccess(conv, acct, resp, release, model), acct, nil
			}
			// free 日额度用尽但账号目录里有 ergo（凭证额度）：同一账号换 ergo 重试同一请求。
			if he, isHTTP := err.(*freecode.HTTPError); isHTTP && he.Code == "model_user_daily_budget_exhausted" && model == "free" && s.accountHasModel(acct, "ergo") {
				if conv != nil {
					conv.Fallback = model + "->ergo"
				}
				if resp2, err2 := fn(acct, "ergo"); err2 == nil {
					s.noteErgoFallback(acct.ID)
					return s.upstreamSuccess(conv, acct, resp2, release, "ergo"), acct, nil
				} else {
					if conv != nil {
						conv.FallbackFailed = true
					}
					// 凭证可能已过期/用尽：把 ergo 从该账号的目录缓存里去掉（/v1/models 不再展示它）。
					if he2, isHTTP2 := err2.(*freecode.HTTPError); isHTTP2 && (isModelUnavailable(he2) || he2.Code == "model_user_daily_budget_exhausted") {
						s.forgetAccountModel(acct.ID, "ergo")
					}
					err = err2
				}
			}
			release()
			lastErr = err
			httpErr, ok := err.(*freecode.HTTPError)
			if !ok {
				excluded[acct.ID] = true
				if conv != nil {
					conv.AccountID = ""
					s.affinity.drop(conv.Key)
				}
				// 传输层失败（多为出口问题）：记到出口账上并换号换出口。
				s.breaker.record(false)
				s.proxies.report(acct.Proxy, err)
				s.Pool.Note(acct.ID, err.Error())
				attempt++
				continue
			}
			s.noteUpstreamError(acct.ID, httpErr)
			if httpErr.Status >= 500 && httpErr.Code != "model_capacity_unavailable" {
				s.breaker.record(false)
			}
			// 拿到上游响应说明出口是通的。
			s.proxies.report(acct.Proxy, nil)
			switch {
			case httpErr.Code == "model_account_concurrency_limited":
				// 上游单账号同一时刻只允许一个 run。不把账号打入长冷却、也不解除会话亲和；
				// 如果池里没有其它空闲账号，短暂退避后重试，直到 queueWait。
				s.Pool.Note(acct.ID, httpErr.Error())
				s.Store.UpdateAccountDebounced(acct.ID, func(a *store.Account) bool {
					if a.LastError == httpErr.Error() {
						return false
					}
					a.LastError = httpErr.Error()
					return true
				})
				if s.queueWait <= 0 {
					return nil, acct, err
				}
				if waitUntil.IsZero() {
					waitUntil = time.Now().Add(s.queueWait)
				}
				if !time.Now().Before(waitUntil) {
					return nil, acct, err
				}
				concurrencyBackoff += time.Second
				if concurrencyBackoff > 3*time.Second {
					concurrencyBackoff = 3 * time.Second
				}
				delay := concurrencyBackoff
				if rem := time.Until(waitUntil); rem < delay {
					delay = rem
				}
				if delay > 0 {
					select {
					case <-ctx.Done():
						return nil, acct, ctx.Err()
					case <-time.After(delay):
					}
				}
				// 不排除该账号、也不消耗换号次数：重新抢占下一个空闲账号（可能是同一账号恢复）。
				attempt--
			case httpErr.Status == http.StatusUnauthorized || isAccountLevelForbidden(httpErr):
				excluded[acct.ID] = true
				if conv != nil {
					conv.AccountID = ""
					s.affinity.drop(conv.Key)
				}
				// 凭据失效 / 账号自身被策略拒绝：标为封禁，后续不再选用。
				s.Pool.Block(acct.ID, httpErr.Error())
				s.Store.UpdateAccountDebounced(acct.ID, func(a *store.Account) bool {
					if a.Blocked && a.BlockReason == httpErr.Error() {
						return false
					}
					a.Blocked = true
					a.BlockReason = httpErr.Error()
					a.LastError = httpErr.Error()
					return true
				})
				attempt++
			case isModelUnavailable(httpErr):
				excluded[acct.ID] = true
				if conv != nil {
					conv.AccountID = ""
					s.affinity.drop(conv.Key)
				}
				// 这个账号没有该模型（例如没有 ergo 凭证）：换个账号试，不冷却出口也不封号。
				s.Pool.Note(acct.ID, httpErr.Error())
				// 把该模型从账号目录缓存里去掉（/v1/models 不再展示这个账号没有的模型）。
				s.forgetAccountModel(acct.ID, model)
				// 不计入换号次数上限：excluded 保证不会死循环（全部账号试完就停）。
				attempt--
			case isExitLevelForbidden(httpErr):
				excluded[acct.ID] = true
				if conv != nil {
					conv.AccountID = ""
					s.affinity.drop(conv.Key)
				}
				// 出口 IP 被上游判为 VPN / 路由不支持：坏的是出口，不是账号。
				// 冷却这条出口并换号，账号保持可用（换条出口就行）。
				s.proxies.report(acct.Proxy, httpErr)
				if isDeadExit(httpErr) && acct.Proxy != "" {
					// IP 死刑落盘：出口健康台账是进程内的，重启也不会再把这条出口分出去。
					_ = s.Store.RetireExit(proxy.EgressKey(acct.Proxy))
					// 顺手把绑在这条死出口上的账号换到可用出口。
					if s.rebindOffDeadExit(acct.ID) {
						s.proxies.prune(s.Store.Accounts())
					}
				}
				s.Pool.Note(acct.ID, httpErr.Error())
				s.Store.UpdateAccountDebounced(acct.ID, func(a *store.Account) bool {
					if a.LastError == httpErr.Error() {
						return false
					}
					a.LastError = httpErr.Error()
					return true
				})
				attempt++
			case httpErr.Retryable():
				excluded[acct.ID] = true
				if conv != nil {
					conv.AccountID = ""
					s.affinity.drop(conv.Key)
				}
				cooldown := httpErr.RetryAfter
				switch httpErr.Code {
				case "model_user_daily_budget_exhausted":
					// 当日额度用尽（"resets in 9h 26m"）：冷却到重置以后再试，别每 45s 撞一次。
					cooldown = dailyBudgetCooldown(httpErr.Message)
				case "model_capacity_unavailable":
					// 上游容量抖动（"Try again in 5 seconds"）：短冷却几秒，本轮结束后重试一轮。
					cooldown = capacityCooldown(httpErr.Message)
					if httpErr.RetryAfter > 0 {
						cooldown = httpErr.RetryAfter
					}
				default:
					if cooldown <= 0 {
						cooldown = 45 * time.Second
					}
				}
				s.Pool.Cooldown(acct.ID, cooldown, httpErr.Error())
				if httpErr.Code != "model_capacity_unavailable" {
					s.limiter.drain(acct.ID, cooldown)
				}
				s.Pool.Note(acct.ID, httpErr.Error())
				s.Store.UpdateAccountDebounced(acct.ID, func(a *store.Account) bool {
					if a.LastError == httpErr.Error() {
						return false
					}
					a.LastError = httpErr.Error()
					return true
				})
				attempt++
			default:
				// 请求本身不合法（400 / 404 / 413 …）：换号也没用，直接返回。
				return nil, acct, err
			}
		}
	}
	if lastErr != nil {
		return nil, nil, lastErr
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if !s.hasEnabledAccount() {
		return nil, nil, errNoAccount
	}
	if s.Pool.HasWhere(nil, eligible) {
		return nil, nil, errAllAccountsBusy
	}
	return nil, nil, errAccountsCooling
}

// pickSlot 抢占一个空闲并发槽并返回账号与释放函数；没有空闲槽时若仍有未排除且
// 未冷却的账号（只是并发/RPM 满）则轮询等待，直到 waitUntil。
func (s *Server) pickSlot(ctx context.Context, preferred *string, excluded map[string]bool, eligible func(*store.Account) bool, waitUntil *time.Time) (*store.Account, func()) {
	skip := func(a *store.Account) bool { return !eligible(a) }
	for {
		var acct *store.Account
		if *preferred != "" {
			acct = s.Pool.PickID(*preferred, excluded, skip)
			*preferred = ""
		}
		if acct == nil {
			acct = s.Pool.PickWhere(excluded, eligible)
		}
		if acct != nil {
			if rel, ok := s.limiter.acquire(acct.ID); ok {
				return acct, rel
			}
		}
		if !s.Pool.HasWhere(excluded, eligible) || s.queueWait <= 0 {
			return nil, nil
		}
		if waitUntil.IsZero() {
			*waitUntil = time.Now().Add(s.queueWait)
		}
		if !time.Now().Before(*waitUntil) {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// capacityCooldown 从上游 529 文案里解析 "Try again in N seconds"，兜底 5 秒。
func capacityCooldown(msg string) time.Duration {
	re := regexp.MustCompile(`(?i)try again in\s+(\d+)\s*(?:s(?:ec(?:ond)?s?)?)?`)
	m := re.FindStringSubmatch(msg)
	if m == nil {
		return 5 * time.Second
	}
	sec, _ := strconv.Atoi(m[1])
	if sec <= 0 || sec > 30 {
		return 5 * time.Second
	}
	return time.Duration(sec) * time.Second
}

// hasEnabledAccount 报告号池里是否还有未停用且未封禁的账号。
func (s *Server) hasEnabledAccount() bool {
	for _, a := range s.Store.Accounts() {
		if !a.Disabled && !a.Blocked {
			return true
		}
	}
	return false
}

// upstreamHTTPError 把错误还原成 *freecode.HTTPError（非上游错误返回 false）。
func upstreamHTTPError(err error) (*freecode.HTTPError, bool) {
	var httpErr *freecode.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr, true
	}
	return nil, false
}

// isAccountLevelForbidden 判定 403 是否属于「账号本身不行」（凭据 / 封号 / 策略），
// 这类才把账号标为封禁终态；其余 403 一律按出口或容量问题处理（换出口 / 换号重试）。
func isAccountLevelForbidden(e *freecode.HTTPError) bool {
	if e == nil || e.Status != http.StatusForbidden {
		return false
	}
	switch e.Code {
	case "social_login_required", "account_blocked", "account_suspended",
		"account_disabled", "email_not_verified", "authentication_required":
		return true
	}
	return false
}

// isExitLevelForbidden 判定 403 是否属于出口 IP 的问题（VPN 判定 / 区域或模型路由不支持）。
// 换一条出口即可恢复，所以只冷却出口、不封账号。
func isExitLevelForbidden(e *freecode.HTTPError) bool {
	if e == nil || e.Status != http.StatusForbidden {
		return false
	}
	// 模型不可用（账号没这个模型/凭证）：不是出口的错，不归出口处理。
	if isModelUnavailable(e) {
		return false
	}
	switch e.Code {
	case "vpn_blocked", "proxy_blocked", "ip_blocked", "region_blocked",
		"unsupported_region", "session_busy",
		"device_verification_required":
		return true
	}
	// 未知 403：先按出口问题处理（宁可换出口，也不误封可用账号）。
	return e.Code != "social_login_required"
}

// isModelUnavailable 判定上游错误是不是「这个账号没有这个模型」（如 ergo 需凭证）。
func isModelUnavailable(e *freecode.HTTPError) bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case "unsupported_model_route", "model_not_available", "model_unavailable", "model_not_found":
		return e.Status == http.StatusForbidden || e.Status == http.StatusNotFound || e.Status == http.StatusBadRequest
	}
	return false
}

// dailyBudgetCooldown 从上游的 "resets in 9h 26m" 文案里解析冷却时长，兜底 1 小时。
func dailyBudgetCooldown(msg string) time.Duration {
	re := regexp.MustCompile(`(?i)resets? in\s+(?:(\d+)h)?\s*(?:(\d+)m)?`)
	m := re.FindStringSubmatch(msg)
	if m == nil {
		return time.Hour
	}
	h, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	d := time.Duration(h)*time.Hour + time.Duration(min)*time.Minute
	if d <= 0 {
		return time.Hour
	}
	return d + time.Minute
}

// isDeadExit 判定 403 是不是「这条出口 IP 不能用了」，这类要落盘、不再分给新账号。
//
// 不含 device_verification_required / session_busy：那是设备或容量问题，不是出口的错。
func isDeadExit(e *freecode.HTTPError) bool {
	switch e.Code {
	case "vpn_blocked", "proxy_blocked", "ip_blocked", "region_blocked", "unsupported_region":
		return true
	}
	return false
}

// --- 通用响应工具 ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeOpenAIErr 写出 OpenAI 风格错误。
func writeOpenAIErr(w http.ResponseWriter, status int, message, code string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": message, "type": openAIErrType(status), "code": code},
	})
}

// writeAnthropicErr 写出 Anthropic 风格错误。
func writeAnthropicErr(w http.ResponseWriter, status int, message, errType string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": message},
	})
}

func openAIErrType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "api_error"
	}
	return "invalid_request_error"
}

func anthropicErrType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status >= 500:
		return "api_error"
	}
	return "invalid_request_error"
}
