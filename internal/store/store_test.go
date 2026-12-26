package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"freecode2api/internal/freecode"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("打开状态文件失败: %v", err)
	}
	return s
}

func TestAccountsCRUDAndReload(t *testing.T) {
	s := newTestStore(t)
	jwk, err := freecode.GenerateJWK()
	if err != nil {
		t.Fatalf("生成 JWK 失败: %v", err)
	}
	acct, created, err := s.AddAccount(Account{Name: "主账号", RefreshToken: "rt-1", DpopJWK: jwk})
	if err != nil || !created {
		t.Fatalf("新增账号失败: created=%v err=%v", created, err)
	}
	if acct.ID == "" {
		t.Fatal("账号 ID 为空")
	}
	// 相同 refresh token 去重。
	if _, created, _ := s.AddAccount(Account{Name: "重复", RefreshToken: "rt-1", DpopJWK: jwk}); created {
		t.Fatal("重复 refresh token 不应重复入库")
	}

	if err := s.UpdateAccount(acct.ID, func(a *Account) bool {
		a.Blocked = true
		a.BlockReason = "凭据失效"
		return true
	}); err != nil {
		t.Fatalf("更新账号失败: %v", err)
	}

	// 重新打开验证落盘。
	reopened, err := Open(s.Path())
	if err != nil {
		t.Fatalf("重新打开失败: %v", err)
	}
	got, ok := reopened.Account(acct.ID)
	if !ok || !got.Blocked || got.BlockReason != "凭据失效" {
		t.Fatalf("落盘内容不对: %+v ok=%v", got, ok)
	}
	if got.DpopJWK == nil || got.DpopJWK.X != jwk.X {
		t.Fatal("DPoP 私钥未持久化")
	}

	if found, err := reopened.DeleteAccount(acct.ID); err != nil || !found {
		t.Fatalf("删除账号失败: found=%v err=%v", found, err)
	}
	if len(reopened.Accounts()) != 0 {
		t.Fatal("删除后仍有账号")
	}
}

func TestCredentialCarriesDPoPKey(t *testing.T) {
	jwk, _ := freecode.GenerateJWK()
	a := &Account{ID: "acc_1", RefreshToken: "rt-x", DpopJWK: jwk}
	cred := a.Credential()
	if cred.ID != "acc_1" || cred.RefreshToken != "rt-x" || !cred.JWK.Valid() {
		t.Fatalf("凭据转换不对: %+v", cred)
	}
}

func TestKeysAndAuth(t *testing.T) {
	s := newTestStore(t)
	if s.HasKeys() {
		t.Fatal("新状态文件不应有密钥")
	}
	key, err := s.CreateKey("测试")
	if err != nil {
		t.Fatalf("签发密钥失败: %v", err)
	}
	if len(key.Key) < 20 || key.Key[:3] != "fc-" {
		t.Fatalf("密钥形态不对: %q", key.Key)
	}
	if !s.HasKeys() || !s.ValidKey(key.Key) {
		t.Fatal("新密钥应通过校验")
	}
	if s.ValidKey("fc-not-a-real-key") {
		t.Fatal("错误密钥不应通过校验")
	}
	if found, err := s.DeleteKey(key.ID); err != nil || !found {
		t.Fatalf("删除密钥失败: found=%v err=%v", found, err)
	}
	if s.HasKeys() {
		t.Fatal("删除后应无密钥")
	}
}

func TestKeyRandomnessAndUniqueness(t *testing.T) {
	s := newTestStore(t)
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		k, err := s.CreateKey("")
		if err != nil {
			t.Fatalf("签发密钥失败: %v", err)
		}
		if seen[k.Key] {
			t.Fatalf("密钥重复: %s", k.Key)
		}
		seen[k.Key] = true
	}
}

