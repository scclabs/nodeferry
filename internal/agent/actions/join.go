package actions

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// join 动作：加入目标集群（contract-actions.md §2.4，破坏性、关上 cutover 打开的窗口）。
//
// 为什么"幂等"这条对 join 特别重要：窗口一旦打开，节点只能向前。hub 在窗口内失联、agent
// 崩溃重启、动作被重发，这三种情况都会让 join 被调用第二次。旧实现（bash 的 cmd_join）在
// 已有 kubelet.conf 时直接 `die`，于是"其实已经 join 成功、只是没来得及回报"的节点会被判失败，
// 而它除了重跑 kubeadm 之外无路可走——重跑要带一个已经用过的 token，还会把刚写好的身份搅乱。
// 所以这里的第一件事是判"是不是已经是目标集群的成员"，是就跳过 kubeadm 直接收尾（LiJ 条）。
//
// 凭据（明文 bootstrap token）的生命周期是三条规则叠出来的，缺一不可：
//   - hub 随 cutover 下发的值**优先于**本地文件里的值（文件可能是上一轮留下的）；
//   - 只有 join **成功**才删本地凭据文件；失败必须留着，否则重试要等 hub 再开一次窗口；
//   - token 不进命令行之外的任何地方：不写日志、不进错误信息、不进 JoinResult。
const (
	// joinKubeletConfPath 是 kubeadm join 真正写完身份的标志（先落 PKI 再写它）。
	joinKubeletConfPath = "/etc/kubernetes/kubelet.conf"
	// joinCACertPath 是节点上的集群 CA；它的公钥 sha256 就是这个节点此刻信任的集群身份。
	joinCACertPath = "/etc/kubernetes/ssl/ca.crt"
	// joinCACertDir 是 kubespray 约定的证书目录：/etc/kubernetes/pki **应该**是它的软链。
	// 真机五个节点上 kubelet 的 clientCAFile 都是它下面的 ca.crt（实测 2026-11-14）。
	joinCACertDir = "/etc/kubernetes/ssl"
	// joinPKIDir 是 kubeadm 认的证书目录。软链布局下它与 joinCACertDir 是同一个目录。
	joinPKIDir = "/etc/kubernetes/pki"
	// joinClientCertPath 是 kubelet 自举完成后拿到的客户端证书（kubeadm 与 kubelet 的约定路径）。
	// 它是"join 真的走完了"的另一半证据：只写 kubelet.conf 不等于身份齐了。
	joinClientCertPath = "/var/lib/kubelet/pki/kubelet-client-current.pem"
	// joinBootstrapConfPath 是 **kubeadm 自己**写的临时引导 kubeconfig。它里面装着明文
	// bootstrap token，而且 kubeadm 只在**成功**时把它删掉：一次失败的 join 会在节点上留下
	// 它，于是（一）它是一份没人管的明文凭据，（二）下一次 join 会在 preflight 直接失败
	//（`FileAvailable--etc-kubernetes-bootstrap-kubelet.conf already exists`）——真实机制
	// 让"重试 join"这条承诺落空。2026-11-14 真机 §8 带外恢复 drill 撞上的就是这个。
	joinBootstrapConfPath = "/etc/kubernetes/bootstrap-kubelet.conf"
	// joinCRISocket 照抄旧脚本：containerd 的 CRI 端点。
	joinCRISocket = "unix:///run/containerd/containerd.sock"
)

// joinIgnorePreflightErrors 是旧脚本里那一串 --ignore-preflight-errors 的名字，逐个照抄。
//
// 四个都不能少：
//   - DirAvailable--etc-kubernetes-manifests：cutover 之后清单目录里还有 nginx-proxy，
//     目录非空会让 kubeadm 的 preflight 直接失败；
//   - FileAvailable--etc-kubernetes-kubelet.conf / FileAvailable--etc-kubernetes-pki-ca.crt：
//     本动作自己的幂等判据允许这两个文件残留（半途的 join 留下的），不忽略就永远重试不了；
//   - Port-10250：即将被 restart 的 kubelet 可能还占着端口（或在 TIME_WAIT）。
//
// 名字里的 `--` 是 kubeadm 的路径编码（/ → --），不是笔误。
var joinIgnorePreflightErrors = []string{
	"DirAvailable--etc-kubernetes-manifests",
	"FileAvailable--etc-kubernetes-kubelet.conf",
	"FileAvailable--etc-kubernetes-pki-ca.crt",
	"Port-10250",
}

// joinLogTailMax 是失败时附进错误的日志尾部字节数。
//
// 取 4 KiB：kubeadm 的报错结论（token 无效 / CA 校验失败 / 端口占用）总在最后几行，
// 取整份日志（几十 KB）只会把真正的结论淹掉；get 到路径的人自己会去 cat。
const joinLogTailMax = 4 << 10

