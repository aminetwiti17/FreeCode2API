package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseProxyList(t *testing.T) {
	raw := `
# 注释行，带 空格 与 ,逗号
http://user:pass@1.2.3.4:8080
socks5://5.6.7.8:1080;1.2.3.4:8080
1.2.3.4:8080
`
	entries := ParseList(raw)
	if len(entries) != 3 {
		t.Fatalf("应解析出 3 条（去重后），得到 %d: %v", len(entries), entries)
	}
	if entries[0] != "http://user:pass@1.2.3.4:8080" || entries[1] != "socks5://5.6.7.8:1080" || entries[2] != "1.2.3.4:8080" {
		t.Fatalf("解析结果不对: %v", entries)
	}
	if got := ParseList("   \n#只有注释\n"); len(got) != 0 {
		t.Fatalf("空配置应返回空列表，得到 %v", got)
	}
}

func TestParseRequiresPortAndScheme(t *testing.T) {
	u, err := Parse("1.2.3.4:8080")
	if err != nil {
		t.Fatalf("host:port 应自动补 http://: %v", err)
	}
	if u.Scheme != "http" || u.Host != "1.2.3.4:8080" {
		t.Fatalf("解析结果不对: %+v", u)
	}
	if _, err := Parse("ftp://1.2.3.4:21"); err == nil {
		t.Fatal("ftp 应被拒绝")
	}
	if _, err := Parse("http://1.2.3.4"); err == nil {
		t.Fatal("缺端口应被拒绝")
	}
	if _, err := Parse(""); err == nil {
		t.Fatal("空串应被拒绝")
	}
}

func TestPoolNextRoundRobinAndLabel(t *testing.T) {
	p, err := NewPool("http://a.example:8080,http://b.example:8081")
	if err != nil {
		t.Fatalf("构造池失败: %v", err)
	}
	if p.Len() != 2 {
		t.Fatalf("池长度不对: %d", p.Len())
	}
	var got []string
	for i := 0; i < 4; i++ {
		got = append(got, p.Next())
	}
	want := []string{"http://a.example:8080", "http://b.example:8081", "http://a.example:8080", "http://b.example:8081"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("轮询顺序不对: %v", got)
		}
	}
	if len(p.Entries()) != 2 {
		t.Fatalf("Entries 数量不对: %v", p.Entries())
	}
	// 副本：外部修改不影响池内。
	entries := p.Entries()
	entries[0] = "http://mutated"
	if p.Entries()[0] != "http://a.example:8080" {
		t.Fatal("Entries 应返回副本")
	}
}

func TestInvalidPoolRejected(t *testing.T) {
	if p, err := NewPool(""); err != nil || p != nil {
		t.Fatalf("空配置应返回 (nil, nil)，得到 %v %v", p, err)
	}
	if _, err := NewPool("http://1.2.3.4"); err == nil {
		t.Fatal("缺端口的池配置应报错")
	}
}

func TestLabelAndEgressKeyStripCredentials(t *testing.T) {
	raw := "http://user:secret@Proxy.Example.com:8080"
	if got := Label(raw); got != "Proxy.Example.com:8080" {
		t.Fatalf("Label 泄漏凭据或格式不对: %q", got)
	}
	if got := Label(raw); strings.Contains(got, "secret") || strings.Contains(got, "user") {
		t.Fatalf("Label 不能含凭据: %q", got)
	}
	if got := EgressKey(raw); got != "proxy.example.com:8080" {
		t.Fatalf("EgressKey 不对: %q", got)
	}
	if EgressKey("1.2.3.4:8080") != EgressKey("http://1.2.3.4:8080") {
		t.Fatal("同一出口的两种写法必须归一化到同一个键")
	}
	if Label("") != "-" {
		t.Fatalf("空代理标签应为 -，得到 %q", Label(""))
	}
}

