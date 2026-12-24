package gate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// healthyEnv 是"满足全部前提"的一套环境事实：任何一项改动都应能被对应测试捕获。
func healthyEnv() nodefacts.Facts {
	sysctl := map[string]string{}
	for _, kv := range expectedSysctl {
		sysctl[kv.Key] = kv.Value
	}
	return nodefacts.Facts{
		Hostname:   "gpu-node-01",
		DiskFreeMB: 40960,
		// 版本类事实属于"前提"，健康节点必须有：读不到 kubelet 版本本身就是硬失败。
		KubeletVersion:    "v1.36.4",
		ContainerdVersion: "2.1.4",
		ProxyUpstreams:    []string{"192.0.2.21", "192.0.2.22", "192.0.2.23"},
		Env: nodefacts.EnvFacts{
			CgroupVersion:           "cgroup2fs",
			KernelRelease:           "5.15.0-119-generic",
			SwapOn:                  0,
			NftOK:                   true,
			HostResolvable:          true,
			Sysctl:                  sysctl,
			ContainerdActive:        true,
			ContainerdEnabled:       true,
			ContainerdSystemdCgroup: true,
			ContainerdConfigPath:    containerdCertsDir,
			ContainerdRunc:          "/usr/local/bin/runc",
			RuncOK:                  true,
			RegistryMirror:          true,
			CNIBins:                 []string{"cilium-cni", "portmap", "host-local", "loopback", "bridge"},
			CNIConfDir:              true,
			ProxyManifest:           true,
			ProxyImage:              "nginx:1.30.1-alpine",
			ProxyImageLocal:         "1",
			KubeletConfig:           true,
			KubeletClientCAFile:     "/etc/kubernetes/ssl/ca.crt",
			KubeadmVersion:          "v1.36.4",
			KubeletCgroupDriver:     "systemd",
			ProtectKernelDefaults:   true,
			PkiLayout:               kubesprayCertDir,
			KubeletEnv:              true,
			KubeletUnitBin:          kubesprayKubeletBin,
		},
	}
}

// runGates 跑一遍门禁，返回 problems / notes / 打过的 ok 行数。
func runGates(f nodefacts.Facts, srcHost, targetVersion string) (problems, notes []string, oks int) {
	ok := func(string, ...any) { oks++ }
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	notes = Check(f, srcHost, targetVersion, ok, fail)
	return problems, notes, oks
}

func TestPreconditionsHealthyNodePasses(t *testing.T) {
	problems, notes, oks := runGates(healthyEnv(), "192.0.2.21", "v1.36.4")
	if len(problems) != 0 {
		t.Fatalf("a healthy node should have no hard failures, got: %#v", problems)
	}
	if len(notes) != 0 {
		t.Fatalf("a healthy node should have no shape deviations, got: %#v", notes)
	}
	if oks != 4 {
		t.Fatalf("all four checks should each print one ok line, got %d lines", oks)
	}
}