// 下面三个是**只为测试**留的接缝：真实值都是墙上时钟与网络，测试改它们是唯一能同时
// 保证"测试不忙等 60 秒"和"流程代码里不出现 if testing"的办法。
// 它们的类型刻意与生产取值同形，改的只是快慢，不是行为。
var (
	// joinHealthzURL 是 join 结束后用于判"注册上了"的本地探针（节点上的 nginx-proxy 入口）。
	// 用 127.0.0.1 而不是写死的控制面 IP：worker 的 kubelet.conf server 就是它，
	// 于是"kubelet 自己能连上 API"被直接验到，而不是间接从控制面列表推。
	// 它是变量而不是常量，只为让测试能把它指到本地测试服务器（见 join_test.go）。
	joinHealthzURL = "https://127.0.0.1:6443/healthz"
	// joinKubeletConfTimeout 是 kubeadm 返回后等 kubelet.conf 落盘的**总**超时（旧脚本 30×2s）。
	joinKubeletConfTimeout = 60 * time.Second
	// joinKubeletConfInterval 是轮询间隔（旧脚本 sleep 2）。
	joinKubeletConfInterval = 2 * time.Second
	// joinHTTPTimeout 是 healthz 探针的超时（旧脚本 curl --max-time 8）。
	joinHTTPTimeout = 8 * time.Second
	// 发现阶段**不设** nodeferry 自己的限时，这里留一段说明免得后人再试一次：
	//
	// 已被回收的引导 token 会让 kubeadm 每 5 秒重试一次（JWS 签名永远不会出现），2026-11-14
	// 真机实测它会一直重试到自己的内部上限（约 5 分钟）才认输，这段时间节点上一个字都没有——
	// 带外 `recover` 因此被误判成"挂死"（验收记录 §14.5）。
	//
	// 试过、并且被真机否掉的做法：kubeadm 加 `--discovery-timeout=90s`。这台 kubeadm（目标集群
	// 的版本）没有这个旗标，直接 `unknown flag` 退出——于是**每一次 join 都失败**，包括事后
	// 还原那一趟。这类端口只能由 kubeadm 自己决定，nodeferry 能做且已做的是把这一步**说出来**
	// （见 joinKubeadmArgs 上方的进度提示）并把真因**讲清**（见 joinFailureHint）。
	// 也不在 Go 侧给 kubeadm 加总超时：它各相本来就有界（kubelet-start 那段是 4 分钟），
	// 在它正常推进时把它杀掉，只会把一次能成的 join 变成一次要人重试的失败。
)

// Join 把本节点加入目标集群（白名单第 4 个动作）。
//
// 流程：解析凭据 → 判是否已是目标集群成员 → （必要时）kubeadm join → 等 kubelet.conf →
// 改写 server → 重启 kubelet → 判 NodeRegistered → 删凭据。
//
// NodeRegistered 是**代理判据**：agent 只能看节点自己能看见的三件事（kubelet active、
// 客户端证书 CN、本地代理 healthz）。真正的注册状态（Node 对象、Ready condition、CSR 批准）
// 在控制面，只有 hub 在 verify 步能确认；这里报 false 不等于"没注册"，只等于"节点本地
// 证明不了"。反过来，这里报 true 是一个强信号：三条同时成立不可能在别的集群上凑出来。
func Join(ctx context.Context, d Deps, args contract.JoinArgs) (contract.JoinResult, error) {
	spec, err := joinResolveSpec(d, args)
	if err != nil {
		return contract.JoinResult{}, err
	}

	// 幂等判据要在动手之前采一次：confBefore 用于判定进来时目标集群身份是否已齐备，
	// 以决定是否跳过 kubeadm（KubeletConfGenerated 报告收尾时的后置状态，不依赖进来时的状态）。
	//
	// 判据是"身份**齐了**"，不是"文件在了"：kubeadm join 会先写 kubelet.conf、再启动 kubelet
	// 自举拿客户端证书。这两步之间失败时，节点上留着 kubelet.conf 而 `/var/lib/kubelet/pki/
	// kubelet-client-current.pem` 不存在——kubelet 每次启动都直接失败，而只看 kubelet.conf
	// 的幂等判据会让下一次 join **跳过 kubeadm**，于是重试永远补不上那半程，还会把这种节点
	// 报成 join 成功。真机 2026-11-14 就是这个状态：kubelet NRestarts=75，重跑 move 也修不好。
	confBefore := joinKubeletConfNonEmpty(d)
	identityComplete := confBefore && joinClientCertPresent(d)
	if confBefore && !identityComplete {
		// 半程状态：必须让 kubeadm 重跑一遍（预检参数里已经忽略 FileAvailable--kubelet.conf）。
		confBefore = false
	}

	if confBefore {
		// 已经是目标集群成员 → 不跑 kubeadm（这正是旧实现直接 die 的地方）。
		if err := joinConfirmTargetCluster(d, spec); err != nil {
			return contract.JoinResult{}, err
		}
	} else {
		if err := joinRunKubeadm(ctx, d, spec); err != nil {
			// 失败路径**不删凭据**：留着它，节点重试（或运维手工重跑）才有下半程可走。
			return contract.JoinResult{}, err
		}
		if err := joinWaitKubeletConf(ctx, d); err != nil {
			return contract.JoinResult{}, err
		}
	}

	// 走到这里 kubelet.conf 一定有内容：要么本来就有，要么刚被 kubeadm 写出来。
	if err := joinFinalize(ctx, d, spec); err != nil {
		return contract.JoinResult{}, err
	}

	result := contract.JoinResult{
		// KubeletConfGenerated 报告收尾时目标集群 kubelet.conf 已就位的后置状态
		// （与 CutoverResult 同口径），走到这里它一定非空存在，幂等重跑同样为 true。
		KubeletConfGenerated: true,
		NodeRegistered:       joinCheckRegistered(ctx, d),
	}

	if err := joinRemoveStaleBootstrap(d); err != nil {
		// 同上：已经 join 成了，这里删不掉只是"明文 token 还留在节点上"。
		return result, err
	}

	if err := removeJoinSpec(d); err != nil {
		// join 已经成了，删不掉只是"明文 token 还留在节点上"这一个问题。把它报出去让 hub 留痕，
		// 但**不**因此判 join 失败——那会让 hub 去重发一个已经完成的破坏性动作。
		return result, fmt.Errorf("join finished, but the local credentials could not be deleted (plaintext token still on the node, needs manual confirmation): %w", err)
	}
	return result, nil
}

