package actions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/gate"
	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// 本文件实现动作契约 §2.3 的 cutover：**打开不可逆窗口**。
//
// 窗口一开，节点两边都不属于（limbo），只能向前走完；失败不回滚、要回退只能反向再 move 一次。
// 因此这里的每一处顺序都不是风格问题：
//
//	① 本地门禁（gate.Fails）——环境形态不对就一个文件都不许改；
//	② 方向性幂等判据——按**当下事实**决定"还剩什么要做"，而不是看"有没有做过"；
//	③ 运行时清场（hygiene）——停 kubelet、清上一个集群留下的运行时残留；
//	④ 清除旧身份（purge）——这一步之后节点再也回不到源集群；
//	⑤ 代理改指目标——join 走 localhost:6443，代理不改就会 join 回源集群；
//	⑥ 写入本地 join 凭据（契约 §3）——窗口内的一切必须在窗口内已在本机。
//
// 判据归属（契约 §1 / §5）：agent 自己算一次门禁与方向，用的是与 hub 同一份纯函数
// （internal/gate）。归属性判定（"这台机器该不该搬"）**不属于本动作**，那是 hub 的
// 集群级决策，agent 只回答"节点上还剩什么要做"。

// cutover 动作用到的节点内绝对路径。
//
// 这些是**节点内路径**（未套根前缀）：nodeio 的每个方法自己会套 Root，只有需要宿主机路径
// 时（os.Stat / os.ReadFile 做备份）才再调一次 deps.Node.Path——套两次会写到 <root><root>/…。
//
// 与 nodefacts 里那份私有常量同源（那边只为采集服务，不导出）：改路径时两处必须一起改，
// 否则会出现"采集看到的身份还在、purge 删的却是另一个路径"这种最危险的漂移。
const (
	cutoverNginxConfPath     = "/etc/nginx/nginx.conf"
	cutoverProxyManifestPath = "/etc/kubernetes/manifests/nginx-proxy.yml"
	cutoverKubeConfDir       = "/etc/kubernetes"
	cutoverCertDir           = "/etc/kubernetes/ssl"
	cutoverKubeletConfPath   = "/etc/kubernetes/kubelet.conf"
	cutoverBootstrapConfPath = "/etc/kubernetes/bootstrap-kubelet.conf"
	cutoverCACertPath        = "/etc/kubernetes/ssl/ca.crt"
	cutoverCAKeyPath         = "/etc/kubernetes/ssl/ca.key"
	cutoverKubeletDir        = "/var/lib/kubelet"
	cutoverKubeletPkiDir     = "/var/lib/kubelet/pki"
	cutoverCNIConfDir        = "/etc/cni/net.d"
	cutoverVarLibCNIDir      = "/var/lib/cni"
	cutoverCiliumRunDir      = "/var/run/cilium"
	cutoverBpfGlobalsDir     = "/sys/fs/bpf/tc/globals"
	cutoverBpfCiliumDir      = "/sys/fs/bpf/cilium"
	cutoverPluginRegistryDir = "/var/lib/kubelet/plugins_registry"
	cutoverPluginsDir        = "/var/lib/kubelet/plugins"
	// cutoverKubeletConfigPath 是 kubespray 渲染的 kubelet 配置：purge **必须保留**它
	// （它是"这台机器是不是 kubespray 形态"的判据，也是 join 后 kubelet 起不起来的判据）。
	cutoverKubeletConfigPath = "/etc/kubernetes/kubelet-config.yaml"
	// cutoverKubeletEnvPath 同理必须保留：节点名与 node-ip 的来源。
	cutoverKubeletEnvPath = "/etc/kubernetes/kubelet.env"

	// cutoverCRIEndpoint 是 crictl 的固定 endpoint（旧脚本里的 CRI_SOCKET）。
	// 写死而不是探测：本仓库不支持 cri-dockerd，探测出一个别的 socket 只会让清理打偏。
	cutoverCRIEndpoint = "unix:///run/containerd/containerd.sock"

	// cutoverAPIServerPort 是本地代理转发的 apiserver 端口。模板里 kubelet 走
	// 127.0.0.1:6443，upstream 必须同端口。
	cutoverAPIServerPort = 6443
)

// cutoverProgress 记录"已经走到哪一步"，只用于失败信息。
//
// 契约要求失败必须说清"停在哪一步、节点现在处于什么状态"：窗口内的失败不可回滚，
// 运维只能拿着这句话决定是继续向前还是反向再 move 一次。
type cutoverProgress struct {
	kubeletStopped  bool
	hygieneDone     bool
	identityRemoved bool
	proxyRepointed  bool
	joinSpecWritten bool
}

