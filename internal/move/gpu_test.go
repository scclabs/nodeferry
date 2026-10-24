package move

import (
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// gpuNode 是一台"装了 GPU、宿主驱动可用"的节点。
func gpuNode() nodefacts.Facts {
	return nodefacts.Facts{
		GPU: nodefacts.GPUFacts{
			Devices:       2,
			PCIDevices:    2,
			NvidiaSMI:     "/usr/bin/nvidia-smi",
			DriverVersion: "550.90.07",
		},
	}
}

func TestGPUFindingsPlainNodeIsSilent(t *testing.T) {
	// 普通节点：不产生任何 GPU 结论（避免日志里出现无意义的 GPU 行）。
	if got := gpuFindings(nodefacts.Facts{}, []string{"nvidia-device-plugin"}); got != nil {
		t.Fatalf("非 GPU 节点不应产生结论: %#v", got)
	}
	// 只有 lspci 认识但没有 /dev/nvidia* 的机器也算 GPU 节点（驱动没装）。
	f := nodefacts.Facts{GPU: nodefacts.GPUFacts{Devices: -1, PCIDevices: 4}}
	if len(gpuFindings(f, nil)) == 0 {
		t.Fatal("lspci 报告了 NVIDIA 设备就应当给出结论")
	}
}

func TestGPUFindingsHealthyGPUNode(t *testing.T) {
	got := gpuFindings(gpuNode(), []string{"nvidia-device-plugin-daemonset"})
	if len(got) == 0 {
		t.Fatal("应给出结论")
	}
	for _, fd := range got {
		if fd.Warn {
			t.Fatalf("健康 GPU 节点不应有风险项: %#v", fd)
		}
	}
	if !hasFinding(got, false, "pre-installed") {
		t.Fatalf("应指出 operator 会判为 pre-installed: %#v", got)
	}
	if !hasFinding(got, false, "nvidia.com/gpu 会在插件重新注册后恢复") {
		t.Fatalf("应指出 GPU 资源会恢复: %#v", got)
	}
}

// TestGPUFindingsMissingNvidiaSMI 是这次 GPU 判据里最关键的一条：
// 宿主没有 nvidia-smi ⇒ 目标集群 operator 的驱动探测会失败 ⇒ 可能 rmmod 重装驱动。
func TestGPUFindingsMissingNvidiaSMI(t *testing.T) {
	f := gpuNode()
	f.GPU.NvidiaSMI = ""
	f.GPU.DriverVersion = ""
	got := gpuFindings(f, []string{"nvidia-device-plugin-daemonset"})
	if !hasFinding(got, true, "宿主上没有 nvidia-smi") {
		t.Fatalf("应就缺少 nvidia-smi 报警: %#v", got)
	}
	if !hasFinding(got, true, "rmmod") {
		t.Fatalf("应说明可能的 rmmod 重装后果: %#v", got)
	}
}

func TestGPUFindingsNoProviderIsWarned(t *testing.T) {
	got := gpuFindings(gpuNode(), nil)
	if !hasFinding(got, true, "静默降级") {
		t.Fatalf("目标集群没有 GPU 供给方时必须警告: %#v", got)
	}
}

func TestGPUFindingsMIGAndContainerDriver(t *testing.T) {
	f := gpuNode()
	f.GPU.MIGInstances = 3
	f.GPU.DriverState = true
	f.GPU.DeviceSockets = []string{"nvidia-gpu.sock"}
	f.GPU.NvidiaDropin = true
	f.GPU.CDIDirs = []string{"/etc/cdi"}
	got := gpuFindings(f, []string{"nvidia-device-plugin-daemonset"})
	if !hasFinding(got, true, "MIG") {
		t.Fatalf("MIG 期望状态需要重做，应警告: %#v", got)
	}
	if !hasFinding(got, true, "tmpfs") {
		t.Fatalf("容器化驱动的重启风险应警告: %#v", got)
	}
	if !hasFinding(got, false, "nvidia-gpu.sock") {
		t.Fatalf("应说明旧 socket 会被清理: %#v", got)
	}
	if !hasFinding(got, false, "99-nvidia.toml") {
		t.Fatalf("应列出宿主上的运行时残留: %#v", got)
	}
}

// TestGPUFindingsNeverBlocks 确认整组 GPU 判据都是"告知"：没有返回值能让调用方阻断。
// （调用方 checkGPUStack 只调用 s.Log.Warn / ok，不碰 fail。）
func TestGPUFindingsNeverBlocks(t *testing.T) {
	f := nodefacts.Facts{GPU: nodefacts.GPUFacts{Devices: 8, PCIDevices: 8}}
	got := gpuFindings(f, nil)
	warns := 0
	for _, fd := range got {
		if fd.Warn {
			warns++
		}
	}
	if warns == 0 {
		t.Fatal("最坏情况下应当有风险项")
	}
	if len(got) == warns {
		t.Fatal("除了风险项，也应有说明项，便于操作者判断")
	}
}

func hasFinding(list []gpuFinding, warn bool, sub string) bool {
	for _, fd := range list {
		if fd.Warn == warn && containsSub([]string{fd.Text}, sub) {
			return true
		}
	}
	return false
}
