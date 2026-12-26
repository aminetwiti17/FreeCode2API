package proxy

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// NewClient 按代理串构造一个 http.Client（同一条出口复用同一个 Transport）。
//
// http / https 走标准库的 CONNECT；socks5 / socks5h 用包内的 SOCKS5 拨号器。
func NewClient(raw string) (*http.Client, error) {
	u, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
		ForceAttemptHTTP2:     true,
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		tr.Proxy = http.ProxyURL(u)
	default:
		dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialSOCKS5(ctx, dialer, u, addr)
		}
	}
	return &http.Client{Transport: tr}, nil
}

// --- SOCKS5（RFC 1928 连接 / RFC 1929 用户名密码认证）---

const (
	socksVersion    = 0x05
	socksAuthNone   = 0x00
	socksAuthUserPw = 0x02
	socksAuthNoWay  = 0xff
	socksCmdConnect = 0x01
	socksATYPIPv4   = 0x01
	socksATYPDomain = 0x03
	socksATYPIPv6   = 0x04
)

var socksReplyError = map[byte]string{
	1: "一般性失败",
	2: "出口规则不允许",
	3: "网络不可达",
	4: "主机不可达",
	5: "连接被拒绝",
	6: "TTL 过期",
	7: "命令不支持",
	8: "地址类型不支持",
}

// probeSOCKS5 在已连通的代理连接上完成握手 + CONNECT（预检用）。
func probeSOCKS5(conn net.Conn, u *url.URL, target string) error {
	host, port, err := splitTarget(target)
	if err != nil {
		return err
	}
	if err := socksHandshake(conn, u); err != nil {
		return err
	}
	return socksConnect(conn, host, port)
}

func socksHandshake(conn net.Conn, u *url.URL) error {
	methods := []byte{socksAuthNone}
	withAuth := u.User != nil && u.User.Username() != ""
	if withAuth {
		methods = append(methods, socksAuthUserPw)
	}
	greeting := append([]byte{socksVersion, byte(len(methods))}, methods...)
	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("SOCKS5 写握手失败: %w", err)
	}
	var reply [2]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return fmt.Errorf("SOCKS5 读握手响应失败: %w", err)
	}
	if reply[0] != socksVersion {
		return fmt.Errorf("SOCKS5 版本不符（%d）", reply[0])
	}
	switch reply[1] {
	case socksAuthNone:
		return nil
	case socksAuthUserPw:
		return socksUserPassAuth(conn, u)
	case socksAuthNoWay:
		return errors.New("SOCKS5 要求认证，但代理串里没有用户名")
	default:
		return fmt.Errorf("SOCKS5 不支持的认证方式（%d）", reply[1])
	}
}

func socksUserPassAuth(conn net.Conn, u *url.URL) error {
	if u.User == nil || u.User.Username() == "" {
		return errors.New("SOCKS5 要求用户名/密码认证，但代理串里没有凭据")
	}
	user := u.User.Username()
	pass, _ := u.User.Password()
	if len(user) > 255 || len(pass) > 255 {
		return errors.New("SOCKS5 用户名或密码过长")
	}
	req := []byte{0x01, byte(len(user))}
	req = append(req, user...)
	req = append(req, byte(len(pass)))
	req = append(req, pass...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS5 写认证失败: %w", err)
	}
	var reply [2]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return fmt.Errorf("SOCKS5 读认证响应失败: %w", err)
	}
	if reply[1] != 0x00 {
		return errors.New("SOCKS5 用户名/密码认证被拒")
	}
	return nil
}

// socksConnect 发 CONNECT 请求：IP 目标用 ATYP=IP，域名用 ATYP=DOMAIN（由出口解析）。
func socksConnect(conn net.Conn, host, port string) error {
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("端口非法: %q", port)
	}
	buf := []byte{socksVersion, socksCmdConnect, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			buf = append(buf, socksATYPIPv4)
			buf = append(buf, v4...)
		} else {
			buf = append(buf, socksATYPIPv6)
			buf = append(buf, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return errors.New("域名过长")
		}
		buf = append(buf, socksATYPDomain, byte(len(host)))
		buf = append(buf, host...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(p))
	buf = append(buf, portBytes[:]...)
	if _, err := conn.Write(buf); err != nil {
		return fmt.Errorf("SOCKS5 写 CONNECT 失败: %w", err)
	}
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return fmt.Errorf("SOCKS5 读 CONNECT 响应失败: %w", err)
	}
	if head[0] != socksVersion {
		return fmt.Errorf("SOCKS5 应答版本不符（%d）", head[0])
	}
	if head[1] != 0x00 {
		reason := socksReplyError[head[1]]
		if reason == "" {
			reason = "未知错误"
		}
		return fmt.Errorf("SOCKS5 CONNECT 被拒（%d %s）", head[1], reason)
	}
	// 吃掉绑定地址（ATYP 决定长度）。
	switch head[3] {
	case socksATYPIPv4:
		if _, err := io.ReadFull(conn, make([]byte, 4+2)); err != nil {
			return fmt.Errorf("SOCKS5 读绑定地址失败: %w", err)
		}
	case socksATYPIPv6:
		if _, err := io.ReadFull(conn, make([]byte, 16+2)); err != nil {
			return fmt.Errorf("SOCKS5 读绑定地址失败: %w", err)
		}
	case socksATYPDomain:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return fmt.Errorf("SOCKS5 读绑定域名长度失败: %w", err)
		}
		if _, err := io.ReadFull(conn, make([]byte, int(l[0])+2)); err != nil {
			return fmt.Errorf("SOCKS5 读绑定地址失败: %w", err)
		}
	default:
		return fmt.Errorf("SOCKS5 未知地址类型（%d）", head[3])
	}
	return nil
}

// dialSOCKS5 通过 SOCKS5 出口连到 addr（"host:port"）。
func dialSOCKS5(ctx context.Context, dialer *net.Dialer, u *url.URL, addr string) (net.Conn, error) {
	conn, err := dialer.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("连不上 SOCKS5 出口: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}
	host, port, err := splitTarget(addr)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := socksHandshake(conn, u); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := socksConnect(conn, host, port); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func splitTarget(target string) (string, string, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return "", "", fmt.Errorf("目标地址非法: %q", target)
	}
	if host == "" || port == "" {
		return "", "", fmt.Errorf("目标地址非法: %q", target)
	}
	return host, port, nil
}
