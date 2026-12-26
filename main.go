// FreeCode2API 把 freecode 桌面端（freecode.sh）的上游模型服务反向复刻成
// OpenAI / Anthropic 双协议兼容的 Go 网关。
//
// 复用桌面端同款的设备登录（OAuth device flow + DPoP）与机器指纹，
// 纯 Go 标准库实现，零外部依赖。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"freecode2api/internal/freecode"
	"freecode2api/internal/server"
	"freecode2api/internal/store"
)

// version 由构建时注入：-ldflags "-X main.version=1.0.0"。
var version = "dev"

func main() {
	var (
		host      = flag.String("host", envOr("FREECODE2API_HOST", "127.0.0.1"), "监听地址")
		port      = flag.Int("port", envInt("FREECODE2API_PORT", 10088), "监听端口")
		dataPath  = flag.String("data", envOr("FREECODE2API_DATA_PATH", ""), "状态文件路径（默认在可执行文件同目录）")
		adminPw   = flag.String("admin-password", envOr("FREECODE2API_ADMIN_PASSWORD", ""), "管理口令（非空时覆盖状态文件中的设置）")
		allowOpen = flag.Bool("allow-insecure", envBool("FREECODE2API_ALLOW_INSECURE", false), "允许非回环监听但不设管理口令（不安全）")
		showVer   = flag.Bool("version", false, "打印版本后退出")
	)
	flag.Parse()

	if *showVer {
		fmt.Println("freecode2api", version)
		return
	}
	if *dataPath == "" {
		*dataPath = defaultDataPath()
	}

	st, err := store.Open(*dataPath)
	if err != nil {
		log.Fatalf("打开状态文件失败: %v", err)
	}
	log.Printf("状态文件: %s", st.Path())
	if *adminPw != "" && st.AdminPassword() != *adminPw {
		if err := st.SetAdminPassword(*adminPw); err != nil {
			log.Fatalf("写入管理口令失败: %v", err)
		}
	}

	client := freecode.NewClient()
	if v := envOr("FREECODE2API_CLIENT_VERSION", ""); v != "" {
		client.Version = v
	}
	if auth := envOr("FREECODE2API_AUTH_URL", ""); auth != "" {
		client.AuthOrigin = auth
	}
	if api := envOr("FREECODE2API_API_URL", ""); api != "" {
		client.APIOrigin = api
	}
	log.Printf("客户端标识: FreeCode/%s（%s/%s）", client.Version, client.Platform, client.Arch)
	log.Printf("安装号: %s", client.InstallID)
	if client.IdentityQuality() != "strong" {
		log.Printf("⚠ 本机机器指纹质量=%s：上游会拒绝设备受限端点（推理）。请在有 SMBIOS/注册表 MachineGuid 的实体机上运行。", client.IdentityQuality())
	} else {
		log.Printf("机器指纹: %s（quality=strong）", shortFingerprint(client))
	}

	srv := server.New(server.Config{Store: st, Client: client, Version: version})
	if !*allowOpen && !isLoopbackHost(*host) && st.AdminPassword() == "" {
		log.Printf("⚠ 监听非回环地址 %s 但未设置管理口令（设 FREECODE2API_ADMIN_PASSWORD 或改监听 127.0.0.1）", *host)
	}

	addr := net.JoinHostPort(*host, fmt.Sprint(*port))
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	log.Printf("FreeCode2API %s 已启动: http://%s/", version, addr)
	if active := countActive(st); active == 0 {
		log.Printf("还没有账号：打开 http://%s/ 点「设备登录」，在浏览器确认一次即可。", addr)
	} else {
		log.Printf("可用账号: %d 个", active)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		srv.Drain()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		srv.Close()
		_ = st.Flush()
	}()

	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("HTTP 服务退出: %v", err)
	}
	log.Printf("已停止。")
}

func countActive(st *store.Store) int {
	n := 0
	for _, a := range st.Accounts() {
		if !a.Disabled && !a.Blocked {
			n++
		}
	}
	return n
}

func shortFingerprint(c *freecode.Client) string {
	if c.Identity == nil {
		return ""
	}
	fp := c.Identity.Fingerprint
	if len(fp) > 10 {
		return fp[:10] + "…"
	}
	return fp
}

func isLoopbackHost(host string) bool {
	switch host {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// defaultDataPath 默认把状态文件放在可执行文件同目录（与 DeepAICode2API 一致）。
func defaultDataPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "freecode2api-data.json"
	}
	return filepath.Join(filepath.Dir(exe), "freecode2api-data.json")
}
