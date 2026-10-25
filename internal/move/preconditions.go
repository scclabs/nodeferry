package move

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// 环境类前提的判据与分级见 docs/requirements.md A/B/C/D。
// 分级不是这里拍脑袋定的：与节点侧脚本 check 的 bad/warn 严格对齐
// （它是现场验证过的那一份），只有两类例外，见下面各处的注释。
//
//   - 缺了工具就无法正确工作的 → 硬失败（环境类，不提供放行开关）；
//   - 只是偏离"已声明支持形态"的 → 返回 notes，调用方只警告（不阻断）。
//
// 所有判据都要求"读得到且符合期望"，读不到一律按不通过处理：
// 把空值当通过，正是 bash 版假绿灯的成因。
const (
	// minKernelMajor/minKernelMinor 是 kube-proxy nftables 模式所需的内核下限。
	// 现场脚本只比了 major（uname -r | cut -d. -f1 >= 5），文案却写 5.13，
	// 于是 5.4 会被误判通过——这里按 5.13 正确比较。
	minKernelMajor = 5
	minKernelMinor = 13
	// kubeletConfigPath 是 kubespray 渲染的 kubelet 配置（不是 /var/lib/kubelet/config.yaml）。
	kubeletConfigPath = "/etc/kubernetes/kubelet-config.yaml"
	// containerdCertsDir 是 kubespray 的镜像加速目录，也是 containerd 的 config_path。
	containerdCertsDir = "/etc/containerd/certs.d"
	// kubesprayCertDir 是 kubespray 的 kube_cert_dir 默认值。
	kubesprayCertDir = "/etc/kubernetes/ssl"
	// kubesprayKubeletBin 是基线里 kubelet 二进制的位置。
	kubesprayKubeletBin = "/usr/local/bin/kubelet"
)

// expectedSysctl 是基线要求的内核参数取值，与现场脚本逐项一致。
// 用切片而非 map：输出顺序必须稳定。
var expectedSysctl = []struct{ Key, Value string }{
	{"net.ipv4.ip_forward", "1"},
	{"net.bridge.bridge-nf-call-iptables", "1"},
	{"net.bridge.bridge-nf-call-arptables", "1"},
	{"net.bridge.bridge-nf-call-ip6tables", "1"},
	{"kernel.keys.root_maxbytes", "25000000"},
	{"kernel.keys.root_maxkeys", "1000000"},
	{"kernel.panic", "10"},
	{"kernel.panic_on_oops", "1"},
	{"vm.overcommit_memory", "1"},
	{"vm.panic_on_oom", "0"},
}

// requiredCNIPlugins 是 Cilium 形态下节点必须具备的 CNI 插件。
// 它们由 nodeferry 的 staging 下发，不是集群自带，所以缺失一定是环境问题。
var requiredCNIPlugins = []string{"cilium-cni", "portmap", "host-local", "loopback", "bridge"}

// gate 统计一节内的门禁失败数：全通过才打一行 ok，免得日志里堆几十行噪音。
type gate struct {
	fail func(string, ...any)
	n    int
}

func (g *gate) failf(format string, args ...any) {
	g.n++
	g.fail(format, args...)
}

