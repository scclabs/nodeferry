// Package nodefacts 采集节点本地的运行时事实。
//
// 设计要点：
//   - **一次 SSH 往返**取全部事实（bash 版按检查项来回连，慢且易错）；
//   - 事实以 key<TAB>value 输出，Go 侧严格解析：缺关键项直接报错，而不是像 bash 那样
//     "变量为空 → 比较通过"（那正是假绿灯的成因）；
//   - 证书只在节点上 base64 取出 PEM，**解析与指纹计算全在 Go 里做**，不依赖节点 openssl。
package nodefacts

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/sshx"
)

// Executor 是采集所需的 SSH 能力（RunScript 执行内嵌的只读采集脚本）。
type Executor interface {
	Run(ctx context.Context, host string, argv ...string) (sshx.Result, error)
	RunScript(ctx context.Context, host, script string) (sshx.Result, error)
}

// Facts 是单台节点的本地事实。
type Facts struct {
	Host           string    `json:"host"`
	Hostname       string    `json:"hostname"`
	CollectedAt    time.Time `json:"collectedAt"`
	KubeletState   string    `json:"kubeletState"` // active / inactive / failed / unknown
	DiskFreeMB     int       `json:"diskFreeMB"`
	StagingMB      int       `json:"stagingMB"`
	IdentityStores []string  `json:"identityStores"`

	// CAFingerprint 是节点 /etc/kubernetes/ssl/ca.crt 的公钥 sha256（节点实际信任的集群 CA）。
	CAFingerprint string `json:"caFingerprint"`
	// KubeletConf 表示 /etc/kubernetes/kubelet.conf 存在：kubeadm join 真正写完身份的标志。
	// “有 CA 但没有它”= join 半途而废（kubeadm 先落 PKI 再写 kubelet.conf），
	// 因此它是“算不算已搬完”的第二个必要条件（见 internal/move/locate.go）。
	KubeletConf bool `json:"kubeletConf"`
	// BootstrapKubeletConf 表示 /etc/kubernetes/bootstrap-kubelet.conf 存在：引导残留。
	BootstrapKubeletConf bool `json:"bootstrapKubeletConf"`
	// ClientCertNotAfter / ClientCertCN 是 kubelet 实际加载的客户端证书信息。
	ClientCertNotAfter time.Time `json:"clientCertNotAfter"`
	ClientCertCN       string    `json:"clientCertCN"`
	// CertDaysLeft 为负数表示已过期。
	CertDaysLeft int `json:"certDaysLeft"`

	// ProxyUpstreams 是 nginx-proxy 的 upstream 列表（排序去重）。
	ProxyUpstreams []string `json:"proxyUpstreams"`
	// KubeletServer 是 kubelet.conf 里的 server（worker 通常为 https://localhost:6443）。
	KubeletServer string `json:"kubeletServer"`

	KubeletVersion    string `json:"kubeletVersion"`
	ContainerdVersion string `json:"containerdVersion"`
	RuncVersion       string `json:"runcVersion"`

	// Env 是环境类事实：与集群身份无关，只回答"这台机器是否满足前提条件"。
	// 判据与分级见 docs/requirements.md A/B/C/D。
	Env EnvFacts `json:"env"`

	// GPU 是 GPU 相关事实：普通节点上全为空/零，属正常。
	GPU GPUFacts `json:"gpu"`
}

