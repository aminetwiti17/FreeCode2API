package freecode

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestProofVerifies(t *testing.T) {
	jwk, err := GenerateJWK()
	if err != nil {
		t.Fatalf("生成 JWK 失败: %v", err)
	}
	if !jwk.Valid() {
		t.Fatal("生成的 JWK 未通过 Valid 校验")
	}
	const url = "https://api.freecode.sh/api/workspace/inference/v1/messages"
	proof, err := jwk.Proof("post", url, "access-token-abc", time.Unix(1700000000, 0))
	if err != nil {
		t.Fatalf("生成 proof 失败: %v", err)
	}
	payload, err := VerifyProof(proof, "POST", url)
	if err != nil {
		t.Fatalf("proof 校验失败: %v", err)
	}
	if payload["htm"] != "POST" || payload["htu"] != url {
		t.Fatalf("proof 绑定信息不对: %v", payload)
	}
	if payload["iat"].(float64) != 1700000000 {
		t.Fatalf("iat 不对: %v", payload["iat"])
	}
	ath, ok := payload["ath"].(string)
	if !ok || ath != sha256B64URL("access-token-abc") {
		t.Fatalf("ath 不对: %v", payload["ath"])
	}
	// 绑定另一个 URL 的 proof 不能通过校验。
	if _, err := VerifyProof(proof, "POST", "https://api.freecode.sh/other"); err == nil {
		t.Fatal("htu 不匹配应当校验失败")
	}
}

func TestProofWithoutTokenHasNoAth(t *testing.T) {
	jwk, _ := GenerateJWK()
	const url = "https://auth.freecode.sh/api/auth/oauth2/token"
	proof, err := jwk.Proof("POST", url, "", time.Now())
	if err != nil {
		t.Fatalf("生成 proof 失败: %v", err)
	}
	payload, err := VerifyProof(proof, "POST", url)
	if err != nil {
		t.Fatalf("校验失败: %v", err)
	}
	if _, ok := payload["ath"]; ok {
		t.Fatal("无 access token 时不应带 ath")
	}
	if header, _ := decodeProofHeader(t, proof); header["typ"] != "dpop+jwt" || header["alg"] != "ES256" {
		t.Fatalf("proof 头不对: %v", header)
	}
}

func decodeProofHeader(t *testing.T, proof string) (map[string]any, string) {
	t.Helper()
	parts := splitProof(t, proof)
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("header 解码失败: %v", err)
	}
	var header map[string]any
	if err := json.Unmarshal(raw, &header); err != nil {
		t.Fatalf("header 解析失败: %v", err)
	}
	return header, parts[0]
}

func splitProof(t *testing.T, proof string) [3]string {
	t.Helper()
	var parts [3]string
	start := 0
	idx := 0
	for i := 0; i < len(proof); i++ {
		if proof[i] == '.' {
			if idx < 3 {
				parts[idx] = proof[start:i]
			}
			idx++
			start = i + 1
		}
	}
	if idx != 2 {
		t.Fatalf("proof 段数不对: %d", idx+1)
	}
	parts[2] = proof[start:]
	return parts
}

func TestInvalidJWKRejected(t *testing.T) {
	bad := &JWK{Kty: "RSA", Crv: "P-256", X: "a", Y: "b", D: "c"}
	if bad.Valid() {
		t.Fatal("非法 JWK 不应通过 Valid")
	}
	if _, err := bad.Proof("GET", "https://x", "", time.Now()); err == nil {
		t.Fatal("非法 JWK 不应能生成 proof")
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"30", 30 * time.Second},
		{"0", 0},
		{"-5", 0},
		{"99999", 5 * time.Minute},
		{"nonsense", 0},
	}
	for _, c := range cases {
		if got := parseRetryAfter(c.in); got != c.want {
			t.Fatalf("parseRetryAfter(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	when := time.Now().Add(20 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(when); got <= 0 || got > 25*time.Second {
		t.Fatalf("parseRetryAfter(HTTP-date) = %v, want ~20s", got)
	}
}
