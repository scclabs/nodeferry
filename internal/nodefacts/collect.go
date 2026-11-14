package nodefacts

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// 本文件是 **Go 原生**的事实采集：直接读文件、直接跑少量命令，不经过 shell。
//
// 与旧 SSH 路径（facts.go 里的 collectScript）的分工：那条路要经 SSH，脚本是唯一可行的载体，
// 随 U5 与 SSH 全链一起删除；agent 跑在节点上，没有理由再让 awk/grep/sed/base64 参与判断——
// 那些"表达式"恰恰是最容易写错、又最难单测的部分（镜像加速判据就栽在这上面）。
//
// 采集的默认姿势：**取不到就留空/unknown，不失败**。只有"文件在、但内容不是合法 PEM"才报错——
// 那是真异常，而"文件不在"是正常状态（新节点上本来就没有 kubelet.conf），由上层按事实判定。

// 采集用到的节点路径。与旧脚本、与 internal/move 里那几处硬编码同源；集中在这里是为了
// 改的时候能一眼看全，而不是散在几十行解析代码里。
const (
	caCertPath           = "/etc/kubernetes/ssl/ca.crt"
	kubeletConfPath      = "/etc/kubernetes/kubelet.conf"
	bootstrapConfPath    = "/etc/kubernetes/bootstrap-kubelet.conf"
	clientCertPath       = "/var/lib/kubelet/pki/kubelet-client-current.pem"
	nginxConfPath        = "/etc/nginx/nginx.conf"
	containerdConfigPath = "/etc/containerd/config.toml"
	kubeletConfigPath    = "/etc/kubernetes/kubelet-config.yaml"
	kubeletEnvPath       = "/etc/kubernetes/kubelet.env"
	proxyManifestPath    = "/etc/kubernetes/manifests/nginx-proxy.yml"
	pkiDirPath           = "/etc/kubernetes/pki"
	identitiesPath       = "/etc/kubernetes-identities"
	cniBinDir            = "/opt/cni/bin"
	cniConfDir           = "/etc/cni/net.d"
	devicePluginDir      = "/var/lib/kubelet/device-plugins"
	// defaultCertsDir 是 containerd 自己 config_path 的默认值：config.toml 没写时按它找 certs.d。
	defaultCertsDir = "/etc/containerd/certs.d"
	// criSocket 是 containerd 的固定 socket（旧的 cri-dockerd 路径不支持，也不打算支持）。
	criSocket = "unix:///run/containerd/containerd.sock"
)

// JoinSpecFileName 是节点上窗口凭据的文件名（`<ToolsDir>/join-spec.json`）。
//
// 导出它是因为**两侧都要用它**：动作侧（internal/agent/actions）写它、删它，
// 事实侧要判"它还在不在"（Facts.JoinSpecPresent）。各写一遍字符串，迟早会出现
// "事实说没有、动作在删另一个文件"这类两处各自正确、合起来错的分叉。
const JoinSpecFileName = "join-spec.json"

// sysctlKeys 是 A 类门禁关心的内核参数；判据与分级见 docs/requirements.md。
//
// 键名顺序即报告里的顺序：运维对着报告逐行核对时，顺序稳定比排序更省眼力。
var sysctlKeys = []string{
	"net.ipv4.ip_forward",
	"net.bridge.bridge-nf-call-iptables",
	"net.bridge.bridge-nf-call-arptables",
	"net.bridge.bridge-nf-call-ip6tables",
	"kernel.keys.root_maxbytes",
	"kernel.keys.root_maxkeys",
	"kernel.panic",
	"kernel.panic_on_oops",
	"vm.overcommit_memory",
	"vm.panic_on_oom",
}

// Options 是采集的上下文参数（与节点本机事实无关的输入）。
type Options struct {
	// Host 是报告里代表这台节点的标识（IP 或名字），不参与采集本身。
	Host string
	// ToolsDir 是**已展开**的节点工作目录（配置里的 `~` 必须已按该节点的 $HOME 展开）。
	// 它只用于量 staging 占用，但未展开时直接拒绝：`du -sm '~/...'` 只是量不到目录而不报错，
	// 那种"静默 0"会让人以为磁盘没被占。
	ToolsDir string
}

