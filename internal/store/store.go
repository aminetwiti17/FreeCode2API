// Package store 是网关的状态文件：上游账号、下游密钥、模型目录缓存与设置。
//
// 单文件 JSON，0600 权限，写操作原子替换（临时文件 + rename）。
// 状态里没有上游密码，只有轮换 refresh token 与绑定的 DPoP 私钥。
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/proxy"
)

// Account 是一个上游账号。
type Account struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Email        string        `json:"email,omitempty"`
	UserID       string        `json:"userId,omitempty"`
	RefreshToken string        `json:"refreshToken"`
	DpopJWK      *freecode.JWK `json:"dpopJwk"`
	Proxy        string        `json:"proxy,omitempty"`

	// DeviceSalt 是旧字段（v1.4 及以前），Open 时迁入 Profile 并清空。
	DeviceSalt string `json:"deviceSalt,omitempty"`

	// Profile 是该账号的完整设备身份（账号 × 出口 × 设备强绑定），nil 表示用主机身份。
	// 四唯一：ExitKey / InstallID / DeviceSalt / Fingerprint 各自全池唯一（SetProfile 强制）。
	Profile *freecode.Profile `json:"profile,omitempty"`

	// ProfileHistory 是历史 epoch（审计：谁、何时、为何换的身份），只增不减。
	ProfileHistory []freecode.Profile `json:"profileHistory,omitempty"`

	Disabled    bool   `json:"disabled,omitempty"`
	Blocked     bool   `json:"blocked,omitempty"`
	BlockReason string `json:"blockReason,omitempty"`
	LastError   string `json:"lastError,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
	LastUsedAt  int64  `json:"lastUsedAt,omitempty"`
}

// Credential 把账号转成上游客户端凭据。
func (a *Account) Credential() *freecode.Credential {
	return &freecode.Credential{ID: a.ID, RefreshToken: a.RefreshToken, JWK: a.DpopJWK}
}

// APIKey 是下游调用密钥。
//
// 盘上只存哈希（sha256）与展示用前缀，不存明文：状态文件泄漏不等于密钥泄漏。
type APIKey struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Key       string `json:"key,omitempty"`    // 旧字段（明文），Open 时迁入 Hash
	Hash      string `json:"hash,omitempty"`   // sha256(明文)
	Prefix    string `json:"prefix,omitempty"` // 前 11 位，展示用
	CreatedAt int64  `json:"createdAt"`

	// RPM 是这把密钥的每分钟请求上限（0 = 不限）。
	RPM float64 `json:"rpm,omitempty"`
}

// ModelsCache 是上游模型目录缓存（按账号归属）。
type ModelsCache struct {
	AccountID    string                  `json:"accountId,omitempty"`
	Models       []freecode.CatalogModel `json:"models"`
	DefaultModel string                  `json:"defaultModel"`
	FetchedAt    int64                   `json:"fetchedAt"`
}

type stateFile struct {
	Version       int          `json:"version"`
	Accounts      []*Account   `json:"accounts"`
	Keys          []*APIKey    `json:"keys"`
	AdminPassword string       `json:"adminPassword,omitempty"`
	Models        *ModelsCache `json:"models,omitempty"`

	// RetiredExits 是被上游判了 IP 死刑的出口（vpn_blocked 类）。
	// 出口健康台账是进程内的，重启就清；这份名单落盘，重启后继续不分配给新账号。
	RetiredExits []string `json:"retiredExits,omitempty"`
}

// Store 是状态文件的读写入口。
//
// 写入分两类：
//   - 关键字段（凭据 / 身份档案 / 密钥 / 出口）——立即落盘；
//   - 频次高的统计字段（lastUsedAt / lastError）——内存先改，合并后延迟落盘（debounce）。
type Store struct {
	path string
	mu   sync.Mutex
	data stateFile

	// 延迟写回：dirty 表示内存里有效变但还没落盘。
	dirty    bool
	timer    *time.Timer
	debounce time.Duration
}

const defaultDebounce = 2 * time.Second

// Open 打开（或初始化）状态文件。
func Open(path string) (*Store, error) {
	s := &Store{path: path, data: stateFile{Version: 1}, debounce: defaultDebounce}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, s.saveLocked()
		}
		return nil, err
	}
	raw, err = decryptState(raw, stateKey())
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, err
	}
	if s.data.Version == 0 {
		s.data.Version = 1
	}
	if s.migrateLocked() {
		return s, s.saveLocked()
	}
	return s, nil
}

// migrateLocked 把旧字段（DeviceSalt）迁入 Profile。
func (s *Store) migrateLocked() bool {
	changed := false
	for _, a := range s.data.Accounts {
		if a.Profile != nil || a.DeviceSalt == "" {
			continue
		}
		p := &freecode.Profile{
			Epoch:      1,
			DeviceSalt: a.DeviceSalt,
			InstallID:  freecode.InstallIDForSalt(a.DeviceSalt),
			Reason:     freecode.ProfileReasonMigrated,
			CreatedAt:  time.Now().Unix(),
		}
		if id, err := freecode.IdentityForProfile(p); err == nil {
			p.Fingerprint = id.Fingerprint
		}
		a.Profile = p
		a.DeviceSalt = ""
		changed = true
	}
	for _, k := range s.data.Keys {
		if k.Key == "" {
			continue
		}
		if k.Hash == "" {
			k.Hash = hashKey(k.Key)
		}
		if k.Prefix == "" && len(k.Key) >= 11 {
			k.Prefix = k.Key[:11]
		}
		k.Key = ""
		changed = true
	}
	return changed
}

// Path 返回状态文件路径。
func (s *Store) Path() string { return s.path }

func (s *Store) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	if key := stateKey(); key != nil {
		if body, err = encryptState(body, key); err != nil {
			return err
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// --- 账号 ---

// Accounts 返回账号列表副本。
func (s *Store) Accounts() []Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Account, 0, len(s.data.Accounts))
	for _, a := range s.data.Accounts {
		out = append(out, *a)
	}
	return out
}

// Account 按 ID 查找账号。
func (s *Store) Account(id string) (Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.data.Accounts {
		if a.ID == id {
			return *a, true
		}
	}
	return Account{}, false
}

// AddAccount 新增账号（同 refreshToken 视为已有账号）。
func (s *Store) AddAccount(a Account) (Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.data.Accounts {
		if existing.RefreshToken == a.RefreshToken {
			return *existing, false, nil
		}
	}
	if a.ID == "" {
		a.ID = "acc_" + randomHex(6)
	}
	if a.CreatedAt == 0 {
		a.CreatedAt = time.Now().Unix()
	}
	stored := a
	s.data.Accounts = append(s.data.Accounts, &stored)
	return stored, true, s.saveLocked()
}

// UpdateAccount 修改账号字段（fn 返回 false 表示不保存）。
func (s *Store) UpdateAccount(id string, fn func(a *Account) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.data.Accounts {
		if a.ID != id {
			continue
		}
		if !fn(a) {
			return nil
		}
		return s.saveLocked()
	}
	return errors.New("账号不存在")
}

// DeleteAccount 删除账号，返回是否命中。
func (s *Store) DeleteAccount(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.data.Accounts {
		if a.ID == id {
			s.data.Accounts = append(s.data.Accounts[:i], s.data.Accounts[i+1:]...)
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// SetProfileAndProxy 原子地设置身份档案与出口（proxyRaw 为 nil 表示不改出口）。
//
// 唯一性是反关联的基础：两个账号共用同一个出口、同一个安装号或同一台“设备”，
// 上游一眼就能把它们归并到一个人身上。冲突直接报错，不静默。
func (s *Store) SetProfileAndProxy(id string, p *freecode.Profile, proxyRaw *string) error {
	if p == nil {
		return errors.New("身份档案不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if proxyRaw != nil && p.ExitKey != "" && proxy.EgressKey(*proxyRaw) != p.ExitKey {
		return fmt.Errorf("档案出口 %q 与账号出口 %q 不一致", p.ExitKey, proxy.EgressKey(*proxyRaw))
	}
	for _, a := range s.data.Accounts {
		if a.ID == id || a.Profile == nil {
			continue
		}
		switch {
		case p.ExitKey != "" && a.Profile.ExitKey == p.ExitKey:
			return fmt.Errorf("出口 %q 已绑定账号 %s", p.ExitKey, a.ID)
		case p.InstallID != "" && a.Profile.InstallID == p.InstallID:
			return fmt.Errorf("安装号与账号 %s 冲突", a.ID)
		case p.DeviceSalt != "" && a.Profile.DeviceSalt == p.DeviceSalt:
			return fmt.Errorf("设备盐与账号 %s 冲突", a.ID)
		case p.Fingerprint != "" && a.Profile.Fingerprint == p.Fingerprint:
			return fmt.Errorf("设备指纹与账号 %s 冲突", a.ID)
		}
	}
	for _, a := range s.data.Accounts {
		if a.ID != id {
			continue
		}
		if a.Profile != nil {
			a.ProfileHistory = append(a.ProfileHistory, *a.Profile)
		}
		a.Profile = p
		a.DeviceSalt = ""
		if proxyRaw != nil {
			a.Proxy = *proxyRaw
		}
		return s.saveLocked()
	}
	return errors.New("账号不存在")
}

// SetProfile 只设身份档案，不改出口。
func (s *Store) SetProfile(id string, p *freecode.Profile) error {
	return s.SetProfileAndProxy(id, p, nil)
}

// ClearProfile 删掉身份档案（回到主机身份），历史 epoch 保留。
func (s *Store) ClearProfile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.data.Accounts {
		if a.ID != id {
			continue
		}
		if a.Profile != nil {
			a.ProfileHistory = append(a.ProfileHistory, *a.Profile)
			a.Profile = nil
		}
		return s.saveLocked()
	}
	return errors.New("账号不存在")
}

// --- 延迟写回 ---

// UpdateAccountDebounced 只改内存，最多 debounce 后才落盘（lastUsedAt / lastError 这类高频统计）。
//
// 高频请求下每一次更新都全量重写状态文件是没必要的写放大；关键字段走 UpdateAccount 立即盘。
func (s *Store) UpdateAccountDebounced(id string, fn func(a *Account) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.data.Accounts {
		if a.ID != id {
			continue
		}
		if !fn(a) {
			return
		}
		s.markDirtyLocked()
		return
	}
}

// markDirtyLocked 标记脏页并安排一次合并落盘（调用方持锁）。
func (s *Store) markDirtyLocked() {
	s.dirty = true
	if s.timer != nil {
		return
	}
	d := s.debounce
	if d <= 0 {
		d = defaultDebounce
	}
	s.timer = time.AfterFunc(d, func() { _ = s.Flush() })
}

// Flush 立即把脏页落盘（关闭前 / 定时器到期时调用）。
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	s.dirty = false
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	return s.saveLocked()
}

// --- 下游密钥 ---

// HasKeys 报告是否已签发过密钥。
func (s *Store) HasKeys() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data.Keys) > 0
}

// Keys 返回密钥列表。
func (s *Store) Keys() []APIKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]APIKey, 0, len(s.data.Keys))
	for _, k := range s.data.Keys {
		out = append(out, *k)
	}
	return out
}

// RetiredExits 返回被判定为死出口的代理键（proxy.EgressKey）。
func (s *Store) RetiredExits() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.data.RetiredExits...)
}

// RetireExit 把一条出口记入死出口名单（幂等）。
func (s *Store) RetireExit(key string) error {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.data.RetiredExits {
		if v == key {
			return nil
		}
	}
	s.data.RetiredExits = append(s.data.RetiredExits, key)
	return s.saveLocked()
}

// CreateKey 签发一个新密钥。返回值的 Key 是明文（只在此刻出现一次），盘上只留哈希。
func (s *Store) CreateKey(name string) (APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == "" {
		name = "default"
	}
	plain := "fc-" + randomHex(24)
	k := &APIKey{
		ID:        "key_" + randomHex(4),
		Name:      name,
		Hash:      hashKey(plain),
		Prefix:    plain[:11],
		CreatedAt: time.Now().Unix(),
	}
	s.data.Keys = append(s.data.Keys, k)
	if err := s.saveLocked(); err != nil {
		return APIKey{}, err
	}
	out := *k
	out.Key = plain
	return out, nil
}

func hashKey(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// DeleteKey 删除密钥。
func (s *Store) DeleteKey(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range s.data.Keys {
		if k.ID == id {
			s.data.Keys = append(s.data.Keys[:i], s.data.Keys[i+1:]...)
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// ValidKey 校验下游密钥。
func (s *Store) ValidKey(key string) bool {
	_, ok := s.MatchKey(key)
	return ok
}

// MatchKey 按密钥串找到密钥条目（下游鉴权 + 用量归属用）。
func (s *Store) MatchKey(key string) (APIKey, bool) {
	h := hashKey(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.data.Keys {
		if k.Hash != "" {
			if subtle.ConstantTimeCompare([]byte(k.Hash), []byte(h)) == 1 {
				return *k, true
			}
			continue
		}
		// 旧条目（还没迁移）：明文比对
		if subtle.ConstantTimeCompare([]byte(k.Key), []byte(key)) == 1 {
			return *k, true
		}
	}
	return APIKey{}, false
}

// SetKeyRPM 设置密钥的每分钟请求上限（0 = 不限）。
func (s *Store) SetKeyRPM(id string, rpm float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.data.Keys {
		if k.ID == id {
			k.RPM = rpm
			return s.saveLocked()
		}
	}
	return errors.New("密钥不存在")
}

// --- 设置 ---

// AdminPassword 返回管理口令（空表示仅回环可用）。
func (s *Store) AdminPassword() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.AdminPassword
}

// SetAdminPassword 设置管理口令。
func (s *Store) SetAdminPassword(pw string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.AdminPassword = pw
	return s.saveLocked()
}

// --- 模型目录 ---

// Models 返回缓存的模型目录（可能为 nil）。
func (s *Store) Models() *ModelsCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Models == nil {
		return nil
	}
	clone := *s.data.Models
	clone.Models = append([]freecode.CatalogModel(nil), s.data.Models.Models...)
	return &clone
}

// SaveModels 保存模型目录缓存。
func (s *Store) SaveModels(cache ModelsCache) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cache.FetchedAt = time.Now().Unix()
	s.data.Models = &cache
	return s.saveLocked()
}

func randomHex(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand 不可用: " + err.Error())
	}
	return hex.EncodeToString(b)[:n]
}