// EnvFacts 是节点的环境类事实，全部来自只读命令。
type EnvFacts struct {
	CgroupVersion  string            `json:"cgroupVersion"` // 期望 cgroup2fs
	KernelRelease  string            `json:"kernelRelease"` // uname -r
	SwapOn         int               `json:"swapOn"`        // 开启 swap 的设备数，-1 表示无法判定
	NftOK          bool              `json:"nftOk"`
	HostResolvable bool              `json:"hostResolvable"`
	Sysctl         map[string]string `json:"sysctl"` // 关键内核参数的实际值

	ContainerdActive        bool   `json:"containerdActive"`
	ContainerdEnabled       bool   `json:"containerdEnabled"`
	ContainerdSystemdCgroup bool   `json:"containerdSystemdCgroup"`
	ContainerdConfigPath    string `json:"containerdConfigPath"`
	ContainerdSandbox       string `json:"containerdSandbox"`
	ContainerdRunc          string `json:"containerdRunc"`
	RuncOK                  bool   `json:"runcOk"`
	RegistryMirror          bool   `json:"registryMirror"`

	CNIBins       []string `json:"cniBins"`
	CNIConfDir    bool     `json:"cniConfDir"`
	ProxyManifest bool     `json:"proxyManifest"`
	ProxyImage    string   `json:"proxyImage"`
	// ProxyImageLocal 是"这个代理镜像是否已在节点本地"：`1` 在、`0` 不在、`unknown` 判不了
	// （节点上没有 crictl）；镜像都没读出来时为空串。
	// 为什么值得单独探测：渲染出的静态 Pod 是 imagePullPolicy: IfNotPresent，本地有就不会联网；
	// 本地没有时 kubelet 会在 join 那一刻去拉它——那正好落在不可逆窗口里。
	ProxyImageLocal string `json:"proxyImageLocal"`

	KubeadmVersion        string `json:"kubeadmVersion"`
	KubeletUnitBin        string `json:"kubeletUnitBin"`
	KubeletEnv            bool   `json:"kubeletEnv"`
	KubeletConfig         bool   `json:"kubeletConfig"`
	KubeletClientCAFile   string `json:"kubeletClientCaFile"`
	KubeletCgroupDriver   string `json:"kubeletCgroupDriver"`
	ProtectKernelDefaults bool   `json:"protectKernelDefaults"`
	ServerTLSBootstrap    bool   `json:"serverTlsBootstrap"`
	// PkiLayout 是 readlink -f /etc/kubernetes/pki 的结果：kubespray 下应是 /etc/kubernetes/ssl。
	PkiLayout string `json:"pkiLayout"`
}

// GPUFacts 是节点的 GPU 相关事实，全部只读。
// 它们回答的是“目标集群的 GPU Operator 会不会动这台机器的驱动”。
type GPUFacts struct {
	Devices    int `json:"devices"`    // /dev/nvidia* 的个数
	PCIDevices int `json:"pciDevices"` // lspci 里 NVIDIA(10de) 设备的个数
	// NvidiaSMI 是 nvidia-smi 的路径；为空表示宿主上没有它。
	// 这是分水岭：目标集群 operator 会在宿主上跑 nvidia-smi，成功就判 pre-installed 不碰驱动，
	// 失败则会 cordon/drain 后 rmmod 并重装驱动。
	NvidiaSMI     string `json:"nvidiaSmi"`
	DriverVersion string `json:"driverVersion"`
	MIGInstances  int    `json:"migInstances"`
	// DriverState 表示存在 /run/nvidia/nvidia-driver.state：驱动由容器安装（/run 是 tmpfs，重启会丢）。
	DriverState  bool   `json:"driverState"`
	DriverRefcnt string `json:"driverRefcnt"`
	// DeviceSockets 是 /var/lib/kubelet/device-plugins/ 下的 socket 名：新 kubelet 会把它们清掉并重新注册。
	DeviceSockets []string `json:"deviceSockets"`
	// NvidiaDropin / NvidiaRuntimeTOML / CDIDirs 是宿主上的运行时残留。
	NvidiaDropin      bool     `json:"nvidiaDropin"`
	NvidiaRuntimeTOML bool     `json:"nvidiaRuntimeToml"`
	CDIDirs           []string `json:"cdiDirs"`
}

