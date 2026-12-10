// Package cluster 是与集群 API 的唯一交互层，基于 client-go 类型化访问。
//
// 与 bash 版的关键差别：
//   - 不再 shell 调用 kubectl（不再有 jsonpath 引号被二次解析、版本差异、PATH 依赖）；
//   - CA 指纹由 Go 解析证书公钥后算 sha256，不依赖节点上的 openssl 与管道拼接；
//   - 登记 kubeconfig 直接读文件；控制面 IP 一律取自 API 的节点 InternalIP，不依赖 server 主机名。
package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ciliumNodeGVR 是 Cilium 的节点对象；用 dynamic client 访问，避免引入 Cilium 依赖。
var ciliumNodeGVR = schema.GroupVersionResource{Group: "cilium.io", Version: "v2", Resource: "ciliumnodes"}

// ControlPlaneKubeconfigPath 是控制面上管理员 kubeconfig 的默认位置。
const ControlPlaneKubeconfigPath = "/etc/kubernetes/admin.conf"

// Client 封装一套集群的 typed + dynamic 客户端。
type Client struct {
	name       string
	apiServer  string
	restConfig *rest.Config
	typed      kubernetes.Interface
	dynamic    dynamic.Interface
	// caFingerprint 是本 kubeconfig 信任的 CA 公钥 sha256（客户端实际信任的那份）。
	caFingerprint string
}

// Options 控制客户端构造。
type Options struct {
	// Name 是集群名（用于日志）。
	Name string
	// Kubeconfig 是 kubeconfig 文件内容。
	Kubeconfig []byte
	// ServerOverride 非空时覆盖 kubeconfig 里的 server（如 https://192.0.2.21:6443）。
	ServerOverride string
	// Context 非空时**按名字选 context**，而不是用文件里的 current-context。
	//
	// 为什么需要它：`config init` 会把一份多集群的 kubeconfig 复制成每个集群一份文件
	// （每份都含全部集群），此时 current-context 指向谁完全看源文件——hub 若依赖它，
	// 一次"动作打到另一个集群上"的现场就会没有任何线索。按集群名选 context 后，
	// 用哪个集群由**注册表里的名字**决定。
	Context string
	// Timeout 是单次请求超时。
	Timeout time.Duration
	// QPS / Burst 是客户端侧的限速（client-go 的令牌桶）。
	//
	// 之所以要可配：client-go 默认 5 QPS / 10 Burst，对"一次拉取全部节点 + 逐台签发 token"
	// 的执行机太慢（50 台的批次会看起来像卡住）；而不限速又会把 apiserver 的队列顶满，
	// 连带拖慢**已经进入不可逆窗口**的节点——那才是真正付不起的代价。
	// 0 表示用下面的兜底值（与旧实现一致）。
	QPS   int
	Burst int
}

const (
	// defaultQPS / defaultBurst 是没有配置时的兜底（与 U2 之前的巡检行为一致）。
	defaultQPS   = 50
	defaultBurst = 100
)

// New 从 kubeconfig 构造客户端。
func New(opts Options) (*Client, error) {
	if len(opts.Kubeconfig) == 0 {
		return nil, errors.New("cluster: kubeconfig is empty")
	}
	rc, err := restConfig(opts)
	if err != nil {
		return nil, err
	}
	if opts.ServerOverride != "" {
		rc.Host = opts.ServerOverride
	}
	if opts.Timeout > 0 {
		rc.Timeout = opts.Timeout
	}
	applyRateLimits(rc, opts.QPS, opts.Burst)

	fp, err := FingerprintFromRESTConfig(rc)
	if err != nil {
		return nil, err
	}
	typed, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, fmt.Errorf("build typed client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return nil, fmt.Errorf("build dynamic client: %w", err)
	}
	return &Client{
		name:          opts.Name,
		apiServer:     rc.Host,
		restConfig:    rc,
		typed:         typed,
		dynamic:       dyn,
		caFingerprint: fp,
	}, nil
}