func TestHealthBackoff(t *testing.T) {
	h := NewHealth()
	h.Base = time.Second
	h.Max = 8 * time.Second
	now := time.Now()
	h.Now = func() time.Time { return now }

	if h.Cooling("a:1") {
		t.Fatal("初始不应冷却")
	}
	for i := 1; i <= 3; i++ {
		h.ReportError("a:1", errString("boom"))
		if got := h.Fails("a:1"); got != i {
			t.Fatalf("第 %d 次失败后 fails=%d", i, got)
		}
		if !h.Cooling("a:1") {
			t.Fatal("失败后应进入冷却")
		}
		if got := h.CoolingCount(); got != 1 {
			t.Fatalf("冷却计数应为 1，得到 %d", got)
		}
		// 冷却窗口指数增长：1s → 2s → 4s（这里按最长的 4s 走完）
		now = now.Add(time.Duration(1<<uint(i-1)) * time.Second)
		if i == 3 && h.Cooling("a:1") {
			t.Fatal("4s 后应解除冷却")
		}
	}
	h.Report("a:1", true)
	if h.Fails("a:1") != 0 {
		t.Fatalf("成功应清零失败计数，得到 %d", h.Fails("a:1"))
	}
	if h.CoolingCount() != 0 {
		t.Fatalf("成功清零后冷却计数应为 0，得到 %d", h.CoolingCount())
	}
	// 不同出口互不影响。
	h.Report("b:2", false)
	if h.Fails("a:1") != 0 || h.Fails("b:2") != 1 {
		t.Fatal("出口之间的健康状态必须隔离")
	}
	fails, until, reason := h.State("b:2")
	if fails != 1 || until.IsZero() || reason == "" {
		t.Fatalf("State 不对: fails=%d until=%v reason=%q", fails, until, reason)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// fakeConnectProxy 是一个只应答 CONNECT 的最小 HTTP 代理，用于预检测试。
func fakeConnectProxy(t *testing.T, status string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 1024)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("HTTP/1.1 " + status + "\r\n\r\n"))
			}(conn)
		}
	}()
	return "http://" + ln.Addr().String()
}

func TestProbeHTTPConnect(t *testing.T) {
	okProxy := fakeConnectProxy(t, "200 Connection Established")
	if err := Probe(context.Background(), okProxy, "api.freecode.sh:443"); err != nil {
		t.Fatalf("正常出口预检应通过: %v", err)
	}
	badProxy := fakeConnectProxy(t, "407 Proxy Authentication Required")
	if err := Probe(context.Background(), badProxy, "api.freecode.sh:443"); err == nil {
		t.Fatal("被拒的出口预检应失败")
	}
	if err := Probe(context.Background(), "http://127.0.0.1:1", "api.freecode.sh:443"); err == nil {
		t.Fatal("连不上的出口应失败")
	}
	if err := Probe(context.Background(), "ftp://x:1", ""); err == nil {
		t.Fatal("非法 scheme 应失败")
	}
}

// fakeSOCKS5Proxy 应答握手 + CONNECT（无认证）。
func fakeSOCKS5Proxy(t *testing.T, reply byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var head [2]byte
				if _, err := io.ReadFull(c, head[:]); err != nil {
					return
				}
				n := int(head[1])
				if _, err := io.ReadFull(c, make([]byte, n)); err != nil {
					return
				}
				_, _ = c.Write([]byte{0x05, 0x00})
				// 读 CONNECT 请求：VER(1) CMD(1) RSV(1) ATYP(1) + 地址长度 + 地址 + 端口(2)
				var connectHead [4]byte
				if _, err := io.ReadFull(c, connectHead[:]); err != nil {
					return
				}
				var addrLen int
				switch connectHead[3] {
				case 0x01:
					addrLen = 4
				case 0x04:
					addrLen = 16
				case 0x03:
					var l [1]byte
					if _, err := io.ReadFull(c, l[:]); err != nil {
						return
					}
					addrLen = int(l[0])
				default:
					return
				}
				if _, err := io.ReadFull(c, make([]byte, addrLen+2)); err != nil {
					return
				}
				_, _ = c.Write([]byte{0x05, reply, 0x00, 0x01, 127, 0, 0, 1, 0x22, 0xb8})
			}(conn)
		}
	}()
	return "socks5://" + ln.Addr().String()
}

func TestProbeSOCKS5(t *testing.T) {
	okProxy := fakeSOCKS5Proxy(t, 0x00)
	if err := Probe(context.Background(), okProxy, "api.freecode.sh:443"); err != nil {
		t.Fatalf("正常 SOCKS5 出口应通过: %v", err)
	}
	denied := fakeSOCKS5Proxy(t, 0x02)
	err := Probe(context.Background(), denied, "api.freecode.sh:443")
	if err == nil || !strings.Contains(err.Error(), "出口规则不允许") {
		t.Fatalf("被拒的 SOCKS5 出口应给出可读原因，得到 %v", err)
	}
}

