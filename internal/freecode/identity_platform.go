package freecode

import (
	"net"
	"runtime"
	"strings"
)

type ifaceInfo struct {
	name     string
	internal bool
	macs     []string
}

// isVirtualInterface 判定网卡是不是容器/虚拟机/隧道的虚拟接口。
// 这些接口会随容器启停出现/消失（MAC 和数量都变），编进快照会让同一台主机
// 每次 Docker 变动就变成一台新设备，因此收集 MAC 时跳过。
func isVirtualInterface(name string) bool {
	n := strings.ToLower(name)
	for _, prefix := range []string{
		"veth", "docker", "br-", "virbr", "lxcbr", "lxdbr", "podman", "cni", "flannel",
		"vxlan", "kube-", "tun", "tap", "tailscale", "wg", "dummy", "zt",
	} {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

// netInterfaces 收集非回环网卡的 MAC（与 Node os.networkInterfaces 的 internal 语义一致）。
func netInterfaces() ([]ifaceInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]ifaceInfo, 0, len(ifaces))
	for _, iface := range ifaces {
		info := ifaceInfo{name: iface.Name, internal: iface.Flags&net.FlagLoopback != 0}
		if iface.HardwareAddr != nil && len(iface.HardwareAddr) == 6 {
			info.macs = append(info.macs, iface.HardwareAddr.String())
		}
		out = append(out, info)
	}
	return out, nil
}

// totalMemory 返回物理内存字节数（用于 memoryBucketGiB）。
func totalMemory() uint64 {
	switch runtime.GOOS {
	case "windows":
		return totalMemoryWindows()
	case "linux":
		return totalMemoryLinux()
	default:
		if out := runCmd("/usr/sbin/sysctl", "-n", "hw.memsize"); out != "" {
			var n uint64
			for _, c := range strings.TrimSpace(out) {
				if c < '0' || c > '9' {
					break
				}
				n = n*10 + uint64(c-'0')
			}
			return n
		}
	}
	return 0
}