// joinRemoveStaleBootstrap 删掉 kubeadm 上一次 join 留下的 /etc/kubernetes/bootstrap-kubelet.conf。
//
// 幂等：不在就是成功（正常路径上 kubeadm 成功后自己会删）。
// 为什么必须由我们来做：kubeadm 只在成功路径删它，而这份文件里是**明文 bootstrap token**。
// 一次失败的 join 会把它留在节点上——既是一份没人管的凭据，又会让下一次 join 在 preflight
// 直接失败（FileAvailable--etc-kubernetes-bootstrap-kubelet.conf），使"重跑同一条命令是安全的"
// 这条承诺对 join 失效。
func joinRemoveStaleBootstrap(d Deps) error {
	if _, ok := d.Node.ReadFile(joinBootstrapConfPath); !ok {
		return nil
	}
	if err := d.Node.Remove(joinBootstrapConfPath); err != nil {
		return fmt.Errorf("cleaning up %s left by the previous failed attempt (contains a plaintext token and blocks retries): %w",
			joinBootstrapConfPath, err)
	}
	return nil
}

// joinResolveSpec 决定用哪份凭据：hub 随本动作下的新值优先，其次本地文件（cutover 落的）。
//
// 为什么 hub 的值优先而不是"本地优先"：本地文件可能是**上一轮窗口**留下的（节点 join 失败、
// hub 又开了一次窗口并重新签发 token）。旧 token 可能已经过期或被 hub 删掉，拿它去 join 会以
// 一条与真实原因无关的 TLS/鉴权报错结束。新值在手上时永远用新值。
func joinResolveSpec(d Deps, args contract.JoinArgs) (contract.JoinSpec, error) {
	hub := args.Spec
	if joinSpecMentionsCredentials(hub) {
		// hub 提了凭据就必须是完整的一份：半份凭据不是"hub 没给"，本动作不许猜
		// （猜错的方向只有拿半个 token 去连集群）。
		if err := validateJoinSpec(hub); err != nil {
			return contract.JoinSpec{}, fmt.Errorf("the join credentials issued by the hub are incomplete (this action refuses to use half a credential): %w", err)
		}
		return hub, nil
	}
	// hub 一个字段都没给是正常路径：cutover 已经把凭据落在本机了。
	local, ok, err := readJoinSpec(d)
	if err != nil {
		return contract.JoinSpec{}, err
	}
	if ok {
		return local, nil
	}
	return contract.JoinSpec{}, fmt.Errorf("the node never received credentials issued by cutover (no JoinSpec in the action arguments, "+
		"and local %s does not exist): cannot join, rerun cutover first so the credentials are placed on node %s", joinSpecFile, d.Host)
}

// joinSpecMentionsCredentials 判"hub 这份 Spec 到底提没提凭据"。
//
// 判据是"有没有提到"而不是"齐不齐"：一个字段都没给 = hub 没带凭据（正常路径，改用本地文件）；
// 只要提了一个字段，它就是**一份要用的凭据**，随后必须通过 validateJoinSpec 的完整性检查。
// 把"半份"当成"没给"会静默回落到本地文件——那可能正是上一轮那个不好用的 token。
func joinSpecMentionsCredentials(spec contract.JoinSpec) bool {
	return strings.TrimSpace(spec.URL) != "" ||
		strings.TrimSpace(spec.Token) != "" ||
		strings.TrimSpace(spec.CACertHash) != ""
}

// joinKubeletConfNonEmpty 判 kubelet.conf 是否**非空**存在。
//
// 为什么必须看"非空"：kubeadm 的 preflight 通过之后会先建文件再填内容，进程被 kill 或
// 掉电就留下一个 0 字节的 kubelet.conf。把它当成"已经有身份了"会让 join 永远跳过 kubeadm，
// 而节点其实一张证书都没有——这正是旧脚本 `[[ -e ]]` 判据的漏洞（它的 -s 只用在等待循环里）。
func joinKubeletConfNonEmpty(d Deps) bool {
	data, ok := d.Node.ReadFile(joinKubeletConfPath)
	return ok && len(strings.TrimSpace(string(data))) > 0
}

