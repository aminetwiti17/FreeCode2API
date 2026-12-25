package freecode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// CatalogModel 是模型目录条目。
type CatalogModel struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Catalog 是 /api/workspace/funded-models 的裁剪结果。
type Catalog struct {
	Models       []CatalogModel `json:"models"`
	DefaultModel string         `json:"defaultModel"`
}

// SessionUser 是 /api/auth/get-session 返回的账号主体。
type SessionUser struct {
	UserID string
	Name   string
	Email  string
}

// Session 调用 /api/auth/get-session：既校验 token，也向服务端登记本机设备指纹。
//
// 桌面端在推理前就用它完成设备注册（第一次带强指纹调用即可放行设备受限端点）。
func (c *Client) Session(ctx context.Context, cred *Credential) (*SessionUser, error) {
	resp, err := c.send(ctx, cred, http.MethodGet, c.APIOrigin, pathSession, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	var payload struct {
		User struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("会话响应解析失败: %w", err)
	}
	if payload.User.ID == "" {
		return nil, fmt.Errorf("会话无效：上游未返回用户")
	}
	return &SessionUser{UserID: payload.User.ID, Name: payload.User.Name, Email: payload.User.Email}, nil
}

// FetchCatalog 拉取账号可用的模型目录。
func (c *Client) FetchCatalog(ctx context.Context, cred *Credential) (*Catalog, error) {
	resp, err := c.send(ctx, cred, http.MethodGet, c.APIOrigin, pathCatalog, nil, map[string]string{
		headerFundedCatalog: "1",
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	var out Catalog
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("模型目录解析失败: %w", err)
	}
	if len(out.Models) == 0 {
		return nil, fmt.Errorf("上游模型目录为空")
	}
	if out.DefaultModel == "" {
		out.DefaultModel = out.Models[0].ID
	}
	return &out, nil
}

// OpenMessages 发起一次 Anthropic Messages 推理请求，返回未读取的响应。
//
// 上游返回 Anthropic 协议的 message 或 SSE 事件流；conversationID 用于会话粘性
// 与上游的账号级排队。
func (c *Client) OpenMessages(ctx context.Context, cred *Credential, body []byte, conversationID string) (*http.Response, error) {
	if conversationID == "" {
		conversationID = newUUID()
	}
	extra := map[string]string{
		headerSurface:       "desktop",
		headerConversation:  conversationID,
		headerConvCreatedAt: fmt.Sprintf("%d", time.Now().UnixMilli()),
	}
	return c.send(ctx, cred, http.MethodPost, c.APIOrigin, pathMessages, body, extra)
}