func (p cutoverProgress) String() string {
	yn := func(b bool, yes, no string) string {
		if b {
			return yes
		}
		return no
	}
	return fmt.Sprintf("kubelet %s, runtime cleanup %s, old identity %s, proxy %s, local join credentials %s",
		yn(p.kubeletStopped, "stopped", "not confirmed stopped"),
		yn(p.hygieneDone, "done", "not done"),
		yn(p.identityRemoved, "removed", "not removed"),
		yn(p.proxyRepointed, "repointed to target", "not repointed"),
		yn(p.joinSpecWritten, "written", "not written"))
}

// cutoverFail 组装失败信息：停在哪一步 + 节点现状 + "不回滚"这句必须写出来，
// 否则运维会以为重跑等于回滚（重跑只是继续向前）。
func cutoverFail(step string, p cutoverProgress, err error) error {
	return fmt.Errorf("cutover stopped at \"%s\": %w\nnode state: %s\n(a failure does not roll back; the scene and backups are kept; to revert, move in reverse once more)",
		step, err, p)
}

// Cutover 打开不可逆窗口（动作契约 §2.3）。
//
// 结果字段是**收尾时的实际状态**（幂等语义）：`OldIdentityRemoved` / `ProxyRepointed` 报的是
// "复核时节点处于什么状态"，不是"本次我做了没做"。所以重试得到同样的结论，hub 不必区分
// "首次完成"与"重发后确认"。
//
// 关键取舍：
//   - 门禁用 args.OldCP 当 srcAPIHost。窗口内能拿到的"来源"信息只有它（注册表在 hub 手里，
//     agent 不能调 hub/集群 API）；而 gate 对 srcAPIHost 只用一次、且只是 notes 级的
//     "上游不含当前控制面"提示，不构成硬失败，因此这个近似是安全的。
//   - 归属判定（这台机器该不该搬）属于 hub 而不是 agent（契约 §1）；agent 只做"动手前的
//     本地复核"与"还剩什么要做"。
//   - upstream 取自 TargetRef：ControlPlanes（全部控制面）非空就用它，为空才回落到单个
//     APIServer。**渲染前必须排序**：同一批节点拿到同一份清单、写出同一份字节，checksum
//     才不会因为 hub 下发顺序不同而在节点之间分叉。上游是列表而不是单个地址，是因为只写
//     一个控制面会把节点的 API 入口变成单点——而这发生在不可逆窗口里。
//   - ControlPlanes 是"host:port"，APIServer 可能是"https://host:port"：两者都走
//     gate.HostOf 只取主机部分，不需要在这里自己拆 URL。
//   - facts.Env.ProxyImage 为空即报错：清单里的镜像字段是部署时注入的，空值意味着这台节点
//     本不该有代理；硬写一个空镜像的静态 Pod 会让 kubelet 起不来（正好落在窗口里）。
//   - args.Join == nil 是**退化路径**（正常路径必须携带，契约 §3）：不报错，但窗口内就没有
//     本地凭据，后续 join 只能等 hub 再下发一次。
//
// 失败不回滚、不删备份与凭据：窗口内删掉现场只会让排障与反向 move 都失去依据。
func Cutover(ctx context.Context, d Deps, args contract.CutoverArgs) (contract.CutoverResult, error) {
	var p cutoverProgress

	// —— 1. 本地门禁：动手之前。
	if strings.TrimSpace(d.ToolsDir) == "" {
		// 备份与 join 凭据都要落在 ToolsDir 下；空的 ToolsDir 会让它们落到进程的当前目录，
		// 窗口一开就又丢一份"窗口内必须在本机"的东西。
		return contract.CutoverResult{}, fmt.Errorf("cutover refused: ToolsDir is empty, cannot determine where backups and join credentials go (no files changed)")
	}
	facts, err := nodefacts.CollectFacts(ctx, d.Node.Env, nodefacts.Options{Host: d.Host, ToolsDir: d.ToolsDir})
	if err != nil {
		return contract.CutoverResult{}, fmt.Errorf("cutover local gate failed to collect node facts (no files changed): %w", err)
	}
	if fails := gate.Fails(facts, args.OldCP, ""); len(fails) > 0 {
		// gate.Fails 只收硬失败（形态偏离的 notes 被丢弃），返回空切片即放行。
		// 注意：这里刻意用返回结论的 Fails，而不是 CLI 那份逐行打印的 Check——
		// 动作只需要一个"能不能动手"，不该把报告逻辑搬进节点。
		return contract.CutoverResult{}, fmt.Errorf("cutover local gate did not pass (no files changed, %d item(s)):\n  - %s",
			len(fails), strings.Join(fails, "\n  - "))
	}

	// —— 2. 方向性幂等：按当下事实决定还剩什么要做（契约 §2.3 的表）。
	targetUpstreams, err := cutoverTargetUpstreams(args.To)
	if err != nil {
		return contract.CutoverResult{}, fmt.Errorf("invalid cutover arguments (no files changed): %w", err)
	}
	needIdentityRemoval := cutoverOldIdentityPresent(facts)
	needProxyRepoint := !cutoverProxyPointsAt(facts, targetUpstreams)

	if !needIdentityRemoval && !needProxyRepoint {
		// 已完成：直接返回成功，不重复动作。唯一例外是本地凭据——上一次可能恰恰死在写凭据这一步
		// （见 cutoverEnsureJoinSpec 的注释），补齐它不改变节点状态、也不会让重试失去幂等性。
		if args.Join != nil {
			if err := cutoverEnsureJoinSpec(d, *args.Join); err != nil {
				return contract.CutoverResult{}, cutoverFail("fill in local join credentials", p, err)
			}
			p.joinSpecWritten = true
		}
		return contract.CutoverResult{OldIdentityRemoved: true, ProxyRepointed: true}, nil
	}

	// 渲染所需的一切都在**动手之前**备齐：任何"动手后才发现缺参数"的失败都会把节点留在 limbo。
	var nginxConf, podManifest []byte
	if needProxyRepoint {
		image := strings.TrimSpace(facts.Env.ProxyImage)
		if image == "" {
			return contract.CutoverResult{}, fmt.Errorf(
				"cutover refused (no files changed): the node has no proxy image (could not read the image from %s). "+
					"this field is injected at deploy time, and an empty value means this node should not have a local proxy at all; "+
					"writing a static Pod with an empty image would stop kubelet from starting, and that falls right inside the irreversible window",
				cutoverProxyManifestPath)
		}
		nginxConf = cutoverRenderNginxConf(targetUpstreams)
		sum := sha256.Sum256(nginxConf)
		// checksum 必须取自**真正写下去的那份字节**，否则 kubelet 不会因配置变化重启静态 Pod。
		podManifest = cutoverRenderNginxPod(image, hex.EncodeToString(sum[:]))
	}

	// —— 3. 运行时清场（hygiene）+ 4. 清除旧身份（purge）。
	// 旧身份已不在时两步一起跳过：契约 §2.3 的"无旧身份、代理仍指旧集群 → 只补做代理改指"。
	// 跳过不是错误——"旧身份不存在"正是本动作的正常出口。
	if needIdentityRemoval {
		hygiene, err := cutoverHygiene(ctx, d)
		p.kubeletStopped = hygiene.StoppedKubelet
		if err != nil {
			return contract.CutoverResult{}, cutoverFail("runtime cleanup (hygiene)", p, err)
		}
		p.hygieneDone = true
		p.kubeletStopped = true

		if err := cutoverPurgeIdentity(ctx, d); err != nil {
			return contract.CutoverResult{}, cutoverFail("purge old identity", p, err)
		}
		p.identityRemoved = true
	}

	// —— 5. 代理改指目标：先备份现网文件，再写渲染结果。
	if needProxyRepoint {
		backupDir, err := cutoverBackupProxy(d)
		if err != nil {
			return contract.CutoverResult{}, cutoverFail("back up the existing proxy config", p, err)
		}
		if err := d.Node.WriteFile(cutoverNginxConfPath, nginxConf, 0o644); err != nil {
			return contract.CutoverResult{}, cutoverFail(
				"write proxy upstream ("+cutoverNginxConfPath+"; scene backed up to "+cutoverBackupText(backupDir)+")", p, err)
		}
		if err := d.Node.WriteFile(cutoverProxyManifestPath, podManifest, 0o644); err != nil {
			// nginx.conf 已经改了而清单没写：这份清单里的 checksum 还是旧的，kubelet 不会因它
			// 重启静态 Pod；但文件不一致这件事必须写进错误里，不能只说"写清单失败"。
			return contract.CutoverResult{}, cutoverFail(
				"write proxy static Pod manifest ("+cutoverProxyManifestPath+"; nginx.conf already repointed to target; scene backed up to "+cutoverBackupText(backupDir)+")", p, err)
		}
		p.proxyRepointed = true
	}

	// —— 6. 写入本地 join 凭据（契约 §3）。
	// 放在窗口步骤之后是按动作顺序，但"已完成"的重试路径也会补写（见上），因此不会出现
	// "purge 成功、凭据写失败、重试直接短路 → 节点永远没有凭据"这种死结。
	if args.Join != nil {
		if err := cutoverEnsureJoinSpec(d, *args.Join); err != nil {
			return contract.CutoverResult{}, cutoverFail("write local join credentials", p, err)
		}
		p.joinSpecWritten = true
	}

	// —— 7. 收尾复核：结果字段报的是**实际状态**，所以重新采一次事实、用与下一轮重试
	// 完全相同的纯函数判一遍。这样"重试得到同样结论"是构造上成立的，而不是靠人记。
	final, err := nodefacts.CollectFacts(ctx, d.Node.Env, nodefacts.Options{Host: d.Host, ToolsDir: d.ToolsDir})
	if err != nil {
		return contract.CutoverResult{}, cutoverFail("final check (re-collect node facts)", p,
			fmt.Errorf("node changes may have completed, but fact collection failed and no trustworthy result can be given: %w", err))
	}
	return contract.CutoverResult{
		OldIdentityRemoved: !cutoverOldIdentityPresent(final),
		ProxyRepointed:     cutoverProxyPointsAt(final, targetUpstreams),
	}, nil
}