// collectScript 是唯一在节点上执行的脚本：只读、幂等、不依赖 openssl。
const collectScript = `set -u
b64() { [ -r "$1" ] && base64 -w0 "$1" 2>/dev/null || true; }
kv() { printf '%s\t%s\n' "$1" "$2"; }
kv hostname "$(hostname 2>/dev/null)"
kv kubelet_state "$(systemctl is-active kubelet 2>/dev/null || true)"
kv disk_free_mb "$(df -Pm / 2>/dev/null | awk 'NR==2{print $4}')"
kv staging_mb "$(du -sm __TOOLS_STAGING__ 2>/dev/null | cut -f1)"
kv identities "$(ls /etc/kubernetes-identities 2>/dev/null | tr '\n' ',')"
kv ca_b64 "$(b64 /etc/kubernetes/ssl/ca.crt)"
# 身份文件是否完整，是“算不算已搬完”的判据（见 internal/move/locate.go）：只看 CA 不够。
kv kubelet_conf "$([ -r /etc/kubernetes/kubelet.conf ] && echo 1 || echo 0)"
kv bootstrap_conf "$([ -r /etc/kubernetes/bootstrap-kubelet.conf ] && echo 1 || echo 0)"
kv client_b64 "$(b64 /var/lib/kubelet/pki/kubelet-client-current.pem)"
kv upstreams "$(awk '/^[[:space:]]*server[[:space:]]+[0-9.]+:6443/ {for(i=1;i<=NF;i++) if ($i ~ /:6443;?$/) {gsub(/;/,"",$i); print $i}}' /etc/nginx/nginx.conf 2>/dev/null | cut -d: -f1 | sort -u | tr '\n' ',')"
kv kubelet_server "$(awk '/^[[:space:]]*server:/{print $2; exit}' /etc/kubernetes/kubelet.conf 2>/dev/null)"
kv kubelet_version "$(kubelet --version 2>/dev/null | awk '{print $2}')"
kv containerd_version "$(containerd --version 2>/dev/null | awk '{print $3}')"
kv runc_version "$(runc --version 2>/dev/null | head -1 | awk '{print $3}')"
# ---- 环境类事实：前提条件门禁的判据（见 docs/requirements.md A/B/C/D）----
# 全部只读；不要在这里增加任何写入、重启或卸载动作。
kc=/etc/kubernetes/kubelet-config.yaml
cc=/etc/containerd/config.toml
kv cgroup_version "$(stat -fc %T /sys/fs/cgroup 2>/dev/null)"
kv kernel_release "$(uname -r 2>/dev/null)"
kv swap_on "$(command -v swapon >/dev/null 2>&1 && swapon --show=NAME --noheadings 2>/dev/null | wc -l | tr -d ' ' || echo unknown)"
kv nft_ok "$(command -v nft >/dev/null 2>&1 && echo 1 || echo 0)"
kv host_resolvable "$(getent hosts "$(hostname)" >/dev/null 2>&1 && echo 1 || echo 0)"
kv sysctl "$(for k in net.ipv4.ip_forward net.bridge.bridge-nf-call-iptables net.bridge.bridge-nf-call-arptables net.bridge.bridge-nf-call-ip6tables kernel.keys.root_maxbytes kernel.keys.root_maxkeys kernel.panic kernel.panic_on_oops vm.overcommit_memory vm.panic_on_oom; do printf '%s=%s;' "$k" "$(sysctl -n "$k" 2>/dev/null)"; done)"
kv containerd_active "$(systemctl is-active containerd 2>/dev/null || true)"
kv containerd_enabled "$(systemctl is-enabled containerd 2>/dev/null || true)"
kv containerd_systemd_cgroup "$(grep -Eq '^[[:space:]]*SystemdCgroup[[:space:]]*=[[:space:]]*true' "$cc" 2>/dev/null && echo 1 || echo 0)"
# 三个值先取出来复用：既省掉重复的 awk，也让 registry_mirror 的判据与报告出去的值同源。
_cc_config_path="$(awk -F'"' '/^[[:space:]]*config_path/{print $2; exit}' "$cc" 2>/dev/null)"
_cc_sandbox="$(awk -F'"' '/^[[:space:]]*sandbox[[:space:]]*=/{print $2; exit}' "$cc" 2>/dev/null)"
# 从 image: 之后取，而不是取行内第 2 个字段：YAML 列表写法（短横线 + image:）下第 2 个字段
# 是 image: 本身。与 collect.go 的 proxyImageFromManifest 同步修，两条路径判据必须一致。
_proxy_image="$(awk '/image:/{sub(/^[^:]*image:[[:space:]]*/,""); print $1; exit}' /etc/kubernetes/manifests/nginx-proxy.yml 2>/dev/null)"
_certsd="${_cc_config_path:-/etc/containerd/certs.d}"
kv containerd_config_path "$_cc_config_path"
kv containerd_sandbox "$_cc_sandbox"
kv containerd_runc "$(awk -F'"' '/^[[:space:]]*BinaryName/{print $2; exit}' "$cc" 2>/dev/null)"
# "配置里写了 runc"不等于"runc 可执行"：单独探测，避免假绿灯。
kv runc_ok "$(r=$(awk -F'"' '/^[[:space:]]*BinaryName/{print $2; exit}' "$cc" 2>/dev/null); [ -n "$r" ] && [ -x "$r" ] && echo 1 || echo 0)"
# 镜像加速的判据：**真正会被拉取的镜像前缀**（pause/sandbox 与代理镜像）在 certs.d 根下
# 是否都有 hosts.toml。写死 registry.k8s.io 是错的：真机 certs.d 下是 nvcr.io、私有前缀、
# docker.io、quay.io —— 检查的那个不存在（假阴性，硬失败整批），真正被引用的一个都没查
# （假阳性，放行后卡在不可逆窗口里）。certs.d 根取自 config.toml 的 config_path。
#
# 本段是**旧 SSH 路径**的采集实现，随 U5 与整份脚本一起删除；新 agent 用 Go 原生采集
# （internal/nodefacts/collect.go）。在删除之前，两条路径的判据必须一致。
# 镜像前缀规则与 docker 一致：没有 / 或首段不含 . : 且不是 localhost 的，都算 docker.io。
_registry_prefix() {
  case "$1" in
    */*) _p="${1%%/*}" ;;
    *) _p=docker.io ;;
  esac
  case "$_p" in
    *.*|*:*|localhost) printf '%s' "$_p" ;;
    *) printf '%s' docker.io ;;
  esac
}
_registry_mirror() {
  _n=0
  for _img in "$_cc_sandbox" "$_proxy_image"; do
    [ -n "$_img" ] || continue
    _n=$((_n + 1))
    [ -r "$_certsd/$(_registry_prefix "$_img")/hosts.toml" ] || return 1
  done
  # 一个被引用的镜像都取不到时不算就绪：证明不了的事不许当成就绪。
  [ "$_n" -gt 0 ]
}
kv registry_mirror "$(_registry_mirror && echo 1 || echo 0)"
kv cni_bins "$(ls /opt/cni/bin 2>/dev/null | tr '\n' ',')"
kv cni_conf_dir "$([ -d /etc/cni/net.d ] && echo 1 || echo 0)"
kv proxy_manifest "$([ -r /etc/kubernetes/manifests/nginx-proxy.yml ] && echo 1 || echo 0)"
kv proxy_image "$_proxy_image"
# 代理镜像在不在本地：不在 + 拉不到 = 代理起不来 = join 卡死。只读探测，判不了就报 unknown。
kv proxy_image_local "$(img="$_proxy_image"; [ -n "$img" ] || exit 0; command -v crictl >/dev/null 2>&1 || { echo unknown; exit 0; }; crictl -r unix:///run/containerd/containerd.sock inspecti "$img" >/dev/null 2>&1 && { echo 1; exit 0; }; crictl -r unix:///run/containerd/containerd.sock images 2>/dev/null | awk -v n="${img##*/}" 'index($0,n){f=1} END{print (f?"1":"0")}')"
kv kubeadm_version "$(kubeadm version -o short 2>/dev/null)"
kv kubelet_unit_bin "$(systemctl cat kubelet 2>/dev/null | sed -n 's/^ExecStart=\([^ ]*\).*/\1/p' | head -1)"
kv kubelet_env "$([ -r /etc/kubernetes/kubelet.env ] && echo 1 || echo 0)"
kv kubelet_config "$([ -r "$kc" ] && echo 1 || echo 0)"
kv kubelet_client_ca "$(awk '/^[[:space:]]*clientCAFile:/{print $2; exit}' "$kc" 2>/dev/null)"
kv kubelet_cgroup_driver "$(awk '/^[[:space:]]*cgroupDriver:/{print $2; exit}' "$kc" 2>/dev/null)"
kv kubelet_protect_kernel "$(grep -Eq '^[[:space:]]*protectKernelDefaults:[[:space:]]*true' "$kc" 2>/dev/null && echo 1 || echo 0)"
kv kubelet_server_tls_bootstrap "$(grep -Eq '^[[:space:]]*serverTLSBootstrap:[[:space:]]*true' "$kc" 2>/dev/null && echo 1 || echo 0)"
kv pki_layout "$(readlink -f /etc/kubernetes/pki 2>/dev/null)"
# ---- GPU 事实：只回答“有没有 GPU、宿主驱动是什么形态”----
# 它们决定目标集群的 GPU Operator 会不会 rmmod 重装宿主驱动（见 docs/compatibility.md）。
kv gpu_devices "$(ls /dev/nvidia[0-9]* 2>/dev/null | wc -l | tr -d ' ')"
kv gpu_pci "$(lspci -nn 2>/dev/null | grep -c '\[10de:')"
kv gpu_smi "$(command -v nvidia-smi 2>/dev/null)"
kv gpu_driver "$(nvidia-smi --query-gpu=driver_version --format=csv,noheader 2>/dev/null | head -1)"
kv gpu_mig "$(nvidia-smi -L 2>/dev/null | grep -c 'MIG')"
kv gpu_driver_state "$([ -f /run/nvidia/nvidia-driver.state ] && echo 1 || echo 0)"
kv gpu_refcnt "$(cat /sys/module/nvidia/refcnt 2>/dev/null)"
kv device_plugins "$(ls /var/lib/kubelet/device-plugins/ 2>/dev/null | tr '\n' ',')"
kv nvidia_dropin "$([ -f /etc/containerd/conf.d/99-nvidia.toml ] && echo 1 || echo 0)"
kv nvidia_runtime_toml "$([ -f /etc/nvidia-container-runtime/config.toml ] && echo 1 || echo 0)"
kv cdi_dirs "$([ -d /etc/cdi ] && printf '%s,' /etc/cdi; [ -d /var/run/cdi ] && printf '%s,' /var/run/cdi)"
exit 0
`