// joinClientCertPresent 报告 kubelet 的客户端证书在不在（join 走完的另一半证据）。
func joinClientCertPresent(d Deps) bool {
	_, ok := d.Node.ReadFile(joinClientCertPath)
	return ok
}

// joinConfirmTargetCluster 在跳过 kubeadm 之前确认"这份 kubelet.conf 确实是目标集群的"。
//
// 只看文件存在是不够的：cutover 之前节点还带着旧集群的 kubelet.conf，误判成"已完成"会让
// 节点停在旧集群里而 hub 以为搬完了。判据取节点 CA 的公钥 sha256（与本动作用来验证 kubeadm
// 的 CACertHash 是同一个量），它回答的正是"这台机器此刻信任谁"。
func joinConfirmTargetCluster(d Deps, spec contract.JoinSpec) error {
	want := nodefacts.NormalizeFingerprint(spec.CACertHash)
	got, err := joinNodeCAFingerprint(d)
	if err != nil {
		// 有身份但读不出 CA：不能猜，更不能当成"一致"。
		return fmt.Errorf("this machine already has %s, but the fingerprint of %s cannot be read, so it cannot be confirmed to belong to the target cluster: %w",
			joinKubeletConfPath, joinCACertPath, err)
	}
	if got == "" {
		return fmt.Errorf("this machine already has %s, but %s is missing or empty: this identity does not belong to the target cluster (CA fingerprint is empty, "+
			"cannot be confirmed), so run reset/cutover before join", joinKubeletConfPath, joinCACertPath)
	}
	if got != want {
		return fmt.Errorf("this machine already has %s, but its CA fingerprint %s ≠ the %s in the credentials: this kubelet.conf belongs to "+
			"**another cluster** (or the identity was left half-done): run reset/cutover before join; this action will not overwrite it",
			joinKubeletConfPath, joinShortHash(got), joinShortHash(want))
	}
	return nil
}

// joinNodeCAFingerprint 读节点 CA 并算公钥 sha256（hex，不带 `sha256:` 前缀）。
//
// 与 nodefacts 采集走同一份算法（FingerprintFromCertPEM）：两边算的不是同一个量的话，
// "与凭据里的 hash 一致"这句话就没有意义了。
func joinNodeCAFingerprint(d Deps) (string, error) {
	pemBytes, ok := d.Node.ReadFile(joinCACertPath)
	if !ok {
		return "", nil
	}
	return nodefacts.FingerprintFromCertPEM(pemBytes)
}

// joinShortHash 把指纹缩到前 12 位用于错误信息：完整的 sha256 放进错误里既长又不好比对。
func joinShortHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12] + "…"
	}
	return hash
}

// joinEnsureKubeletCACert 在"kubelet 读 CA 的那个路径上没有 CA"时，把 hub 随 JoinSpec 下发的
// 目标 CA 落下去。返回一句说明（为空表示没动手），由调用方写进 kubeadm 日志。
//
// 真机来由（2026-11-14，`.54`）：kubespray 的约定是 `/etc/kubernetes/pki` **软链到**
// `/etc/kubernetes/ssl`，于是 kubeadm 写 `pki/ca.crt` 就等于写 kubelet 读的 `ssl/ca.crt`。
// 一旦那个软链被换成一个**真目录**（不在本工具的职责内，但现场确实会有人留下这种形状），
// 两个路径就是两个不同的文件：cutover 删掉 `ssl/ca.crt` 之后 kubeadm 把 CA 落到 `pki/ca.crt`，
// kubelet 读 `ssl/ca.crt` 读不到，进程直接退出
// （`failed to run Kubelet: open /etc/kubernetes/ssl/ca.crt: no such file or directory`），
// 而 kubeadm 只在 4 分钟后报一句 `kubelet-wait-bootstrap` 超时——一句看不出病因的话。
//
// 判据是"这两个目录是不是同一个"（`EvalSymlinks` 比实体路径），不是字符串比路径：要量的
// 恰恰就是"kubelet 读的文件是不是 kubeadm 写的那个"。三种情形：
//
//	文件已在位            → 什么都不做；
//	两个目录同一个（正常） → 什么都不做：kubeadm 自己会下载 CA 并做 token 哈希校验，别抢它的活；
//	两个目录不同（偏离）   → 落盘。此时 kubeadm 无论如何都写不到 kubelet 读的路径上，
//	                        这一步是这条路径上唯一的出路。
//
// 判据读不到（目录不存在等）→ 什么都不做并返回空：判据读不出来时不动手，与别处口径一致。
func joinEnsureKubeletCACert(d Deps, spec contract.JoinSpec) (string, error) {
	if strings.TrimSpace(spec.CACertPEM) == "" {
		return "", nil // old hub does not send this material: do nothing (a normal layout does not need it either)
	}
	// 落盘的字节与 hub 下发的一致（只补一个缺失的行尾）：写下去的应当是**同一份**证书，
	// 不是"我们重新排版过的一份"。
	pem := spec.CACertPEM
	if !strings.HasSuffix(pem, "\n") {
		pem += "\n"
	}
	if _, ok := d.Node.ReadFile(joinCACertPath); ok {
		return "", nil // already in place: do not overwrite the one on the node
	}
	// EvalSymlinks 读不出来给空串（与采集那套同源）：空 = 那个目录不在，判据读不到就不动手。
	pkiReal := d.Node.EvalSymlinks(joinPKIDir)
	certReal := d.Node.EvalSymlinks(joinCACertDir)
	if certReal == "" {
		return "", nil // cannot tell which directory kubelet reads; do not guess
	}
	if pkiReal == certReal {
		return "", nil // symlink layout: kubeadm writes into the file kubelet reads
	}
	// 落盘之前先自己核对一遍：这份 CA 必须与本次 join 要用的 CA 指纹一致。不一致说明 hub
	// 下发了一份自相矛盾的凭据——写下去等于让节点信任一个说不清的 CA，宁可不写、报出来。
	want := nodefacts.NormalizeFingerprint(spec.CACertHash)
	if want != "" {
		got, err := nodefacts.FingerprintFromCertPEM([]byte(pem))
		if err != nil {
			return "", fmt.Errorf("the CA issued by the hub is not valid PEM: %w", err)
		}
		if got != want {
			return "", fmt.Errorf("the CA fingerprint %s issued by the hub does not match the CA fingerprint %s of this join: "+
				"refusing to write it to %s (check the hub registry and the enrollment credentials first)", got, want, joinCACertPath)
		}
	}
	if err := d.Node.MkdirAll(joinCACertDir, 0o755); err != nil {
		return "", fmt.Errorf("failed to prepare %s: %w", joinCACertDir, err)
	}
	if err := d.Node.WriteFile(joinCACertPath, []byte(pem), 0o644); err != nil {
		return "", fmt.Errorf("failed to write the target cluster CA to %s: %w", joinCACertPath, err)
	}
	return fmt.Sprintf("the target cluster CA was placed at %s (this machine resolves %s to %s, not %s; kubeadm writes the former, kubelet reads the latter)",
		joinCACertPath, joinPKIDir, joinOrUnknown(pkiReal), certReal), nil
}