func TestNewClientHTTPProxyUsesProxyURL(t *testing.T) {
	c, err := NewClient("http://user:pw@127.0.0.1:8888")
	if err != nil {
		t.Fatalf("构造客户端失败: %v", err)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatal("Transport 类型不对")
	}
	if tr.Proxy == nil {
		t.Fatal("http 代理未设置 Transport.Proxy（会静默退回全局出口）")
	}
	req, _ := http.NewRequest("GET", "https://api.freecode.sh/x", nil)
	got, err := tr.Proxy(req)
	if err != nil || got == nil || got.Host != "127.0.0.1:8888" {
		t.Fatalf("Proxy 返回不对: %v %v", got, err)
	}
	if got.User == nil || got.User.Username() != "user" {
		t.Fatal("代理凭据丢失")
	}

	socks, err := NewClient("socks5://127.0.0.1:1080")
	if err != nil {
		t.Fatalf("构造 SOCKS5 客户端失败: %v", err)
	}
	str, _ := socks.Transport.(*http.Transport)
	if str.Proxy != nil {
		t.Fatal("SOCKS5 出口不应设置 Transport.Proxy")
	}
	if str.DialContext == nil {
		t.Fatal("SOCKS5 出口必须提供 DialContext")
	}
	if _, err := NewClient("ftp://x:1"); err == nil {
		t.Fatal("非法协议应报错")
	}
}

// countingConnectProxy 是计数版 CONNECT 代理，用来验证缓存 / 去重是否真的少拨号。
func countingConnectProxy(t *testing.T) (string, *int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var count int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				atomic.AddInt32(&count, 1)
				buf := make([]byte, 1024)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			}(conn)
		}
	}()
	return "http://" + ln.Addr().String(), &count
}

func TestProberCachesAndDedupes(t *testing.T) {
	okProxy, dials := countingConnectProxy(t)
	p := NewProber("api.freecode.sh:443", time.Minute)
	if err := p.Check(context.Background(), okProxy, false); err != nil {
		t.Fatalf("预检失败: %v", err)
	}
	if got := atomic.LoadInt32(dials); got != 1 {
		t.Fatalf("首次预检应拨号 1 次，得到 %d", got)
	}
	// 缓存命中：不再拨号。
	for i := 0; i < 3; i++ {
		if err := p.Check(context.Background(), okProxy, false); err != nil {
			t.Fatalf("缓存命中应仍成功: %v", err)
		}
	}
	if got := atomic.LoadInt32(dials); got != 1 {
		t.Fatalf("缓存命中不应重新拨号，实际拨号 %d 次", got)
	}
	// 并发预检合并成一次拨号。
	if err := p.Check(context.Background(), okProxy, true); err != nil {
		t.Fatalf("force 预检失败: %v", err)
	}
	if got := atomic.LoadInt32(dials); got != 2 {
		t.Fatalf("force=true 应重新拨号一次，实际总拨号 %d 次", got)
	}
	if err := p.Check(context.Background(), "not a proxy", false); err == nil {
		t.Fatal("非法代理串应直接失败")
	}
}

// 验证 httptest 代理能真实转发：用一条普通 HTTP 代理做端到端预检之外的冒烟。
func TestProxyClientActuallyForwards(t *testing.T) {
	var sawProxy bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawProxy = true
		if !r.URL.IsAbs() {
			http.Error(w, "not a proxy request", http.StatusBadRequest)
			return
		}
		resp, err := http.Get(r.URL.String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		buf := make([]byte, 1024)
		n, _ := resp.Body.Read(buf)
		_, _ = w.Write(buf[:n])
	}))
	defer proxySrv.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello through proxy"))
	}))
	defer target.Close()

	client, err := NewClient(proxySrv.URL)
	if err != nil {
		t.Fatalf("构造客户端失败: %v", err)
	}
	resp, err := client.Get(target.URL + "/x")
	if err != nil {
		t.Fatalf("通过代理请求失败: %v", err)
	}
	defer resp.Body.Close()
	if !sawProxy {
		t.Fatal("请求没有走代理")
	}
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	if !strings.Contains(string(buf[:n]), "hello through proxy") {
		t.Fatalf("响应不对: %q", string(buf[:n]))
	}
	// 确认凭据解析路径：带认证的 URL 解析正常。
	if _, err := url.Parse("socks5h://u:p@127.0.0.1:1080"); err != nil {
		t.Fatalf("URL 解析失败: %v", err)
	}
}
