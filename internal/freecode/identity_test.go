package freecode

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func sampleSnapshot() machineSnapshot {
	return normalizeSnapshot(machineSnapshot{
		CPU:       snapshotCPU{Brand: "11th Gen Intel(R) Core(TM) i5-11400H @ 2.70GHz", Cores: 12, Manufacturer: "GenuineIntel", PhysicalCores: 6},
		MachineID: "f5d69801-81a8-42f3-86f6-f0a8b9d67239",
		Network:   snapshotNetwork{InterfaceCount: 4, MacAddresses: []string{"54:6c:eb:1a:7a:c5", "54:6c:eb:1a:7a:c5"}},
		OS:        snapshotOS{Arch: "x64", Distro: "Windows 10.0.26300", Hostname: "Lizi", Platform: "win32"},
		Runtime:   snapshotRuntime{Arch: "x64", CPUCount: 12, MemoryBucketGiB: 16, NodeVersion: "v22.20.0", Platform: "win32", Shell: "cmd.exe"},
		System:    snapshotSystem{Manufacturer: "LENOVO", Model: "82JK", Serial: "PF3W2FJF", UUID: "F28DBB7C-E3A9-11EC-80F2-6C24089F4971"},
	})
}

func TestSnapshotShape(t *testing.T) {
	s := sampleSnapshot()
	want := `{"cpu":{"brand":"11th Gen Intel(R) Core(TM) i5-11400H @ 2.70GHz","cores":12,"manufacturer":"GenuineIntel","physicalCores":6},"machineId":"f5d69801-81a8-42f3-86f6-f0a8b9d67239","network":{"interfaceCount":4,"macAddresses":["54:6c:eb:1a:7a:c5"]},"os":{"arch":"x64","distro":"Windows 10.0.26300","hostname":"Lizi","platform":"win32"},"runtime":{"arch":"x64","cpuCount":12,"memoryBucketGiB":16,"nodeVersion":"v22.20.0","platform":"win32","shell":"cmd.exe"},"system":{"manufacturer":"LENOVO","model":"82JK","serial":"PF3W2FJF","uuid":"F28DBB7C-E3A9-11EC-80F2-6C24089F4971"}}`
	if got := stableJSON(s); got != want {
		t.Fatalf("snapshot JSON 与桌面端不一致:\n got %s\nwant %s", got, want)
	}
}