// joinRunKubeadm 检查前置条件、跑一次 kubeadm join，并把输出落到 0600 日志。
//
// 日志落在 Deps.LogsDir（节点的 ~/.nodeferry/logs，运维统一看这一个目录）。它不在 ToolsDir 之下，
// reset 只清 ToolsDir 与身份路径，因此失败日志不会被下一次 reset 顺手删掉。
func joinRunKubeadm(ctx context.Context, d Deps, spec contract.JoinSpec) error {
	// 前置一：containerd 必须在跑。kubeadm 会通过 CRI 去问运行时，问不到时的报错
	// （"failed to get runtime ... connection refused"）指向的是 socket，不是"你还没 prep"。
	if state := d.Node.Output(ctx, "systemctl", "is-active", "containerd"); state != "active" {
		return fmt.Errorf("containerd is not active (actually %q): run prep before join—"+
			"kubeadm finds the runtime via %s, and when containerd is not up it only reports an unhelpful socket error",
			joinOrUnknown(state), joinCRISocket)
	}
	// 前置二：kubeadm 得在。缺它时节点停在"旧身份已经删了、新的还没入网"的窗口里，
	// 这句话必须出现在错误里，否则看到的人只会去想 token 的问题。
	if !d.Node.HasCommand("kubeadm") {
		return fmt.Errorf("kubeadm not found: the node has no kubeadm installed, so join cannot finish. " +
			"cutover has already deleted the old identity, so the node is stuck in the window of \"left the old cluster, not yet in the target cluster\"; " +
			"install a kubeadm matching the target cluster version first, then retry this action")
	}

	// 上一次失败的 join 会留下 kubeadm 的 bootstrap kubeconfig：既挡着重试，又是又一份明文凭据。
	// 走到这里说明 kubelet.conf 不存在（真正的 join 还没成），那份文件按定义就是垃圾。
	if err := joinRemoveStaleBootstrap(d); err != nil {
		return err
	}

	// 前置三（自愈）：kubelet 读 CA 的路径上没文件、而 kubeadm 又写不到那个路径时，把 hub
	// 下发的 CA 落下去。必须在 kubeadm 之前：kubelet 是 kubeadm 的最后一个相里被拉起来的，
	// 那时文件必须已经在位，否则就是 4 分钟超时。
	caNote, err := joinEnsureKubeletCACert(d, spec)
	if err != nil {
		return err
	}

	logPath := joinLogPath(d)
	// 用 RunCapture 而不是 RunOK：kubeadm 把结论写在 **stderr**，只要 stdout 的话，
	// 失败时日志是空的、错误里只剩一句 exit status 1（2026-11-14 真机就是这样）。
	// 先说一声再动手：kubeadm 只在 stderr 上按相输出，重试时更是长时间一句话都没有。
	// 带外通道上没人能区分"在跑"与"挂死"（2026-11-14 真机就是这么被误判的）。
	if d.Logf != nil {
		d.Logf("starting kubeadm join (target %s): this step may stay silent for a few minutes (kubeadm retries discovery on its own)",
			joinEndpoint(spec.URL))
	}
	out, runErr := d.Node.RunCapture(ctx, "kubeadm", joinKubeadmArgs(spec)...)
	if caNote != "" {
		// 留痕：这条落在与 kubeadm 输出同一个日志里，失败时它就在错误里的"日志尾部"。
		out = "# nodeferry: " + caNote + "\n" + out
	}
	if err := joinWriteLog(d, logPath, out); err != nil {
		// 日志写不下去不该把一次**成功**的 join 说成失败（凭据清理与收尾还在后面）。
		// 但它会让"失败时把日志尾部附进错误"这条承诺失效，所以成功路径也要说一声。
		if runErr == nil {
			return fmt.Errorf("kubeadm join succeeded, but the log could not be written to %s: %w", logPath, err)
		}
		// 失败路径：日志是排障的第一手材料，写不下去就得在错误里显式说明缺了它。
		return fmt.Errorf("kubeadm join failed: %w (the log also could not be written to %s: %v, so there is no log to attach)", runErr, logPath, err)
	}
	if runErr != nil {
		// token 不在参数里回显：joinKubeadmArgs 的输出会带上明文 token，绝不许进错误信息。
		return fmt.Errorf("kubeadm join failed: %w\n  full log: %s\nlog tail:\n%s%s",
			runErr, logPath, joinIndent(joinTail(d, logPath), "    | "), joinFailureHint(out))
	}
	return nil
}

