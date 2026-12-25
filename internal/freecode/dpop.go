// Package freecode 是上游 freecode.sh 的客户端：OAuth 设备登录 / DPoP 自证 /
// 机器指纹 / 模型目录 / Anthropic Messages 推理。
//
// 它只关心 wire protocol 与凭据本身，不知道号池、存储与控制台的存在。
// 文件划分：
//   - dpop.go       ES256 DPoP 私钥（JWK）与自证头（RFC 9449）
//   - identity.go   机器指纹（x-freecode-machine-identity）与安装号
//   - client.go     Client 构造、公共请求头、access token 缓存与刷新、do()
//   - endpoints.go  业务端点（get-session / funded-models / inference/v1/messages）
//   - deviceflow.go 设备授权流程与 token 兑换
//   - errors.go     HTTPError 与上游错误码提取
package freecode

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// JWK 是 P-256 的 DPoP 私钥（与桌面端 dpopPrivateJwk 的字段一致）。
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

// Valid 校验 JWK 字段形态（与桌面端 normalizePrivateJwk 同规则）。
func (k *JWK) Valid() bool {
	if k == nil || k.Kty != "EC" || k.Crv != "P-256" {
		return false
	}
	for _, f := range []string{k.X, k.Y, k.D} {
		if len(f) < 40 || len(f) > 90 || strings.ContainsAny(f, "+/=\n ") {
			return false
		}
	}
	return true
}

// GenerateJWK 生成新的 P-256 DPoP 私钥。
func GenerateJWK() (*JWK, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	enc := func(v *big.Int) string {
		b := make([]byte, 32)
		v.FillBytes(b)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return &JWK{
		Kty: "EC",
		Crv: "P-256",
		X:   enc(key.X),
		Y:   enc(key.Y),
		D:   enc(key.D),
	}, nil
}

func (k *JWK) decode(t *JWK) (*ecdsa.PrivateKey, error) {
	if !k.Valid() {
		return nil, errors.New("invalid dpop private key")
	}
	read := func(s string) (*big.Int, error) {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil, err
		}
		return new(big.Int).SetBytes(b), nil
	}
	x, err := read(t.X)
	if err != nil {
		return nil, err
	}
	y, err := read(t.Y)
	if err != nil {
		return nil, err
	}
	d, err := read(t.D)
	if err != nil {
		return nil, err
	}
	pub := ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	if !pub.Curve.IsOnCurve(x, y) {
		return nil, errors.New("invalid dpop public point")
	}
	return &ecdsa.PrivateKey{PublicKey: pub, D: d}, nil
}

// Proof 生成一次性的 DPoP 自证头。
//
// accessToken 非空时按 RFC 9449 附 ath（access token 的 sha256）。
func (k *JWK) Proof(method, url, accessToken string, now time.Time) (string, error) {
	key, err := k.decode(k)
	if err != nil {
		return "", err
	}
	header := map[string]any{
		"typ": "dpop+jwt",
		"alg": "ES256",
		"jwk": map[string]string{"kty": k.Kty, "crv": k.Crv, "x": k.X, "y": k.Y},
	}
	hdrJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"htm": strings.ToUpper(method),
		"htu": url,
		"iat": now.Unix(),
		"jti": newUUID(),
	}
	if accessToken != "" {
		sum := sha256.Sum256([]byte(accessToken))
		payload["ath"] = base64.RawURLEncoding.EncodeToString(sum[:])
	}
	payJSON, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	h := base64.RawURLEncoding.EncodeToString(hdrJSON)
	p := base64.RawURLEncoding.EncodeToString(payJSON)
	input := h + "." + p
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return fmt.Sprintf("%s.%s", input, base64.RawURLEncoding.EncodeToString(sig)), nil
}

// VerifyProof 校验 DPoP 头的签名与字段（测试与离线排查用）。
func VerifyProof(proof, method, url string) (map[string]any, error) {
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed proof")
	}
	var header struct {
		Typ string `json:"typ"`
		Alg string `json:"alg"`
		Jwk *JWK   `json:"jwk"`
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(hdrJSON, &header); err != nil {
		return nil, err
	}
	if header.Typ != "dpop+jwt" || header.Alg != "ES256" || header.Jwk == nil {
		return nil, errors.New("unexpected proof header")
	}
	var payload map[string]any
	payJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payJSON, &payload); err != nil {
		return nil, err
	}
	if payload["htm"] != strings.ToUpper(method) || payload["htu"] != url {
		return nil, errors.New("proof bound to another request")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, errors.New("bad signature encoding")
	}
	x, err := base64.RawURLEncoding.DecodeString(header.Jwk.X)
	if err != nil {
		return nil, err
	}
	y, err := base64.RawURLEncoding.DecodeString(header.Jwk.Y)
	if err != nil {
		return nil, err
	}
	pub := ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, errors.New("signature mismatch")
	}
	return payload, nil
}
