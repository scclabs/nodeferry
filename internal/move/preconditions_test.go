package move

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
		Hostname:       "gpu-node-01",
		ProxyUpstreams: []string{"192.0.2.21", "192.0.2.22", "192.0.2.23"},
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
			KubeletCgroupDriver:     "systemd",
			ProtectKernelDefaults:   true,
			PkiLayout:               kubesprayCertDir,
			KubeletEnv:              true,
			KubeletUnitBin:          kubesprayKubeletBin,
		},
	}
}

// runGates 跑一遍门禁，返回 problems / notes / 打过的 ok 行数。
func runGates(f nodefacts.Facts, srcHost string) (problems, notes []string, oks int) {
	ok := func(string, ...any) { oks++ }
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	notes = checkNodePreconditions(f, srcHost, ok, fail)
	return problems, notes, oks
}

func TestPreconditionsHealthyNodePasses(t *testing.T) {
	problems, notes, oks := runGates(healthyEnv(), "192.0.2.21")
	if len(problems) != 0 {
		t.Fatalf("健康节点不应有硬失败，实际: %#v", problems)
	}
	if len(notes) != 0 {
		t.Fatalf("健康节点不应有形态偏离，实际: %#v", notes)
	}
	if oks != 4 {
		t.Fatalf("四节判据都应打一行 ok，实际 %d 行", oks)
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
		{"内核过旧", func(f *nodefacts.Facts) { f.Env.KernelRelease = "5.4.0-150-generic" }, "5.13"},
		{"内核读不到", func(f *nodefacts.Facts) { f.Env.KernelRelease = "" }, "读不到内核版本"},
		{"swap 未关", func(f *nodefacts.Facts) { f.Env.SwapOn = 2 }, "swap"},
		{"swap 读不到", func(f *nodefacts.Facts) { f.Env.SwapOn = -1 }, "读不到 swap"},
		{"没有 nft", func(f *nodefacts.Facts) { f.Env.NftOK = false }, "nft"},
		{"主机名不可解析", func(f *nodefacts.Facts) { f.Env.HostResolvable = false }, "解析"},
		{"sysctl 不符", func(f *nodefacts.Facts) { f.Env.Sysctl["vm.overcommit_memory"] = "0" }, "内核参数不符"},
		{"sysctl 读不到", func(f *nodefacts.Facts) { delete(f.Env.Sysctl, "kernel.panic") }, "kernel.panic"},
		{"containerd 未运行", func(f *nodefacts.Facts) { f.Env.ContainerdActive = false }, "containerd"},
		{"cgroup driver 不匹配", func(f *nodefacts.Facts) { f.Env.ContainerdSystemdCgroup = false }, "SystemdCgroup"},
		{"缺镜像加速", func(f *nodefacts.Facts) { f.Env.RegistryMirror = false }, "hosts.toml"},
		{"runc 不可执行", func(f *nodefacts.Facts) { f.Env.RuncOK = false }, "runc"},
		{"缺 CNI 插件", func(f *nodefacts.Facts) { f.Env.CNIBins = []string{"loopback"} }, "缺少 CNI 插件"},
		{"缺 CNI 目录", func(f *nodefacts.Facts) { f.Env.CNIConfDir = false }, "/etc/cni/net.d"},
		{"缺 nginx-proxy", func(f *nodefacts.Facts) { f.Env.ProxyManifest = false }, "nginx-proxy.yml"},
		{"upstream 为空", func(f *nodefacts.Facts) { f.ProxyUpstreams = nil }, "upstream 为空"},
		{"代理镜像读不出来", func(f *nodefacts.Facts) { f.Env.ProxyImage = "" }, "读不出 image"},
		{"缺 kubelet 配置", func(f *nodefacts.Facts) { f.Env.KubeletConfig = false }, kubeletConfigPath},
		{"kubelet cgroupDriver 不是 systemd", func(f *nodefacts.Facts) { f.Env.KubeletCgroupDriver = "cgroupfs" }, "cgroupDriver"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyEnv()
			tc.mutate(&f)
			problems, _, _ := runGates(f, "192.0.2.21")
			if len(problems) == 0 {
				t.Fatalf("应被拦下，但没有产生任何硬失败")
			}
			if !containsSub(problems, tc.wantSub) {
				t.Fatalf("硬失败信息里应包含 %q，实际: %#v", tc.wantSub, problems)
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
		{"证书目录非基线", func(f *nodefacts.Facts) { f.Env.PkiLayout = "/etc/kubernetes/pki" }, "证书目录"},
		{"无 kubelet.env", func(f *nodefacts.Facts) { f.Env.KubeletEnv = false }, "kubelet.env"},
		{"二进制位置不同", func(f *nodefacts.Facts) { f.Env.KubeletUnitBin = "/usr/bin/kubelet" }, "/usr/bin/kubelet"},
		{"未开 protectKernelDefaults", func(f *nodefacts.Facts) { f.Env.ProtectKernelDefaults = false }, "protectKernelDefaults"},
		{"开了 serverTLSBootstrap", func(f *nodefacts.Facts) { f.Env.ServerTLSBootstrap = true }, "CSR"},
		{"containerd 未开机自启", func(f *nodefacts.Facts) { f.Env.ContainerdEnabled = false }, "开机自启"},
		{"config_path 不同", func(f *nodefacts.Facts) { f.Env.ContainerdConfigPath = "/etc/containerd/config.d" }, "config_path"},
		{"上游不含注册表控制面", func(f *nodefacts.Facts) { f.ProxyUpstreams = []string{"10.0.0.9"} }, "不含注册表里的控制面"},
		{"代理镜像不在本地", func(f *nodefacts.Facts) { f.Env.ProxyImageLocal = "0" }, "join 时 kubelet 会联网拉取"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyEnv()
			tc.mutate(&f)
			problems, notes, _ := runGates(f, "192.0.2.21")
			if len(problems) != 0 {
				t.Fatalf("形态偏离不应阻断，实际硬失败: %#v", problems)
			}
			if !containsSub(notes, tc.wantSub) {
				t.Fatalf("提示里应包含 %q，实际: %#v", tc.wantSub, notes)
			}
		})
	}
}

// TestPreconditionsClientCAFileMissingIsNote：detach 后到 join 前 clientCAFile 缺失是正常状态，
// 不能当成硬失败（现场脚本同样只 warn）。
func TestPreconditionsClientCAFileMissingIsNote(t *testing.T) {
	f := healthyEnv()
	f.Env.KubeletClientCAFile = ""
	problems, notes, _ := runGates(f, "")
	if len(problems) != 0 {
		t.Fatalf("clientCAFile 缺失不应阻断，实际: %#v", problems)
	}
	if !containsSub(notes, "clientCAFile") {
		t.Fatalf("应提示 clientCAFile 缺失，实际: %#v", notes)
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
			t.Errorf("parseMajorMinor(%q) = (%d,%d,%v)，期望 (%d,%d,%v)", tc.in, maj, min, ok, tc.maj, tc.min, tc.ok)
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
		if got := hostOf(in); got != want {
			t.Errorf("hostOf(%q) = %q，期望 %q", in, got, want)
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

// TestPreflightFailedTellsComponentsAreNotInstalled 锁住这条提示。
// 用户最常问的就是“裸机能不能直接用”，所以“本工具不装组件 + 去哪儿看准备清单”
// 必须出现在失败信息里，而不是只出现在文档里。
func TestPreflightFailedTellsComponentsAreNotInstalled(t *testing.T) {
	msg := preflightFailed([]string{"缺少 CNI 插件 cilium-cni", "containerd 未运行"}).Error()
	for _, want := range []string{
		"预检未通过（未做任何改动）",
		"缺少 CNI 插件 cilium-cni",
		"containerd 未运行",
		"不会由本工具安装",
		"docs/runbook.md",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("预检失败信息里应含 %q，实际:\n%s", want, msg)
		}
	}
}

// TestBareOSNodeIsRejectedWithFullList 把边界写死：只有操作系统与 IP 的裸机
// 属于"什么都不满足"，必须在 preflight 被拦下并逐条列出缺什么。
// 它同时也是文档（docs/runbook.md §3.6）里那份准备清单的可执行版本。
func TestBareOSNodeIsRejectedWithFullList(t *testing.T) {
	// 夹具必须与真实采集在裸机上的结果一致：采集不到的项是 -1 / 空 / false。
	// 注意 Go 零值 0 会被读成“swap 设备数为 0 = 已关闭”而假通过（采集层把缺失映射为 -1，
	// 有 TestSwapUnknownIsNotZero 锁着，这里不重复踩）。
	f := nodefacts.Facts{DiskFreeMB: 40960, Env: nodefacts.EnvFacts{SwapOn: -1}}
	var problems []string
	ok := func(string, ...any) {}
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	_ = checkNodePreconditions(f, "", ok, fail)

	for _, want := range []string{
		"cgroup", "内核", "swap", "nft", "内核参数", "主机名",
		"containerd", "SystemdCgroup", "hosts.toml", "runc",
		"CNI", "cni/net.d", "nginx-proxy", "upstream",
		"kubelet-config.yaml", "cgroupDriver",
	} {
		if !containsSub(problems, want) {
			t.Errorf("裸机预检应就 %q 报错，实际: %#v", want, problems)
		}
	}
	if len(problems) < 15 {
		t.Fatalf("裸机应被全部环境类前提拦下，实际只有 %d 条: %#v", len(problems), problems)
	}
	t.Logf("裸机预检共 %d 条:\n  - %s", len(problems), strings.Join(problems, "\n  - "))
}