// joinKubeadmArgs 拼 kubeadm join 的参数（顺序照抄旧脚本，便于与真机日志逐字对照）。
//
// 这里只放**已在真机验证过**的旗标：2026-11-14 为了把发现阶段的重试从 5 分钟收短，加过一个
// `--discovery-timeout`，这台 kubeadm 直接 `unknown flag` 退出，每一次 join（含事后还原那一趟）
// 都失败。教训写在那段"发现阶段不设限时"的注释里。
//
// 注意这里**没有** --v=5：旧脚本带它是为了在日志里留排查线索，而 kubeadm 的 verbose 日志
// 会把 bootstrap token 的 ID 打出来（不构成凭据，但也没有理由为一个排障开关付这份噪音）。
func joinKubeadmArgs(spec contract.JoinSpec) []string {
	return []string{
		"join", joinEndpoint(spec.URL),
		"--token", spec.Token,
		"--discovery-token-ca-cert-hash", spec.CACertHash,
		"--cri-socket", joinCRISocket,
		"--ignore-preflight-errors=" + strings.Join(joinIgnorePreflightErrors, ","),
	}
}

// joinFailureHint 从 kubeadm 的输出里认出一类"报错措辞与真因不符"的失败，补一句人话。
//
// 目前只认一条：`could not find a JWS signature in the cluster-info ConfigMap for token ID ...`。
// 它的真因几乎总是**引导 token 已经不可用**（被 hub 回收、过期或抄错），而 kubeadm 的说法
// （"签名还没到"）会把人往"目标集群有问题"上带。2026-11-14 真机复现：token 被回收后 kubeadm
// 每 5 秒重试一次、直到 kubeadm 自己的发现阶段上限（真机实测约 5 分钟）才认输，看起来就像"卡死了"。
//
// 认不出来就返回空串：宁可少说，不要瞎猜。
func joinFailureHint(out string) string {
	if !strings.Contains(out, "could not find a JWS signature") {
		return ""
	}
	return "\nHint: this error usually means the bootstrap token is no longer usable (revoked by the hub, expired, or mistyped). " +
		"the window credentials are only valid while the batch is still running; once the batch has ended, reopen the window on the hub side; " +
		"retrying the same command on the node will not help."
}

// joinEndpoint 把凭据里的地址归一成 kubeadm 要的 `host:port`。
//
// kubeadm 自己会补 `https://`，喂给它带 scheme 的地址会死在参数校验上（真机实测）：
//
//	discovery.bootstrapToken.apiServerEndpoint: Invalid value: "https://192.0.2.10:6443":
//	address https://192.0.2.10:6443: too many colons in address
//
// hub 侧已经改成直接下发端点形态；这一层归一留下是为了**窗口内已经落盘的凭据**：
// cutover 写下的 `join-spec.json` 是“只能向前”的那份东西，不能因为上游改了写法就作废——
// 升级二进制之后，节点必须拿旧凭据也能把 join 做完。
func joinEndpoint(raw string) string {
	e := strings.TrimSpace(raw)
	e = strings.TrimPrefix(e, "https://")
	e = strings.TrimPrefix(e, "http://")
	if i := strings.IndexByte(e, '/'); i >= 0 {
		e = e[:i]
	}
	return e
}

