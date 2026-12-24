package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// nodeReader 是"读集群里的 Node 对象"这一个能力。
//
// 为什么要抽成接口而不是直接用 *cluster.Client：hub 需要的是**读节点**，不是"一整套
// 集群客户端"。接口让"清单里写 node 名"与"冷却判据"这两条路径可以单独测——而它们
// 恰恰是判据最容易写错的地方（读不到时的处置、地址反查的顺序）。
// 真机路径仍然只有一份实现（*cluster.Client）。
type nodeReader interface {
	Node(ctx context.Context, name string) (*corev1.Node, error)
	NodeByIP(ctx context.Context, ip string) (*corev1.Node, error)
}

// nodePruneClient 是"读一个 Node 对象 + 删一个 Node 对象"这两个能力。
//
// 为什么要单独一个接口：这是 hub 唯一会**主动改动集群侧状态**的地方（删掉一条陈旧登记），
// 判据（同名对象是不是这台机器的、它还在不在跑）必须能在单测里逐条摆出来；
// 而"读"与"删"必须成对出现——只给读的能力就不该有人去删。
type nodePruneClient interface {
	Node(ctx context.Context, name string) (*corev1.Node, error)
	DeleteNode(ctx context.Context, name string) error
	// 源集群侧还有两样东西随"这台机器曾经在这里"一起留下（契约 §2.3 把三样都点名了）：
	// CiliumNode（cilium-operator 在 Node 对象被删后一般会自己收，但真机上不一定及时）与
	// 这台机器的 CSR（`system:node:<名字>` 用户名下的那些，含 kubelet-serving）。
	CiliumNode(ctx context.Context, name string) (cluster.CiliumNodeInfo, error)
	DeleteCiliumNode(ctx context.Context, name string) error
	CSRs(ctx context.Context) ([]certv1.CertificateSigningRequest, error)
	DeleteCSR(ctx context.Context, name string) error
}

// 本文件是 hub 读**集群侧事实**的唯一入口：就绪核对要读源集群的 `Node` 对象
// （地址解析、年龄=冷却判据），切片2 的参数装配还要读控制面配置。
//
// 为什么不在启动时就把所有集群客户端建好：那会把"某个集群的 kubeconfig 坏了"
// 变成"整个 hub 起不来"——而 hub 起来之后仍能服务别的集群、仍能接受提交（那一台会被
// 就绪核对按台跳过）。**能力缺失要落在具体动作上，不要落在进程启动上。**

// clusterTimeout 是单次集群 API 调用的上限。
//
// 就绪核对处在"人按下回车"的路径上：它慢 30 秒与失败一样糟（运维会以为卡住）。
// 3 秒足够一个健康的控制面应答一次 GET；不够就是那个集群有问题，该报出来。
const clusterTimeout = 3 * time.Second

type cachedClusterClient struct {
	cli     *cluster.Client
	path    string
	modTime time.Time
	size    int64
}

type clusterCache struct {
	mu      sync.Mutex
	clients map[string]cachedClusterClient
}

func newClusterCache() *clusterCache {
	return &clusterCache{clients: map[string]cachedClusterClient{}}
}

// client 返回某个集群的客户端（按集群名与 kubeconfig 文件 (ModTime, Size) 缓存）。
//
// 不永久缓存错误：文件缺失或损坏修复后，下一次调用立即重建恢复，无需重启 hub；
// 文件被轮换/修改（ModTime 或 Size 变化）时自动重载；文件被删或重载失败时立即清理旧缓存。
// 缓存 key 是集群名，集群名来自注册表（已校验过不含路径分隔符）。
func (c *clusterCache) client(cfg rolecfg.Hub, name string) (*cluster.Client, error) {
	path, err := cfg.KubeconfigPath(name)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st, err := os.Stat(path)
	if err != nil {
		delete(c.clients, name)
		return nil, kubeconfigReadError(name, path, err)
	}
	if entry, ok := c.clients[name]; ok &&
		entry.path == path &&
		entry.size == st.Size() &&
		entry.modTime.Equal(st.ModTime()) {
		return entry.cli, nil
	}
	cli, st2, err := buildClusterClientAt(cfg, name, path)
	if err != nil {
		delete(c.clients, name)
		return nil, err
	}
	c.clients[name] = cachedClusterClient{
		cli:     cli,
		path:    path,
		modTime: st2.ModTime(),
		size:    st2.Size(),
	}
	return cli, nil
}

// ClusterClient 构造某个**登记集群**的完整客户端。
//
// 导出的原因只有一个：`nodes --discover` 要在命令行侧列集群的 Node——而"怎么找到这个集群的
// kubeconfig、用哪个 context、限速多少"必须与 hub 内部**逐字同一份**判断（这里是唯一实现）。
// 两处各写一遍的结果，是"命令行看到的节点"与"hub 看到的节点"在某次配置调整后悄悄分叉。
func ClusterClient(cfg rolecfg.Hub, name string) (*cluster.Client, error) {
	return buildClusterClient(cfg, name)
}