// checkNodePreconditions 校验节点是否满足已声明支持形态的环境类前提。
// srcAPIHost 是节点当前所属集群的 apiserver 主机（取自注册表），可为空。
// 返回的 notes 是形态偏离（未验证形态）；problems 由 fail 收集，非空即应当拒绝执行。
func checkNodePreconditions(f nodefacts.Facts, srcAPIHost string, ok, fail func(string, ...any)) []string {
	env := f.Env
	var notes []string

	// —— A 主机与内核 ——
	a := &gate{fail: fail}
	if env.CgroupVersion != "cgroup2fs" {
		a.failf("节点 cgroup 不是 v2（读到 %q）：kubelet 配了 failCgroupV1，join 后起不来", dashIfEmpty(env.CgroupVersion))
	}
	if maj, min, parsed := parseMajorMinor(env.KernelRelease); !parsed {
		a.failf("读不到内核版本（%q）：无法确认 nftables 模式所需的 >= %d.%d", env.KernelRelease, minKernelMajor, minKernelMinor)
	} else if maj < minKernelMajor || (maj == minKernelMajor && min < minKernelMinor) {
		a.failf("内核 %s 低于 %d.%d：kube-proxy 的 nftables 模式不可用", env.KernelRelease, minKernelMajor, minKernelMinor)
	}
	switch {
	case env.SwapOn < 0:
		a.failf("读不到 swap 状态（节点上没有 swapon）：无法确认 swap 已关闭")
	case env.SwapOn > 0:
		a.failf("节点仍开着 %d 个 swap 设备：kubelet 在 failSwapOn 下会拒绝启动", env.SwapOn)
	}
	if !env.NftOK {
		a.failf("节点上没有 nft 命令：nftables 模式的 kube-proxy 无法工作")
	}
	if !env.HostResolvable {
		a.failf("主机名 %s 无法被 getent hosts 解析", dashIfEmpty(f.Hostname))
	}
	var badSysctl []string
	for _, want := range expectedSysctl {
		if got := env.Sysctl[want.Key]; got != want.Value {
			badSysctl = append(badSysctl, fmt.Sprintf("%s=%s（应为 %s）", want.Key, dashIfEmpty(got), want.Value))
		}
	}
	if len(badSysctl) > 0 {
		a.failf("内核参数不符（%d/%d 项）：%s", len(badSysctl), len(expectedSysctl), strings.Join(badSysctl, "；"))
	}
	if a.n == 0 {
		ok("主机与内核：cgroup v2、内核 %s、swap 已关、nft 可用、%d 项内核参数一致", env.KernelRelease, len(expectedSysctl))
	}

	// —— B 容器运行时 ——
	b := &gate{fail: fail}
	if !env.ContainerdActive {
		b.failf("节点上 containerd 不是 active：起不了任何 Pod")
	}
	if !env.ContainerdSystemdCgroup {
		b.failf("containerd 未配置 SystemdCgroup = true：与 kubelet 的 cgroupDriver=systemd 不一致")
	}
	if !env.RegistryMirror {
		b.failf("缺少 %s/registry.k8s.io/hosts.toml：离线环境拉不到 pause 与代理镜像", containerdCertsDir)
	}
	if !env.RuncOK {
		b.failf("containerd 配置的 runc 不存在或不可执行（读到 %q）", dashIfEmpty(env.ContainerdRunc))
	}
	if b.n == 0 {
		ok("容器运行时：containerd active、SystemdCgroup、runc %s、镜像加速已配置", dashIfEmpty(env.ContainerdRunc))
	}

	// —— C CNI 与节点本地 API 代理 ——
	c := &gate{fail: fail}
	have := make(map[string]bool, len(env.CNIBins))
	for _, n := range env.CNIBins {
		have[n] = true
	}
	var missing []string
	for _, want := range requiredCNIPlugins {
		if !have[want] {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		c.failf("缺少 CNI 插件 %s：在 /opt/cni/bin 下没找到", strings.Join(missing, ", "))
	}
	if !env.CNIConfDir {
		c.failf("缺少 /etc/cni/net.d：cilium-agent 没有地方下发 CNI 配置")
	}
	if !env.ProxyManifest {
		c.failf("缺少 /etc/kubernetes/manifests/nginx-proxy.yml：Cilium 用 k8sServiceHost=localhost，没有本地代理这个节点永远 NotReady")
	}
	if len(f.ProxyUpstreams) == 0 {
		c.failf("nginx-proxy 的 upstream 为空：节点没有可用的本地 apiserver 入口")
	}
	// 镜像必须由节点给出：工具不提供镜像、也不猜镜像。凭空挑一个的后果是 join 那一刻 kubelet
	// 联网去拉它——正好落在不可逆窗口里，离线环境必然卡死。
	if env.ProxyManifest && env.ProxyImage == "" {
		c.failf("nginx-proxy 清单里读不出 image：工具不会替你挑一个镜像（那会变成 join 时联网拉镜像）；请在节点上写明用哪个镜像")
	}
	if c.n == 0 {
		ok("CNI 与本地代理：%d 个 CNI 插件齐备、上游 %d 个控制面", len(requiredCNIPlugins), len(f.ProxyUpstreams))
	}

	// —— D kubelet 配置：读不到是硬失败，形态差异留给 notes ——
	d := &gate{fail: fail}
	if !env.KubeletConfig {
		d.failf("读不到 %s：这不是 kubespray 形态的节点", kubeletConfigPath)
	}
	if env.KubeletCgroupDriver != "systemd" {
		d.failf("kubelet 的 cgroupDriver 是 %q（应为 systemd）：与 containerd 不一致", dashIfEmpty(env.KubeletCgroupDriver))
	}
	if d.n == 0 {
		ok("kubelet 配置：读得到 %s、cgroupDriver=systemd", kubeletConfigPath)
	}

	// —— 形态偏离：不阻断，但必须让操作者知道这是未验证形态 ——

	// 上游是否覆盖当前控制面：现场脚本对此是硬失败，这里降为提示。
	// 理由：注册表里的 apiserver 可能是外部 LB/VIP，本来就不该出现在节点 nginx 配置里；
	// 真正"代理指向别的集群"会被 join 后的 verify 当场抓住。
	if srcAPIHost != "" && !containsString(f.ProxyUpstreams, srcAPIHost) {
		notes = append(notes, fmt.Sprintf("nginx-proxy 上游（%s）不含注册表里的控制面 %s：若集群用外部 LB 属正常，否则需要重渲染",
			strings.Join(f.ProxyUpstreams, ", "), srcAPIHost))
	}
	if !env.ContainerdEnabled {
		notes = append(notes, "containerd 未设为开机自启：节点重启后起不来")
	}
	if env.ContainerdConfigPath != containerdCertsDir {
		notes = append(notes, fmt.Sprintf("containerd 的 config_path 是 %s（期望 %s）：镜像加速可能不生效", dashIfEmpty(env.ContainerdConfigPath), containerdCertsDir))
	}
	if env.KubeletClientCAFile == "" {
		notes = append(notes, "kubelet-config.yaml 里暂时没有 clientCAFile：摘除身份后到 join 前缺失属正常，join 会补上")
	}
	if p := env.PkiLayout; p != "" && p != kubesprayCertDir {
		notes = append(notes, fmt.Sprintf("证书目录不是 %s（读到 %s）", kubesprayCertDir, p))
	}
	if !env.KubeletEnv {
		notes = append(notes, "kubelet 不读 /etc/kubernetes/kubelet.env：节点名与 node-ip 的来源与基线不同")
	}
	if bin := env.KubeletUnitBin; bin != "" && bin != kubesprayKubeletBin {
		notes = append(notes, fmt.Sprintf("kubelet 二进制在 %s（基线是 %s）", bin, kubesprayKubeletBin))
	}
	if !env.ProtectKernelDefaults {
		notes = append(notes, "kubelet 未开 protectKernelDefaults：内核参数不再由 kubelet 校验")
	}
	if env.ServerTLSBootstrap {
		notes = append(notes, "kubelet 开了 serverTLSBootstrap：join 后须在目标集群批准 kube-serving CSR，否则日志与指标接口不可用")
	}
	// 镜像读不出来已经硬失败，这里只说"本地没有"：能不能拉得到我们判不了，但必须赶在
	// 不可逆窗口之前把这句话说清楚。
	if env.ProxyImageLocal == "0" {
		notes = append(notes, fmt.Sprintf("节点本地没有代理镜像 %s：join 时 kubelet 会联网拉取（离线环境请先导入镜像或修好镜像加速）", env.ProxyImage))
	}
	return notes
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// hostOf 从 "https://192.0.2.21:6443"、"192.0.2.21:6443"、"192.0.2.21" 里取出主机部分。
func hostOf(endpoint string) string {
	s := strings.TrimSpace(endpoint)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexByte(s, ':'); i > 0 && !strings.Contains(s[i:], "]") {
		s = s[:i]
	}
	return strings.Trim(s, "[]")
}

// parseMajorMinor 从 "5.15.0-119-generic" 这类 uname -r 输出里取主、次版本号。
func parseMajorMinor(release string) (int, int, bool) {
	parts := strings.SplitN(strings.TrimSpace(release), ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	maj, ok1 := leadingInt(parts[0])
	min, ok2 := leadingInt(parts[1])
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return maj, min, true
}

// leadingInt 取字符串开头的连续数字（忽略 "-119-generic" 之类的后缀）。
func leadingInt(s string) (int, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:i])
	return n, err == nil
}

// preflightFailed 统一预检失败的错误文案。
//
// 除了逐条列出问题，还要顺带回答一个一定会被问到的问题："是不是工具自己会装？"
// 不装。环境类前提（kubelet / containerd / runc / CNI 插件 / 内核参数 / 本地代理）
// nodeferry 一并不提供，它假设这台机器已经是计算节点形态（见 docs/runbook.md
// “新节点上线前的准备”与 docs/requirements.md §A–§D）。
func preflightFailed(problems []string) error {
	return fmt.Errorf("预检未通过（未做任何改动）:\n  - %s\n"+
		"（kubelet/containerd/runc/CNI 等组件不会由本工具安装："+
		"新节点上线前的准备清单见 docs/runbook.md 的“新节点上线前的准备”）",
		strings.Join(problems, "\n  - "))
}
