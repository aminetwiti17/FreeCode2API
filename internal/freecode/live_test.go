package freecode

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

type liveCred struct {
	RefreshToken string `json:"refresh_token"`
	JWK          JWK    `json:"jwk"`
}

// TestLiveUpstream 是可选的真实上游冒烟测试（默认跳过）。
//
// 需要一个账号凭据文件（FREECODE_LIVE_CRED=<path>，内容
// {"refresh_token":"fc_rt_…","jwk":{…}}）。refresh token 会轮换，
// 测试会把新的 refresh token 写回同一文件。
func TestLiveUpstream(t *testing.T) {
	path := os.Getenv("FREECODE_LIVE_CRED")
	if path == "" {
		t.Skip("未提供 FREECODE_LIVE_CRED，跳过真实上游冒烟")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取凭据文件失败: %v", err)
	}
	var saved liveCred
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("凭据文件解析失败: %v", err)
	}
	client := NewClient()
	if client.IdentityQuality() != "strong" {
		t.Skipf("本机指纹质量 %s，无法通过上游设备校验", client.IdentityQuality())
	}
	client.OnRefresh = func(_, refreshToken, _ string, _ time.Time) {
		saved.RefreshToken = refreshToken
		if out, err := json.Marshal(saved); err == nil {
			_ = os.WriteFile(path, out, 0o600)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cred := &Credential{ID: "live", RefreshToken: saved.RefreshToken, JWK: &saved.JWK}

	session, err := client.Session(ctx, cred)
	if err != nil {
		t.Fatalf("get-session 失败: %v", err)
	}
	t.Logf("账号: %s <%s>", session.Name, session.Email)

	catalog, err := client.FetchCatalog(ctx, cred)
	if err != nil {
		t.Fatalf("拉取模型目录失败: %v", err)
	}
	t.Logf("模型目录: %+v", catalog.Models)
	if len(catalog.Models) == 0 {
		t.Fatal("模型目录为空")
	}

	body, _ := json.Marshal(map[string]any{
		"model":      catalog.DefaultModel,
		"max_tokens": 32,
		"messages":   []any{map[string]any{"role": "user", "content": "say hi only"}},
	})
	resp, err := client.OpenMessages(ctx, cred, body, Conversation{})
	if err != nil {
		t.Fatalf("推理失败: %v", err)
	}
	defer resp.Body.Close()
	raw2, _ := readAllLimited(resp.Body, 1<<20)
	if !strings.Contains(string(raw2), "content") {
		t.Fatalf("推理响应异常: %s", string(raw2))
	}
	t.Logf("推理响应: %.200s", string(raw2))
}
