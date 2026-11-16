// Package nodefacts 采集节点本地的运行时事实。
//
// 设计要点（U5 之后：agent 在节点本地直接采集，不再有 SSH 通道）：
//   - **一次采集拿到全部事实**（旧 SSH 版按检查项来回连，慢且易错）；
//   - 采集失败一律显式：缺关键项就报错，而不是像 bash 那样"变量为空 → 比较通过"
//     （那正是假绿灯的成因）；
//   - 证书只在节点上取出 PEM，**解析与指纹计算全在 Go 里做**，不依赖节点 openssl。
package nodefacts

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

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

	// JoinSpecPresent 表示节点上还留着窗口凭据（<ToolsDir>/join-spec.json）。
	//
	// 为什么它必须进事实：join 的收尾里有"删掉本地凭据"这一步，而收尾只在动作真的跑起来时
	// 才发生。上一次 join 中断在收尾之前（例如 kubeadm 已成功、收尾命令失败）时，节点已经是
	// 目标集群的**完整成员**——再跑一遍清单时决策拍会说"不需要 join"，于是删凭据这一步
	// 永远轮不到，明文 bootstrap token 就一直躺在节点上。这条事实就是那个例外。
	JoinSpecPresent bool `json:"joinSpecPresent"`
}

// Identity 把事实里"归属判据用到的那几个量"摘出来，形态与 Hello / ReportIdentity 上报的摘要一致。
//
// 为什么要有它（而不是让调用方自己拼）：归属判据的输入只有一组量，两处各拼一遍就会漂移——
// 漏掉 JoinSpecPresent 会把窗口内的机器判成"完整成员"，漏掉 ProxyUpstreams 会让"搬了一半"
// 看起来一切正常。CollectFacts 与 CollectIdentity 本来共用同一份采集（collectIdentity），
// 这里只是把同一份采集的产物换一个出口，作为"节点最近一次自报的身份"并入 hub 的在线视图。
func (f Facts) Identity() Identity {
	return Identity{
		CollectedAt:     f.CollectedAt,
		CAFingerprint:   f.CAFingerprint,
		KubeletConf:     f.KubeletConf,
		ClientCertCN:    f.ClientCertCN,
		KubeletActive:   f.KubeletState == "active",
		ProxyUpstreams:  f.ProxyUpstreams,
		JoinSpecPresent: f.JoinSpecPresent,
	}
}

// EnvFacts 是节点的环境类事实，全部来自只读命令。
type EnvFacts struct {
	CgroupVersion  string            `json:"cgroupVersion"` // want cgroup2fs
	KernelRelease  string            `json:"kernelRelease"` // uname -r
	SwapOn         int               `json:"swapOn"`        // number of swap devices enabled; -1 means undetermined
	NftOK          bool              `json:"nftOk"`
	HostResolvable bool              `json:"hostResolvable"`
	Sysctl         map[string]string `json:"sysctl"` // actual values of key kernel parameters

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
	Devices    int `json:"devices"`    // count of /dev/nvidia*
	PCIDevices int `json:"pciDevices"` // count of NVIDIA (10de) devices in lspci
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

// validateToolsDir 是 Collect 的入口门禁（纯函数，便于单测）：未展开的 `~` 直接拒绝。
//
// 放行的话后果很隐蔽：`du -sm '~/.nodeferry/tools/staging'` 只是量不到目录，
// staging_mb 变成 0，报告里看不出任何异常。
func validateToolsDir(toolsDir string) error {
	if toolsDir == "~" || strings.HasPrefix(toolsDir, "~/") {
		return fmt.Errorf("toolsDir %q is still an unexpanded `~`: expand it against this host's $HOME before collecting facts", toolsDir)
	}
	return nil
}

// fingerprintPrefix 是 kubeadm 那侧给指纹加的前缀（`--discovery-token-ca-cert-hash`）。
//
// 单独一个常量只为"加前缀"与"去前缀"用同一个字面量：两处各写一遍，改一处就会
// 悄悄让 join 的 token 门禁认不出自己的哈希。
const fingerprintPrefix = "sha256:"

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
		return "", fmt.Errorf("serialize public key: %w", err)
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
	// 前缀按**大小写无关**去：kubeadm 输出的是小写 `sha256:`，但人手从工单/工具里粘出来
	// 常常是大写。前缀与 hex 的大小写都不该改变"同一个 CA"这个事实。
	if len(h) >= len(fingerprintPrefix) && strings.EqualFold(h[:len(fingerprintPrefix)], fingerprintPrefix) {
		h = h[len(fingerprintPrefix):]
	}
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
	return fingerprintPrefix + fp, nil
}

func parseCert(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, errors.New("not a valid PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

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