// toolsStagingPlaceholder 是采集脚本里 staging 目录的占位符，由 collectScriptFor 替换。
//
// 为什么不在脚本里写死 /root/tools：工作目录现在由配置决定（默认 ~/.nodeferry/tools），
// 而且 `~` 只有远端自己知道该展开成什么。脚本是内嵌常量、不带参数，所以留一个占位符。
const toolsStagingPlaceholder = "__TOOLS_STAGING__"

// validateToolsDir 是 Collect 的入口门禁（纯函数，便于单测）：未展开的 `~` 直接拒绝。
//
// 放行的话后果很隐蔽：`du -sm '~/.nodeferry/tools/staging'` 只是量不到目录，
// staging_mb 变成 0，报告里看不出任何异常。
func validateToolsDir(toolsDir string) error {
	if toolsDir == "~" || strings.HasPrefix(toolsDir, "~/") {
		return fmt.Errorf("toolsDir %q 还是未展开的 `~`：应先按该主机的 $HOME 展开再采集事实", toolsDir)
	}
	return nil
}

// collectScriptFor 生成真正下发的采集脚本（纯函数，便于单测）。
//
// staging 路径来自配置，可能含空格或引号，一律 ShellQuote 后再拼进 `du -sm`；
// 空路径退化成 "/staging"（du 失败 → staging_mb 记 0），不会误报占用。
func collectScriptFor(toolsDir string) string {
	staging := strings.TrimRight(toolsDir, "/") + "/staging"
	return strings.Replace(collectScript, toolsStagingPlaceholder, sshx.ShellQuote(staging), 1)
}