// joinLogPath 是本次 join 的日志路径（节点内逻辑路径；nodeio 自己套根前缀）。
//
// 文件名带 unix 秒：同一节点上重试多次时，上一轮的失败日志必须留着（它可能就是这一轮
// 唯一能拿来做对比的东西），所以不能覆盖同名文件。
func joinLogPath(d Deps) string {
	dir := d.LogsDir
	if dir == "" {
		dir = filepath.Join(d.ToolsDir, "logs")
	}
	return filepath.Join(dir, fmt.Sprintf("kubeadm-join-%d.log", time.Now().Unix()))
}

// joinWriteLog 以 0600 写日志：kubeadm 的输出里会出现 kubeadm 自己打印的 join 命令
// （含明文 token），它不是公开材料。
func joinWriteLog(d Deps, path, out string) error {
	if err := d.Node.WriteFile(path, []byte(out), 0o600); err != nil {
		return fmt.Errorf("write join log %s: %w", path, err)
	}
	return nil
}

// joinTail 读回日志尾部用于拼错误信息；读不到就说明白，不要静默给空串。
func joinTail(d Deps, path string) string {
	data, ok := d.Node.ReadFile(path)
	if !ok {
		return "(log file could not be read)"
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "(log is empty)"
	}
	if len(s) > joinLogTailMax {
		// 截断必须从**尾部**保留：结论在最后。
		s = "…(earlier output omitted)\n" + s[len(s)-joinLogTailMax:]
	}
	return s
}

// joinIndent 给多行文本加前缀，让错误信息里的日志与正文分得开。
func joinIndent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

// joinWaitKubeletConf 在 kubeadm 返回后等 kubelet.conf 落盘。
//
// 为什么必须等：kubeadm join 成功返回时 kubelet 才刚拿到 bootstrap kubeconfig，真正的
// TLS 引导（写 kubelet.conf）由 kubelet 在随后的几秒到几十秒内完成。不等就往下走，
// 收尾会去改写一个还不存在的文件。轮询而不是 sleep 固定时长：多数节点 2~3 秒就好了。
//
// 超时是**失败**：join 结果里 KubeletConfGenerated 的含义是"身份文件真的就位了"，
// 没就位时报 true 就是假绿灯（契约要求 join 自己给结论，不许含糊）。
func joinWaitKubeletConf(ctx context.Context, d Deps) error {
	deadline := time.Now().Add(joinKubeletConfTimeout)
	for {
		if joinKubeletConfNonEmpty(d) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("waited %s and %s was still not written (kubelet TLS bootstrap did not finish): "+
				"this action keeps the local credentials so it can be retried; check journalctl -u kubelet and the kubeadm log in %s first",
				joinKubeletConfTimeout, joinKubeletConfPath, d.ToolsDir)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(joinKubeletConfInterval):
		}
	}
}

// joinFinalize 做 join 之后的收尾：对齐 API 入口 → 让 kubelet 加载新身份。
//
// 顺序是"先改配置再重启"：kubelet.conf 只在启动时读一次，重启之前改等于没改。旧脚本反过来
// （先 restart 再 sed）多付了一次 restart，还留下一个"重启后读到的还是旧 server"的窗口。
func joinFinalize(ctx context.Context, d Deps, spec contract.JoinSpec) error {
	if target := joinServerOverride(spec); target != "" {
		if err := joinRewriteServer(d, target); err != nil {
			return err
		}
	}
	// 重启与改写无关：kubeadm join 之后 kubelet 必须重启才会加载新身份，所以即便 hub 说
	// "不要动 server"，这一步也照做。
	// daemon-reload **不接单元名**：`systemctl daemon-reload kubelet` 会被 systemd 判
	// "Too many arguments." 并以退出码 1 失败——2026-11-14 真机上 join 就卡在这一步
	// （kubeadm 已经成功、节点也已经注册，却因为这句收尾命令把整批记成失败）。
	// 它刷新的是全部单元定义，与具体单元无关，所以单独跑一次。
	if _, err := d.Node.RunOK(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload failed: %w", err)
	}
	for _, unit := range []string{"enable", "restart"} {
		if _, err := d.Node.RunOK(ctx, "systemctl", unit, "kubelet"); err != nil {
			return fmt.Errorf("systemctl %s kubelet failed: %w", unit, err)
		}
	}
	return nil
}

// joinServerOverride 给出 kubelet.conf 里应该写的 server。
//
// joinServerOverride 给出 kubelet.conf 里应该写的 server；返回空串表示"不改写"。
//
// 空的语义就是**不要动**，不是"回落某个默认值"：契约 §2.4 与旧流程一致（旧脚本里是
// `if [[ -n "$SERVER_OVERRIDE" ]]`），值由调用方（hub）显式给——旧流程就是写死传的
// localhost:6443（见 internal/move/steps.go 的 SERVER_OVERRIDE=localhost:6443）。
// agent 不替 hub 猜这个值：猜错的后果是把 kubelet 指到一个没人监听的入口（比如控制面节点上
// 并没有本地代理），而这是 join 之后才发现的事——那时不可逆窗口已经开了一半。
func joinServerOverride(spec contract.JoinSpec) string {
	return strings.TrimSpace(spec.ServerOverride)
}