// cutoverOldIdentityPresent 判"旧集群身份是否还在节点上"（方向性幂等的第一半）。
//
// 三个信号任一命中就算还在：kubelet.conf（kubeadm join 真正写完身份的标志）、
// ca.crt（节点实际信任的集群 CA）、kubelet 正在跑。
//
// 为什么把 bootstrap-kubelet.conf 也算进来（契约的表格里没写它）：它是**引导残留**，
// purge 会删它；不把它算作"身份还在"，就会出现"跳过 purge，却把引导残留永久留在节点上"。
// 它对 join 的影响比 kubelet.conf 小，但一样是上一个集群的东西。
//
// 注意判据方向：**"旧身份不存在"绝不是错误**，而是本动作的正常出口（契约 §2.3）。
func cutoverOldIdentityPresent(f nodefacts.Facts) bool {
	return f.KubeletConf || f.CAFingerprint != "" || f.BootstrapKubeletConf || f.KubeletState == "active"
}

// cutoverTargetUpstreams 给出代理应该指向的控制面主机列表（方向性幂等与渲染共用同一份判据）。
//
// 优先用 TargetRef.ControlPlanes（目标集群全部控制面，形如 host:port）；它为空时才回落到
// 单个 APIServer——那是**退化情形**（hub 没给全量控制面，或旧调用方只会填 APIServer），
// 节点仍然能走完窗口，只是 API 入口变成单点。
//
// 两种形态都交给 gate.HostOf 只取主机部分（它会去 scheme/路径/端口/brackets），
// 因此 "https://192.0.2.21:6443" 与 "192.0.2.21:6443" 得到同一个值。
func cutoverTargetUpstreams(to contract.TargetRef) ([]string, error) {
	if len(to.ControlPlanes) > 0 {
		hosts := make([]string, 0, len(to.ControlPlanes))
		for _, cp := range to.ControlPlanes {
			host := gate.HostOf(cp)
			if host == "" {
				return nil, fmt.Errorf("%q in the target ControlPlanes cannot be resolved to a host", cp)
			}
			hosts = append(hosts, host)
		}
		return hosts, nil
	}
	host := gate.HostOf(to.APIServer)
	if host == "" {
		return nil, fmt.Errorf("target APIServer %q cannot be resolved to a host (ControlPlanes is also empty)", to.APIServer)
	}
	return []string{host}, nil
}