// Collect 采集一台节点的事实。
//
// toolsDir 是**已解析**的远端工作目录（配置里的 `~` 已按该主机的 $HOME 展开，见
// internal/move/toolsdir.go）：它只用于报告 staging 占用。
func Collect(ctx context.Context, ex Executor, host, toolsDir string) (Facts, error) {
	if err := validateToolsDir(toolsDir); err != nil {
		return Facts{}, err
	}
	res, err := ex.RunScript(ctx, host, collectScriptFor(toolsDir))
	if err != nil {
		return Facts{}, err
	}
	kv, err := parseKV(res.Stdout)
	if err != nil {
		return Facts{}, fmt.Errorf("解析 %s 的采集输出: %w", host, err)
	}
	f := Facts{
		Host:         host,
		CollectedAt:  time.Now(),
		Hostname:     kv["hostname"],
		KubeletState: orUnknown(kv["kubelet_state"]),
		// 量不到即为 -1（未知），不要退回 0：0 在报告里长得像"磁盘满了"，
		// 而且 agent 的 Go 原生采集（collect.go）对同一事实用同一约定，两条路径必须一致。
		DiskFreeMB:           atoiOrUnknown(kv["disk_free_mb"]),
		StagingMB:            atoiOrUnknown(kv["staging_mb"]),
		IdentityStores:       splitCSV(kv["identities"]),
		ProxyUpstreams:       splitCSV(kv["upstreams"]),
		KubeletServer:        kv["kubelet_server"],
		KubeletConf:          flag(kv, "kubelet_conf"),
		BootstrapKubeletConf: flag(kv, "bootstrap_conf"),
		KubeletVersion:       kv["kubelet_version"],
		ContainerdVersion:    kv["containerd_version"],
		RuncVersion:          kv["runc_version"],
	}
	f.Env = parseEnvFacts(kv)
	f.GPU = parseGPUFacts(kv)

	// CA 指纹：节点上没有 ca.crt 时留空，由上层给出明确 FAIL（而不是静默通过）。
	if b64 := kv["ca_b64"]; b64 != "" {
		pemBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return f, fmt.Errorf("解码 %s 的 ca.crt: %w", host, err)
		}
		fp, err := FingerprintFromCertPEM(pemBytes)
		if err != nil {
			return f, fmt.Errorf("计算 %s 的 CA 指纹: %w", host, err)
		}
		f.CAFingerprint = fp
	}

	if b64 := kv["client_b64"]; b64 != "" {
		pemBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return f, fmt.Errorf("解码 %s 的客户端证书: %w", host, err)
		}
		cert, err := parseCert(pemBytes)
		if err != nil {
			return f, fmt.Errorf("解析 %s 的客户端证书: %w", host, err)
		}
		f.ClientCertNotAfter = cert.NotAfter
		f.ClientCertCN = cert.Subject.CommonName
		f.CertDaysLeft = int(time.Until(cert.NotAfter).Hours() / 24)
	}
	return f, nil
}