// TestPreconditionsHardFailures 逐项确认"环境类硬失败"真的会拦下来。
// 每一项都对应 docs/requirements.md 里的一条硬门禁。
func TestPreconditionsHardFailures(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*nodefacts.Facts)
		wantSub string
	}{
		{"cgroup v1", func(f *nodefacts.Facts) { f.Env.CgroupVersion = "tmpfs" }, "cgroup"},
		{"kernel too old", func(f *nodefacts.Facts) { f.Env.KernelRelease = "5.4.0-150-generic" }, "5.13"},
		{"kernel unreadable", func(f *nodefacts.Facts) { f.Env.KernelRelease = "" }, "cannot read kernel version"},
		{"swap not off", func(f *nodefacts.Facts) { f.Env.SwapOn = 2 }, "swap"},
		{"swap state unreadable", func(f *nodefacts.Facts) { f.Env.SwapOn = -1 }, "cannot read swap state"},
		{"no nft", func(f *nodefacts.Facts) { f.Env.NftOK = false }, "nft"},
		{"hostname not resolvable", func(f *nodefacts.Facts) { f.Env.HostResolvable = false }, "cannot be resolved"},
		{"sysctl mismatch", func(f *nodefacts.Facts) { f.Env.Sysctl["vm.overcommit_memory"] = "0" }, "kernel parameters do not match"},
		{"sysctl unreadable", func(f *nodefacts.Facts) { delete(f.Env.Sysctl, "kernel.panic") }, "kernel.panic"},
		{"containerd not running", func(f *nodefacts.Facts) { f.Env.ContainerdActive = false }, "containerd"},
		{"cgroup driver mismatch", func(f *nodefacts.Facts) { f.Env.ContainerdSystemdCgroup = false }, "SystemdCgroup"},
		{"missing registry mirror", func(f *nodefacts.Facts) { f.Env.RegistryMirror = false }, "hosts.toml"},
		{"runc not executable", func(f *nodefacts.Facts) { f.Env.RuncOK = false }, "runc"},
		{"missing CNI plugin", func(f *nodefacts.Facts) { f.Env.CNIBins = []string{"loopback"} }, "missing CNI plugin"},
		{"missing CNI directory", func(f *nodefacts.Facts) { f.Env.CNIConfDir = false }, "/etc/cni/net.d"},
		{"missing nginx-proxy", func(f *nodefacts.Facts) { f.Env.ProxyManifest = false }, "nginx-proxy.yml"},
		{"upstream empty", func(f *nodefacts.Facts) { f.ProxyUpstreams = nil }, "upstream is empty"},
		{"proxy image unreadable", func(f *nodefacts.Facts) { f.Env.ProxyImage = "" }, "cannot read image"},
		{"missing kubelet config", func(f *nodefacts.Facts) { f.Env.KubeletConfig = false }, kubeletConfigPath},
		{"root disk low", func(f *nodefacts.Facts) { f.DiskFreeMB = 2047 }, "below the required 2048 MB"},
		{"root disk unreadable", func(f *nodefacts.Facts) { f.DiskFreeMB = -1 }, "cannot read free space"},
		{"identities not empty", func(f *nodefacts.Facts) { f.IdentityStores = []string{"old-cluster"} }, "/etc/kubernetes-identities is not empty"},
		{"kubelet cgroupDriver is not systemd", func(f *nodefacts.Facts) { f.Env.KubeletCgroupDriver = "cgroupfs" }, "cgroupDriver"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyEnv()
			tc.mutate(&f)
			problems, _, _ := runGates(f, "192.0.2.21", "v1.36.4")
			if len(problems) == 0 {
				t.Fatalf("should have been blocked, but produced no hard failure")
			}
			if !containsSub(problems, tc.wantSub) {
				t.Fatalf("hard-failure message should contain %q, got: %#v", tc.wantSub, problems)
			}
		})
	}
}

// TestPreconditionsShapeDeviationsAreNotes 确认形态偏离只提示、不阻断：
// 这些差异不影响机制成立，硬失败会把"本来能用的机器"挡在门外。
func TestPreconditionsShapeDeviationsAreNotes(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*nodefacts.Facts)
		wantSub string
	}{
		{"certificate directory off baseline", func(f *nodefacts.Facts) { f.Env.PkiLayout = "/etc/kubernetes/pki" }, "certificate directory"},
		{"no kubelet.env", func(f *nodefacts.Facts) { f.Env.KubeletEnv = false }, "kubelet.env"},
		{"binary location differs", func(f *nodefacts.Facts) { f.Env.KubeletUnitBin = "/usr/bin/kubelet" }, "/usr/bin/kubelet"},
		{"protectKernelDefaults not enabled", func(f *nodefacts.Facts) { f.Env.ProtectKernelDefaults = false }, "protectKernelDefaults"},
		{"serverTLSBootstrap enabled", func(f *nodefacts.Facts) { f.Env.ServerTLSBootstrap = true }, "CSR"},
		{"containerd not enabled on boot", func(f *nodefacts.Facts) { f.Env.ContainerdEnabled = false }, "enabled to start on boot"},
		{"config_path unavailable (judged by default root)", func(f *nodefacts.Facts) { f.Env.ContainerdConfigPath = "" }, "config_path"},
		{"upstream does not include the registry control plane", func(f *nodefacts.Facts) { f.ProxyUpstreams = []string{"10.0.0.9"} }, "does not include the control plane"},
		{"proxy image not local", func(f *nodefacts.Facts) { f.Env.ProxyImageLocal = "0" }, "kubelet will pull it over the network during join"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyEnv()
			tc.mutate(&f)
			problems, notes, _ := runGates(f, "192.0.2.21", "v1.36.4")
			if len(problems) != 0 {
				t.Fatalf("shape deviation must not block, got hard failures: %#v", problems)
			}
			if !containsSub(notes, tc.wantSub) {
				t.Fatalf("notice should contain %q, got: %#v", tc.wantSub, notes)
			}
		})
	}
}