// cutoverProxyPointsAt 判"本地代理是否已经指向目标控制面"（方向性幂等的第二半）。
//
// 判据是**集合相等**：upstream 恰好就是目标控制面列表。多一个别的地址就说明代理还能连到
// 别的控制面，必须重渲染；少一个则说明 proxy 是单点（可能上一次是 fallback 渲染的），
// 也必须重渲染。比较前两边都排序去重（facts.ProxyUpstreams 本身已排序去重，这里再做一次
// 是为了让判据独立于"渲染时排过序"这个前提）。
//
// 代理指向旧集群时这里返回 false，而不是报错——那正是契约 §2.3 的"半途"状态。
func cutoverProxyPointsAt(f nodefacts.Facts, wantUpstreams []string) bool {
	want := cutoverSortedUnique(wantUpstreams)
	if len(want) == 0 {
		return false
	}
	got := cutoverSortedUnique(f.ProxyUpstreams)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// cutoverSortedUnique 排序 + 去重（返回新切片，不动入参）。
//
// 为什么要排序：同一批节点拿到的是同一份控制面清单，只是**下发顺序未必一致**；不排序就会
// 渲染出内容相同、字节不同的 nginx.conf，进而算出不同的 checksum——同一批次里本该一致的东西
// 出现分叉，其后每一步对账（备份、验收、重试）都多一层噪声。
func cutoverSortedUnique(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := append([]string(nil), in...)
	sort.Strings(cp)
	out := cp[:1]
	for _, s := range cp[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

// cutoverStopKubelet 停 kubelet；已经是停着的就什么都不做（幂等、能少动就少动）。
//
// 返回"本次是否真的执行了 stop"。为什么必须确认真停了（而不是"发过 stop 命令"）：
// kubelet 还在跑时清掉的旧身份会被它自己重新注册回来，hub 侧的删除也会被它重建。
func cutoverStopKubelet(ctx context.Context, d Deps) (bool, error) {
	if strings.TrimSpace(d.Node.Output(ctx, "systemctl", "is-active", "kubelet")) != "active" {
		return false, nil
	}
	if _, err := d.Node.RunOK(ctx, "systemctl", "stop", "kubelet"); err != nil {
		return false, fmt.Errorf("kubelet is active but cannot be stopped (all later cleanup would be wasted, and the source record deleted by the hub would be re-registered by it): %w", err)
	}
	return true, nil
}

// cutoverHygieneReport 记录运行时清场"做了什么、跳过了什么"。
//
// Skipped 是**非致命**的缺口：工具没装、或某条清理命令失败。这里刻意不把它升级成动作失败——
// 清场是"尽量少留旧集群残留"，它不构成窗口的成败判据（成败判据是 kubelet 已停 + 旧身份已删 +
// 代理已改指）。但缺口必须可查，否则"清理过了"就是一句无法核对的话。
type cutoverHygieneReport struct {
	StoppedKubelet      bool
	RemovedContainers   int
	RemovedPodSandboxes int
	RemovedNftTables    int
	RemovedLinks        int
	Skipped             []string
}

// cutoverHygiene 清理上一个集群在宿主机上的运行时残留（组件与镜像全部保留）。
//
// 每步都幂等：kubelet active 才停；crictl 有 id 才 rm/rmp；目录按条目删（目录本身留着，
// 否则下一轮门禁的"CNI 配置目录存在"会从通过变成失败）；网卡与 nft 表按当下输出挑。
func cutoverHygiene(ctx context.Context, d Deps) (cutoverHygieneReport, error) {
	var rep cutoverHygieneReport
	skipped := func(format string, args ...any) {
		rep.Skipped = append(rep.Skipped, fmt.Sprintf(format, args...))
	}

	stopped, err := cutoverStopKubelet(ctx, d)
	if err != nil {
		return rep, err
	}
	rep.StoppedKubelet = stopped

	// crictl：固定 endpoint，且只在真的有容器/Pod 时才动手。
	if !d.Node.HasCommand("crictl") {
		skipped("crictl is not installed: skipping old container and Pod sandbox cleanup (left for kubelet to reclaim when the new cluster comes up)")
	} else {
		if ids := strings.Fields(d.Node.Output(ctx, "crictl", cutoverCRIArgs("ps", "-aq")...)); len(ids) > 0 {
			args := append(cutoverCRIArgs("rm", "-f"), ids...)
			if _, err := d.Node.RunOK(ctx, "crictl", args...); err != nil {
				skipped("crictl rm -f failed (%d old container(s)): %v", len(ids), err)
			} else {
				rep.RemovedContainers = len(ids)
			}
		}
		if ids := strings.Fields(d.Node.Output(ctx, "crictl", cutoverCRIArgs("pods", "-q")...)); len(ids) > 0 {
			args := append(cutoverCRIArgs("rmp", "-f"), ids...)
			if _, err := d.Node.RunOK(ctx, "crictl", args...); err != nil {
				skipped("crictl rmp -f failed (%d old Pod sandbox(es)): %v", len(ids), err)
			} else {
				rep.RemovedPodSandboxes = len(ids)
			}
		}
	}

	// CNI / Cilium 的宿主机残留。按目录条目删，保留目录自身。
	for _, dir := range []string{cutoverCNIConfDir, cutoverVarLibCNIDir, cutoverBpfGlobalsDir, cutoverBpfCiliumDir} {
		if err := cutoverRemoveChildren(d, dir); err != nil {
			skipped("failed to empty %s: %v", dir, err)
		}
	}
	// /var/run/cilium 整个目录（含子目录）都清。
	if err := d.Node.RemoveAll(cutoverCiliumRunDir); err != nil {
		skipped("failed to recursively delete %s: %v", cutoverCiliumRunDir, err)
	}

	// cilium 与 lxc* 网卡：从 `ip -o link` 的当下输出里挑，逐个删。
	if !d.Node.HasCommand("ip") {
		skipped("ip is not installed: skipping cilium/lxc interface cleanup")
	} else {
		for _, name := range cutoverParseCiliumLinks(d.Node.Output(ctx, "ip", "-o", "link")) {
			if _, err := d.Node.RunOK(ctx, "ip", "link", "del", name); err != nil {
				skipped("failed to delete interface %s: %v", name, err)
			} else {
				rep.RemovedLinks++
			}
		}
	}

	// 旧集群的 nft 表（kube-proxy / cilium）：表名里带这两个词的都是上一个集群留下的。
	if !d.Node.HasCommand("nft") {
		skipped("nft is not installed: skipping old-cluster nft table cleanup (old tables will be overwritten when the new cluster rebuilds them)")
	} else {
		for _, t := range cutoverParseNftTables(d.Node.Output(ctx, "nft", "list", "tables")) {
			if !cutoverIsOldClusterTable(t.name) {
				continue
			}
			if _, err := d.Node.RunOK(ctx, "nft", "delete", "table", t.family, t.name); err != nil {
				skipped("failed to delete nft table %s %s: %v", t.family, t.name, err)
			} else {
				rep.RemovedNftTables++
			}
		}
	}

	// kubelet 插件注册残留：死 socket 会让新 kubelet 反复 dial 失败并按 1m/2m 退避重试。
	if err := cutoverRemoveSockets(d, cutoverPluginRegistryDir); err != nil {
		skipped("failed to clean .sock files under %s: %v", cutoverPluginRegistryDir, err)
	}
	for _, name := range d.Node.ListDir(cutoverPluginsDir) {
		if name == "kubernetes.io" {
			// kubelet 自己的目录（含 CSI 卷挂载记账），一律保留。
			continue
		}
		if err := d.Node.RemoveAll(filepath.Join(cutoverPluginsDir, name)); err != nil {
			skipped("failed to delete old driver directory %s: %v", filepath.Join(cutoverPluginsDir, name), err)
		}
	}
	return rep, nil
}

// cutoverPurgeIdentity 清除旧集群身份（不可逆）。
//
// 只删"旧身份"这一组文件，**明确列出**而不是 `rm -rf /etc/kubernetes/*.conf`：后者的失控面
// 太大，而这里必须逐字保证保留 kubespray 侧的
// kubelet.env / kubelet-config.yaml / manifests/nginx-proxy.yml / nginx.conf
// （以及 containerd 配置）——它们决定节点还能不能加入目标集群。
func cutoverPurgeIdentity(ctx context.Context, d Deps) error {
	if _, err := cutoverStopKubelet(ctx, d); err != nil {
		return err
	}

	// 删除顺序即判据语义（见 cutoverOldIdentityPresent）：kubelet.conf、/etc/kubernetes/bootstrap-kubelet.conf、
	// ssl/ca.crt 三个判据文件**最后**删。任一步中途失败时它们仍在，重跑会判定"旧身份还在"并续跑 purge；
	// 只有全部删完，判据才消失。反过来先删判据就会在中途失败后被误判为"已完成"（残留永久留在节点上）。
	// nodeio.Remove 对"本来就不在"是成功的：purge 必须幂等。
	remove := func(paths ...string) error {
		for _, f := range paths {
			if err := d.Node.Remove(f); err != nil {
				return fmt.Errorf("delete old identity file %s: %w", f, err)
			}
		}
		return nil
	}
	if err := remove(
		cutoverCAKeyPath,
		filepath.Join(cutoverKubeletDir, "config.yaml"),
		filepath.Join(cutoverKubeletDir, "kubeadm-flags.env"),
		filepath.Join(cutoverKubeletDir, "bootstrap-kubelet.conf"),
	); err != nil {
		return err
	}

	// 备份/临时残留（kubeadm、kubespray，以及 join 改写 server 时写的 .bak-*）：按通配逐个删，不用 shell 展开。
	for _, g := range []struct{ dir, pattern string }{
		{cutoverKubeConfDir, "kubelet.conf-*"},
		{cutoverKubeConfDir, "kubelet.conf.bak-*"},
		{cutoverKubeConfDir, "kubelet.conf.*~"},
		{cutoverKubeConfDir, "kubeadm-client.conf*"},
		{cutoverCertDir, "ca.crt-*"},
		{cutoverCertDir, "ca.crt.*~"},
	} {
		for _, name := range d.Node.Glob(filepath.Join(g.dir, g.pattern)) {
			if err := d.Node.Remove(filepath.Join(g.dir, name)); err != nil {
				return fmt.Errorf("delete old identity leftover %s: %w", filepath.Join(g.dir, name), err)
			}
		}
	}

	// kubelet 的客户端证书与 kubeconfig：join 会重新签发。
	// 只删目录内的条目、保留 /var/lib/kubelet/pki 自身（kubelet 期望它存在）。
	if err := cutoverRemoveChildren(d, cutoverKubeletPkiDir); err != nil {
		return fmt.Errorf("empty %s: %w", cutoverKubeletPkiDir, err)
	}

	// 判据文件最后删（上方注释）。
	return remove(cutoverKubeletConfPath, cutoverBootstrapConfPath, cutoverCACertPath)
}

// cutoverBackupText 把备份目录写进失败信息：窗口内出问题时，"现场备份在哪"与"停在哪一步"
// 同等重要。没有可备份的文件时也要说清楚，否则读到的只是一句空路径。
func cutoverBackupText(dir string) string {
	if dir == "" {
		return "(neither proxy file existed, no backup needed)"
	}
	return dir
}

// cutoverBackupProxy 把现有代理配置备份到 <ToolsDir>/backup/proxy-<unix 秒>/。
//
// 返回备份目录；两个文件都不存在时返回空串（没什么可备份，也不建空目录）。
// 备份是**副本**：不删、不改原件，失败信息里也不删备份——窗口内的现场是排障与反向 move 的唯一依据。
func cutoverBackupProxy(d Deps) (string, error) {
	var existing []string
	for _, p := range []string{cutoverNginxConfPath, cutoverProxyManifestPath} {
		if _, err := os.Stat(d.Node.Path(p)); err == nil {
			existing = append(existing, p)
		}
	}
	if len(existing) == 0 {
		return "", nil
	}
	dir := filepath.Join(d.ToolsDir, "backup", fmt.Sprintf("proxy-%d", time.Now().Unix()))
	for _, p := range existing {
		data, err := os.ReadFile(d.Node.Path(p))
		if err != nil {
			return "", fmt.Errorf("read %s before backup: %w", p, err)
		}
		mode := os.FileMode(0o644)
		if st, err := os.Stat(d.Node.Path(p)); err == nil {
			mode = st.Mode().Perm()
		}
		dst := filepath.Join(dir, filepath.Base(p))
		if err := d.Node.WriteFile(dst, data, mode); err != nil {
			return "", fmt.Errorf("back up %s to %s: %w", p, dst, err)
		}
	}
	return dir, nil
}

// cutoverEnsureJoinSpec 确保本地 join 凭据就是这一次下发的那份（契约 §3）。
//
// 内容一致就不重写：重试时不该为了"确认一下"去动窗口内的凭据文件（也就不会刷新 mtime、
// 不会在写一半时把上一份好凭据弄坏）。不一致或缺失才写——这正是"上一次死在写凭据那一步"
// 的补救路径。
func cutoverEnsureJoinSpec(d Deps, spec contract.JoinSpec) error {
	got, ok, err := readJoinSpec(d)
	if err != nil {
		// 已损坏的凭据必须被覆盖，而不是把错误抛出去：窗口内正确的做法是重写。
		ok = false
	}
	if ok && got == spec {
		return nil
	}
	return writeJoinSpec(d, spec)
}

// cutoverRemoveChildren 删除目录下的每个条目（目录自身保留）。
//
// 目录不存在就是无事可做（ListDir 读不到返回 nil）——这是幂等的前提。
func cutoverRemoveChildren(d Deps, dir string) error {
	for _, name := range d.Node.ListDir(dir) {
		if err := d.Node.RemoveAll(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// cutoverRemoveSockets 删除目录下所有 .sock（只认后缀，其它条目不动）。
func cutoverRemoveSockets(d Deps, dir string) error {
	for _, name := range d.Node.ListDir(dir) {
		if !strings.HasSuffix(name, ".sock") {
			continue
		}
		if err := d.Node.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// cutoverCRIArgs 给每次 crictl 调用补上固定 endpoint。
// 用同一个构造函数，就不会出现"ps 用了 A socket、rm 用了 B socket"这种清理打偏。
func cutoverCRIArgs(args ...string) []string {
	return append([]string{"--runtime-endpoint", cutoverCRIEndpoint}, args...)
}

// cutoverNftTable 是 `nft list tables` 里的一行（family + 表名）。
type cutoverNftTable struct{ family, name string }

// cutoverParseNftTables 解析 `nft list tables` 的输出（形如 `table ip filter`）。
// 纯函数：便于穷举"哪些表会被删"而不必碰真机的 nft。
func cutoverParseNftTables(out string) []cutoverNftTable {
	var tables []cutoverNftTable
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "table" {
			continue
		}
		tables = append(tables, cutoverNftTable{family: fields[1], name: fields[2]})
	}
	return tables
}

// cutoverIsOldClusterTable 判定一张 nft 表是不是上一个集群留下的。
// 判据取表名（family 是 ip/ip6/inet，没有区分度）。
func cutoverIsOldClusterTable(name string) bool {
	return strings.Contains(name, "kube-proxy") || strings.Contains(name, "cilium")
}

// cutoverParseCiliumLinks 从 `ip -o link` 的输出里挑出 cilium 与 lxc* 网卡名。
//
// 输出形如 `7: cilium_host@cilium_net: <BROADCAST,MULTICAST,UP> mtu 1500 ...`；
// 先切出 `名字@对端`，去掉 `@对端` 再按前缀匹配。纯函数，便于单测穷举命名形态。
func cutoverParseCiliumLinks(out string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		i := strings.Index(line, ": ")
		if i < 0 {
			continue
		}
		rest := line[i+2:]
		j := strings.IndexByte(rest, ':')
		if j < 0 {
			continue
		}
		name := rest[:j]
		if k := strings.IndexByte(name, '@'); k >= 0 {
			name = name[:k]
		}
		name = strings.TrimSpace(name)
		if name == "" || seen[name] || !cutoverCiliumLinkName(name) {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// cutoverCiliumLinkName 判一个网卡名是否属于旧集群的 cilium 数据面。
func cutoverCiliumLinkName(name string) bool {
	for _, p := range []string{"cilium_host", "cilium_net", "cilium_vxlan", "lxc"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// cutoverNginxConfTemplate 与真机上验证过的渲染结果**逐字节一致**（旧实现 internal/move
// 的 renderNginxConf 用的就是这一份）。
//
// 为什么必须逐字对齐：Cilium 用 k8sServiceHost=localhost，节点全靠本机这个代理连控制面；
// 换一个写法就等于换了一条连接路径，而这条路径只有在真机上才会暴露问题。
const cutoverNginxConfTemplate = `error_log stderr notice;

worker_processes 2;
worker_rlimit_nofile 65535;
worker_shutdown_timeout 10s;

events {
  multi_accept on;
  use epoll;
  worker_connections 16384;
}

stream {
  upstream kube_apiserver {
    least_conn;
%UPSTREAMS%    }

  server {
    listen        127.0.0.1:6443;
    proxy_pass    kube_apiserver;
    proxy_timeout 10m;
    proxy_connect_timeout 1s;
  }
}

http {
  aio threads;
  aio_write on;
  tcp_nopush on;
  tcp_nodelay on;

  keepalive_timeout 5m;
  keepalive_requests 100;
  reset_timedout_connection on;
  server_tokens off;
  autoindex off;

  server {
    listen 8081;
    location /healthz {
      access_log off;
      return 200;
    }
    location /stub_status {
      stub_status on;
      access_log off;
    }
  }
}
`

// cutoverRenderNginxConf 渲染 nginx.conf（**纯函数**：无 IO、无时间、无随机，输入定则输出定）。
//
// 入参是控制面地址（`host` 或 `host:port`／带 scheme 都行：内部统一走 gate.HostOf 归一成
// 主机），端口固定 6443——kubelet 走 127.0.0.1:6443，upstream 必须同端口。
//
// 函数内部先排序去重：调用方给的顺序不应影响输出字节——同一批节点必须写出同一份内容，
// 否则 checksum 会分叉。上游是列表而不是单个地址：只写一个控制面等于把节点的 API 入口
// 变成单点，而这发生在不可逆窗口里。
//
// 解析不出主机的条目直接跳过（渲染是纯函数，不报错）：真正的校验在 cutoverTargetUpstreams，
// 那里会给 hub 一个能看懂的错，而不是到这里渲染出一份缺 upstream 的配置。
//
// 关于 JoinSpec.ServerOverride：它**不是**本函数的输入，也不该是。它作用于 kubelet.conf 的
// server（kubespray worker 约定 localhost:6443），由 join 消费（契约 §2.4）；代理侧的
// listen 地址与 upstream 都与它无关。把它塞进渲染只会造出一份没有真机验证过的模板。
func cutoverRenderNginxConf(apiServerEndpoints []string) []byte {
	hosts := make([]string, 0, len(apiServerEndpoints))
	for _, ep := range apiServerEndpoints {
		if host := gate.HostOf(ep); host != "" {
			hosts = append(hosts, host)
		}
	}
	var b strings.Builder
	for _, host := range cutoverSortedUnique(hosts) {
		fmt.Fprintf(&b, "    server %s:%d;\n", host, cutoverAPIServerPort)
	}
	out := strings.Replace(cutoverNginxConfTemplate, "%UPSTREAMS%", b.String(), 1)
	return []byte(out)
}

// cutoverNginxPodTemplate 与真机验证过的静态 Pod 清单一致。
const cutoverNginxPodTemplate = `apiVersion: v1
kind: Pod
metadata:
  name: nginx-proxy
  namespace: kube-system
  labels:
    addonmanager.kubernetes.io/mode: Reconcile
    k8s-app: kube-nginx
  annotations:
    nginx-cfg-checksum: "%CHECKSUM%"
spec:
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  nodeSelector:
    kubernetes.io/os: linux
  priority: 2000001000
  priorityClassName: system-node-critical
  containers:
  - name: nginx-proxy
    image: %IMAGE%
    imagePullPolicy: IfNotPresent
    resources:
      requests:
        cpu: 25m
        memory: 32M
    livenessProbe:
      httpGet:
        path: /healthz
        port: 8081
    readinessProbe:
      httpGet:
        path: /healthz
        port: 8081
    volumeMounts:
    - mountPath: /etc/nginx
      name: etc-nginx
      readOnly: true
  volumes:
  - name: etc-nginx
    hostPath:
      path: /etc/nginx
`

// cutoverRenderNginxPod 渲染代理静态 Pod 清单（**纯函数**）。
//
// checksum 由调用方从"真正写下去的 nginx.conf 字节"算出：它变了 kubelet 才会重启静态 Pod。
// 镜像来自节点事实（facts.Env.ProxyImage），本函数不提供默认值、也不猜——凭空挑一个镜像
// 等于在 join 那一刻联网拉取。
func cutoverRenderNginxPod(image, checksum string) []byte {
	out := strings.Replace(cutoverNginxPodTemplate, "%IMAGE%", image, 1)
	out = strings.Replace(out, "%CHECKSUM%", checksum, 1)
	return []byte(out)
}
