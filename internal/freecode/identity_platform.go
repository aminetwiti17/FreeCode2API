package freecode

import (
	"net"
	"runtime"
	"strings"
)

type ifaceInfo struct {
	internal bool
	macs     []string
}

// netInterfaces 收集非回环网卡的 MAC（与 Node os.networkInterfaces 的 internal 语义一致）。
func netInterfaces() ([]ifaceInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]ifaceInfo, 0, len(ifaces))
	for _, iface := range ifaces {
		info := ifaceInfo{internal: iface.Flags&net.FlagLoopback != 0}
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