// TestPreconditionsClientCAFileMissingIsNote：detach 后到 join 前 clientCAFile 缺失是正常状态，
// 不能当成硬失败（现场脚本同样只 warn）。
func TestPreconditionsClientCAFileMissingIsNote(t *testing.T) {
	f := healthyEnv()
	f.Env.KubeletClientCAFile = ""
	problems, notes, _ := runGates(f, "", "v1.36.4")
	if len(problems) != 0 {
		t.Fatalf("missing clientCAFile must not block, got: %#v", problems)
	}
	if !containsSub(notes, "clientCAFile") {
		t.Fatalf("should notice missing clientCAFile, got: %#v", notes)
	}
}

func TestParseMajorMinor(t *testing.T) {
	cases := []struct {
		in       string
		maj, min int
		ok       bool
	}{
		{"5.15.0-119-generic", 5, 15, true},
		{"6.8.0-45-generic", 6, 8, true},
		{"5.13", 5, 13, true},
		{"4.19.0-27-amd64", 4, 19, true},
		{"5.14.0-427.13.1.el9_4.x86_64", 5, 14, true},
		{"", 0, 0, false},
		{"weird", 0, 0, false},
	}
	for _, tc := range cases {
		maj, min, ok := parseMajorMinor(tc.in)
		if ok != tc.ok || maj != tc.maj || min != tc.min {
			t.Errorf("parseMajorMinor(%q) = (%d,%d,%v), want (%d,%d,%v)", tc.in, maj, min, ok, tc.maj, tc.min, tc.ok)
		}
	}
}

