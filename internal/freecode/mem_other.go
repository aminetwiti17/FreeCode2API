//go:build !windows

package freecode

import "strings"

func totalMemoryWindows() uint64 { return 0 }

func totalMemoryLinux() uint64 {
	content, err := readFileString("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		var n uint64
		for _, c := range fields[1] {
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + uint64(c-'0')
		}
		return n * 1024
	}
	return 0
}
