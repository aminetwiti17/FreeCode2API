package freecode

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 机器指纹（x-freecode-machine-identity）复刻桌面端 local/runtime.mjs 的
// calculateMachineIdentity：同一份 snapshot → 同一份指纹，服务端按指纹登记设备。
//
// 服务端只接受 quality=strong（取到 machineId 或硬件 UUID）的设备，
// 否则设备受限端点（推理等）返回 403 device_verification_required。
const (
	identityVersion = 1
	maxMACAddresses = 8
)

var genericHardwareUUIDs = map[string]bool{
	"03000200040005000006000700080009": true,
	"00020003000400050006000700080009": true,
	"123456781234567890abcddeefaabbcc": true,
}

// Identity 是编码前的机器指纹。
type Identity struct {
	Version     int
	Fingerprint string
	Quality     string
	Components  map[string]any
}

// Encoded 是 x-freecode-machine-identity 头的值（base64url JSON）。
func (i *Identity) Encoded() (string, error) {
	payload := struct {
		V int            `json:"v"`
		F string         `json:"f"`
		Q string         `json:"q"`
		C map[string]any `json:"c"`
	}{i.Version, i.Fingerprint, i.Quality, i.Components}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

type snapshotSystem struct {
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	Serial       string `json:"serial"`
	UUID         string `json:"uuid"`
}
type snapshotCPU struct {
	Brand         string `json:"brand"`
	Cores         int    `json:"cores"`
	Manufacturer  string `json:"manufacturer"`
	PhysicalCores int    `json:"physicalCores"`
}
type snapshotOS struct {
	Arch     string `json:"arch"`
	Distro   string `json:"distro"`
	Hostname string `json:"hostname"`
	Platform string `json:"platform"`
}
type snapshotRuntime struct {
	Arch            string `json:"arch"`
	CPUCount        int    `json:"cpuCount"`
	MemoryBucketGiB int    `json:"memoryBucketGiB"`
	NodeVersion     string `json:"nodeVersion"`
	Platform        string `json:"platform"`
	Shell           string `json:"shell"`
}
type snapshotNetwork struct {
	InterfaceCount int      `json:"interfaceCount"`
	MacAddresses   []string `json:"macAddresses"`
}

// snapshot 的字段顺序即桌面端 stableJson 的键序（按字母序），
// 保证指纹逐字节一致。
type machineSnapshot struct {
	CPU       snapshotCPU     `json:"cpu"`
	MachineID string          `json:"machineId"`
	Network   snapshotNetwork `json:"network"`
	OS        snapshotOS      `json:"os"`
	Runtime   snapshotRuntime `json:"runtime"`
	System    snapshotSystem  `json:"system"`
}

// rawHardware 是平台探测的原始结果。
type rawHardware struct {
	machineID    string
	manufacturer string
	model        string
	serial       string
	uuid         string
	cpuBrand     string
	cpuVendor    string
	cores        int
	physical     int
	distro       string
}

func cleanSignal(v string) string {
	r := strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
	if r == "" {
		return ""
	}
	switch strings.ToLower(r) {
	case "unknown", "none", "null", "default string", "to be filled by o.e.m.",
		"to be filled by o.e.m", "not specified", "not applicable", "n/a",
		"system serial number", "system product name":
		return ""
	}
	if strings.Trim(r, "0") == "" {
		return ""
	}
	return r
}

func hardwareUUID(v string) string {
	hexed := strings.ToLower(strings.ReplaceAll(v, "-", ""))
	if len(hexed) == 32 {
		same := true
		for i := 2; i < 32; i += 2 {
			if hexed[i:i+2] != hexed[0:2] {
				same = false
				break
			}
		}
		if same {
			return ""
		}
	}
	if genericHardwareUUIDs[hexed] {
		return ""
	}
	return v
}

func validMAC(v string) bool {
	if len(v) != 17 {
		return false
	}
	if v == "00:00:00:00:00:00" {
		return false
	}
	for i, c := range v {
		if i%3 == 2 {
			if c != ':' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func memoryBucketGiB(totalBytes uint64) int {
	gib := float64(totalBytes) / (1 << 30)
	if gib < 1 {
		gib = 1
	}
	return int(pow2Round(gib))
}

func pow2Round(v float64) float64 {
	// 2 ** Math.round(Math.log2(v))，夹到最小 1。
	exp := int(math.Round(math.Log2(v)))
	if exp < 0 {
		exp = 0
	}
	return float64(int(1) << uint(exp))
}

func cpuManufacturer(model string) string {
	low := strings.ToLower(model)
	switch {
	case strings.Contains(low, "apple"):
		return "Apple Inc."
	case strings.Contains(low, "intel"):
		return "Intel"
	case strings.Contains(low, "amd"):
		return "AMD"
	}
	return ""
}

func nodeArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "386":
		return "ia32"
	case "arm64":
		return "arm64"
	}
	return runtime.GOARCH
}

func nodePlatform() string {
	switch runtime.GOOS {
	case "windows":
		return "win32"
	case "darwin":
		return "darwin"
	}
	return runtime.GOOS
}

// shellName 返回指纹快照里的 runtime.shell。
//
// 非 Windows 固定 "bash"：$SHELL 随启动方式变化（nohup/systemd/交互），会让
// 同一台机器每次重启都变成一台新设备（实测 fingerprint 会变）。
func shellName() string {
	if runtime.GOOS != "windows" {
		return "bash"
	}
	sh := os.Getenv("ComSpec")
	if sh == "" {
		sh = os.Getenv("COMSPEC")
	}
	if sh == "" {
		sh = os.Getenv("SHELL")
	}
	if sh == "" {
		return ""
	}
	return filepath.Base(sh)
}

// nodeVersion 是桌面端 Electron 内嵌的 Node 版本；取不到时用这一常量，
// 只影响指纹取值（服务端不校验版本号），不影响可用性。
// shortcut: 常量硬编码 Node 版本，桌面端升级 Electron 后指纹会与桌面端不同（仍各自合法），需要时改为探测 freecode.exe。
const defaultNodeVersion = "v22.20.0"

func hardwareSnapshot() machineSnapshot {
	raw := platformHardware()
	ifaces, _ := netInterfaces()
	macs := make([]string, 0, 4)
	count := 0
	for _, iface := range ifaces {
		if iface.internal || isVirtualInterface(iface.name) {
			continue
		}
		count++
		// 很多容器/虚拟机网卡的 MAC 是 00:00:00:00:00:00 或 ff:ff:ff:ff:ff:ff，
		// 且 veth 对端 ID 会随每次容器重启变化；只收正常的单播 MAC。
		for _, m := range iface.macs {
			if validMAC(m) && !strings.HasPrefix(m, "ff:") && !strings.HasPrefix(m, "02:") {
				macs = append(macs, strings.ToLower(m))
			}
		}
	}
	sort.Strings(macs)
	macs = dedupeStrings(macs)
	cpus := runtime.NumCPU()
	cores := raw.cores
	if cores == 0 {
		cores = cpus
	}
	physical := raw.physical
	if physical == 0 {
		physical = cpus
	}
	maker := raw.cpuVendor
	if maker == "" {
		maker = cpuManufacturer(raw.cpuBrand)
	}
	distro := raw.distro
	if distro == "" {
		distro = fmt.Sprintf("%s %s", osTypeName(), kernelRelease())
	}
	return normalizeSnapshot(machineSnapshot{
		CPU:       snapshotCPU{Brand: raw.cpuBrand, Cores: cores, Manufacturer: maker, PhysicalCores: physical},
		MachineID: raw.machineID,
		Network:   snapshotNetwork{InterfaceCount: count, MacAddresses: macs},
		OS:        snapshotOS{Arch: nodeArch(), Distro: distro, Hostname: hostName(), Platform: nodePlatform()},
		Runtime: snapshotRuntime{
			Arch:            nodeArch(),
			CPUCount:        cpus,
			MemoryBucketGiB: memoryBucketGiB(totalMemory()),
			NodeVersion:     defaultNodeVersion,
			Platform:        nodePlatform(),
			Shell:           shellName(),
		},
		System: snapshotSystem{Manufacturer: raw.manufacturer, Model: raw.model, Serial: raw.serial, UUID: raw.uuid},
	})
}

func normalizeSnapshot(in machineSnapshot) machineSnapshot {
	t := cleanSignal
	macs := make([]string, 0, len(in.Network.MacAddresses))
	seen := map[string]bool{}
	for _, m := range in.Network.MacAddresses {
		c := t(m)
		if c != "" && !seen[c] {
			seen[c] = true
			macs = append(macs, c)
		}
	}
	sort.Strings(macs)
	return machineSnapshot{
		CPU: snapshotCPU{
			Brand:         t(in.CPU.Brand),
			Cores:         max0(in.CPU.Cores),
			Manufacturer:  t(in.CPU.Manufacturer),
			PhysicalCores: max0(in.CPU.PhysicalCores),
		},
		MachineID: t(in.MachineID),
		Network:   snapshotNetwork{InterfaceCount: max0(in.Network.InterfaceCount), MacAddresses: macs},
		OS: snapshotOS{
			Arch:     t(in.OS.Arch),
			Distro:   t(in.OS.Distro),
			Hostname: t(in.OS.Hostname),
			Platform: t(in.OS.Platform),
		},
		Runtime: snapshotRuntime{
			Arch:            t(in.Runtime.Arch),
			CPUCount:        max0(in.Runtime.CPUCount),
			MemoryBucketGiB: max0(in.Runtime.MemoryBucketGiB),
			NodeVersion:     t(in.Runtime.NodeVersion),
			Platform:        t(in.Runtime.Platform),
			Shell:           t(in.Runtime.Shell),
		},
		System: snapshotSystem{
			Manufacturer: t(in.System.Manufacturer),
			Model:        t(in.System.Model),
			Serial:       t(in.System.Serial),
			UUID:         hardwareUUID(t(in.System.UUID)),
		},
	}
}

func max0(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func dedupeStrings(in []string) []string {
	out := in[:0]
	var last string
	for i, v := range in {
		if i == 0 || v != last {
			out = append(out, v)
		}
		last = v
	}
	return out
}

func stableJSON(v any) string {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

func sha256B64URL(text string) string {
	sum := sha256.Sum256([]byte(text))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func componentHash(kind, value string) (string, bool) {
	if value == "" || value == "{}" {
		return "", false
	}
	return sha256B64URL(fmt.Sprintf("freecode:machine-component:v%d:%s\x00%s", identityVersion, kind, value)), true
}

// computeIdentity 由 snapshot 计算指纹与质量等级（与桌面端同算法）。
func computeIdentity(s machineSnapshot) *Identity {
	strong := 0
	if s.MachineID != "" {
		strong++
	}
	if s.System.UUID != "" {
		strong++
	}
	quality := "weak"
	if strong > 0 {
		quality = "strong"
	} else if len(s.Network.MacAddresses) > 0 {
		quality = "medium"
	}
	components := map[string]any{}
	add := func(kind, value string) {
		if h, ok := componentHash(kind, value); ok {
			components[kind] = h
		}
	}
	add("os_machine", s.MachineID)
	add("hardware_uuid", s.System.UUID)
	add("hardware_serial", s.System.Serial)
	add("hostname", s.OS.Hostname)
	if h, ok := componentHash("system_shape", stableJSON(struct {
		Arch            string      `json:"arch"`
		CPU             snapshotCPU `json:"cpu"`
		Distro          string      `json:"distro"`
		Manufacturer    string      `json:"manufacturer"`
		MemoryBucketGiB int         `json:"memoryBucketGiB"`
		Model           string      `json:"model"`
		Platform        string      `json:"platform"`
	}{
		Arch: s.OS.Arch, CPU: s.CPU, Distro: s.OS.Distro, Manufacturer: s.System.Manufacturer,
		MemoryBucketGiB: s.Runtime.MemoryBucketGiB, Model: s.System.Model, Platform: s.OS.Platform,
	})); ok {
		components["system_shape"] = h
	}
	macs := make([]string, 0, maxMACAddresses)
	for i, mac := range s.Network.MacAddresses {
		if i >= maxMACAddresses {
			break
		}
		if h, ok := componentHash("mac", mac); ok {
			macs = append(macs, h)
		}
	}
	if len(macs) > 0 {
		components["mac"] = macs
	}
	fingerprint := sha256B64URL(fmt.Sprintf("freecode:machine-fingerprint:v%d\x00%s", identityVersion, stableJSON(s)))
	return &Identity{Version: identityVersion, Fingerprint: fingerprint, Quality: quality, Components: components}
}

var (
	identityOnce sync.Once
	identityVal  *Identity
	identityErr  error

	baseSnapshotOnce sync.Once
	baseSnapshotVal  machineSnapshot
)

// hostSnapshot 返回本机硬件快照（进程内缓存，只探测一次）。
func hostSnapshot() machineSnapshot {
	baseSnapshotOnce.Do(func() { baseSnapshotVal = hardwareSnapshot() })
	return baseSnapshotVal
}

// DetectIdentity 返回本机机器指纹（进程内缓存）。
func DetectIdentity() (*Identity, error) {
	identityOnce.Do(func() {
		identityVal = computeIdentity(hostSnapshot())
		if len(identityVal.Fingerprint) != 43 {
			identityErr = errors.New("machine fingerprint 生成失败")
		}
	})
	return identityVal, identityErr
}

// DetectIdentityFor 用账号盐从本机快照派生该账号专属的设备指纹。
//
// 上游按设备限流（429 model_device_rate_limited）：所有账号共用一份主机指纹时
// 一个桶满了整池一起挂。salt 必须按账号持久化：同一账号重启后要派生出同一台设备。
// salt 为空时回退到主机指纹。
func DetectIdentityFor(salt string) (*Identity, error) {
	if salt == "" {
		return DetectIdentity()
	}
	id := computeIdentity(deriveSnapshot(hostSnapshot(), salt))
	if len(id.Fingerprint) != 43 {
		return nil, errors.New("machine fingerprint 生成失败")
	}
	return id, nil
}

// deriveSnapshot 用账号盐把本机快照派生成该账号的设备快照。
//
// machineId / hardware uuid 派生成形状合法的 UUID（保住 quality=strong），
// hostname 加 6 位盐后缀；其余字段（cpu / mac / os）保持本机真实值。
func deriveSnapshot(s machineSnapshot, salt string) machineSnapshot {
	if s.MachineID != "" {
		s.MachineID = deriveUUID(salt, "machine", s.MachineID)
	}
	if s.System.UUID != "" {
		s.System.UUID = deriveUUID(salt, "uuid", s.System.UUID)
	}
	if s.OS.Hostname != "" {
		s.OS.Hostname = s.OS.Hostname + "-" + saltSuffix(salt)
	}
	return s
}

// deriveUUID 把 (kind, salt, 原值) 派生成形状合法的 UUID（上游按 UUID 形状登记设备）。
func deriveUUID(salt, kind, base string) string {
	sum := sha256.Sum256([]byte("freecode:device-salt:v1\x00" + kind + "\x00" + salt + "\x00" + base))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func saltSuffix(salt string) string {
	sum := sha256.Sum256([]byte("freecode:device-salt-host:v1\x00" + salt))
	return hex.EncodeToString(sum[:3])
}

// InstallID 读取桌面端共享的安装号（%APPDATA%\freecode\installation.json）。
// 桌面端已写入时直接复用，否则生成一个并落盘。
func InstallID() string {
	path := installIDPath()
	if b, err := os.ReadFile(path); err == nil {
		var v struct {
			Version        int    `json:"version"`
			InstallationId string `json:"installationId"`
		}
		if json.Unmarshal(b, &v) == nil && v.Version == 1 && isValidInstallID(v.InstallationId) {
			return v.InstallationId
		}
	}
	id := "h1_" + hex.EncodeToString(sha256Sum(randomBytes(16)))
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	body, _ := json.Marshal(struct {
		Version        int    `json:"version"`
		InstallationId string `json:"installationId"`
	}{1, id})
	_ = os.WriteFile(path, append(body, '\n'), 0o600)
	return id
}

func isValidInstallID(v string) bool {
	if len(v) != 3+64 || !strings.HasPrefix(v, "h1_") {
		return false
	}
	for _, c := range v[3:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func installIDPath() string {
	root := os.Getenv("APPDATA")
	if root == "" {
		root, _ = os.UserConfigDir()
	}
	return filepath.Join(root, "freecode", "installation.json")
}

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func newUUID() string {
	b := randomBytes(16)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// --- 平台探测 ---

func runCmd(name string, args ...string) string {
	cmd := exec.Command(name, args...)
	cmd.Env = os.Environ()
	deadline := time.Now().Add(15 * time.Second)
	done := make(chan struct{})
	var out []byte
	go func() {
		out, _ = cmd.Output()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Until(deadline)):
		_ = cmd.Process.Kill()
	}
	return string(out)
}

func platformHardware() rawHardware {
	switch runtime.GOOS {
	case "windows":
		return windowsHardware()
	case "darwin":
		return darwinHardware()
	default:
		return linuxHardware()
	}
}

func windowsHardware() rawHardware {
	var raw rawHardware
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	reg := filepath.Join(root, "System32", "reg.exe")
	ps := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")

	regOut := runCmd(reg, "query", `HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid")
	if guid := parseMachineGuid(regOut); guid != "" {
		raw.machineID = guid
	}
	const cim = `$p=Get-CimInstance Win32_ComputerSystemProduct -ErrorAction SilentlyContinue;$c=Get-CimInstance Win32_ComputerSystem -ErrorAction SilentlyContinue;$b=Get-CimInstance Win32_BIOS -ErrorAction SilentlyContinue;$x=Get-CimInstance Win32_Processor -ErrorAction SilentlyContinue|Select-Object -First 1;[pscustomobject]@{Manufacturer=$c.Manufacturer;Model=$c.Model;Serial=$b.SerialNumber;Uuid=$p.UUID;CpuManufacturer=$x.Manufacturer;CpuBrand=$x.Name;Cores=$x.NumberOfLogicalProcessors;PhysicalCores=$x.NumberOfCores}|ConvertTo-Json -Compress`
	var system struct {
		Manufacturer    string `json:"Manufacturer"`
		Model           string `json:"Model"`
		Serial          string `json:"Serial"`
		Uuid            string `json:"Uuid"`
		CpuManufacturer string `json:"CpuManufacturer"`
		CpuBrand        string `json:"CpuBrand"`
		Cores           any    `json:"Cores"`
		PhysicalCores   any    `json:"PhysicalCores"`
	}
	if out := runCmd(ps, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", cim); out != "" {
		_ = json.Unmarshal([]byte(out), &system)
	}
	raw.manufacturer = system.Manufacturer
	raw.model = system.Model
	raw.serial = system.Serial
	raw.uuid = system.Uuid
	raw.cpuVendor = system.CpuManufacturer
	raw.cpuBrand = system.CpuBrand
	raw.cores = anyInt(system.Cores)
	raw.physical = anyInt(system.PhysicalCores)
	raw.distro = "Windows " + windowsRelease(reg)
	return raw
}

func windowsRelease(reg string) string {
	out := runCmd(reg, "query", `HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion`)
	vals := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) >= 3 && strings.HasPrefix(f[1], "REG_") {
			vals[f[0]] = strings.Join(f[2:], " ")
		}
	}
	major, minor, build := vals["CurrentMajorVersionNumber"], vals["CurrentMinorVersionNumber"], vals["CurrentBuildNumber"]
	if major == "" || minor == "" || build == "" {
		return kernelRelease()
	}
	return fmt.Sprintf("%s.%s.%s", major, minor, build)
}

func parseMachineGuid(out string) string {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 3 || !strings.EqualFold(f[0], "MachineGuid") {
			continue
		}
		guid := strings.TrimSpace(f[len(f)-1])
		trimmed := strings.Trim(guid, "{}")
		if len(trimmed) != 36 || strings.Count(trimmed, "-") != 4 {
			continue
		}
		if hardwareUUID(trimmed) == "" {
			continue
		}
		return guid
	}
	return ""
}

func linuxHardware() rawHardware {
	first := func(paths ...string) string {
		for _, p := range paths {
			if b, err := os.ReadFile(p); err == nil {
				if v := strings.TrimSpace(string(b)); v != "" {
					return v
				}
			}
		}
		return ""
	}
	raw := rawHardware{
		machineID:    first("/etc/machine-id", "/var/lib/dbus/machine-id"),
		manufacturer: first("/sys/class/dmi/id/sys_vendor"),
		model:        first("/sys/class/dmi/id/product_name"),
		serial:       first("/sys/class/dmi/id/product_serial"),
		uuid:         first("/sys/class/dmi/id/product_uuid"),
	}
	if rel := first("/etc/os-release"); rel != "" {
		for _, line := range strings.Split(rel, "\n") {
			if strings.HasPrefix(line, "PRETTY_NAME=") {
				raw.distro = strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"'`)
			}
		}
	}
	return raw
}

func darwinHardware() rawHardware {
	var raw rawHardware
	out := runCmd("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice")
	pick := func(key string) string {
		idx := strings.Index(out, `"`+key+`"`)
		if idx < 0 {
			return ""
		}
		rest := out[idx+len(key)+2:]
		if eq := strings.Index(rest, "="); eq >= 0 {
			rest = strings.TrimSpace(rest[eq+1:])
			rest = strings.TrimLeft(rest, "<")
			rest = strings.TrimPrefix(rest, `"`)
			if end := strings.IndexAny(rest, `">`); end >= 0 {
				return rest[:end]
			}
		}
		return ""
	}
	raw.uuid = pick("IOPlatformUUID")
	raw.machineID = raw.uuid
	raw.serial = pick("IOPlatformSerialNumber")
	raw.model = pick("model")
	raw.manufacturer = pick("manufacturer")
	if raw.manufacturer == "" {
		raw.manufacturer = "Apple Inc."
	}
	sys := strings.Split(strings.TrimSpace(runCmd("/usr/sbin/sysctl", "-n", "machdep.cpu.brand_string", "hw.physicalcpu", "hw.logicalcpu")), "\n")
	if len(sys) > 0 {
		raw.cpuBrand = strings.TrimSpace(sys[0])
	}
	if len(sys) > 1 {
		raw.physical, _ = strconv.Atoi(strings.TrimSpace(sys[1]))
	}
	if len(sys) > 2 {
		raw.cores, _ = strconv.Atoi(strings.TrimSpace(sys[2]))
	}
	raw.distro = "macOS " + kernelRelease()
	return raw
}

func anyInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(t))
		return n
	}
	return 0
}

func hostName() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

func osTypeName() string {
	switch runtime.GOOS {
	case "windows":
		return "Windows_NT"
	case "darwin":
		return "Darwin"
	}
	return "Linux"
}

func kernelRelease() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	cmd := exec.Command("uname", "-r")
	if out, err := cmd.Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}
