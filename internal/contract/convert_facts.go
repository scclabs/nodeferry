package contract

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是节点事实的镜像搬运。facts 是唯一"结果结构体在别处已经有一个 Go 类型"的动作：
// 领域类型是 internal/nodefacts.Facts（采集侧与 --report 都在用），线格式是 wire.Facts。
//
// 时间戳的约定（两端一致，否则每条事实都像变了）：
//   - 零值时间 → nil 字段（不往线上送 1970/公元 1 年这种无意义时刻）；
//   - 解码一律转 UTC：事实是"某一瞬间"，本地时区不参与语义，转成 UTC 才能比较与持久化。

func timestampToWire(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func timestampFromWire(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime().UTC()
}

// factsToWire 是 nodefacts.Facts → wire.Facts。
func factsToWire(f nodefacts.Facts) *wire.Facts {
	return &wire.Facts{
		Host:                 f.Host,
		Hostname:             f.Hostname,
		CollectedAt:          timestampToWire(f.CollectedAt),
		KubeletState:         f.KubeletState,
		DiskFreeMb:           int64(f.DiskFreeMB),
		StagingMb:            int64(f.StagingMB),
		IdentityStores:       f.IdentityStores,
		CaFingerprint:        f.CAFingerprint,
		KubeletConf:          f.KubeletConf,
		BootstrapKubeletConf: f.BootstrapKubeletConf,
		ClientCertNotAfter:   timestampToWire(f.ClientCertNotAfter),
		ClientCertCn:         f.ClientCertCN,
		CertDaysLeft:         int64(f.CertDaysLeft),
		ProxyUpstreams:       f.ProxyUpstreams,
		KubeletServer:        f.KubeletServer,
		KubeletVersion:       f.KubeletVersion,
		ContainerdVersion:    f.ContainerdVersion,
		RuncVersion:          f.RuncVersion,
		Env:                  envFactsToWire(f.Env),
		Gpu:                  gpuFactsToWire(f.GPU),
		JoinSpecPresent:      f.JoinSpecPresent,
	}
}

// factsFromWire 是 wire.Facts → nodefacts.Facts。
func factsFromWire(w *wire.Facts) nodefacts.Facts {
	if w == nil {
		return nodefacts.Facts{}
	}
	return nodefacts.Facts{
		Host:                 w.GetHost(),
		Hostname:             w.GetHostname(),
		CollectedAt:          timestampFromWire(w.GetCollectedAt()),
		KubeletState:         w.GetKubeletState(),
		DiskFreeMB:           int(w.GetDiskFreeMb()),
		StagingMB:            int(w.GetStagingMb()),
		IdentityStores:       w.GetIdentityStores(),
		CAFingerprint:        w.GetCaFingerprint(),
		KubeletConf:          w.GetKubeletConf(),
		BootstrapKubeletConf: w.GetBootstrapKubeletConf(),
		ClientCertNotAfter:   timestampFromWire(w.GetClientCertNotAfter()),
		ClientCertCN:         w.GetClientCertCn(),
		CertDaysLeft:         int(w.GetCertDaysLeft()),
		ProxyUpstreams:       w.GetProxyUpstreams(),
		KubeletServer:        w.GetKubeletServer(),
		KubeletVersion:       w.GetKubeletVersion(),
		ContainerdVersion:    w.GetContainerdVersion(),
		RuncVersion:          w.GetRuncVersion(),
		Env:                  envFactsFromWire(w.GetEnv()),
		GPU:                  gpuFactsFromWire(w.GetGpu()),
		JoinSpecPresent:      w.GetJoinSpecPresent(),
	}
}

func envFactsToWire(e nodefacts.EnvFacts) *wire.EnvFacts {
	return &wire.EnvFacts{
		CgroupVersion:           e.CgroupVersion,
		KernelRelease:           e.KernelRelease,
		SwapOn:                  int64(e.SwapOn),
		NftOk:                   e.NftOK,
		HostResolvable:          e.HostResolvable,
		Sysctl:                  e.Sysctl,
		ContainerdActive:        e.ContainerdActive,
		ContainerdEnabled:       e.ContainerdEnabled,
		ContainerdSystemdCgroup: e.ContainerdSystemdCgroup,
		ContainerdConfigPath:    e.ContainerdConfigPath,
		ContainerdSandbox:       e.ContainerdSandbox,
		ContainerdRunc:          e.ContainerdRunc,
		RuncOk:                  e.RuncOK,
		RegistryMirror:          e.RegistryMirror,
		CniBins:                 e.CNIBins,
		CniConfDir:              e.CNIConfDir,
		ProxyManifest:           e.ProxyManifest,
		ProxyImage:              e.ProxyImage,
		ProxyImageLocal:         e.ProxyImageLocal,
		KubeadmVersion:          e.KubeadmVersion,
		KubeletUnitBin:          e.KubeletUnitBin,
		KubeletEnv:              e.KubeletEnv,
		KubeletConfig:           e.KubeletConfig,
		KubeletClientCaFile:     e.KubeletClientCAFile,
		KubeletCgroupDriver:     e.KubeletCgroupDriver,
		ProtectKernelDefaults:   e.ProtectKernelDefaults,
		ServerTlsBootstrap:      e.ServerTLSBootstrap,
		PkiLayout:               e.PkiLayout,
	}
}

func envFactsFromWire(w *wire.EnvFacts) nodefacts.EnvFacts {
	if w == nil {
		return nodefacts.EnvFacts{}
	}
	return nodefacts.EnvFacts{
		CgroupVersion:           w.GetCgroupVersion(),
		KernelRelease:           w.GetKernelRelease(),
		SwapOn:                  int(w.GetSwapOn()),
		NftOK:                   w.GetNftOk(),
		HostResolvable:          w.GetHostResolvable(),
		Sysctl:                  w.GetSysctl(),
		ContainerdActive:        w.GetContainerdActive(),
		ContainerdEnabled:       w.GetContainerdEnabled(),
		ContainerdSystemdCgroup: w.GetContainerdSystemdCgroup(),
		ContainerdConfigPath:    w.GetContainerdConfigPath(),
		ContainerdSandbox:       w.GetContainerdSandbox(),
		ContainerdRunc:          w.GetContainerdRunc(),
		RuncOK:                  w.GetRuncOk(),
		RegistryMirror:          w.GetRegistryMirror(),
		CNIBins:                 w.GetCniBins(),
		CNIConfDir:              w.GetCniConfDir(),
		ProxyManifest:           w.GetProxyManifest(),
		ProxyImage:              w.GetProxyImage(),
		ProxyImageLocal:         w.GetProxyImageLocal(),
		KubeadmVersion:          w.GetKubeadmVersion(),
		KubeletUnitBin:          w.GetKubeletUnitBin(),
		KubeletEnv:              w.GetKubeletEnv(),
		KubeletConfig:           w.GetKubeletConfig(),
		KubeletClientCAFile:     w.GetKubeletClientCaFile(),
		KubeletCgroupDriver:     w.GetKubeletCgroupDriver(),
		ProtectKernelDefaults:   w.GetProtectKernelDefaults(),
		ServerTLSBootstrap:      w.GetServerTlsBootstrap(),
		PkiLayout:               w.GetPkiLayout(),
	}
}

func gpuFactsToWire(g nodefacts.GPUFacts) *wire.GPUFacts {
	return &wire.GPUFacts{
		Devices:           int64(g.Devices),
		PciDevices:        int64(g.PCIDevices),
		NvidiaSmi:         g.NvidiaSMI,
		DriverVersion:     g.DriverVersion,
		MigInstances:      int64(g.MIGInstances),
		DriverState:       g.DriverState,
		DriverRefcnt:      g.DriverRefcnt,
		DeviceSockets:     g.DeviceSockets,
		NvidiaDropin:      g.NvidiaDropin,
		NvidiaRuntimeToml: g.NvidiaRuntimeTOML,
		CdiDirs:           g.CDIDirs,
	}
}

func gpuFactsFromWire(w *wire.GPUFacts) nodefacts.GPUFacts {
	if w == nil {
		return nodefacts.GPUFacts{}
	}
	return nodefacts.GPUFacts{
		Devices:           int(w.GetDevices()),
		PCIDevices:        int(w.GetPciDevices()),
		NvidiaSMI:         w.GetNvidiaSmi(),
		DriverVersion:     w.GetDriverVersion(),
		MIGInstances:      int(w.GetMigInstances()),
		DriverState:       w.GetDriverState(),
		DriverRefcnt:      w.GetDriverRefcnt(),
		DeviceSockets:     w.GetDeviceSockets(),
		NvidiaDropin:      w.GetNvidiaDropin(),
		NvidiaRuntimeTOML: w.GetNvidiaRuntimeToml(),
		CDIDirs:           w.GetCdiDirs(),
	}
}