// FingerprintFromCertPEM 与 cluster 包同算法：证书公钥 DER 的 sha256。
//
// 归一化（`NormalizeFingerprint`）与计算放在同一个包里是有意的：指纹的**形态**与它的
// **算法**是同一件事的两半——注册表里存裸 hex，kubeadm 的 --discovery-token-ca-cert-hash
// 带 `sha256:` 前缀，两边比较前必须先同形。形态规则只许有一份，否则同一个 CA 会因为一个
// 前缀被判成"串了集群"（agent 的 join/verify 两个动作都吃过这个亏，各自写过一份）。
func FingerprintFromCertPEM(certPEM []byte) (string, error) {
	cert, err := parseCert(certPEM)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return "", fmt.Errorf("序列化公钥: %w", err)
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

// NormalizeFingerprint 把指纹归一成"裸 hex"（去 `sha256:` 前缀、去首尾空白、小写）。
//
// 比较指纹前必须先过这一步：同一个 CA 在不同来源里的形态不同（注册表存裸 hex，
// kubeadm 的 hash 带前缀），直接逐字比会把"同一个 CA"判成"串了集群"。
// 这里刻意只做形态归一、不做校验：长度/字符是否合法由调用方按需要判。
func NormalizeFingerprint(hash string) string {
	h := strings.TrimSpace(hash)
	h = strings.TrimPrefix(h, "sha256:")
	return strings.ToLower(strings.TrimSpace(h))
}

// KubeadmJoinTokenHashFromPEM 返回 kubeadm 的 --discovery-token-ca-cert-hash 值。
//
// 真机核对过（控制面实测，2026-10-24）：
//
//	kubeadm token create --print-join-command  → sha256:1f0c2d3e…（= 公钥 SPKI 的 sha256）
//	openssl x509 -pubkey | pkey -pubin -outform der | sha256sum → 同上
//	openssl x509 -outform der | sha256sum（证书整体 DER）      → sha256:9a8b7c6d…（**不是**这个）
//
// 也就是说这个值恰好等于注册表里用于识别集群的 CA 指纹（FingerprintFromCertPEM）。
// 早期实现误用"证书 DER 的 sha256"，被 target-prep 的
// "token 的 CA hash 不属于目标集群" 门禁当场拦下——门禁的作用正在于此。
func KubeadmJoinTokenHashFromPEM(certPEM []byte) (string, error) {
	fp, err := FingerprintFromCertPEM(certPEM)
	if err != nil {
		return "", err
	}
	return "sha256:" + fp, nil
}

func parseCert(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, errors.New("不是合法的 PEM 证书")
	}
	return x509.ParseCertificate(block.Bytes)
}

// parseKV 解析 key<TAB>value 行；值里允许出现 '='（只按第一个 TAB 切分）。
func parseKV(out string) (map[string]string, error) {
	kv := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		i := strings.IndexByte(line, '\t')
		if i < 0 {
			// 采集脚本偶发输出（如 systemctl 警告）不致命，但记录下来便于排查
			kv["__unparsed"] = strings.TrimSpace(kv["__unparsed"] + " | " + line)
			continue
		}
		kv[strings.TrimSpace(line[:i])] = line[i+1:]
	}
	if _, ok := kv["kubelet_state"]; !ok {
		return nil, fmt.Errorf("输出缺少 kubelet_state 字段（原始输出片段: %.120q）", out)
	}
	return kv, nil
}

