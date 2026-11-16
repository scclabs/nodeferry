package hub

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 本文件是**动作参数的纯装配**：把注册表里的集群描述、集群 API 里现取的凭据，
// 拼成契约 §2 定义的那几个参数结构。这里不碰 IO（除了参数里已经拿到的字节），
// 因此每一条判断都可以单测。
//
// 为什么要把"装配"和"下发"分开：装配错了（比如 verify 里下发控制面 IP 而不是
// localhost:6443）会让一台好机器报出**假失败**，而这正是 runbook §5 专门盯的一条。
// 分出来之后，"给什么值"是可以断言的，"值有没有送到"才是下一层的事。

// nodeLocalAPIServer 是节点本地 API 入口。
//
// 契约 §2.5 原文：`VerifyExpect.APIServer` 指的是**节点本地 API 入口**，
// 不是目标控制面地址——下发控制面 IP 会得到假失败（节点自己的 apiserver 只监听
// localhost 的时候，连控制面 IP 是连不上的）。
const nodeLocalAPIServer = "localhost:6443"

// joinTokenTTL 是引导 token 的有效期。
//
// 为什么是 2 小时而不是 kubeadm 的默认 24 小时：这张 token 的**唯一用途**是让本次
// 批次里的节点在窗口内加入目标集群，窗口本身只有几分钟。凭据活得越久，泄露面越大；
// 2 小时给"批次排队 + 单台卡住重试"留了充裕余量，又远短于一天。
const joinTokenTTL = 2 * time.Hour

// targetRefFor 把注册表里的目标集群翻成 `contract.TargetRef`。
//
// 为什么原样带上 ControlPlanes 与 CAFingerprint：agent 侧的 cutover 需要
// ① 用 ControlPlanes 算出要写进 nginx 代理的 upstream 列表（只给 APIServer 一个入口
// 会让节点只认一台控制面，那台挂了就再也切不回来）；② 用 CAFingerprint 在本地核对
// "我要加入的到底是哪个集群"。
func targetRefFor(to registry.Cluster) contract.TargetRef {
	return contract.TargetRef{
		Name:          to.Name,
		APIServer:     to.APIServer,
		CAFingerprint: strings.ToLower(strings.TrimSpace(to.CAFingerprint)),
		ControlPlanes: append([]string(nil), to.ControlPlanes...),
	}
}

// joinURLFor 是节点要加入的 API 地址，写成 **kubeadm 的端点形态 `host:port`**。
//
// 为什么不是 `https://host:port`：这份值唯一的消费者是 `kubeadm join <端点>`，
// 而 kubeadm 自己会补 `https://`——喂给它带 scheme 的地址会直接死在参数校验上：
//
//	discovery.bootstrapToken.apiServerEndpoint: Invalid value: "https://192.0.2.10:6443":
//	address https://192.0.2.10:6443: too many colons in address
//
// 这不是假想：2026-11-14 的真机验收里 `join` 就是这样失败的，而现场 `kubeadm join` 的
// 报错因为只收 stdout 而是一片空白（见 docs/acceptance/records/0.6.1-live.md）。
// 端点形态还有一个好处：`join-spec.json` 是窗口内**带外人工**也要照着敲的凭据，
// 里面的地址应当能直接粘进 kubeadm。
//
// 固定 `:6443`：kubeadm 的 join 走的就是 kube-apiserver 的默认端口，
// 注册表里的 apiServer 是**控制面 IP**（不含端口，见 registry 的校验）。
func joinURLFor(apiServer string) string {
	host := strings.TrimSpace(apiServer)
	// 归一化：旧版本下发过带 scheme 的地址，注册表里又只有裸 IP，两种输入都要出同一个结果。
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	if strings.Contains(host, ":") {
		return host
	}
	return host + ":6443"
}

// joinTokenHashFromFingerprint 由注册表里的 CA 指纹算出 kubeadm 的
// `--discovery-token-ca-cert-hash` 值。
//
// 为什么可以直接换算：这个 hash 的定义就是"CA 公钥 SPKI 的 sha256"，
// 与注册表里用于**识别集群身份**的指纹是同一个值（`nodefacts.KubeadmJoinTokenHashFromPEM`
// 的注释里有真机核对记录）。因此这里不需要再读一次集群——**少一次读就少一次
// "读到的和判据用的不是同一个东西"的机会**。
//
// 但格式必须显式检查：注册表里的指纹是 64 位小写 hex，kubeadm 要的是带
// `sha256:` 前缀的同一串。写错这里，节点会在 join 时报"证书指纹不匹配"，
// 而人会先去怀疑集群——所以宁可在这里就拦住。
func joinTokenHashFromFingerprint(fingerprint string) (string, error) {
	fp := strings.ToLower(strings.TrimSpace(fingerprint))
	fp = strings.TrimPrefix(fp, "sha256:")
	if fp == "" {
		return "", fmt.Errorf("the target cluster has no CA fingerprint: caFingerprint in the registry is empty, " +
			"cannot compute the CA certificate hash that join needs")
	}
	raw, err := hex.DecodeString(fp)
	if err != nil || len(raw) != 32 {
		return "", fmt.Errorf("the target cluster's CA fingerprint %q is not 64 lowercase hex characters: caFingerprint in the registry "+
			"should be the hex sha256 (re-run `nodeferry config init <kubeconfig>` to refresh it)", fingerprint)
	}
	return "sha256:" + fp, nil
}