// restConfig 从 kubeconfig 造 REST 配置；opts.Context 非空时按名字选 context。
func restConfig(opts Options) (*rest.Config, error) {
	if strings.TrimSpace(opts.Context) == "" {
		rc, err := clientcmd.RESTConfigFromKubeConfig(opts.Kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("parse kubeconfig: %w", err)
		}
		return rc, nil
	}
	raw, err := clientcmd.Load(opts.Kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parse kubeconfig: %w", err)
	}
	selected := opts.Context
	if _, ok := raw.Contexts[selected]; !ok {
		names := make([]string, 0, len(raw.Contexts))
		for name := range raw.Contexts {
			names = append(names, name)
		}
		sort.Strings(names)
		// 回退：文件里**只有一个 context** 时就用它。
		//
		// 为什么必须有这条回退：集群短名是**推导**出来的，而 context 名与文件路径毫无关系。
		// kubespray/kubeadm 的 kubeconfig 里集群名是 `cluster.local`（通用名，被 setup 的
		// genericNames 判为不能用），于是短名改用文件路径推导——`…/maas.conf` → `maas`；
		// 而它的 context 叫 `kubernetes-admin@cluster.local`。要求两者相等，等于让最普通的
		// kubeadm kubeconfig 永远用不了（真机 2026-11-15 踩过：`nodes --discover --in maas`
		// 与 `nodes --in maas --movable` 全都卡在这一句上）。
		//
		// 只在"只有一个 context"时回退：那时这个文件不可能是别的集群的（hub 只读按集群名
		// 取到的那个文件，见 hub.buildClusterClient）。多个 context 才是有歧义的输入——
		// 那需要人来指定，而不是让程序替他从 current-context 里猜（那正是 Options.Context
		// 想避免的：动作打到哪个集群不能由源文件决定）。
		if len(raw.Contexts) != 1 {
			return nil, fmt.Errorf("kubeconfig has no context %q (it must match the cluster name in the registry); the file has %s: "+
				"rename this cluster's context to %q (`kubectl config rename-context <old-name> %s`), "+
				"or leave only one context in this kubeconfig",
				opts.Context, strings.Join(names, " / "), opts.Context, opts.Context)
		}
		selected = names[0]
	}
	rc, err := clientcmd.NewNonInteractiveClientConfig(*raw, selected, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build client config for context %q: %w", selected, err)
	}
	return rc, nil
}

// applyRateLimits 把配置里的限速落到 rest.Config 上（抽出来是为了能单测这段判据）。
//
// 两条兜底都是**有意的宽容**：0/负数当"没配"用默认值；Burst < QPS 时对齐到 QPS。
// 为什么不在这里报错：这一层是"把参数变成客户端"，任何一个数值组合都不该让
// 整个集群客户端构造失败（那会让 hub 连排障都做不了）。给人看的配置校验在 rolecfg 里。
func applyRateLimits(rc *rest.Config, qps, burst int) {
	if qps <= 0 {
		qps = defaultQPS
	}
	if burst <= 0 {
		burst = defaultBurst
	}
	if burst < qps {
		// 令牌桶的 Burst 小于 QPS 会让"瞬时可用额度"比稳态还小，实际表现是请求被
		// 无谓地摊平（配反了）。
		burst = qps
	}
	rc.QPS = float32(qps)
	rc.Burst = burst
}

// Name 返回集群名。
func (c *Client) Name() string { return c.name }

// APIServer 返回实际连接的 API server 地址。
func (c *Client) APIServer() string { return c.apiServer }

// CAFingerprint 返回本 kubeconfig 信任的 CA 公钥 sha256。
func (c *Client) CAFingerprint() string { return c.caFingerprint }

// ReadyZ 返回 /readyz 的响应体（正常为 "ok"）。
func (c *Client) ReadyZ(ctx context.Context) (string, error) {
	body, err := c.typed.Discovery().RESTClient().Get().AbsPath("/readyz").DoRaw(ctx)
	if err != nil {
		return "", fmt.Errorf("readyz request failed: %w", err)
	}
	return string(body), nil
}

// ServerVersion 返回目标集群 apiserver 的版本（如 v1.36.4）。
// 用 apiserver 自己的版本而不是控制面节点的 kubelet 版本：
// skew 规则约束的是 kubelet ↔ apiserver。
func (c *Client) ServerVersion() (string, error) {
	info, err := c.typed.Discovery().ServerVersion()
	if err != nil {
		return "", fmt.Errorf("read apiserver version failed: %w", err)
	}
	// 合法 JSON 但缺 gitVersion 时不得返回空串当成功：版本门禁会把空值当作“目标版本不可用”放行。
	if strings.TrimSpace(info.GitVersion) == "" {
		return "", errors.New("apiserver version response has no gitVersion")
	}
	return info.GitVersion, nil
}