func TestHostOf(t *testing.T) {
	cases := map[string]string{
		"https://192.0.2.21:6443": "192.0.2.21",
		"192.0.2.21:6443":         "192.0.2.21",
		"192.0.2.21":              "192.0.2.21",
		"https://api.example.com": "api.example.com",
		"":                        "",
	}
	for in, want := range cases {
		if got := HostOf(in); got != want {
			t.Errorf("HostOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func containsSub(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestBareOSNodeIsRejectedWithFullList 把边界写死：只有操作系统与 IP 的裸机
// 属于"什么都不满足"，必须在 preflight 被拦下并逐条列出缺什么。
// 它同时也是文档（docs/requirements.md §A–§D）里那份准备清单的可执行版本。
func TestBareOSNodeIsRejectedWithFullList(t *testing.T) {
	// 夹具必须与真实采集在裸机上的结果一致：采集不到的项是 -1 / 空 / false。
	// 注意 Go 零值 0 会被读成“swap 设备数为 0 = 已关闭”而假通过（采集层把缺失映射为 -1，
	// 有 TestSwapUnknownIsNotZero 锁着，这里不重复踩）。
	f := nodefacts.Facts{DiskFreeMB: 40960, Env: nodefacts.EnvFacts{SwapOn: -1}}
	var problems []string
	ok := func(string, ...any) {}
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	_ = Check(f, "", "v1.36.4", ok, fail)

	for _, want := range []string{
		"cgroup", "kernel", "swap", "nft", "kernel parameters", "hostname",
		"containerd", "SystemdCgroup", "hosts.toml", "runc",
		"CNI", "cni/net.d", "nginx-proxy", "upstream",
		"kubelet-config.yaml", "cgroupDriver",
	} {
		if !containsSub(problems, want) {
			t.Errorf("bare-OS precheck should report %q, got: %#v", want, problems)
		}
	}
	if len(problems) < 15 {
		t.Fatalf("bare metal should be blocked by all environment prerequisites, but only %d were reported: %#v", len(problems), problems)
	}
	t.Logf("bare-metal precheck reported %d items:\n  - %s", len(problems), strings.Join(problems, "\n  - "))
}

// TestPrePrepFailsExemptsPrepFixableItems 验证 5 类 prep 可自动收敛的配置项：
// 全量 Fails 必须报错，PrePrepFails 必须放行。
func TestPrePrepFailsExemptsPrepFixableItems(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*nodefacts.Facts)
		wantSub string
	}{
		{"swap enabled", func(f *nodefacts.Facts) { f.Env.SwapOn = 2 }, "swap"},
		{"hostname unresolvable with non-empty hostname", func(f *nodefacts.Facts) { f.Env.HostResolvable = false }, "cannot be resolved"},
		{"sysctl mismatch", func(f *nodefacts.Facts) { f.Env.Sysctl["vm.overcommit_memory"] = "0" }, "kernel parameters do not match"},
		{"sysctl missing", func(f *nodefacts.Facts) { delete(f.Env.Sysctl, "net.ipv4.ip_forward") }, "net.ipv4.ip_forward"},
		{"containerd missing SystemdCgroup", func(f *nodefacts.Facts) { f.Env.ContainerdSystemdCgroup = false }, "SystemdCgroup"},
		{"registry mirror not ready", func(f *nodefacts.Facts) { f.Env.RegistryMirror = false }, "hosts.toml"},
		{"missing /etc/cni/net.d", func(f *nodefacts.Facts) { f.Env.CNIConfDir = false }, "/etc/cni/net.d"},
		{
			name: "all 5 prep-fixable items broken together",
			mutate: func(f *nodefacts.Facts) {
				f.Env.SwapOn = 1
				f.Env.HostResolvable = false
				f.Env.Sysctl["kernel.panic"] = "0"
				f.Env.ContainerdSystemdCgroup = false
				f.Env.RegistryMirror = false
				f.Env.CNIConfDir = false
			},
			wantSub: "swap",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyEnv()
			tc.mutate(&f)

			full := Fails(f, "192.0.2.21", "v1.36.4")
			if len(full) == 0 || !containsSub(full, tc.wantSub) {
				t.Fatalf("full Fails should report %q, got: %#v", tc.wantSub, full)
			}
			if pre := PrePrepFails(f, "192.0.2.21", "v1.36.4"); len(pre) != 0 {
				t.Fatalf("PrePrepFails should exempt prep-fixable issue, got: %#v", pre)
			}
		})
	}
}

// TestPrePrepFailsBlocksHardPrerequisites 验证 prep 无法修复的硬前提在 PrePrepFails 中仍一律拦截。
func TestPrePrepFailsBlocksHardPrerequisites(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*nodefacts.Facts)
		wantSub string
	}{
		{"swap unreadable (no swapon)", func(f *nodefacts.Facts) { f.Env.SwapOn = -1 }, "cannot read swap state"},
		{"unresolvable with empty hostname", func(f *nodefacts.Facts) { f.Hostname = ""; f.Env.HostResolvable = false }, "cannot be resolved"},
		{"unresolvable with whitespace hostname", func(f *nodefacts.Facts) { f.Hostname = "   "; f.Env.HostResolvable = false }, "cannot be resolved"},
		{"cgroup v1", func(f *nodefacts.Facts) { f.Env.CgroupVersion = "tmpfs" }, "cgroup"},
		{"kernel too old", func(f *nodefacts.Facts) { f.Env.KernelRelease = "5.4.0-150-generic" }, "5.13"},
		{"kernel unreadable", func(f *nodefacts.Facts) { f.Env.KernelRelease = "" }, "cannot read kernel version"},
		{"unsupported kubelet version", func(f *nodefacts.Facts) { f.KubeletVersion = "v1.30.0" }, "not within the supported k8s range"},
		{"kubelet newer than target apiserver", func(f *nodefacts.Facts) { f.KubeletVersion = "v1.36.4" }, "newer than target apiserver"},
		{"no nft", func(f *nodefacts.Facts) { f.Env.NftOK = false }, "nft"},
		{"root disk low", func(f *nodefacts.Facts) { f.DiskFreeMB = 2047 }, "below the required 2048 MB"},
		{"root disk unreadable", func(f *nodefacts.Facts) { f.DiskFreeMB = -1 }, "cannot read free space"},
		{"identities not empty", func(f *nodefacts.Facts) { f.IdentityStores = []string{"old-cluster"} }, "/etc/kubernetes-identities is not empty"},
		{"containerd not active", func(f *nodefacts.Facts) { f.Env.ContainerdActive = false }, "containerd on the node is not active"},
		{"runc not executable", func(f *nodefacts.Facts) { f.Env.RuncOK = false }, "runc"},
		{"missing CNI plugin", func(f *nodefacts.Facts) { f.Env.CNIBins = []string{"loopback"} }, "missing CNI plugin"},
		{"missing nginx-proxy manifest", func(f *nodefacts.Facts) { f.Env.ProxyManifest = false }, "nginx-proxy.yml"},
		{"upstream empty", func(f *nodefacts.Facts) { f.ProxyUpstreams = nil }, "upstream is empty"},
		{"proxy image unreadable", func(f *nodefacts.Facts) { f.Env.ProxyImage = "" }, "cannot read image"},
		{"missing kubelet config", func(f *nodefacts.Facts) { f.Env.KubeletConfig = false }, kubeletConfigPath},
		{"kubelet cgroupDriver not systemd", func(f *nodefacts.Facts) { f.Env.KubeletCgroupDriver = "cgroupfs" }, "cgroupDriver"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyEnv()
			tc.mutate(&f)
			targetVer := "v1.36.4"
			if tc.name == "kubelet newer than target apiserver" {
				targetVer = "v1.35.0"
			}
			problems := PrePrepFails(f, "192.0.2.21", targetVer)
			if len(problems) == 0 {
				t.Fatalf("PrePrepFails should have blocked hard prerequisite, got no failure")
			}
			if !containsSub(problems, tc.wantSub) {
				t.Fatalf("PrePrepFails should contain %q, got: %#v", tc.wantSub, problems)
			}
		})
	}
}

// TestPrePrepFailsMatchesPrePrepCheck 锁住 PrePrepFails 与 PrePrepCheck 同源一致。
func TestPrePrepFailsMatchesPrePrepCheck(t *testing.T) {
	f := healthyEnv()
	f.Env.SwapOn = 1
	f.Env.ContainerdActive = false
	f.Env.CNIBins = []string{"loopback"}

	var viaCheck []string
	PrePrepCheck(f, "192.0.2.21", "v1.36.4", func(string, ...any) {}, func(format string, args ...any) {
		viaCheck = append(viaCheck, fmt.Sprintf(format, args...))
	})
	viaFails := PrePrepFails(f, "192.0.2.21", "v1.36.4")
	if strings.Join(viaFails, "\n") != strings.Join(viaCheck, "\n") {
		t.Fatalf("PrePrepFails and PrePrepCheck disagree:\nPrePrepFails=%v\nPrePrepCheck=%v", viaFails, viaCheck)
	}
}