// joinSpecFor 把"集群引用 + 刚签发的 token"拼成 `contract.JoinSpec`。
//
// ServerOverride 固定 `localhost:6443`：契约 §2.4 的 kubespray worker 约定是
// 节点本地入口，且 §2.5 明说**必须由 hub 显式下发**（空 = 不改写 kubelet.conf 的 server，
// 那不是我们想要的语义）。
func joinSpecFor(to registry.Cluster, tok cluster.BootstrapToken, caPEM []byte) (contract.JoinSpec, error) {
	hash, err := joinTokenHashFromFingerprint(to.CAFingerprint)
	if err != nil {
		return contract.JoinSpec{}, err
	}
	// CA PEM 是**自愈材料**（见 contract-actions.md §3），所以这里分两种处置，不混成一条：
	//
	//   - 没有（登记凭据里没读到）→ 只留痕、继续。正常布局的节点根本用不到它，为"少一份顺带的
	//     材料"拒绝一次搬运，代价比它换来的收益大得多（调用方的 joinSpecSummary 会打
	//     `caCertPem=无`，事后看得出是哪一次没带）；
	//   - 有但读不出来、或与注册表指纹对不上 → **拒绝整批**。这已经不是"少一份材料"，而是登记
	//     凭据与注册表打架：窗口还没开，此时停下比开完窗口再在节点上报错便宜得多。
	if len(caPEM) > 0 {
		pemFP, err := cluster.FingerprintFromCertPEM(caPEM)
		if err != nil {
			return contract.JoinSpec{}, fmt.Errorf("cannot read the CA in the registered credentials of target cluster %s: %w", to.Name, err)
		}
		if want := nodefacts.NormalizeFingerprint(to.CAFingerprint); want != "" && pemFP != want {
			return contract.JoinSpec{}, fmt.Errorf("the CA fingerprint %[2]s in the registered credentials of target cluster %[1]s does not match the registry %[3]s: "+
				"refusing to hand out a CA of unknown origin (fix the registry or re-run `nodeferry config init` first)", to.Name, pemFP, want)
		}
	}
	token := tok.Token()
	if strings.TrimSpace(tok.ID) == "" || strings.TrimSpace(tok.Secret) == "" {
		return contract.JoinSpec{}, fmt.Errorf("bootstrap token is empty: issuance failed or the caller passed a zero value (refusing to hand out partial credentials)")
	}
	return contract.JoinSpec{
		URL:            joinURLFor(to.APIServer),
		Token:          token,
		CACertHash:     hash,
		ServerOverride: nodeLocalAPIServer,
		CACertPEM:      string(caPEM),
	}, nil
}

// verifyArgsFor 是 verify 的参数。
//
// 两个值都来自目标集群的**身份**（注册表），而不是从节点上读出来的东西：
// verify 的整个意义就是"把节点上的现状与 hub 的期望比一遍"，
// 如果期望值也是从节点上读的，这个动作就变成了自我确认。
func verifyArgsFor(to registry.Cluster) contract.VerifyArgs {
	return contract.VerifyArgs{
		Expect: contract.VerifyExpect{
			CAFingerprint: strings.ToLower(strings.TrimSpace(to.CAFingerprint)),
			APIServer:     nodeLocalAPIServer,
		},
		// 默认 false：拉镜像是几百 MB 的副作用，只在明确要求时才做（契约 §2.5）。
		PullImages: false,
	}
}

// oldCPFor 是 cutover 参数里的 `OldCP`：节点**当前**所属集群的 apiserver 主机。
//
// 它的用途是 agent 侧的本地门禁（gate.Fails 的 srcAPIHost，见 gate.Check 的签名），
// 即"我现在连的是不是我以为的那个源集群"。取不到源集群描述时给空串：门禁会把
// "拿不到源 API 主机"当作不阻断的形态偏离，而不是失败——**不知道不该等同于不合格**。
func oldCPFor(from registry.Cluster, ok bool) string {
	if !ok {
		return ""
	}
	return from.APIServer
}

// machineIDEntry 把清单条目规范成 machine-id（能规范就规范，不能就原样返回）。
//
// 就绪核对已经把条目解析成了 machine-id，这里再用一次是为了让"批次里钉死的身份"
// 在日志与审计里也统一——审计里出现两种写法会让人没法按 machine-id 检索。
func machineIDEntry(entry string) string {
	if id, err := identity.CanonicalMachineID(entry); err == nil {
		return id
	}
	return entry
}