func buildClusterClient(cfg rolecfg.Hub, name string) (*cluster.Client, error) {
	path, err := cfg.KubeconfigPath(name)
	if err != nil {
		return nil, err
	}
	cli, _, err := buildClusterClientAt(cfg, name, path)
	return cli, err
}

func buildClusterClientAt(cfg rolecfg.Hub, name, path string) (*cluster.Client, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, kubeconfigReadError(name, path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, nil, kubeconfigReadError(name, path, err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, kubeconfigReadError(name, path, err)
	}
	cli, err := cluster.New(cluster.Options{
		Name:       name,
		Kubeconfig: data,
		// 按集群名选 context：一份多集群的 kubeconfig 会被复制成每个集群一份，
		// current-context 指向谁完全看源文件（见 cluster.Options.Context）。
		Context: name,
		Timeout: clusterTimeout,
		// 限速来自配置（limits.apiQPS/apiBurst）：client-go 默认 5 QPS 会让"50 台的批次"
		// 看起来像卡住，而不限速又会顶满 apiserver 的队列、连带拖慢已经进入窗口的节点。
		QPS:   cfg.Limits.APIQPS,
		Burst: cfg.Limits.APIBurst,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build the client for cluster %q: %w", name, err)
	}
	// 契约 §5.1：核对 kubeconfig 实际信任的 CA 公钥指纹与注册表登记的一致，防止文件放错集群。
	if err := verifyClusterCAFingerprint(cfg, name, path, cli); err != nil {
		return nil, nil, err
	}
	return cli, st, nil
}

func verifyClusterCAFingerprint(cfg rolecfg.Hub, name, path string, cli *cluster.Client) error {
	for _, rc := range cfg.Clusters {
		if rc.Name != name {
			continue
		}
		wantFP := nodefacts.NormalizeFingerprint(rc.CAFingerprint)
		if wantFP == "" {
			return nil
		}
		gotFP, err := cluster.FingerprintFromCertPEM(cli.CACertPEM())
		if err != nil {
			return fmt.Errorf("failed to compute CA fingerprint from kubeconfig %s for cluster %q: %w", path, name, err)
		}
		gotFP = nodefacts.NormalizeFingerprint(gotFP)
		if gotFP != wantFP {
			return fmt.Errorf("kubeconfig %s for cluster %q trusts CA %s, which does not match registered CA fingerprint %s", path, name, gotFP, wantFP)
		}
		return nil
	}
	return nil
}

func kubeconfigReadError(name, path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the registered kubeconfig for cluster %q is not at %s: first run `nodeferry config init <kubeconfig>` on the executor "+
			"to register it (the hub reads clusters only through registered credentials and does not SSH to the control plane)", name, path)
	}
	return fmt.Errorf("failed to read the registered kubeconfig %s for cluster %q: %w", path, name, err)
}

// sourceClient 取源集群的"读节点"能力；取不到时返回错误（调用方决定按台跳过还是整批拒绝）。
func (s *Server) sourceClient(name string) (nodeReader, error) {
	return s.sourceNodes(name)
}

// cachedTokenWriter 是生产路径：真实客户端同时满足 nodeReader 与 clusterTokenWriter。
//
// 同样要显式判错再返回（nil 指针塞进接口会得到"非 nil 的接口"，见 cachedSourceNodes）。
func (s *Server) cachedTokenWriter(name string) (clusterTokenWriter, error) {
	cli, err := s.clusters.client(s.cfg, name)
	if err != nil {
		return nil, err
	}
	return cli, nil
}

// cachedNodePruner 是生产路径：同一份集群客户端缓存，只是把接口收窄到"读+删 Node"。
// 同 cachedTokenWriter：必须先判错再返回，别把 nil 指针塞进接口。
func (s *Server) cachedNodePruner(name string) (nodePruneClient, error) {
	cli, err := s.clusters.client(s.cfg, name)
	if err != nil {
		return nil, err
	}
	return cli, nil
}

// podReader 是"列出调度到某节点上的 Pod"的能力（业务负载判据）。
type podReader interface {
	PodsOnNode(ctx context.Context, nodeName string) ([]corev1.Pod, error)
}

// cachedSourcePods 是生产路径：同一份集群客户端缓存，收窄到"列 Pod"。同样必须先判错再返回。
func (s *Server) cachedSourcePods(name string) (podReader, error) {
	cli, err := s.clusters.client(s.cfg, name)
	if err != nil {
		return nil, err
	}
	return cli, nil
}