// joinServerLineRe 匹配 kubelet.conf 里的 server 行，用于把入口改写成本机代理。
//
// YAML 而非 JSON：kubelet.conf 是 kubeconfig（yaml），`server:` 一定在行首（可能带缩进）。
// 只吃这一行，不碰其它字段——证书、cluster 名、context 都不该被本动作动。
var joinServerLineRe = regexp.MustCompile(`(?m)^([ \t]*server:)[ \t]*(\S+)`)

// joinRewriteServer 把 kubelet.conf 的 server 改成 https://<target>。
//
// 幂等：已经是目标值就一个字节都不写（也不留备份）。重发动作时不该在节点上堆一串
// kubelet.conf.bak-*，那既不解释问题，也让"哪一份才是真配置"变得难判。
// 改写前先备份：这是**唯一**一个我们主动改 kubelet 身份文件的地方，改错了要能一眼回到原样。
func joinRewriteServer(d Deps, target string) error {
	data, ok := d.Node.ReadFile(joinKubeletConfPath)
	if !ok {
		// 走到这里说明前面刚确认过它非空——读不到就是"我们刚写的东西没了"，
		// 继续下去会拿一个空文件去覆盖 kubelet 的身份配置。
		return fmt.Errorf("when rewriting the server, could not read %s (it was just confirmed to exist)", joinKubeletConfPath)
	}
	want := "https://" + target
	updated, changed := joinReplaceServerLine(string(data), want)
	if !changed {
		return nil
	}
	// 备份用 WriteFile（原子替换）而不是直接 cp：备份本身也不该以"写了一半"的状态存在。
	backup := fmt.Sprintf("%s.bak-%d", joinKubeletConfPath, time.Now().Unix())
	if err := d.Node.WriteFile(backup, data, 0o600); err != nil {
		return fmt.Errorf("failed to back up %s to %s (no rewrite without a backup): %w", joinKubeletConfPath, backup, err)
	}
	if err := d.Node.WriteFile(joinKubeletConfPath, []byte(updated), 0o600); err != nil {
		return fmt.Errorf("failed to rewrite the server of %s to %s: %w", joinKubeletConfPath, want, err)
	}
	return nil
}

// joinReplaceServerLine 是纯函数（便于单测穷举）：把 server 行换成 want，返回新内容与是否改过。
//
// "文件里没有 server 行"不算错误、也不算改过：kubeadm 的 kubelet.conf 一定有它，
// 真没有说明这份文件不是 kubeadm 写的，本动作不该凭猜测往里塞一行——保持原样，
// 由后面的 NodeRegistered 代理判据（kubelet active + CN + healthz）去暴露问题。
func joinReplaceServerLine(content, want string) (string, bool) {
	changed := false
	out := joinServerLineRe.ReplaceAllStringFunc(content, func(line string) string {
		m := joinServerLineRe.FindStringSubmatch(line)
		if m[2] == want {
			return line
		}
		changed = true
		return m[1] + " " + want
	})
	return out, changed
}

// joinCheckRegistered 给出 NodeRegistered 的**代理判据**：三条都满足才算 true。
//
//   - kubelet active：身份被 kubelet 真加载了；
//   - 客户端证书 CN == system:node:<hostname>：这是 kubelet 用新身份向目标集群认证后拿到的
//     证书（CN 由节点名决定），CN 不对说明用的还是别人的身份。CN 从 nodefacts 采来的事实里读，
//     不在这里自己解析 PEM——同一份判据只能有一份实现（契约 §5 的教训）。
//   - https://127.0.0.1:6443/healthz 通：kubelet 所依赖的 API 入口真的可达（代理已指向目标）。
//
// 任一条判不了（采集失败、探针超时）都返回 false：本判据的用途是"节点自己说得出结论"，
// 说不出来就不是 true，真正的结论由 hub 在 verify 步拿控制面事实确认。
func joinCheckRegistered(ctx context.Context, d Deps) bool {
	facts, err := Facts(ctx, d)
	if err != nil {
		return false
	}
	if facts.KubeletState != "active" {
		return false
	}
	hostname := strings.TrimSpace(d.Node.Output(ctx, "hostname"))
	if hostname == "" || facts.ClientCertCN != "system:node:"+hostname {
		return false
	}
	return joinHealthzOK(ctx)
}

// joinHealthzOK 探一次本地 API 代理的 healthz。
//
// 用 InsecureSkipVerify 是有意的：这一步回答的是"这条链路通不通"，证书链校验是 verify 步
// 拿 CA 指纹做的事。在这里做校验会把"代理指错了集群"报成"证书校验失败"，反而不好读。
func joinHealthzOK(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, joinHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, joinHealthzURL, nil)
	if err != nil {
		return false
	}
	client := &http.Client{
		Timeout: joinHTTPTimeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // see above: this only checks reachability
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return false
	}
	// apiserver 的 /healthz 回 "ok"；nginx-proxy 透传它。回别的内容说明 6443 后面不是 apiserver。
	return strings.TrimSpace(string(body)) == "ok"
}

// joinOrUnknown 把空输出显示成 unknown，避免错误信息里出现 `实际 ""` 这种读不出信息的话。
func joinOrUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}
