package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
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