// CollectFacts 采集一台节点的事实。
func CollectFacts(ctx context.Context, env *Env, opts Options) (Facts, error) {
	if err := validateToolsDir(opts.ToolsDir); err != nil {
		return Facts{}, err
	}

	hostname := env.Output(ctx, "hostname")
	proxyImage := proxyImageFromManifest(env)

	f := Facts{
		Host:                 opts.Host,
		CollectedAt:          time.Now(),
		Hostname:             hostname,
		KubeletState:         orUnknown(env.Output(ctx, "systemctl", "is-active", "kubelet")),
		DiskFreeMB:           diskFreeMB(ctx, env),
		StagingMB:            stagingMB(ctx, env, opts.ToolsDir),
		IdentityStores:       env.ListDir(identitiesPath),
		KubeletConf:          env.FileExists(kubeletConfPath),
		BootstrapKubeletConf: env.FileExists(bootstrapConfPath),
		ProxyUpstreams:       nginxUpstreams(env),
		KubeletServer:        kubeletServer(env),
		KubeletVersion:       nthField(env.Output(ctx, "kubelet", "--version"), 2),
		ContainerdVersion:    nthField(env.Output(ctx, "containerd", "--version"), 3),
		RuncVersion:          nthField(firstLine(env.Output(ctx, "runc", "--version")), 3),
		// 窗口凭据只看"在不在"：内容含明文 token，采集侧一个字都不读。
		JoinSpecPresent: env.FileExists(filepath.Join(opts.ToolsDir, JoinSpecFileName)),
	}
	f.Env = collectEnvFacts(ctx, env, hostname, proxyImage)
	f.GPU = collectGPUFacts(ctx, env)

	// CA 指纹：节点上没有 ca.crt 时留空，由上层给出明确 FAIL（而不是静默通过）。
	if pemBytes, ok := env.ReadFile(caCertPath); ok {
		fp, err := FingerprintFromCertPEM(pemBytes)
		if err != nil {
			return f, fmt.Errorf("计算 %s 的 CA 指纹: %w", opts.Host, err)
		}
		f.CAFingerprint = fp
	}

	// 客户端证书：kubelet 实际加载的那张，CN 应为 system:node:<hostname>。
	if pemBytes, ok := env.ReadFile(clientCertPath); ok {
		cert, err := parseCert(pemBytes)
		if err != nil {
			return f, fmt.Errorf("解析 %s 的客户端证书: %w", opts.Host, err)
		}
		f.ClientCertNotAfter = cert.NotAfter
		f.ClientCertCN = cert.Subject.CommonName
		f.CertDaysLeft = int(time.Until(cert.NotAfter).Hours() / 24)
	}

	return f, nil
}

// collectEnvFacts 组装"这台机器满不满足前提条件"的那一组事实。
func collectEnvFacts(ctx context.Context, env *Env, hostname, proxyImage string) EnvFacts {
	containerd := env.ReadText(containerdConfigPath)

	out := EnvFacts{
		CgroupVersion: env.Output(ctx, "stat", "-fc", "%T", "/sys/fs/cgroup"),
		KernelRelease: env.Output(ctx, "uname", "-r"),
		SwapOn:        swapDevices(ctx, env),
		NftOK:         env.HasCommand("nft"),

		// "主机名能解析"是 kubelet 注册与 join 的前提（kubelet 用 hostname 当 Node 名）。
		HostResolvable: hostResolvable(ctx, env, hostname),
		Sysctl:         sysctlValues(ctx, env),

		ContainerdActive:        env.Output(ctx, "systemctl", "is-active", "containerd") == "active",
		ContainerdEnabled:       env.Output(ctx, "systemctl", "is-enabled", "containerd") == "enabled",
		ContainerdSystemdCgroup: systemdCgroup(containerd),
		ContainerdConfigPath:    configValue(containerd, "config_path"),
		ContainerdSandbox:       configValue(containerd, "sandbox"),
		ContainerdRunc:          configValue(containerd, "BinaryName"),

		CNIBins:       env.ListDir(cniBinDir),
		CNIConfDir:    env.DirExists(cniConfDir),
		ProxyManifest: env.FileExists(proxyManifestPath),
		ProxyImage:    proxyImage,

		KubeadmVersion:        env.Output(ctx, "kubeadm", "version", "-o", "short"),
		KubeletUnitBin:        kubeletUnitBin(ctx, env),
		KubeletEnv:            env.FileExists(kubeletEnvPath),
		KubeletConfig:         env.FileExists(kubeletConfigPath),
		KubeletClientCAFile:   yamlScalar(env, kubeletConfigPath, "clientCAFile"),
		KubeletCgroupDriver:   yamlScalar(env, kubeletConfigPath, "cgroupDriver"),
		ProtectKernelDefaults: yamlBool(env, kubeletConfigPath, "protectKernelDefaults"),
		ServerTLSBootstrap:    yamlBool(env, kubeletConfigPath, "serverTLSBootstrap"),
		PkiLayout:             env.EvalSymlinks(pkiDirPath),
	}

	// "配置里写了 runc"不等于"runc 可执行"：后者才是能不能起容器的分界线。
	out.RuncOK = out.ContainerdRunc != "" && env.Executable(out.ContainerdRunc)
	out.RegistryMirror = registryMirrorReady(env, out, proxyImage)
	out.ProxyImageLocal = proxyImageLocal(ctx, env, proxyImage)

	return out
}

