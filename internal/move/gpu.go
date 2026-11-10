package move

import (
	"context"
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// checkGPUStack 探测节点与目标集群的 GPU 栈，**只警告、不阻断**。
//
// 决策见 docs/requirements.md §H：GPU 栈属于"探测 + 判定 + 警告"，
// 因为真正决定后果的是目标集群那一侧的配置（是否重装驱动、有没有 device plugin），
// 而不是这台机器本身——拦住平移并不能解决那些问题，只会把可用路径堵死。
func checkGPUStack(ctx context.Context, s *Session, f nodefacts.Facts, ok func(string, ...any)) {
	providers, err := s.toClient.GPUProviderDaemonSets(ctx)
	if err != nil {
		// 读不到目标集群的 GPU 供给方不影响平移机制本身，只少一条判断依据。
		s.Log.Warn("读不到目标集群的 GPU 相关 DaemonSet", "err", err)
	}
	// 两条证据并列（设计意图见 docs/research/nodeferry-gpu-node-migration-nvidia-stack.md §10 第 2 条）：
	// ① 有没有 GPU 相关 DaemonSet（含 gpu-operator 命名空间）；
	// ② 有没有节点已经在 allocatable 里卖 nvidia.com/gpu——这一条比名单更硬，
	//    说明确实有 device plugin 注册成功过，能兜底“供给方不叫这些名字”的情况。
	capacity, err := s.toClient.GPUCapacityNodes(ctx)
	if err != nil {
		s.Log.Warn("读不到目标集群节点的 GPU 可分配量", "err", err)
	}
	// 供给方清单也可能不短（chart 就是几个 DaemonSet，再叠加容量节点），与 Pod 清单同一个规矩：
	// 结论里给预览，全量落到 debug（见 listPreview / logFullList）。
	suppliers := append(providers, capacity...)
	findings := gpuFindings(f, suppliers)
	if len(findings) == 0 {
		ok("未发现 GPU 设备，跳过 GPU 栈检查")
		return
	}
	for _, fd := range findings {
		if fd.Warn {
			s.Log.Warn("GPU 风险: " + fd.Text)
			continue
		}
		ok("GPU 栈: " + fd.Text)
	}
	s.logFullList("目标集群的 GPU 供给方", suppliers)
}

// gpuFinding 是一条 GPU 相关结论：Warn 为真表示需要警惕，否则只是说明。
type gpuFinding struct {
	Warn bool
	Text string
}

// gpuFindings 把 GPU 事实与目标集群的 GPU 供给方变成结论。纯函数，便于单测。
func gpuFindings(f nodefacts.Facts, providers []string) []gpuFinding {
	g := f.GPU
	// 普通节点：什么都不说（GPU 相关判据全部跳过）。
	if g.Devices <= 0 && g.PCIDevices <= 0 {
		return nil
	}
	var out []gpuFinding
	add := func(warn bool, format string, args ...any) {
		out = append(out, gpuFinding{Warn: warn, Text: fmt.Sprintf(format, args...)})
	}

	add(false, "发现 %d 个 NVIDIA 设备（lspci 报告 %d 个）", g.Devices, g.PCIDevices)

	// 这一条是整套 GPU 判据里最有价值的一条：目标集群的 GPU Operator 会在宿主上
	// 跑 `chroot /host nvidia-smi`，成功就判 pre-installed 不动驱动，失败则会
	// cordon/drain 之后 rmmod 并重装驱动。
	switch {
	case g.NvidiaSMI == "":
		add(true, "宿主上没有 nvidia-smi：目标集群若装了 GPU Operator，驱动探测会失败，节点加入后可能被 rmmod 并重装驱动")
	case g.DriverVersion == "":
		add(true, "nvidia-smi 在 %s 但读不到驱动版本：请确认驱动是否可用", g.NvidiaSMI)
	default:
		add(false, "宿主 nvidia-smi 在 %s（驱动 %s）：目标集群若装了 GPU Operator，会判为 pre-installed，不动宿主驱动",
			g.NvidiaSMI, g.DriverVersion)
	}
	if g.DriverState {
		add(true, "存在 /run/nvidia/nvidia-driver.state（驱动由容器安装）：/run 是 tmpfs，节点重启后容器化驱动会消失")
	}

	// 目标集群没有供给方 = 平移后 GPU 资源静默消失，这是"看起来成功、实际降级"的典型。
	if len(providers) == 0 {
		add(true, "目标集群没有 GPU 供给方（没有任何 GPU 相关 DaemonSet，也没有节点在 allocatable 里卖 nvidia.com/gpu）：平移后 nvidia.com/gpu 不会恢复，节点会静默降级为无 GPU")
	} else {
		add(false, "目标集群的 GPU 供给方：%s（nvidia.com/gpu 会在插件重新注册后恢复）", listPreview(providers))
	}

	if g.MIGInstances > 0 {
		add(true, "GPU 上仍有 %d 个 MIG 实例：MIG 与 time-slicing 的期望状态在集群侧，必须在目标集群重做，否则资源量会回落",
			g.MIGInstances)
	}
	if len(g.DeviceSockets) > 0 {
		add(false, "旧 device plugin socket（%s）会由新 kubelet 清理并重新注册", strings.Join(g.DeviceSockets, ", "))
	}
	var residue []string
	if g.NvidiaDropin {
		residue = append(residue, "/etc/containerd/conf.d/99-nvidia.toml")
	}
	if g.NvidiaRuntimeTOML {
		residue = append(residue, "/etc/nvidia-container-runtime/config.toml")
	}
	residue = append(residue, g.CDIDirs...)
	if len(residue) > 0 {
		add(false, "宿主上的 GPU 运行时残留：%s（新集群的 toolkit 会按自己的配置重写）", strings.Join(residue, ", "))
	}
	return out
}