// cachedSourceNodes 是生产路径：按集群名从缓存里取客户端。
//
// 注意这里**必须显式判错再返回**，不能写成 `return s.clusters.client(...)`：
// 失败时那个 *cluster.Client 是 nil，而把 nil 指针塞进接口会得到一个"非 nil 的接口"——
// 调用方 `if srcCli != nil` 会通过，然后在第一次方法调用时 panic。
// 这是 Go 里最典型的"判空判掉了却还是崩"的现场。
func (s *Server) cachedSourceNodes(name string) (nodeReader, error) {
	cli, err := s.clusters.client(s.cfg, name)
	if err != nil {
		return nil, err
	}
	return cli, nil
}

// cachedTargetVersion 是生产路径：从缓存里的集群客户端读目标 apiserver 版本。
// 读不到就返回错误，调用方（决策拍）失败关闭——版本门禁不能拿空值当通过。
func (s *Server) cachedTargetVersion(name string) (string, error) {
	cli, err := s.clusters.client(s.cfg, name)
	if err != nil {
		return "", err
	}
	return cli.ServerVersion()
}

// ciliumReader 是 Cilium 判据要的两项读取（生产路径 = *cluster.Client；单测换成假的）。
type ciliumReader interface {
	CiliumNode(ctx context.Context, name string) (cluster.CiliumNodeInfo, error)
	CiliumPool(ctx context.Context) (cluster.CiliumPool, error)
}

// ciliumRegisterWait 是 verify 等 cilium-agent 注册 CiliumNode 的上限：join 后节点仍 NotReady（真机 2–17 秒），注册通常几十秒内完成。
// ciliumRegisterPoll 是重读间隔。两者只为让测试缩短，不是配置项。
var (
	ciliumRegisterWait = 90 * time.Second
	ciliumRegisterPoll = 2 * time.Second
)

// cachedCiliumReader 是生产路径：从缓存里取集群客户端。同样必须先判错再返回（见 cachedSourceNodes）。
func (s *Server) cachedCiliumReader(name string) (ciliumReader, error) {
	cli, err := s.clusters.client(s.cfg, name)
	if err != nil {
		return nil, err
	}
	return cli, nil
}

// awaitCiliumNode 读 CiliumNode。只有"对象不存在"（尚未注册）才在 ciliumRegisterWait 之内按
// ciliumRegisterPoll 重读；读取出错与"已存在"原样返回，由调用方立即判定，不等待。
// 等满仍不存在 → (Exists=false, nil)；ctx 取消 → 立即返回 ctx 错误。
func (s *Server) awaitCiliumNode(ctx context.Context, cli ciliumReader, nodeName string) (cluster.CiliumNodeInfo, error) {
	deadline := time.Now().Add(ciliumRegisterWait)
	for attempt := 1; ; attempt++ {
		info, err := cli.CiliumNode(ctx, nodeName)
		wait := min(ciliumRegisterPoll, time.Until(deadline))
		if err != nil || info.Exists || wait <= 0 {
			return info, err
		}
		s.log.Debug("CiliumNode not registered yet; waiting for cilium-agent", "node", nodeName, "attempt", attempt, "wait", wait.String())
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return cluster.CiliumNodeInfo{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// cachedCiliumCheck 是生产路径：读目标集群的 CiliumNode 与 IPAM 池，判节点地址块归属。
// 返回问题清单；空 = 通过。读不到一律失败关闭，不猜"没有地址块"。
func (s *Server) cachedCiliumCheck(ctx context.Context, clusterName, nodeName string) []string {
	cli, err := s.ciliumReaders(clusterName)
	if err != nil {
		return []string{"cannot read target cluster for Cilium IPAM check: " + err.Error()}
	}
	info, err := s.awaitCiliumNode(ctx, cli, nodeName)
	if err != nil {
		return []string{"cannot read CiliumNode " + nodeName + " in the target cluster: " + err.Error()}
	}
	if !info.Exists {
		return []string{fmt.Sprintf("CiliumNode %s still not registered by cilium-agent after waiting %s", nodeName, ciliumRegisterWait)}
	}
	if len(info.IPAMPodCIDRs) == 0 {
		return []string{"CiliumNode " + nodeName + " has no ipam.podCIDRs: cannot verify the node address block"}
	}
	pool, err := cli.CiliumPool(ctx)
	if err != nil {
		return []string{"cannot read target cluster Cilium IPAM pool: " + err.Error()}
	}
	for _, cidr := range info.IPAMPodCIDRs {
		if err := cluster.PoolContains(pool.CIDR, pool.MaskSize, cidr); err != nil {
			return []string{fmt.Sprintf("Cilium IPAM block %s does not belong to target pool %s: %v", cidr, pool.CIDR, err)}
		}
	}
	return nil
}
