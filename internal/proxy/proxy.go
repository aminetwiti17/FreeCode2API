// Package proxy 是号池共用的出口代理池：解析 / 轮询分配 / 脱敏标签 /
// 健康台账 / CONNECT 预检 / 按出口分桶的 http.Client。
//
// 一个账号绑一条出口（store.Account.Proxy）—— 上游按出口 IP 做风控与限流，
// 所以「按账号分出口」而不是全局一条代理。
package proxy

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
)

// Pool 是线程安全的轮询代理池。
type Pool struct {
	entries []string

	mu   sync.Mutex
	next int
}

// NewPool 解析代理列表；raw 为空时返回 (nil, nil)。
//
// 支持换行 / 逗号 / 分号 / 空白分隔，整行 `#` 为注释。
// 元素可以是完整 URL，也可以是 host:port（按 http:// 处理）。
func NewPool(raw string) (*Pool, error) {
	entries := ParseList(raw)
	if len(entries) == 0 {
		return nil, nil
	}
	for _, entry := range entries {
		if _, err := Parse(entry); err != nil {
			return nil, fmt.Errorf("代理格式非法：%s（%v）", Label(entry), err)
		}
	}
	return &Pool{entries: entries}, nil
}

// ParseList 把多行 / 逗号分隔的代理串解析为列表（去空、去重、去注释）。
func ParseList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	splitter := strings.NewReplacer(";", "\n", ",", "\n", " ", "\n", "\t", "\n")
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, entry := range strings.Split(splitter.Replace(line), "\n") {
			entry = strings.TrimSpace(entry)
			if entry == "" || strings.HasPrefix(entry, "#") || seen[entry] {
				continue
			}
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out
}

// Parse 规范化并校验代理串：缺 scheme 时补 http://，要求 host 与 port。
func Parse(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("代理串为空")
	}
	if !strings.Contains(s, "://") {
		// host:port 里的 host 会被 url.Parse 当成 scheme，先补 scheme 避免静默失效。
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("解析失败: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q", u.Scheme)
	}
	if u.Host == "" || u.Port() == "" {
		return nil, errors.New("缺少 host:port")
	}
	return u, nil
}

// Len 返回代理数量。
func (p *Pool) Len() int {
	if p == nil {
		return 0
	}
	return len(p.entries)
}

// Next 轮询返回一个代理；池为空时返回空串。
func (p *Pool) Next() string {
	if p == nil || len(p.entries) == 0 {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	raw := p.entries[p.next%len(p.entries)]
	p.next++
	return raw
}

// Entries 返回池内全部代理串（副本）。
func (p *Pool) Entries() []string {
	if p == nil {
		return nil
	}
	out := make([]string, len(p.entries))
	copy(out, p.entries)
	return out
}

// Label 返回不含凭据的 host:port（日志 / 控制台用）。
func Label(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "-"
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "invalid"
	}
	return u.Host
}

// EgressKey 是出口的归一化比较键：小写 host:port（去掉 scheme 与凭据）。
//
// 空代理串返回空串（不能回退成 Label 的 "-"：那会把“没绑出口”当成同一条出口，
// 撞上身份档案的出口唯一性）。
func EgressKey(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return strings.ToLower(Label(raw))
}

// ReadFile 读取代理文件（每行一个，支持 # 注释）。
func ReadFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Tag 返回出口的标签（代理串的 #fragment，如 socks5://u:p@h:1080#us-residential）。
// 标签只用于展示与调度策略，不参与出口的身份比较（EgressKey 仍是 host:port）。
func Tag(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.Contains(raw, "#") {
		return ""
	}
	_, tag, _ := strings.Cut(raw, "#")
	return strings.TrimSpace(tag)
}