func TestModelsCacheAndPassword(t *testing.T) {
	s := newTestStore(t)
	if s.Models() != nil {
		t.Fatal("初始模型缓存应为空")
	}
	if err := s.SaveModels(ModelsCache{
		AccountID:    "acc_1",
		Models:       []freecode.CatalogModel{{ID: "free", Label: "Free"}, {ID: "gemini-neon", Label: "Helium"}},
		DefaultModel: "free",
	}); err != nil {
		t.Fatalf("保存模型缓存失败: %v", err)
	}
	cache := s.Models()
	if cache == nil || len(cache.Models) != 2 || cache.DefaultModel != "free" {
		t.Fatalf("模型缓存不对: %+v", cache)
	}
	if cache.FetchedAt == 0 {
		t.Fatal("FetchedAt 未写入")
	}
	// 返回的是副本：改动不影响存储。
	cache.Models[0].ID = "mutated"
	if s.Models().Models[0].ID != "free" {
		t.Fatal("Models() 应返回副本")
	}

	if err := s.SetAdminPassword("s3cr3t"); err != nil {
		t.Fatalf("设置口令失败: %v", err)
	}
	raw, _ := os.ReadFile(s.Path())
	var dump map[string]any
	if err := json.Unmarshal(raw, &dump); err != nil {
		t.Fatalf("状态文件不是合法 JSON: %v", err)
	}
	if dump["adminPassword"] != "s3cr3t" {
		t.Fatalf("口令未落盘: %v", dump["adminPassword"])
	}
}

func TestStateFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 不按 POSIX 位执行 0600 权限，改由部署时设置 ACL")
	}
	s := newTestStore(t)
	info, err := os.Stat(s.Path())
	if err != nil {
		t.Fatalf("状态文件不存在: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("状态文件权限应为 0600，得到 %o", info.Mode().Perm())
	}
}

func TestProfileUniquenessAndMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("打开状态文件失败: %v", err)
	}
	a1, _, _ := st.AddAccount(Account{Name: "a", RefreshToken: "rt1"})
	a2, _, _ := st.AddAccount(Account{Name: "b", RefreshToken: "rt2"})
	p1 := &freecode.Profile{Epoch: 1, DeviceSalt: "salt1", InstallID: "h1_aaaa", ExitKey: "1.2.3.4:1080"}
	if err := st.SetProfile(a1.ID, p1); err != nil {
		t.Fatalf("设置身份档案失败: %v", err)
	}
	for _, dup := range []*freecode.Profile{
		{Epoch: 1, DeviceSalt: "salt2", InstallID: "h1_bbbb", ExitKey: "1.2.3.4:1080"}, // 出口冲突
		{Epoch: 1, DeviceSalt: "salt3", InstallID: "h1_aaaa", ExitKey: "5.6.7.8:1080"}, // 安装号冲突
		{Epoch: 1, DeviceSalt: "salt1", InstallID: "h1_cccc", ExitKey: "5.6.7.8:1080"}, // 设备盐冲突
		{Epoch: 1, DeviceSalt: "salt4", InstallID: "h1_dddd", ExitKey: "5.6.7.8:1080", Fingerprint: ""},
	} {
		if err := st.SetProfile(a2.ID, dup); err == nil && dup.DeviceSalt != "salt4" {
			t.Fatalf("唯一性冲突应报错: %+v", dup)
		}
	}
	// 换一代身份：历史保留
	next := &freecode.Profile{Epoch: 2, DeviceSalt: "salt9", InstallID: "h1_zzzz", ExitKey: "1.2.3.4:1080"}
	if err := st.SetProfile(a1.ID, next); err != nil {
		t.Fatalf("换身份失败: %v", err)
	}
	got, _ := st.Account(a1.ID)
	if got.Profile.Epoch != 2 || len(got.ProfileHistory) != 1 || got.ProfileHistory[0].DeviceSalt != "salt1" {
		t.Fatalf("历史 epoch 未保留: %+v", got)
	}

	// 旧字段 DeviceSalt 迁入 Profile
	legacy := `{"version":1,"accounts":[{"id":"acc_old","name":"o","refreshToken":"rt_old","deviceSalt":"legacysalt"}]}`
	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	ls, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("打开旧状态文件失败: %v", err)
	}
	old, _ := ls.Account("acc_old")
	if old.Profile == nil || old.Profile.DeviceSalt != "legacysalt" || old.Profile.InstallID == "" || old.DeviceSalt != "" {
		t.Fatalf("旧 DeviceSalt 未迁移: %+v", old)
	}
}