// 与桌面端 Node 原型在同一份 snapshot 上算出的指纹比对（逐字节一致）。
func TestIdentityMatchesDesktopPrototype(t *testing.T) {
	id := computeIdentity(sampleSnapshot())
	if id.Quality != "strong" {
		t.Fatalf("quality 应为 strong，得到 %s", id.Quality)
	}
	const wantFingerprint = "s8YmnQWmcjQUYaBJFI2mPHtghOdc9ZF2w3WR_YQJNLs"
	if id.Fingerprint != wantFingerprint {
		t.Fatalf("指纹与桌面端不一致:\n got %s\nwant %s", id.Fingerprint, wantFingerprint)
	}
	encoded, err := id.Encoded()
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("base64url 解码失败: %v", err)
	}
	var payload struct {
		V int            `json:"v"`
		F string         `json:"f"`
		Q string         `json:"q"`
		C map[string]any `json:"c"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	if payload.V != 1 || payload.F != wantFingerprint || payload.Q != "strong" {
		t.Fatalf("payload 字段不对: %+v", payload)
	}
	for _, key := range []string{"os_machine", "hardware_uuid", "hardware_serial", "hostname", "system_shape", "mac"} {
		if _, ok := payload.C[key]; !ok {
			t.Fatalf("components 缺少 %s", key)
		}
	}
}

func TestWeakAndMediumQuality(t *testing.T) {
	s := normalizeSnapshot(machineSnapshot{Network: snapshotNetwork{MacAddresses: []string{"54:6c:eb:1a:7a:c5"}}})
	if q := computeIdentity(s).Quality; q != "medium" {
		t.Fatalf("只有 MAC 应为 medium，得到 %s", q)
	}
	empty := computeIdentity(normalizeSnapshot(machineSnapshot{}))
	if empty.Quality != "weak" {
		t.Fatalf("空快照应为 weak，得到 %s", empty.Quality)
	}
	if _, ok := empty.Components["mac"]; ok {
		t.Fatal("空快照不应有 mac 组件")
	}
}

func TestCleanSignalAndHardwareUUID(t *testing.T) {
	cases := map[string]string{
		"  Unknown ":             "",
		"To Be Filled By O.E.M.": "",
		"00000000":               "",
		"  LENOVO   IdeaPad ":    "LENOVO IdeaPad",
		"Default string":         "",
		"System Serial Number":   "",
		"N/A":                    "",
		"PF3W2FJF":               "PF3W2FJF",
	}
	for in, want := range cases {
		if got := cleanSignal(in); got != want {
			t.Errorf("cleanSignal(%q) = %q, want %q", in, got, want)
		}
	}
	if got := hardwareUUID("ffffffff-ffff-ffff-ffff-ffffffffffff"); got != "" {
		t.Errorf("全 f UUID 应被过滤，得到 %q", got)
	}
	if got := hardwareUUID("03000200040005000006000700080009"); got != "" {
		t.Errorf("通用 UUID 应被过滤，得到 %q", got)
	}
	if got := hardwareUUID("F28DBB7C-E3A9-11EC-80F2-6C24089F4971"); got == "" {
		t.Error("真实 UUID 不应被过滤")
	}
}

func TestMemoryBucket(t *testing.T) {
	cases := []struct {
		bytes uint64
		want  int
	}{
		{16 << 30, 16},
		{15 << 30, 16},
		{2 << 30, 2},
		{0, 1},
	}
	for _, c := range cases {
		if got := memoryBucketGiB(c.bytes); got != c.want {
			t.Errorf("memoryBucketGiB(%d GiB) = %d, want %d", c.bytes>>30, got, c.want)
		}
	}
}

func TestInstallIDPathUsesAppData(t *testing.T) {
	t.Setenv("APPDATA", `C:\Users\x\AppData\Roaming`)
	if got, want := installIDPath(), filepath.Join(`C:\Users\x\AppData\Roaming`, "freecode", "installation.json"); got != want {
		t.Fatalf("installIDPath = %s, want %s", got, want)
	}
	if !isValidInstallID("h1_" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef") {
		t.Fatal("合法安装号未通过校验")
	}
	if isValidInstallID("h1_short") {
		t.Fatal("非法安装号通过了校验")
	}
}

func TestDeriveSnapshotPerAccountSalt(t *testing.T) {
	base := sampleSnapshot()
	hostID := computeIdentity(base)
	a := computeIdentity(deriveSnapshot(base, "aaaa1111111111111111111111111111"))
	b := computeIdentity(deriveSnapshot(base, "bbbb2222222222222222222222222222"))
	a2 := computeIdentity(deriveSnapshot(base, "aaaa1111111111111111111111111111"))

	if len(a.Fingerprint) != 43 {
		t.Fatalf("派生指纹长度 %d", len(a.Fingerprint))
	}
	if a.Quality != hostID.Quality || a.Quality != "strong" {
		t.Fatalf("派生后 quality = %s，期望 strong", a.Quality)
	}
	if a.Fingerprint != a2.Fingerprint {
		t.Fatal("同一盐派生的指纹必须稳定（重启后同一台设备）")
	}
	if a.Fingerprint == b.Fingerprint {
		t.Fatal("不同盐必须派生出不同设备指纹")
	}
	if a.Fingerprint == hostID.Fingerprint {
		t.Fatal("派生指纹不能等于主机指纹")
	}
	if _, ok := a.Components["os_machine"]; !ok {
		t.Fatal("派生后丢了 os_machine 组件")
	}
	// 派生出来的 machineId 必须是合法 UUID 形状（上游按 UUID 登记设备）。
	if got := deriveUUID("aaaa1111111111111111111111111111", "machine", base.MachineID); len(got) != 36 || strings.Count(got, "-") != 4 {
		t.Fatalf("派生 UUID 形状不合法: %q", got)
	}
}

func TestClientIdentityPerAccount(t *testing.T) {
	c := &Client{
		Identity: computeIdentity(sampleSnapshot()),
		ProfileFor: func(accountID string) *Profile {
			if accountID == "acc_a" {
				return &Profile{Epoch: 1, DeviceSalt: "aaaa1111111111111111111111111111"}
			}
			return nil
		},
	}
	salted := c.clientHeaders("acc_a")[headerMachineIdentity]
	host := c.clientHeaders("acc_b")[headerMachineIdentity]
	if salted == "" || host == "" {
		t.Fatal("缺 x-freecode-machine-identity 头")
	}
	if salted == host {
		t.Fatal("配了设备盐的账号必须与主机指纹不同")
	}
	if c.clientHeaders("acc_a")[headerMachineIdentity] != salted {
		t.Fatal("同一账号的设备指纹必须稳定")
	}
}

// 虚拟接口（容器/隧道）不能进指纹快照：它们随容器启停变化，会让同一台机频繁变成新设备。
func TestVirtualInterfacesExcluded(t *testing.T) {
	for _, name := range []string{"veth1a2b3c", "docker0", "br-76765448bd6b", "virbr0", "tailscale0", "tun0", "wg0", "cni0"} {
		if !isVirtualInterface(name) {
			t.Fatalf("%s 应判为虚拟接口", name)
		}
	}
	for _, name := range []string{"eth0", "enp3s0", "wlan0", "eno1", "en0"} {
		if isVirtualInterface(name) {
			t.Fatalf("%s 不应判为虚拟接口", name)
		}
	}
}
