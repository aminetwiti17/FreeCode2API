package pool

import (
	"path/filepath"
	"testing"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/store"
)

func newPool(t *testing.T, tokens ...string) (*Pool, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("打开状态文件失败: %v", err)
	}
	jwk, _ := freecode.GenerateJWK()
	for _, tok := range tokens {
		if _, _, err := st.AddAccount(store.Account{Name: tok, RefreshToken: tok, DpopJWK: jwk}); err != nil {
			t.Fatalf("新增账号失败: %v", err)
		}
	}
	return New(st), st
}

func TestPickRoundRobin(t *testing.T) {
	p, _ := newPool(t, "a", "b", "c")
	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		acct := p.Pick(nil)
		if acct == nil {
			t.Fatal("应能选到账号")
		}
		seen[acct.RefreshToken]++
	}
	for _, tok := range []string{"a", "b", "c"} {
		if seen[tok] != 2 {
			t.Fatalf("轮询不均: %v", seen)
		}
	}
}

func TestPickSkipsDisabledBlockedAndCooled(t *testing.T) {
	p, st := newPool(t, "a", "b", "c")
	accounts := st.Accounts()
	_ = st.UpdateAccount(accounts[0].ID, func(a *store.Account) bool { a.Disabled = true; return true })
	_ = st.UpdateAccount(accounts[1].ID, func(a *store.Account) bool { a.Blocked = true; return true })

	acct := p.Pick(nil)
	if acct == nil || acct.RefreshToken != "c" {
		t.Fatalf("应只选到 c，得到 %+v", acct)
	}

	p.Cooldown(acct.ID, time.Minute, "429")
	if got := p.Pick(nil); got != nil {
		t.Fatalf("全部不可用时应返回 nil，得到 %+v", got)
	}
	p.OK(acct.ID)
	if got := p.Pick(nil); got == nil {
		t.Fatal("OK() 后应恢复可用")
	}
}

func TestPickHonoursExclude(t *testing.T) {
	p, st := newPool(t, "a", "b")
	accounts := st.Accounts()
	excluded := map[string]bool{accounts[0].ID: true}
	acct := p.Pick(excluded)
	if acct == nil || acct.RefreshToken != "b" {
		t.Fatalf("应跳过被排除账号，得到 %+v", acct)
	}
	excluded[accounts[1].ID] = true
	if got := p.Pick(excluded); got != nil {
		t.Fatalf("全部被排除时应返回 nil，得到 %+v", got)
	}
}

func TestPickEmptyPool(t *testing.T) {
	p, _ := newPool(t)
	if got := p.Pick(nil); got != nil {
		t.Fatalf("空号池应返回 nil，得到 %+v", got)
	}
}

func TestStatusAndReset(t *testing.T) {
	p, st := newPool(t, "a")
	acct := st.Accounts()[0]
	p.Cooldown(acct.ID, time.Minute, "session_busy")
	until, reason := p.Status(acct.ID)
	if !until.After(time.Now()) || reason != "session_busy" {
		t.Fatalf("冷却状态不对: until=%v reason=%s", until, reason)
	}
	p.Reset(acct.ID)
	if _, reason := p.Status(acct.ID); reason != "" {
		t.Fatalf("Reset 后应清空原因，得到 %q", reason)
	}
}

func TestBlockRecordsReason(t *testing.T) {
	p, st := newPool(t, "a")
	acct := st.Accounts()[0]
	p.Block(acct.ID, "401")
	if _, reason := p.Status(acct.ID); reason != "401" {
		t.Fatalf("Block 应记录原因，得到 %q", reason)
	}
}

func TestPickSkippingFallsBackWhenAllSkipped(t *testing.T) {
	p, st := newPool(t, "a", "b")
	accounts := st.Accounts()
	// 只有 b 被 skip 时选到 a。
	onlyB := map[string]bool{accounts[1].ID: true}
	acct := p.PickSkipping(nil, func(a *store.Account) bool { return onlyB[a.ID] })
	if acct == nil || acct.RefreshToken != "a" {
		t.Fatalf("应跳过被 skip 的账号，得到 %+v", acct)
	}
	// 全部被 skip 时退回普通选择，避免整池饿死。
	everyone := map[string]bool{accounts[0].ID: true, accounts[1].ID: true}
	if got := p.PickSkipping(nil, func(a *store.Account) bool { return everyone[a.ID] }); got == nil {
		t.Fatal("全部被 skip 时应退回 Pick，不能返回 nil")
	}
	// 仍遵守 exclude。
	if got := p.PickSkipping(map[string]bool{accounts[0].ID: true, accounts[1].ID: true}, func(a *store.Account) bool { return true }); got != nil {
		t.Fatalf("全部被排除时应返回 nil，得到 %+v", got)
	}
}