// 高频统计字段走延迟写回：内存立刻生效，落盘合并（Flush 后一致）。
func TestDebouncedUpdateFlushes(t *testing.T) {
	st := newTestStore(t)
	a, _, _ := st.AddAccount(Account{Name: "a", RefreshToken: "rt-d"})
	st.UpdateAccountDebounced(a.ID, func(acc *Account) bool { acc.LastUsedAt = 12345; return true })
	if got, _ := st.Account(a.ID); got.LastUsedAt != 12345 {
		t.Fatalf("内存未更新: %+v", got)
	}
	// 还没落盘（debounce 内）
	raw, _ := os.ReadFile(st.Path())
	if strings.Contains(string(raw), "12345") {
		t.Fatal("debounce 内不应立即落盘")
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("Flush 失败: %v", err)
	}
	raw, _ = os.ReadFile(st.Path())
	if !strings.Contains(string(raw), "12345") {
		t.Fatal("Flush 后应落盘")
	}
}

// 下游密钥只存哈希；旧明文密钥在 Open 时迁移；列表不带明文。
func TestKeyHashingAndMigration(t *testing.T) {
	st := newTestStore(t)
	created, err := st.CreateKey("k1")
	if err != nil {
		t.Fatalf("签发密钥失败: %v", err)
	}
	if created.Key == "" || !strings.HasPrefix(created.Key, "fc-") {
		t.Fatalf("签发应返回明文: %+v", created)
	}
	if _, ok := st.MatchKey(created.Key); !ok {
		t.Fatal("明文应能匹配到密钥")
	}
	if _, ok := st.MatchKey("fc-wrong"); ok {
		t.Fatal("错误密钥不应匹配")
	}
	raw, _ := os.ReadFile(st.Path())
	if strings.Contains(string(raw), created.Key) {
		t.Fatal("状态文件里不应出现明文密钥")
	}
	for _, k := range st.Keys() {
		if k.Key != "" {
			t.Fatalf("内存里也不该留明文: %+v", k)
		}
	}

	// 旧明文密钥迁移
	legacy := `{"version":1,"keys":[{"id":"key_old","name":"old","key":"fc-legacyplaintext000000000000000000","createdAt":1}]}`
	p := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	ls, err := Open(p)
	if err != nil {
		t.Fatalf("打开旧状态失败: %v", err)
	}
	if _, ok := ls.MatchKey("fc-legacyplaintext000000000000000000"); !ok {
		t.Fatal("旧明文密钥应仍可用")
	}
	raw, _ = os.ReadFile(p)
	if strings.Contains(string(raw), "fc-legacyplaintext") {
		t.Fatal("旧明文应已迁成哈希")
	}
}

// 设了 FREECODE2API_STATE_KEY 时状态文件加密落盘，没口令打不开。
func TestStateEncryption(t *testing.T) {
	t.Setenv("FREECODE2API_STATE_KEY", "test-secret-key")
	p := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(p)
	if err != nil {
		t.Fatalf("打开失败: %v", err)
	}
	if _, _, err := st.AddAccount(Account{Name: "a", RefreshToken: "rt-secret"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if !strings.HasPrefix(string(raw), "FC2A1") || strings.Contains(string(raw), "rt-secret") {
		t.Fatal("状态文件应加密且不含明文凭据")
	}
	// 没口令打不开
	t.Setenv("FREECODE2API_STATE_KEY", "")
	if _, err := Open(p); err == nil {
		t.Fatal("没口令应打不开加密状态文件")
	}
	// 口令对了能打开，内容还在
	t.Setenv("FREECODE2API_STATE_KEY", "test-secret-key")
	st2, err := Open(p)
	if err != nil {
		t.Fatalf("解密打开失败: %v", err)
	}
	if len(st2.Accounts()) != 1 || st2.Accounts()[0].RefreshToken != "rt-secret" {
		t.Fatalf("解密后内容不对: %+v", st2.Accounts())
	}
}
