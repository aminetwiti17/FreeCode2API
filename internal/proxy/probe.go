package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultProbeTarget 是出口预检的默认目标（与上游同域）。
const DefaultProbeTarget = "api.freecode.sh:443"

// Probe 验证代理能否把 target（host:port）穿透出去。
//
// http / https 发 CONNECT 并检查 2xx；socks5 / socks5h 走 RFC 1928 握手 + CONNECT
// （用户名密码认证按 RFC 1929）。失败返回可读原因。
func Probe(ctx context.Context, raw, target string) error {
	u, err := Parse(raw)
	if err != nil {
		return err
	}
	if target == "" {
		target = DefaultProbeTarget
	}
	conn, err := dialProxy(ctx, u)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return probeHTTPConnect(conn, u, target)
	case "socks5", "socks5h":
		return probeSOCKS5(conn, u, target)
	}
	return fmt.Errorf("不支持的代理协议 %q", u.Scheme)
}

// dialProxy 建立到代理本身的连接（https 代理在这里完成 TLS）。
func dialProxy(ctx context.Context, u *url.URL) (net.Conn, error) {
	d := net.Dialer{Timeout: 6 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("连不上出口: %w", err)
	}
	if strings.ToLower(u.Scheme) != "https" {
		return conn, nil
	}
	tc := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("出口 TLS 握手失败: %w", err)
	}
	return tc, nil
}

// probeHTTPConnect 在 http / https 代理上发 CONNECT，检查 2xx。
func probeHTTPConnect(conn net.Conn, u *url.URL, target string) error {
	var req strings.Builder
	req.WriteString("CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n")
	if u.User != nil {
		pw, _ := u.User.Password()
		token := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pw))
		req.WriteString("Proxy-Authorization: Basic " + token + "\r\n")
	}
	req.WriteString("\r\n")
	if _, err := conn.Write([]byte(req.String())); err != nil {
		return fmt.Errorf("写 CONNECT 失败: %w", err)
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("读 CONNECT 响应失败: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 || !strings.HasPrefix(fields[1], "2") {
		return fmt.Errorf("CONNECT 被拒（%s）", strings.TrimSpace(line))
	}
	return nil
}

// Prober 是带缓存与去重的出口预检器。
type Prober struct {
	ttl    time.Duration
	target string

	mu       sync.Mutex
	cache    map[string]probeEntry
	inflight map[string]chan struct{}
}

type probeEntry struct {
	err     error
	expires time.Time
}

// NewProber 构造预检器（ttl 默认 10 分钟，target 默认 DefaultProbeTarget）。
func NewProber(target string, ttl time.Duration) *Prober {
	if target == "" {
		target = DefaultProbeTarget
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &Prober{ttl: ttl, target: target, cache: map[string]probeEntry{}, inflight: map[string]chan struct{}{}}
}

// Check 预检一条出口；force=true 时忽略缓存。同一出口的并发预检会合并成一次。
func (p *Prober) Check(ctx context.Context, raw string, force bool) error {
	if p == nil {
		return Probe(ctx, raw, "")
	}
	key := EgressKey(raw)
	if key == "" || key == "-" || key == "invalid" {
		return errors.New("代理格式非法")
	}
	if !force {
		p.mu.Lock()
		if e, ok := p.cache[key]; ok && time.Now().Before(e.expires) {
			p.mu.Unlock()
			return e.err
		}
		if ch, ok := p.inflight[key]; ok {
			p.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return ctx.Err()
			}
			p.mu.Lock()
			e := p.cache[key]
			p.mu.Unlock()
			return e.err
		}
		ch := make(chan struct{})
		p.inflight[key] = ch
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.inflight, key)
			p.mu.Unlock()
			close(ch)
		}()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	err := Probe(probeCtx, raw, p.target)
	p.mu.Lock()
	p.cache[key] = probeEntry{err: err, expires: time.Now().Add(p.ttl)}
	p.mu.Unlock()
	return err
}