// collectGPUFacts 组装 GPU 事实；普通节点上这些字段全为空/零，属正常。
func collectGPUFacts(ctx context.Context, env *Env) GPUFacts {
	smiPath := ""
	if p, err := env.LookPath("nvidia-smi"); err == nil {
		smiPath = p
	}

	return GPUFacts{
		Devices:           len(env.Glob("/dev/nvidia[0-9]*")),
		PCIDevices:        countLinesContaining(env.Output(ctx, "lspci", "-nn"), "[10de:"),
		NvidiaSMI:         smiPath,
		DriverVersion:     firstLine(env.Output(ctx, "nvidia-smi", "--query-gpu=driver_version", "--format=csv,noheader")),
		MIGInstances:      countLinesContaining(env.Output(ctx, "nvidia-smi", "-L"), "MIG"),
		DriverState:       env.FileExists("/run/nvidia/nvidia-driver.state"),
		DriverRefcnt:      env.ReadText("/sys/module/nvidia/refcnt"),
		DeviceSockets:     env.ListDir(devicePluginDir),
		NvidiaDropin:      env.FileExists("/etc/containerd/conf.d/99-nvidia.toml"),
		NvidiaRuntimeTOML: env.FileExists("/etc/nvidia-container-runtime/config.toml"),
		CDIDirs:           cdiDirs(env),
	}
}

// ---- 单项采集 ----

// diskFreeMB 取 / 的空闲兆字节数（`df -Pm /` 的第 2 行第 4 列）；取不到返回 -1（未知）。
//
// 为什么未知是 -1 而不是 0：0 在报告里长得像"磁盘满了"，而 -1 明确表示"没量到"。
// 两者都会让空间门禁失败（fail-safe），但前者会把人往错误的方向引。
func diskFreeMB(ctx context.Context, env *Env) int {
	lines := strings.Split(env.Output(ctx, "df", "-Pm", "/"), "\n")
	if len(lines) < 2 {
		return -1
	}
	return atoiOrUnknown(nthField(lines[1], 4))
}

// stagingMB 量 toolsDir/staging 的占用（`du -sm` 的第 1 列）；量不到返回 -1（未知）。
func stagingMB(ctx context.Context, env *Env, toolsDir string) int {
	staging := strings.TrimRight(toolsDir, "/") + "/staging"
	return atoiOrUnknown(nthField(env.Output(ctx, "du", "-sm", staging), 1))
}

// swapDevices 返回开启 swap 的设备数；没有 swapon 命令时返回 -1（未知）。
//
// 为什么未知要用 -1 而不是 0：0 的含义是"确认没开 swap"，而"判不了"必须区别于"没问题"，
// 否则就会在最不该放行的地方放行。
func swapDevices(ctx context.Context, env *Env) int {
	if !env.HasCommand("swapon") {
		return -1
	}
	n := 0
	for _, line := range strings.Split(env.Output(ctx, "swapon", "--show=NAME", "--noheadings"), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// hostResolvable 判定主机名能否被解析（kubelet 用 hostname 当 Node 名，解析不了就注册不上）。
func hostResolvable(ctx context.Context, env *Env, hostname string) bool {
	if hostname == "" {
		return false
	}
	_, err := env.RunOK(ctx, "getent", "hosts", hostname)
	return err == nil
}

// sysctlValues 逐个取内核参数的实际值；取不到就留空串（上层按"期望值 vs 实际值"比对）。
func sysctlValues(ctx context.Context, env *Env) map[string]string {
	out := make(map[string]string, len(sysctlKeys))
	for _, k := range sysctlKeys {
		out[k] = env.Output(ctx, "sysctl", "-n", k)
	}
	return out
}

// kubeletUnitBin 取 unit 里 ExecStart= 的可执行文件路径。
func kubeletUnitBin(ctx context.Context, env *Env) string {
	for _, line := range strings.Split(env.Output(ctx, "systemctl", "cat", "kubelet"), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "ExecStart=") {
			continue
		}
		bin := strings.TrimPrefix(t, "ExecStart=")
		if i := strings.IndexByte(bin, ' '); i >= 0 {
			bin = bin[:i]
		}
		return bin
	}
	return ""
}

// apiEndpointRE 匹配本地 API 代理的 endpoint（`<ip>:6443`，nginx 配置里可能带结尾分号）。
var apiEndpointRE = regexp.MustCompile(`^[0-9.]+:6443;?$`)

// nginxUpstreams 解析 nginx.conf 里的 `server <ip>:6443;`，返回**排序去重**的 IP 列表。
//
// 只认 server 行里的 6443 endpoint：nginx.conf 里还有别的 server 块（80/443），
// 把它们混进"上游"会让"代理指向哪个集群"这个判断变得没有意义。
func nginxUpstreams(env *Env) []string {
	seen := make(map[string]bool)
	var out []string
	for _, line := range strings.Split(env.ReadText(nginxConfPath), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "server" || !apiEndpointRE.MatchString(fields[1]) {
			continue
		}
		for _, f := range fields[1:] {
			f = strings.TrimSuffix(f, ";")
			if !apiEndpointRE.MatchString(f) {
				continue
			}
			ip := strings.SplitN(f, ":", 2)[0]
			if !seen[ip] {
				seen[ip] = true
				out = append(out, ip)
			}
		}
	}
	sort.Strings(out)
	return out
}

// kubeletServer 取 kubelet.conf 里的 server（worker 上通常是 https://localhost:6443）。
func kubeletServer(env *Env) string {
	for _, line := range strings.Split(env.ReadText(kubeletConfPath), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "server:") {
			return nthField(t, 2)
		}
	}
	return ""
}

