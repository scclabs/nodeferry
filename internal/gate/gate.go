package gate

import (
	"fmt"
	"slices"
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
	// minRootFreeMB 是根分区的最小空闲量（requirements §E：≥ 2048MB）。
	minRootFreeMB = 2048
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
// 它们随基线形态（kubespray 的 Cilium 部署）落到 /opt/cni/bin，不由 nodeferry 下发
// （U5 已随脚本面删除 staging 下发），所以缺失一定是环境问题。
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

// Check 校验节点是否满足已声明支持形态的环境类前提。
//
// **这是全仓唯一一份门禁判据。** hub（配批次前）、CLI（预检）、agent（动手前本地复核）
// 三处都调它，见 docs/contracts/contract-actions.md §1「cutover 动手前的本地判据 agent 也要
// 自己算一次，用的是同一份纯函数」。它是纯函数：只看 Facts 与源集群 API 主机名，不碰 IO。
//
// ok/fail 是"判定的呈现方式"：CLI 逐行打印，agent 传一个空 ok、把 fail 收进错误里。
// 判定与呈现分开，是为了让同一个结论在两处都不必重写一遍。
// srcAPIHost 是节点当前所属集群的 apiserver 主机（取自注册表），可为空。
// targetVersion 是目标集群 apiserver 的版本（如 v1.36.4）。hub 从目标集群 API 读；
// agent 侧本地复核拿不到它，传空串时只记 note，不阻断。
// 返回的 notes 是形态偏离（未验证形态）；problems 由 fail 收集，非空即应当拒绝执行。
func Check(f nodefacts.Facts, srcAPIHost, targetVersion string, ok, fail func(string, ...any)) []string {
	return check(f, srcAPIHost, targetVersion, false, ok, fail)
}

// PrePrepCheck 是含 prep 动作批次在决策拍使用的硬前提门禁，与 Check 同源。
//
// 仅豁免 prep 能够自动收敛的 5 项配置：
//   - swap 处于开启状态（SwapOn > 0；SwapOn < 0 表示缺 swapon 命令读不到状态，仍硬拦）；
//   - 主机名不可解析且节点存在非空主机名（Hostname 为空时 prep 无法补写 /etc/hosts，仍硬拦）；
//   - sysctl 内核参数不匹配；
//   - containerd 缺少 SystemdCgroup = true 或镜像加速 hosts.toml（ContainerdActive / RuncOK 仍硬拦）；
//   - 缺少 /etc/cni/net.d 目录（缺 /opt/cni/bin 插件二进制仍硬拦）。
//
// 其余所有环境前提（cgroup v2、内核版本、版本区间与 skew、nft、磁盘空间、身份残留、
// containerd 运行态、runc、CNI 插件、nginx-proxy、kubelet 配置）一律严格拦截。
func PrePrepCheck(f nodefacts.Facts, srcAPIHost, targetVersion string, ok, fail func(string, ...any)) []string {
	return check(f, srcAPIHost, targetVersion, true, ok, fail)
}

func check(f nodefacts.Facts, srcAPIHost, targetVersion string, allowPrepFixable bool, ok, fail func(string, ...any)) []string {
	env := f.Env
	var notes []string

	// —— A 主机与内核 ——
	a := &gate{fail: fail}
	if env.CgroupVersion != "cgroup2fs" {
		a.failf("node cgroup is not v2 (read %q): kubelet is configured with failCgroupV1, so it will not start after join", dashIfEmpty(env.CgroupVersion))
	}
	if maj, min, parsed := parseMajorMinor(env.KernelRelease); !parsed {
		a.failf("cannot read kernel version (%q): cannot confirm >= %d.%d required by nftables mode", env.KernelRelease, minKernelMajor, minKernelMinor)
	} else if maj < minKernelMajor || (maj == minKernelMajor && min < minKernelMinor) {
		a.failf("kernel %s is below %d.%d: kube-proxy nftables mode is not available", env.KernelRelease, minKernelMajor, minKernelMinor)
	}
	// 版本类判据（节点 kubelet 的支持区间、containerd 基线）与内核同属"前提"，放在这一节：
	// 它们的输入全在节点本地，不需要目标集群，因此**决策拍之前**就能判死。
	notes = append(notes, a.checkVersions(f)...)
	// 目标集群版本类判据：kubelet ↔ apiserver 的 skew 与 kubeadm 版本约束。
	// targetVersion 为空时（agent 本地复核）只记 note；hub 侧读不到目标版本会自己判失败。
	notes = append(notes, a.checkTargetSkew(f, targetVersion)...)
	switch {
	case env.SwapOn < 0:
		a.failf("cannot read swap state (swapon is not on the node): cannot confirm swap is off")
	case env.SwapOn > 0 && !allowPrepFixable:
		a.failf("node still has %d swap device(s): kubelet will refuse to start under failSwapOn", env.SwapOn)
	}
	if !env.NftOK {
		a.failf("nft command not found on the node: kube-proxy in nftables mode cannot work")
	}
	if !env.HostResolvable && !(allowPrepFixable && strings.TrimSpace(f.Hostname) != "") {
		a.failf("hostname %s cannot be resolved by getent hosts", dashIfEmpty(f.Hostname))
	}
	// 根分区余量与身份残留（requirements §E）：读不到就判不过，不猜。
	switch {
	case f.DiskFreeMB < 0:
		a.failf("cannot read free space of / (df): cannot confirm at least %d MB is available", minRootFreeMB)
	case f.DiskFreeMB < minRootFreeMB:
		a.failf("root filesystem has %d MB free, below the required %d MB", f.DiskFreeMB, minRootFreeMB)
	}
	if len(f.IdentityStores) > 0 {
		a.failf("/etc/kubernetes-identities is not empty (%s): it must be empty before the window opens", strings.Join(f.IdentityStores, ", "))
	}
	if !allowPrepFixable {
		var badSysctl []string
		for _, want := range expectedSysctl {
			if got := env.Sysctl[want.Key]; got != want.Value {
				badSysctl = append(badSysctl, fmt.Sprintf("%s=%s (expected %s)", want.Key, dashIfEmpty(got), want.Value))
			}
		}
		if len(badSysctl) > 0 {
			a.failf("kernel parameters do not match (%d/%d items): %s", len(badSysctl), len(expectedSysctl), strings.Join(badSysctl, "; "))
		}
	}
	if a.n == 0 {
		ok("host and kernel: cgroup v2, kernel %s, swap off, nft available, %d kernel parameters match", env.KernelRelease, len(expectedSysctl))
	}

	// —— B 容器运行时 ——
	b := &gate{fail: fail}
	if !env.ContainerdActive {
		b.failf("containerd on the node is not active: no Pod can start")
	}
	if !env.ContainerdSystemdCgroup && !allowPrepFixable {
		b.failf("containerd is not configured with SystemdCgroup = true: inconsistent with kubelet cgroupDriver=systemd")
	}
	if !env.RegistryMirror && !allowPrepFixable {
		b.failf("registry mirror not ready: %s (config_path in config.toml) lacks hosts.toml for the referenced registry prefixes; offline, pause and proxy images cannot be pulled", dashIfEmpty(env.ContainerdConfigPath))
	}
	if !env.RuncOK {
		b.failf("runc from the containerd config does not exist or is not executable (read %q)", dashIfEmpty(env.ContainerdRunc))
	}
	if b.n == 0 {
		ok("container runtime: containerd active, SystemdCgroup, runc %s, registry mirror configured", dashIfEmpty(env.ContainerdRunc))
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
		c.failf("missing CNI plugin %s: not found under /opt/cni/bin", strings.Join(missing, ", "))
	}
	if !env.CNIConfDir && !allowPrepFixable {
		c.failf("missing /etc/cni/net.d: cilium-agent has nowhere to install the CNI config")
	}
	if !env.ProxyManifest {
		c.failf("missing /etc/kubernetes/manifests/nginx-proxy.yml: Cilium uses k8sServiceHost=localhost, so without a local proxy this node stays NotReady forever")
	}
	if len(f.ProxyUpstreams) == 0 {
		c.failf("nginx-proxy upstream is empty: the node has no usable local apiserver entry")
	}
	// 镜像必须由节点给出：工具不提供镜像、也不猜镜像。凭空挑一个的后果是 join 那一刻 kubelet
	// 联网去拉它——正好落在不可逆窗口里，离线环境必然卡死。
	if env.ProxyManifest && env.ProxyImage == "" {
		c.failf("cannot read image from the nginx-proxy manifest: the tool will not pick an image for you (that would mean pulling one over the network during join); write the image to use on the node")
	}
	if c.n == 0 {
		ok("CNI and local proxy: %d CNI plugins present, %d control-plane upstreams", len(requiredCNIPlugins), len(f.ProxyUpstreams))
	}

	// —— D kubelet 配置：读不到是硬失败，形态差异留给 notes ——
	d := &gate{fail: fail}
	if !env.KubeletConfig {
		d.failf("cannot read %s: this is not a kubespray-shaped node", kubeletConfigPath)
	}
	if env.KubeletCgroupDriver != "systemd" {
		d.failf("kubelet cgroupDriver is %q (expected systemd): inconsistent with containerd", dashIfEmpty(env.KubeletCgroupDriver))
	}
	if d.n == 0 {
		ok("kubelet config: %s readable, cgroupDriver=systemd", kubeletConfigPath)
	}

	// —— 形态偏离：不阻断，但必须让操作者知道这是未验证形态 ——

	// 上游是否覆盖当前控制面：现场脚本对此是硬失败，这里降为提示。
	// 理由：注册表里的 apiserver 可能是外部 LB/VIP，本来就不该出现在节点 nginx 配置里；
	// 真正"代理指向别的集群"会被 join 后的 verify 当场抓住。
	if srcAPIHost != "" && !slices.Contains(f.ProxyUpstreams, srcAPIHost) {
		notes = append(notes, fmt.Sprintf("nginx-proxy upstream (%s) does not include the control plane %s from the registry: normal if the cluster uses an external LB, otherwise a re-render is needed",
			strings.Join(f.ProxyUpstreams, ", "), srcAPIHost))
	}
	if !env.ContainerdEnabled {
		notes = append(notes, "containerd is not enabled to start on boot: the node will not come up after a reboot")
	}
	if env.ContainerdConfigPath == "" {
		// 取不到 config_path 时判据退回 containerd 默认根；说清楚是因为它决定了"去哪儿找 hosts.toml"。
		notes = append(notes, fmt.Sprintf("containerd config.toml has no config_path: registry mirror is judged against the default root %s", containerdCertsDir))
	}
	if env.KubeletClientCAFile == "" {
		notes = append(notes, "kubelet-config.yaml has no clientCAFile for now: this is expected after the identity is removed and before join; join will restore it")
	}
	if p := env.PkiLayout; p != "" && p != kubesprayCertDir {
		notes = append(notes, fmt.Sprintf("certificate directory is not %s (read %s)", kubesprayCertDir, p))
	}
	if !env.KubeletEnv {
		notes = append(notes, "kubelet does not read /etc/kubernetes/kubelet.env: node name and node-ip sources differ from the baseline")
	}
	if bin := env.KubeletUnitBin; bin != "" && bin != kubesprayKubeletBin {
		notes = append(notes, fmt.Sprintf("kubelet binary is at %s (baseline is %s)", bin, kubesprayKubeletBin))
	}
	if !env.ProtectKernelDefaults {
		notes = append(notes, "kubelet does not set protectKernelDefaults: kernel parameters are no longer validated by kubelet")
	}
	if env.ServerTLSBootstrap {
		notes = append(notes, "kubelet sets serverTLSBootstrap: after join the kube-serving CSR must be approved on the target cluster, or the log and metrics endpoints will not work")
	}
	// 镜像读不出来已经硬失败，这里只说"本地没有"：能不能拉得到我们判不了，但必须赶在
	// 不可逆窗口之前把这句话说清楚。
	if env.ProxyImageLocal == "0" {
		notes = append(notes, fmt.Sprintf("proxy image %s is not present locally: kubelet will pull it over the network during join (in an offline environment, import the image first or fix the registry mirror)", env.ProxyImage))
	}
	return notes
}

// HostOf 从 "https://192.0.2.21:6443"、"192.0.2.21:6443"、"192.0.2.21" 里取出主机部分。
func HostOf(endpoint string) string {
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

// dashIfEmpty 让"读不到"在文案里显式可见（`?` 而不是空白），否则日志里会出现
// "certs.d 根： 下缺少 hosts.toml"这种读起来像 bug 的句子。
func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "?"
	}
	return s
}
