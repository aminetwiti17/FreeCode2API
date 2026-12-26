// Package pool 是号池的运行时调度：分组轮询、冷却、失败换号。
//
// 账号本身存在 store；pool 只记运行时状态（游标 / 冷却 / 封禁原因）。
package pool

import (
	"sync"
	"time"

	"freecode2api/internal/store"
)

// Pool 在 store 的账号列表上做轮询选择。
type Pool struct {
	st     *store.Store
	mu     sync.Mutex
	cursor int
	// cooldownUntil 记录账号的冷却截止时间（429 / 容量 / 上游抖动）。
	cooldownUntil map[string]time.Time
	// reason 记录最近一次失败原因，便于控制台显示。
	reason map[string]string
}

// New 构造号池。
func New(st *store.Store) *Pool {
	return &Pool{st: st, cooldownUntil: map[string]time.Time{}, reason: map[string]string{}}
}

// Pick 按轮询顺序选出下一个可用账号，排除 exclude 中的账号。
//
// 可用判据：未停用、未封禁、不在冷却期。全部处于冷却时返回 nil。
func (p *Pool) Pick(exclude map[string]bool) *store.Account {
	accounts := p.st.Accounts()
	if len(accounts) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	total := len(accounts)
	for i := 0; i < total; i++ {
		idx := (p.cursor + i) % total
		a := &accounts[idx]
		if exclude[a.ID] || a.Disabled || a.Blocked {
			continue
		}
		if until, ok := p.cooldownUntil[a.ID]; ok && now.Before(until) {
			continue
		}
		p.cursor = (idx + 1) % total
		return a
	}
	return nil
}

// PickSkipping 在 Pick 的基础上跳过 skip 判定为不可用的账号
// （例如账号绑定的出口代理正在冷却）；全部被跳过时退回 Pick，避免整池饿死。
func (p *Pool) PickSkipping(exclude map[string]bool, skip func(a *store.Account) bool) *store.Account {
	if skip == nil {
		return p.Pick(exclude)
	}
	accounts := p.st.Accounts()
	if len(accounts) == 0 {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	try := func(applySkip bool) *store.Account {
		total := len(accounts)
		for i := 0; i < total; i++ {
			idx := (p.cursor + i) % total
			a := &accounts[idx]
			if exclude[a.ID] || a.Disabled || a.Blocked {
				continue
			}
			if until, ok := p.cooldownUntil[a.ID]; ok && now.Before(until) {
				continue
			}
			if applySkip && skip(a) {
				continue
			}
			p.cursor = (idx + 1) % total
			return a
		}
		return nil
	}
	acct := try(true)
	if acct == nil {
		acct = try(false)
	}
	p.mu.Unlock()
	return acct
}

// PickWhere 选出下一个满足 eligible 的可用账号（未排除、未停用、未封禁、未冷却）。
// 与 PickSkipping 不同：全部被 eligible 拒绝时直接返回 nil，不回退到不满足条件的账号。
func (p *Pool) PickWhere(exclude map[string]bool, eligible func(a *store.Account) bool) *store.Account {
	accounts := p.st.Accounts()
	if len(accounts) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	total := len(accounts)
	for i := 0; i < total; i++ {
		idx := (p.cursor + i) % total
		a := &accounts[idx]
		if exclude[a.ID] || a.Disabled || a.Blocked {
			continue
		}
		if until, ok := p.cooldownUntil[a.ID]; ok && now.Before(until) {
			continue
		}
		if eligible != nil && !eligible(a) {
			continue
		}
		p.cursor = (idx + 1) % total
		return a
	}
	return nil
}

// Cooldown 让账号进入冷却（Retry-After 或退避）。
func (p *Pool) Cooldown(id string, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d <= 0 {
		d = 30 * time.Second
	}
	p.cooldownUntil[id] = time.Now().Add(d)
	p.reason[id] = reason
}

// Block 把账号标为封禁终态（上游策略 / 凭据失效）。
func (p *Pool) Block(id, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reason[id] = reason
}

// Note 记录最近一次失败原因。
func (p *Pool) Note(id, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reason[id] = reason
}

// OK 清除账号的冷却与失败原因。
func (p *Pool) OK(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cooldownUntil, id)
	delete(p.reason, id)
}

// Status 返回账号的运行时状态（控制台展示用）。
func (p *Pool) Status(id string) (cooldownUntil time.Time, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cooldownUntil[id], p.reason[id]
}

// Reset 清空运行时状态（账号被删 / 重新登录后）。
func (p *Pool) Reset(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cooldownUntil, id)
	delete(p.reason, id)
}

// HasWhere 报告是否存在满足 eligible 的可用账号（不推进轮询游标）。
func (p *Pool) HasWhere(exclude map[string]bool, eligible func(a *store.Account) bool) bool {
	accounts := p.st.Accounts()
	if len(accounts) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for i := range accounts {
		a := &accounts[i]
		if exclude[a.ID] || a.Disabled || a.Blocked {
			continue
		}
		if until, ok := p.cooldownUntil[a.ID]; ok && now.Before(until) {
			continue
		}
		if eligible != nil && !eligible(a) {
			continue
		}
		return true
	}
	return false
}

// PickID 指定账号优先：该账号可用（未停用/封禁/不在冷却与 exclude、skip 放行）时直接选它。
//
// 用于会话亲和：同一会话固定同一个账号，换取上游会话级前缀缓存与上下文连续性。
// 不推进轮询游标（其余账号的公平性不受影响）。
func (p *Pool) PickID(id string, exclude map[string]bool, skip func(a *store.Account) bool) *store.Account {
	if id == "" {
		return nil
	}
	accounts := p.st.Accounts()
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for i := range accounts {
		a := accounts[i]
		if a.ID != id || exclude[a.ID] || a.Disabled || a.Blocked {
			continue
		}
		if until, ok := p.cooldownUntil[a.ID]; ok && now.Before(until) {
			return nil
		}
		if skip != nil && skip(&a) {
			return nil
		}
		return &a
	}
	return nil
}