// GPUProviderDaemonSets 返回目标集群里可能提供 GPU 资源的 DaemonSet（`命名空间/名字`：
// GPU Operator 的 device plugin、裸 nvidia-device-plugin、DCGM 等）。
// 只读探测：它决定“平移后 nvidia.com/gpu 会不会回来”。
//
// 必须扫**全部**命名空间：NVIDIA GPU Operator 的 chart 默认装在自己的 `gpu-operator`
// 命名空间（真机上 `gpu-operator/nvidia-cuda-validator` 就是这么来的），只看 kube-system
// 会把“目标集群明明有供给方”读成“没有供给方”——那是一条风险告知，说反了直接影响
// “要不要把 GPU 节点搬过去”的判断（设计意图见
// docs/research/nodeferry-gpu-node-migration-nvidia-stack.md §10 第 2 条）。
func (c *Client) GPUProviderDaemonSets(ctx context.Context) ([]string, error) {
	list, err := c.typed.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list cluster DaemonSets failed: %w", err)
	}
	return gpuProviderDSNames(list.Items), nil
}

// gpuProviderDSNames 从 DaemonSet 列表里挑出 GPU 供给方（`命名空间/名字`）。纯函数，便于单测。
//
// 不按命名空间筛：GPU Operator 默认在 `gpu-operator`，裸 device plugin 常在 `kube-system`，
// 两者都是供给方（名字里带 nvidia/gpu/dcgm 即可，见 nameMatchesGPU）。
func gpuProviderDSNames(dss []appsv1.DaemonSet) []string {
	var out []string
	for _, ds := range dss {
		if nameMatchesGPU(ds.Name) {
			out = append(out, ds.Namespace+"/"+ds.Name)
		}
	}
	sort.Strings(out)
	return out
}

// gpuResourceName 是 device plugin 向 kubelet 注册的资源名。
const gpuResourceName = corev1.ResourceName("nvidia.com/gpu")

// GPUCapacityNodes 返回目标集群里**已经在卖** GPU 的节点（`节点名(nvidia.com/gpu=N)`）。
//
// 这是比 DaemonSet 名单更硬的一条证据：kubelet 的 allocatable 里有这个资源，说明确实
// 有 device plugin 注册成功了（见 Kubernetes Device Plugins 文档）。供给方用别的名字、
// 或不以 DaemonSet 形式部署时由它兜底，与上面那份研究文档里的两种探测方式是同一件事。
func (c *Client) GPUCapacityNodes(ctx context.Context) ([]string, error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	return gpuCapacityNodeNames(nodes), nil
}

// gpuCapacityNodeNames 从节点列表里挑出 allocatable 里**真在卖** nvidia.com/gpu 的（纯函数）。
// 资源名存在但数量为 0 不算：那只是插件注册过、现在没有可用设备。
func gpuCapacityNodeNames(nodes []corev1.Node) []string {
	var out []string
	for _, n := range nodes {
		if q, ok := n.Status.Allocatable[gpuResourceName]; ok && !q.IsZero() {
			out = append(out, fmt.Sprintf("%s(nvidia.com/gpu=%s)", n.Name, q.String()))
		}
	}
	sort.Strings(out)
	return out
}

// nameMatchesGPU 判断 DaemonSet 名字是否与 GPU 相关。
func nameMatchesGPU(name string) bool {
	lower := strings.ToLower(name)
	for _, kw := range []string{"nvidia", "gpu", "dcgm"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// Nodes 返回全部节点。
func (c *Client) Nodes(ctx context.Context) ([]corev1.Node, error) {
	list, err := c.typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	return list.Items, nil
}

// Node 返回单个节点；不存在时返回 (nil, nil)。
func (c *Client) Node(ctx context.Context, name string) (*corev1.Node, error) {
	n, err := c.typed.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read node %s: %w", name, err)
	}
	return n, nil
}

// NodeByIP 按内网 IP 找节点（只读）；不存在时返回 (nil, nil)。
//
// 用 IP 而不是名字是因为节点名可能已经不在集群里（刚被摘除/刚接入）。
func (c *Client) NodeByIP(ctx context.Context, ip string) (*corev1.Node, error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	for i := range nodes {
		if NodeInternalIP(nodes[i]) == ip {
			return &nodes[i], nil
		}
	}
	return nil, nil
}

// DeleteNode 删除节点对象（幂等：不存在视为成功）。
func (c *Client) DeleteNode(ctx context.Context, name string) error {
	err := c.typed.CoreV1().Nodes().Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete node %s: %w", name, err)
	}
	return nil
}

