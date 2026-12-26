package freecode

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

// Profile 是一个账号的完整设备身份：账号 × 出口 IP × 设备强绑定。
//
// 一份档案 = 一台"设备"：设备盐（派生指纹）、安装号、时区与显示标签。
// 档案只增不改：要换身份就换 Epoch（新盐 + 新安装号），旧档案留在审计里。
type Profile struct {
	Epoch       int    `json:"epoch"`
	DeviceSalt  string `json:"deviceSalt"`
	InstallID   string `json:"installId"`
	Timezone    string `json:"timezone,omitempty"`
	Platform    string `json:"platform,omitempty"`
	Arch        string `json:"arch,omitempty"`
	DeviceLabel string `json:"deviceLabel,omitempty"`
	ExitKey     string `json:"exitKey,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	CreatedAt   int64  `json:"createdAt,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// 身份档案变更原因（审计用）。
const (
	ProfileReasonInit     = "init"
	ProfileReasonExitDead = "exit_dead"
	ProfileReasonManual   = "manual"
	ProfileReasonMigrated = "migrated"
)

// NewProfile 生成一份新身份档案：新盐 → 新指纹、新安装号。
func NewProfile(epoch int, exitKey, reason string) (*Profile, error) {
	salt := hex.EncodeToString(randomBytes(16))
	p := &Profile{
		Epoch:      epoch,
		DeviceSalt: salt,
		InstallID:  InstallIDForSalt(salt),
		ExitKey:    exitKey,
		Reason:     reason,
		CreatedAt:  time.Now().Unix(),
	}
	id, err := DetectIdentityFor(salt)
	if err != nil {
		return nil, err
	}
	p.Fingerprint = id.Fingerprint
	return p, nil
}

// InstallIDForSalt 按盐派生安装号（h1_<64 hex>，与桌面端的取值形状一致）。
func InstallIDForSalt(salt string) string {
	sum := sha256.Sum256([]byte("freecode:install-id:v1\x00" + salt))
	return "h1_" + hex.EncodeToString(sum[:])
}

// IdentityForProfile 用档案里的盐派生设备指纹。profile 为 nil 时回退主机指纹。
func IdentityForProfile(p *Profile) (*Identity, error) {
	if p == nil {
		return DetectIdentity()
	}
	if p.DeviceSalt == "" {
		return nil, errors.New("身份档案缺少设备盐")
	}
	return DetectIdentityFor(p.DeviceSalt)
}

// NextEpoch 返回换身份后的新档案：盐与安装号都换掉，出口与平台信息沿用。
func (p *Profile) NextEpoch(exitKey, reason string) (*Profile, error) {
	next := 1
	if p != nil && p.Epoch > 0 {
		next = p.Epoch + 1
	}
	np, err := NewProfile(next, exitKey, reason)
	if err != nil {
		return nil, err
	}
	if p != nil {
		np.Timezone, np.Platform, np.Arch, np.DeviceLabel = p.Timezone, p.Platform, p.Arch, p.DeviceLabel
	}
	return np, nil
}
