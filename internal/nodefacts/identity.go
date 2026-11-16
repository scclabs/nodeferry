package nodefacts

import (
	"context"
	"fmt"
	"path/filepath"
	"time"
)

// 本文件是**身份摘要**的采集：只回答"这台现在算谁的"，不回答"健不健康"。
//
// 它与 CollectFacts 的关系不是"另一份判据"，而是**同一份判据的极小子集**：两者共用
// collectIdentity 这一个实现（路径常量、CA 指纹算法、客户端证书解析都只此一处）。
// 为什么必须如此：采集侧与动作侧各写一遍身份的判据，就会出现"采集看到身份还在、
// purge 删的却是另一个路径"这类两处各自正确、合起来错的漂移——本仓库为此付过学费
// （见 internal/contract/locate.go 开头与 internal/agent/actions/cutover.go 的路径注释）。
//
// 为什么需要它：hub 要回答"节点属于哪套集群"，靠的只能是节点自报 + 执行机上的注册表。
// 完整 facts 要跑 kubelet/containerd/runc --version、df/du、nvidia-smi（见 CollectFacts），
// 而"归属"需要的只是几次文件读 + 一次 systemctl is-active——把完整采集塞进每次入网握手
// 是没道理的。

// Identity 是节点侧采集的极小事实集，随入网握手（Hello）上报给 hub。
//
// 它是**快照**：只说明"采集那一刻"节点上的形态。展示层必须把 CollectedAt 一起显示，
// 并明确它不代替受理时的就绪核对（identity 会被人工改动、也会在窗口内变化）。
type Identity struct {
	// CollectedAt 是采集时刻。
	CollectedAt time.Time `json:"collectedAt"`
	// CAFingerprint 是节点实际信任的集群 CA（/etc/kubernetes/ssl/ca.crt）公钥 sha256；
	// 读不到为空——"没有身份"与"身份读不到"在判定上都按"没有 CA 输入"处理。
	CAFingerprint string `json:"caFingerprint"`
	// KubeletConf 表示 kubeadm join 真正写完身份的标志文件在不在。
	KubeletConf bool `json:"kubeletConf"`
	// ClientCertCN 是 kubelet 实际加载的客户端证书 CN（读不到为空）。
	// 它与 kubeadm join 收尾、verify 用的是同一个量（agent/actions/join.go 的 identityComplete）。
	ClientCertCN string `json:"clientCertCN"`
	// KubeletActive 是 `systemctl is-active kubelet` 是否 active。
	// 它给"证书文件读不到但机器明显是健康的"留了一个出口（判据见 contract.Locate 的
	// completeIdentity）：两类误判的代价不对称，所以这里偏向保守。
	KubeletActive bool `json:"kubeletActive"`
	// ProxyUpstreams 是 nginx-proxy 的上游控制面地址（纯 IP、去重排序）。
	// 它回答的是"流量现在发给谁"，与 CA 回答的"信任谁"是两把独立的钥匙。
	ProxyUpstreams []string `json:"proxyUpstreams"`
	// JoinSpecPresent 表示本地还留着窗口凭据（<ToolsDir>/join-spec.json）。
	// 窗口凭据只在不可逆窗口内存在，因此它是"这台正在搬家"最直接的证据。
	JoinSpecPresent bool `json:"joinSpecPresent"`
}

// HasCollectedAt 表示这份摘要带没带采集时刻——"带没带"是上报纪律，不是采集结果。
//
// 为什么不能写成 CollectedAt.IsZero()：线格式里"没带"是 0，而 time.Unix(0, 0) 得到的是
// 1970-01-01，它**不是** Go 的零值 Time。用 IsZero 会把"这次声明没带时刻"读成"1970 年采的"，
// 之后每一次时刻比较都会给出一个看似合理的错误答案（2026-11-15 的修复里就踩到过）。
func (i Identity) HasCollectedAt() bool {
	return !i.CollectedAt.IsZero() && i.CollectedAt.Unix() > 0
}

// CollectIdentity 采集一台节点的身份摘要。
//
// 与 CollectFacts 同样采取"取不到就留空、不失败"的姿势：只有"文件在、内容不是合法 PEM"
// 才报错（那是真异常）；"文件不在"是正常状态（新机器上本来就没有 kubelet.conf）。
func CollectIdentity(ctx context.Context, env *Env, opts Options) (Identity, error) {
	if err := validateToolsDir(opts.ToolsDir); err != nil {
		return Identity{}, err
	}
	id, _, err := collectIdentity(ctx, env, opts.ToolsDir, opts.Host)
	return id, err
}

// identityExtras 是采集身份时顺带读到的、Facts 需要而摘要不带的量。
//
// 它存在的唯一理由是**别让 CollectFacts 为了这两样再读一遍**：两次 systemctl、两次解析同一张
// 证书，就是两处判据分叉的起点。
type identityExtras struct {
	// KubeletState 是 `systemctl is-active kubelet` 的原始输出（空 = 拿不到，Facts 记为 unknown）。
	KubeletState string
	// ClientCertNotAfter 是客户端证书的到期时刻；ClientCertOK 表示确实读到并解析成功。
	ClientCertNotAfter time.Time
	ClientCertOK       bool
}

// collectIdentity 是身份采集的**唯一实现**：CollectFacts 与 CollectIdentity 都走它。
//
// host 只用于错误消息（"计算 <host> 的 CA 指纹"），不参与采集——错误消息里没有主机名时，
// 批量采集出一个坏证书根本没人知道是哪台。
func collectIdentity(ctx context.Context, env *Env, toolsDir, host string) (Identity, identityExtras, error) {
	var x identityExtras
	x.KubeletState = env.Output(ctx, "systemctl", "is-active", "kubelet")
	id := Identity{
		CollectedAt:     time.Now(),
		KubeletConf:     env.FileExists(kubeletConfPath),
		KubeletActive:   x.KubeletState == "active",
		ProxyUpstreams:  nginxUpstreams(env),
		JoinSpecPresent: env.FileExists(filepath.Join(toolsDir, JoinSpecFileName)),
	}
	// CA 指纹：节点上没有 ca.crt 时留空，由上层给出明确 FAIL（而不是静默通过）。
	if pemBytes, ok := env.ReadFile(caCertPath); ok {
		fp, err := FingerprintFromCertPEM(pemBytes)
		if err != nil {
			return id, x, fmt.Errorf("compute the CA fingerprint of %s: %w", host, err)
		}
		id.CAFingerprint = fp
	}

	// 客户端证书：kubelet 实际加载的那张，CN 应为 system:node:<hostname>。
	if pemBytes, ok := env.ReadFile(clientCertPath); ok {
		cert, err := parseCert(pemBytes)
		if err != nil {
			return id, x, fmt.Errorf("parse the client certificate of %s: %w", host, err)
		}
		id.ClientCertCN = cert.Subject.CommonName
		x.ClientCertNotAfter = cert.NotAfter
		x.ClientCertOK = true
	}

	return id, x, nil
}