// DeleteSecret 删除指定命名空间下的 Secret（幂等：不存在视为成功）。
func (c *Client) DeleteSecret(ctx context.Context, namespace, name string) error {
	err := c.typed.CoreV1().Secrets(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Secret %s/%s: %w", namespace, name, err)
	}
	return nil
}

// CiliumNodeInfo 是 CiliumNode 的巡检所需信息。
type CiliumNodeInfo struct {
	Exists       bool
	IPAMPodCIDRs []string
	CreationTime time.Time
}

// CiliumNode 读取 CiliumNode（不存在时 Exists=false）。
func (c *Client) CiliumNode(ctx context.Context, name string) (CiliumNodeInfo, error) {
	u, err := c.dynamic.Resource(ciliumNodeGVR).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return CiliumNodeInfo{}, nil
		}
		return CiliumNodeInfo{}, fmt.Errorf("read CiliumNode %s: %w", name, err)
	}
	cidrs, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "ipam", "podCIDRs")
	return CiliumNodeInfo{
		Exists:       true,
		IPAMPodCIDRs: cidrs,
		CreationTime: u.GetCreationTimestamp().Time,
	}, nil
}

// DeleteCiliumNode 删除 CiliumNode（幂等）。
func (c *Client) DeleteCiliumNode(ctx context.Context, name string) error {
	err := c.dynamic.Resource(ciliumNodeGVR).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete CiliumNode %s: %w", name, err)
	}
	return nil
}

// PodsOnNode 返回调度到该节点上的 Pod（含 DaemonSet 与镜像 Pod，由调用方筛选）。
func (c *Client) PodsOnNode(ctx context.Context, nodeName string) ([]corev1.Pod, error) {
	list, err := c.typed.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + nodeName})
	if err != nil {
		return nil, fmt.Errorf("list Pods on node %s: %w", nodeName, err)
	}
	return list.Items, nil
}

// CSRs 返回全部证书签名请求。
func (c *Client) CSRs(ctx context.Context) ([]certv1.CertificateSigningRequest, error) {
	list, err := c.typed.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list CSRs: %w", err)
	}
	return list.Items, nil
}

// DeleteCSR 删除一个 CSR（幂等）。
func (c *Client) DeleteCSR(ctx context.Context, name string) error {
	err := c.typed.CertificatesV1().CertificateSigningRequests().Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete CSR %s: %w", name, err)
	}
	return nil
}

// CiliumPool 描述集群的 Cilium IPAM 池（来自 kube-system/cilium-config）。
type CiliumPool struct {
	IPAM     string // 例如 cluster-pool
	CIDR     string // 例如 10.244.0.0/13
	MaskSize int    // 例如 24
}

// CiliumPool 读取集群的 Cilium IPAM 配置。Cilium 在 cluster-pool 模式下自己给节点分配
// podCIDR 并写入 CiliumNode，**不读** kube-controller-manager 写的 Node.spec.podCIDR，
// 因此判断"节点拿到的地址块是否正确"必须以这里为准（真机已核对）。
func (c *Client) CiliumPool(ctx context.Context) (CiliumPool, error) {
	cm, err := c.typed.CoreV1().ConfigMaps("kube-system").Get(ctx, "cilium-config", metav1.GetOptions{})
	if err != nil {
		return CiliumPool{}, fmt.Errorf("read kube-system/cilium-config: %w", err)
	}
	pool := CiliumPool{
		IPAM: cm.Data["ipam"],
		CIDR: cm.Data["cluster-pool-ipv4-cidr"],
	}
	// 掩码必须显式配好：判据依赖它（"节点块落在池内 + 掩码一致"）。
	// 取不到就报错，而不是把 0 传下去让 PoolContains 静默跳过比较。
	raw := strings.TrimSpace(cm.Data["cluster-pool-ipv4-mask-size"])
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return CiliumPool{}, fmt.Errorf("cilium-config of cluster %s lacks a valid cluster-pool-ipv4-mask-size (currently %q): cannot verify the node address block mask",
			c.Name(), raw)
	}
	pool.MaskSize = n
	if pool.CIDR == "" {
		return CiliumPool{}, fmt.Errorf("cluster %s has no cluster-pool-ipv4-cidr configured (ipam=%s)", c.Name(), pool.IPAM)
	}
	return pool, nil
}

