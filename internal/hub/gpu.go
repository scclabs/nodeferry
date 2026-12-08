package hub

import (
	"context"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// gpuWarningsFor 是纯函数：给定节点 GPU 事实与目标集群 GPU 供给方，返回风险告知。
// GPU 是风险告知（requirements §H），不阻断搬运；但必须进报告，不能只留在日志里。
func gpuWarningsFor(f nodefacts.Facts, providerDS []string) []string {
	g := f.GPU
	var out []string
	if g.PCIDevices > 0 && g.Devices == 0 {
		out = append(out, "NVIDIA device present but no /dev/nvidia*: the driver is not installed; the target cluster operator will install it")
	}
	if g.Devices > 0 && strings.TrimSpace(g.NvidiaSMI) == "" {
		out = append(out, "GPU present but no nvidia-smi on the host: the target operator's driver probe may fail and rmmod/reinstall the driver")
	}
	if g.DriverState {
		out = append(out, "driver was installed by a container (/run/nvidia/nvidia-driver.state): /run is tmpfs, the driver is lost on reboot")
	}
	if g.MIGInstances > 0 {
		out = append(out, "MIG instances present: MIG config is cluster-side and must be redone in the target cluster")
	}
	if g.Devices > 0 && len(providerDS) == 0 {
		out = append(out, "target cluster has no GPU provider DaemonSet: nvidia.com/gpu will not return after the move")
	}
	if len(g.DeviceSockets) > 0 || g.NvidiaDropin || g.NvidiaRuntimeTOML || len(g.CDIDirs) > 0 {
		out = append(out, "old device-plugin socket or runtime residue on the node: the new kubelet will clear the socket and re-register, but MIG/time-slicing expectations are cluster-side")
	}
	return out
}

// cachedGPUWarnings 是生产路径：读目标集群的 GPU 供给方 DaemonSet，再与节点 GPU 事实合成警告。
// 非 GPU 节点直接返回空（普通节点上 GPU 字段全为零，属正常）。
func (s *Server) cachedGPUWarnings(ctx context.Context, clusterName string, facts nodefacts.Facts) []string {
	if facts.GPU.PCIDevices == 0 && facts.GPU.Devices == 0 {
		return nil
	}
	cli, err := s.clusters.client(s.cfg, clusterName)
	if err != nil {
		return []string{"cannot read target cluster GPU provider: " + err.Error()}
	}
	ds, err := cli.GPUProviderDaemonSets(ctx)
	if err != nil {
		return []string{"cannot read target cluster GPU provider: " + err.Error()}
	}
	return gpuWarningsFor(facts, ds)
}