// proxyImageFromManifest 取代理静态 Pod 清单里的镜像。
//
// 从 `image:` 之后取，而不是取行内第 2 个字段：YAML 列表写法（`- image: <ref>`）下第 2 个
// 字段是 `image:` 本身，那个垃圾值会被当成镜像名一路传下去（连累镜像加速判据算出错误的
// registry 前缀）。渲染模板是映射写法，但节点上的清单可能被人手改过。
func proxyImageFromManifest(env *Env) string {
	for _, line := range strings.Split(env.ReadText(proxyManifestPath), "\n") {
		i := strings.Index(line, "image:")
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(line[i+len("image:"):])
		if rest == "" {
			continue
		}
		return nthField(rest, 1)
	}
	return ""
}

// proxyImageLocal 判定代理镜像在不在节点本地：`1` 在、`0` 不在、`unknown` 判不了（没有 crictl）。
//
// 为什么值得单独探测：渲染出的静态 Pod 是 imagePullPolicy: IfNotPresent，本地有就不联网；
// 本地没有时 kubelet 会在 join 那一刻去拉它——那正好落在不可逆窗口里。
func proxyImageLocal(ctx context.Context, env *Env, image string) string {
	if image == "" {
		return ""
	}
	if !env.HasCommand("crictl") {
		// 判不了就报判不了：把 unknown 说成 0 会凭空制造一个硬失败。
		return "unknown"
	}
	if _, err := env.RunOK(ctx, "crictl", "-r", criSocket, "inspecti", image); err == nil {
		return "1"
	}
	// inspecti 对镜像 ID/摘要的形态挑食，退一步按名字在 `crictl images` 里找。
	return presentFlag(strings.Contains(env.Output(ctx, "crictl", "-r", criSocket, "images"), imageBase(image)))
}

// ---- containerd 配置与镜像加速 ----

// configValue 取 containerd 配置里第一处 `<key> = "<value>"` 的取值。
//
// 这里按**前缀**匹配是刻意的，不要"顺手"改成严格匹配：沙箱镜像在 containerd 1.x 里叫
// `sandbox_image`、2.x 里叫 `sandbox`，前缀匹配同时覆盖两者。改成 `sandbox=` 严格匹配后，
// 1.x 节点上这个值会变空，于是"被引用的镜像前缀"少一个（沙箱镜像恰恰是每次建 Pod 都要拉的那个），
// 判据就会从"缺 hosts.toml 就拦"退化成"没检查就当没事"——那正是本次要修的假阳性。
func configValue(config, key string) string {
	for _, line := range strings.Split(config, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, key) {
			continue
		}
		if v := quotedValue(t); v != "" {
			return v
		}
	}
	return ""
}

// quotedValue 取一行里第一对引号之间的内容。
func quotedValue(line string) string {
	i := strings.IndexByte(line, '"')
	if i < 0 {
		return ""
	}
	rest := line[i+1:]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// systemdCgroup 判定 containerd 是否配了 SystemdCgroup = true。
func systemdCgroup(config string) bool {
	for _, line := range strings.Split(config, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "SystemdCgroup") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(t, "SystemdCgroup"))
		if strings.TrimSpace(strings.TrimPrefix(rest, "=")) == "true" {
			return true
		}
	}
	return false
}