// PoolContains 校验 nodeCIDR 是否是 pool 内、且掩码长度为 maskSize 的合法网段。
// 纯函数，便于离线单测（形态与真机一致：pool /13、每节点掩码 24；示例 10.244.11.0/24 ✅）。
func PoolContains(pool string, maskSize int, nodeCIDR string) error {
	p, err := netip.ParsePrefix(strings.TrimSpace(pool))
	if err != nil {
		return fmt.Errorf("invalid pool CIDR %q: %w", pool, err)
	}
	n, err := netip.ParsePrefix(strings.TrimSpace(nodeCIDR))
	if err != nil {
		return fmt.Errorf("invalid node CIDR %q: %w", nodeCIDR, err)
	}
	// 掩码取不到时不得静默跳过：这条比较是"地址块是否正确"判据的一半。
	if maskSize <= 0 {
		return fmt.Errorf("cluster IPAM mask %d is invalid (must be > 0): the mask check must not be skipped when the value is unavailable", maskSize)
	}
	if n.Bits() != maskSize {
		return fmt.Errorf("node CIDR %s mask %d ≠ cluster IPAM mask %d", nodeCIDR, n.Bits(), maskSize)
	}
	if n.Bits() < p.Bits() {
		return fmt.Errorf("node CIDR %s is larger than pool %s", nodeCIDR, pool)
	}
	if !p.Contains(n.Masked().Addr()) {
		return fmt.Errorf("node CIDR %s is not inside cluster pool %s", nodeCIDR, pool)
	}
	return nil
}

// NodeInternalIP 返回节点的 InternalIP（没有则返回空串）。
func NodeInternalIP(n corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

// CACertPEM 返回 kubeconfig 里那份 CA 证书的 PEM。
//
// 它是**公开材料**（证书，不是私钥）——join 在"节点上 kubelet 读 CA 的路径与 kubeadm 写 CA 的
// 路径不是同一个文件"时要用它把 CA 落到位（真机 2026-11-14 的证书目录偏离缺陷，见
// docs/contracts/contract-actions.md §3）。New 里算指纹时已经把 CA 读进 restConfig.CAData。
func (c *Client) CACertPEM() []byte { return c.restConfig.CAData }

// FingerprintFromRESTConfig 计算 kubeconfig 信任的 CA 公钥 sha256。
func FingerprintFromRESTConfig(rc *rest.Config) (string, error) {
	if len(rc.CAData) == 0 {
		if rc.CAFile == "" {
			return "", errors.New("kubeconfig provides no CA (certificate-authority-data/file)")
		}
		data, err := os.ReadFile(rc.CAFile)
		if err != nil {
			return "", fmt.Errorf("read CA file %s: %w", rc.CAFile, err)
		}
		rc.CAData = data
	}
	return FingerprintFromCertPEM(rc.CAData)
}

// FingerprintFromCertPEM 解析证书并返回"公钥 DER 的 sha256"（小写十六进制）。
// 与 OpenSSH 的 `openssl x509 -pubkey | openssl pkey -pubin -outform der | sha256sum` 等价。
func FingerprintFromCertPEM(certPEM []byte) (string, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return "", errors.New("not a valid PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("parse certificate: %w", err)
	}
	der, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return "", fmt.Errorf("serialize public key: %w", err)
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

func trimSpace(s string) string {
	for len(s) > 0 {
		switch s[0] {
		case ' ', '\t', '\n', '\r':
			s = s[1:]
			continue
		}
		break
	}
	for len(s) > 0 {
		switch s[len(s)-1] {
		case ' ', '\t', '\n', '\r':
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}