func splitCSV(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.Split(strings.Trim(s, ","), ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseEnvFacts 把环境类 KV 组装成结构化事实。
func parseEnvFacts(kv map[string]string) EnvFacts {
	return EnvFacts{
		CgroupVersion:           kv["cgroup_version"],
		KernelRelease:           kv["kernel_release"],
		SwapOn:                  atoiOrUnknown(kv["swap_on"]),
		NftOK:                   flag(kv, "nft_ok"),
		HostResolvable:          flag(kv, "host_resolvable"),
		Sysctl:                  parsePairs(kv["sysctl"]),
		ContainerdActive:        kv["containerd_active"] == "active",
		ContainerdEnabled:       kv["containerd_enabled"] == "enabled",
		ContainerdSystemdCgroup: flag(kv, "containerd_systemd_cgroup"),
		ContainerdConfigPath:    kv["containerd_config_path"],
		ContainerdSandbox:       kv["containerd_sandbox"],
		ContainerdRunc:          kv["containerd_runc"],
		RuncOK:                  flag(kv, "runc_ok"),
		RegistryMirror:          flag(kv, "registry_mirror"),
		CNIBins:                 splitCSV(kv["cni_bins"]),
		CNIConfDir:              flag(kv, "cni_conf_dir"),
		ProxyManifest:           flag(kv, "proxy_manifest"),
		ProxyImage:              kv["proxy_image"],
		ProxyImageLocal:         kv["proxy_image_local"],
		KubeadmVersion:          kv["kubeadm_version"],
		KubeletUnitBin:          kv["kubelet_unit_bin"],
		KubeletEnv:              flag(kv, "kubelet_env"),
		KubeletConfig:           flag(kv, "kubelet_config"),
		KubeletClientCAFile:     kv["kubelet_client_ca"],
		KubeletCgroupDriver:     kv["kubelet_cgroup_driver"],
		ProtectKernelDefaults:   flag(kv, "kubelet_protect_kernel"),
		ServerTLSBootstrap:      flag(kv, "kubelet_server_tls_bootstrap"),
		PkiLayout:               kv["pki_layout"],
	}
}

// parseGPUFacts 组装 GPU 事实。普通节点上这些字段全为空/零，属正常。
func parseGPUFacts(kv map[string]string) GPUFacts {
	return GPUFacts{
		Devices:           atoiOrUnknown(kv["gpu_devices"]),
		PCIDevices:        atoiOrUnknown(kv["gpu_pci"]),
		NvidiaSMI:         strings.TrimSpace(kv["gpu_smi"]),
		DriverVersion:     strings.TrimSpace(kv["gpu_driver"]),
		MIGInstances:      atoiOrUnknown(kv["gpu_mig"]),
		DriverState:       flag(kv, "gpu_driver_state"),
		DriverRefcnt:      strings.TrimSpace(kv["gpu_refcnt"]),
		DeviceSockets:     splitCSV(kv["device_plugins"]),
		NvidiaDropin:      flag(kv, "nvidia_dropin"),
		NvidiaRuntimeTOML: flag(kv, "nvidia_runtime_toml"),
		CDIDirs:           splitCSV(kv["cdi_dirs"]),
	}
}

// flag 读采集脚本输出的布尔标记（1/0）。
func flag(kv map[string]string, key string) bool { return kv[key] == "1" }

// parsePairs 解析 "k=v;k=v;" 形式：采集脚本用它一次带回多个同类取值，
// 避免把 sysctl 的每个键铺成独立 KV 项。
func parsePairs(s string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(strings.Trim(s, ";"), ";") {
		if i := strings.IndexByte(part, '='); i > 0 {
			out[part[:i]] = part[i+1:]
		}
	}
	return out
}

// atoiOrUnknown 与 atoi 的区别：空值或非法值返回 -1（未知），而不是 0。
// 用于"取不到就必须是未知、不能默认为通过"的判据（如 swap 是否开启）。
func atoiOrUnknown(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return -1
	}
	return n
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return strings.TrimSpace(s)
}