// registryPrefix 返回镜像所在的 registry 前缀，规则与 docker 一致。
//
// 这是"镜像加速判据"的地基，所以做成纯函数单独测：
//   - `registry.k8s.io/pause:3.9` → `registry.k8s.io`
//   - `docker.io/library/pause`   → `docker.io`
//   - `pause:3.9`（没有 /）        → `docker.io`（裸名字默认走 docker hub）
//   - `myregistry/pause`（首段没有 . 或 :）→ `docker.io`
//   - `localhost:5000/pause`      → `localhost:5000`
func registryPrefix(image string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return ""
	}
	slash := strings.IndexByte(image, '/')
	if slash < 0 {
		return "docker.io"
	}
	first := image[:slash]
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return first
	}
	return "docker.io"
}

// imageBase 取镜像名的最后一段（`crictl images` 的输出里没有 registry 前缀）。
func imageBase(image string) string {
	if i := strings.LastIndexByte(image, '/'); i >= 0 {
		return image[i+1:]
	}
	return image
}

// referencedRegistries 返回节点上**真的会被拉取**的镜像所在的 registry 前缀。
//
// 只有这两个：暂停/沙箱镜像（kubelet 每次新建 sandbox 都要）与代理镜像（静态 Pod）。
// 其它镜像不在这台机器的关键路径上，多查它们只会制造无谓的硬失败。
func referencedRegistries(env EnvFacts, proxyImage string) []string {
	var out []string
	for _, img := range []string{env.ContainerdSandbox, proxyImage} {
		if p := registryPrefix(img); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// registryMirrorReady 判定镜像加速是否就绪：**每个被引用的 registry 前缀**在 certs.d 根下
// 都要有 hosts.toml。
//
// 为什么要这么判：旧实现写死了前缀 `registry.k8s.io` 与写死了根 `/etc/containerd/certs.d`，
// 而真机 certs.d 下是 `nvcr.io`、私有前缀、`docker.io`、`quay.io`——于是
// "检查的那个不存在（假阴性：硬失败整批），存在的全没检查（假阳性：放行后卡在不可逆窗口里）"。
// certs.d 根取自 `config.toml` 的 `config_path`（缺省按 containerd 自己的默认值）。
func registryMirrorReady(env *Env, facts EnvFacts, proxyImage string) bool {
	certsDir := facts.ContainerdConfigPath
	if certsDir == "" {
		certsDir = defaultCertsDir
	}
	prefixes := referencedRegistries(facts, proxyImage)
	if len(prefixes) == 0 {
		// 一个被引用的镜像都取不到时不算就绪：证明不了的事不许当成就绪。
		return false
	}
	for _, p := range prefixes {
		if !env.FileExists(certsDir + "/" + p + "/hosts.toml") {
			return false
		}
	}
	return true
}

// ---- YAML 取值（kubelet-config.yaml 那几行）----

// yamlScalar 取 `key: value` 的 value（如 clientCAFile / cgroupDriver）。
func yamlScalar(env *Env, path, key string) string {
	for _, line := range strings.Split(env.ReadText(path), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, key+":") {
			return nthField(t, 2)
		}
	}
	return ""
}

// yamlBool 判定 `key: true`（如 protectKernelDefaults / serverTLSBootstrap）。
func yamlBool(env *Env, path, key string) bool {
	for _, line := range strings.Split(env.ReadText(path), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, key+":") {
			continue
		}
		if strings.TrimSpace(strings.TrimPrefix(t, key+":")) == "true" {
			return true
		}
	}
	return false
}

// cdiDirs 返回存在的 CDI 目录（顺序固定，便于报告逐行核对）。
func cdiDirs(env *Env) []string {
	var out []string
	for _, d := range []string{"/etc/cdi", "/var/run/cdi"} {
		if env.DirExists(d) {
			out = append(out, d)
		}
	}
	return out
}

// ---- 小工具 ----

// firstLine 取第一行（命令输出可能多行，取第一条就是"这一个值"）。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// nthField 取空白分隔的第 n 个字段（1 起算）；越界返回空串。
func nthField(s string, n int) string {
	fields := strings.Fields(s)
	if n < 1 || len(fields) < n {
		return ""
	}
	return fields[n-1]
}

// countLinesContaining 数包含子串的行数（等价 `grep -c`）。
func countLinesContaining(text, sub string) int {
	n := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, sub) {
			n++
		}
	}
	return n
}

// presentFlag 把布尔判据转成采集层的三态字面量。
func presentFlag(ok bool) string {
	if ok {
		return "1"
	}
	return "0"
}
