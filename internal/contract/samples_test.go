package contract

import (
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// 本文件是全部契约测试共用的**满字段样本**：每个字段都填上非零值。
//
// 为什么必须"满"：镜像/编解码类的缺陷绝大多数发生在"某个字段忘了搬"，而零值恰好与
// "没搬"长得一样——用零值样本测，漏掉字段也是绿的。这里每个字段都不同、都可辨认，
// 于是漏搬一个字符都会让某条断言红。
var (
	sampleCollectedAt    = time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	sampleCertNotAfter   = time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)
	sampleCAFingerprint  = strings.Repeat("a1", 32) // 64 位十六进制，与真实指纹同形
	sampleCAFingerprintB = strings.Repeat("b2", 32)
)

func sampleEnvFacts() nodefacts.EnvFacts {
	return nodefacts.EnvFacts{
		CgroupVersion:           "cgroup2fs",
		KernelRelease:           "5.15.0-105-generic",
		SwapOn:                  -1,
		NftOK:                   true,
		HostResolvable:          true,
		Sysctl:                  map[string]string{"net.ipv4.ip_forward": "1", "vm.overcommit_memory": "1"},
		ContainerdActive:        true,
		ContainerdEnabled:       true,
		ContainerdSystemdCgroup: true,
		ContainerdConfigPath:    "/etc/containerd/certs.d",
		ContainerdSandbox:       "pause:3.9",
		ContainerdRunc:          "/usr/bin/runc",
		RuncOK:                  true,
		RegistryMirror:          true,
		CNIBins:                 []string{"/opt/cni/bin/calico", "/opt/cni/bin/loopback"},
		CNIConfDir:              true,
		ProxyManifest:           true,
		ProxyImage:              "registry.k8s.io/pause:3.9",
		ProxyImageLocal:         "1",
		KubeadmVersion:          "v1.29.4",
		KubeletUnitBin:          "/usr/bin/kubelet",
		KubeletEnv:              true,
		KubeletConfig:           true,
		KubeletClientCAFile:     "/etc/kubernetes/ssl/ca.crt",
		KubeletCgroupDriver:     "systemd",
		ProtectKernelDefaults:   true,
		ServerTLSBootstrap:      false,
		PkiLayout:               "/etc/kubernetes/ssl",
	}
}

func sampleGPUFacts() nodefacts.GPUFacts {
	return nodefacts.GPUFacts{
		Devices:           8,
		PCIDevices:        8,
		NvidiaSMI:         "/usr/bin/nvidia-smi",
		DriverVersion:     "550.54.15",
		MIGInstances:      0,
		DriverState:       false,
		DriverRefcnt:      "1",
		DeviceSockets:     []string{"nvidia-gpu.sock"},
		NvidiaDropin:      true,
		NvidiaRuntimeTOML: true,
		CDIDirs:           []string{"/etc/cdi", "/var/run/cdi"},
	}
}

func sampleFacts() nodefacts.Facts {
	return nodefacts.Facts{
		Host:                 "gpu-a1",
		Hostname:             "gpu-a1",
		CollectedAt:          sampleCollectedAt,
		KubeletState:         "active",
		DiskFreeMB:           12345,
		StagingMB:            67,
		IdentityStores:       []string{"/etc/kubernetes"},
		CAFingerprint:        sampleCAFingerprint,
		KubeletConf:          true,
		BootstrapKubeletConf: false,
		ClientCertNotAfter:   sampleCertNotAfter,
		ClientCertCN:         "system:node:gpu-a1",
		CertDaysLeft:         364,
		ProxyUpstreams:       []string{"192.0.2.11", "192.0.2.12"},
		KubeletServer:        "https://localhost:6443",
		KubeletVersion:       "v1.29.4",
		ContainerdVersion:    "1.7.16",
		RuncVersion:          "1.1.12",
		Env:                  sampleEnvFacts(),
		GPU:                  sampleGPUFacts(),
		// 样本取"窗口凭据还在"：它是 JoinSpecPresent 的**非零**值，
		// 否则 TestCodecRoundTrip 会以为这个字段本来就不会被带上线。
		JoinSpecPresent: true,
	}
}

func sampleTargetRef() TargetRef {
	// 样本必须是"满字段"的：TestCodecRoundTrip 用它保证新加的字段真的过了线格式。
	// 多控制面是常态（本地代理的 upstream 要靠它），所以样本给两个地址。
	return TargetRef{
		Name:          "cluster-b",
		APIServer:     "192.0.2.21",
		CAFingerprint: sampleCAFingerprintB,
		ControlPlanes: []string{"192.0.2.21:6443", "192.0.2.22:6443"},
	}
}

func sampleJoinSpec() JoinSpec {
	return JoinSpec{
		URL:            "https://192.0.2.21:6443",
		Token:          "abcdef.0123456789abcdef",
		CACertHash:     "sha256:" + strings.Repeat("cd", 32),
		ServerOverride: "localhost:6443",
	}
}

// sampleArgs 返回该动作参数的满字段样本。
func sampleArgs(a Action) any {
	switch a {
	case ActionFacts:
		return FactsArgs{}
	case ActionPrep:
		return PrepArgs{Runtime: &RuntimeConfig{
			ConfigTOML: []byte("version = 2\n[plugins]\n"),
			CertsD:     map[string][]byte{"nvcr.io": []byte("server = \"https://nvcr.io\"\n")},
		}}
	case ActionCutover:
		return CutoverArgs{To: sampleTargetRef(), OldCP: "192.0.2.11", Join: ptr(sampleJoinSpec())}
	case ActionJoin:
		return JoinArgs{Spec: sampleJoinSpec()}
	case ActionVerify:
		return VerifyArgs{Expect: VerifyExpect{CAFingerprint: sampleCAFingerprintB, APIServer: "192.0.2.21"}}
	case ActionReset:
		return ResetArgs{Targets: []string{"cluster-a", "cluster-b"}}
	default:
		return nil
	}
}

// sampleResult 返回该动作结果的满字段样本。
func sampleResult(a Action) any {
	switch a {
	case ActionFacts:
		return sampleFacts()
	case ActionPrep:
		return PrepResult{Applied: []string{"containerd/config.toml"}, Skipped: []string{"certs.d"}, ContainerdRestarted: true}
	case ActionCutover:
		return CutoverResult{OldIdentityRemoved: true, ProxyRepointed: true}
	case ActionJoin:
		return JoinResult{KubeletConfGenerated: true, NodeRegistered: true}
	case ActionVerify:
		return VerifyResult{Checks: []CheckResult{
			{Name: "ca-fingerprint", OK: true, Detail: "node CA = target CA"},
			{Name: "proxy-upstream", OK: false, Detail: "upstream still contains 192.0.2.11"},
		}}
	case ActionReset:
		return ResetResult{Removed: []string{"cluster-a"}, Remaining: []string{"cluster-b"}}
	default:
		return nil
	}
}

func ptr[T any](v T) *T { return &v }

// sampleNode 是一台形态完整的节点引用。
func sampleNode() Node {
	return Node{Name: "gpu-a1", IP: "192.0.2.31", MachineID: "ec2a1b2c3d4e5f60"}
}
