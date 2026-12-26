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
	// ErgoVoucher 是当日模型凭证（ergo 模型）的领取状态。
	ErgoVoucher *ErgoVoucher `json:"ergoVoucher,omitempty"`
}

// ErgoVoucher 是模型凭证（ergo 模型日额度）的空位与已领凭证。
type ErgoVoucher struct {
	NextClaimableVoucherID string             `json:"nextClaimableVoucherId,omitempty"`
	ActiveVoucher          *ErgoVoucherTicket `json:"activeVoucher,omitempty"`
}

// ErgoVoucherTicket 是一张已领取的凭证。
type ErgoVoucherTicket struct {
	ID        string `json:"id,omitempty"`
	Status    string `json:"status,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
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

// Usage 拉账号用量（/api/workspace/usage）：today.usedRatio / resetsAt、totals、activity。
func (c *Client) Usage(ctx context.Context, cred *Credential) (map[string]any, error) {
	resp, err := c.send(ctx, cred, http.MethodGet, c.APIOrigin, pathUsage, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := readAllLimited(resp.Body, 1<<20)
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("用量响应解析失败: %w", err)
	}
	if u, ok := payload["usage"].(map[string]any); ok {
		return u, nil
	}
	return payload, nil
}

// ClaimVoucher 领一张模型凭证（ergo 的日额度）。
func (c *Client) ClaimVoucher(ctx context.Context, cred *Credential, voucherID string) (map[string]any, error) {
	body, err := json.Marshal(map[string]string{"voucherId": voucherID})
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, cred, http.MethodPost, c.APIOrigin, pathVoucherClaim, body, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := readAllLimited(resp.Body, 1<<20)
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("凭证响应解析失败: %w", err)
	}
	return payload, nil
}

// Conversation 是上游会话标识。
//
// 同一会话复用同一个 id 与 created-at，才能吃到上游的会话级前缀缓存
// （每条新会话都重新计一次 700+ token 的固定前置）。
type Conversation struct {
	ID        string
	CreatedAt int64 // 毫秒
}

// NewConversationID 生成一个上游会话 ID。
func NewConversationID() string { return newUUID() }

// OpenMessages 发起一次 Anthropic Messages 推理请求，返回未读取的响应。
//
// 上游返回 Anthropic 协议的 message 或 SSE 事件流；conv 用于会话粘性与上游前缀缓存。
func (c *Client) OpenMessages(ctx context.Context, cred *Credential, body []byte, conv Conversation) (*http.Response, error) {
	if conv.ID == "" {
		conv.ID = newUUID()
	}
	if conv.CreatedAt == 0 {
		conv.CreatedAt = time.Now().UnixMilli()
	}
	extra := map[string]string{
		headerSurface:       "desktop",
		headerConversation:  conv.ID,
		headerConvCreatedAt: fmt.Sprintf("%d", conv.CreatedAt),
	}
	return c.send(ctx, cred, http.MethodPost, c.APIOrigin, pathMessages, body, extra)
}
