package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"strings"
)

// 状态文件可选静态加密：设了 FREECODE2API_STATE_KEY 就把整份状态
// （refresh token、DPoP 私钥、代理凭据）加密后落盘。
//
// 文件格式：magic 行 + base64(nonce || AES-256-GCM 密文)。
// 密钥由口令 sha256 派生（部署时给一个高熵随机串即可）。
const (
	stateMagic     = "FC2A1\n"
	stateKeyEnvVar = "FREECODE2API_STATE_KEY"
)

func stateKey() []byte {
	raw := strings.TrimSpace(os.Getenv(stateKeyEnvVar))
	if raw == "" {
		return nil
	}
	sum := sha256.Sum256([]byte("freecode2api-state-v1\x00" + raw))
	return sum[:]
}

// encryptState 用口令加密状态明文。
func encryptState(plain, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, nonce, plain, nil)
	out := append([]byte(stateMagic), []byte(base64.StdEncoding.EncodeToString(append(nonce, sealed...)))...)
	return append(out, '\n'), nil
}

// decryptState 解密状态文件；未加密的文件原样返回。
func decryptState(raw, key []byte) ([]byte, error) {
	text := string(raw)
	if !strings.HasPrefix(text, stateMagic) {
		return raw, nil
	}
	if len(key) == 0 {
		return nil, errors.New("状态文件已加密，但未设置 " + stateKeyEnvVar)
	}
	blob, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(text, stateMagic)))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(blob) < gcm.NonceSize() {
		return nil, errors.New("状态文件密文不完整")
	}
	plain, err := gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], nil)
	if err != nil {
		return nil, errors.New("状态文件解密失败（口令不对或文件被改）")
	}
	return plain, nil
}
