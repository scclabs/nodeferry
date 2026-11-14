// verify.go —— 白名单第 5 个动作：验收（只读）。
//
// 契约（docs/refactor/contract-actions.md §2.5）：**hub 给期望，agent 只比对报结论**。
// 旧脚本（nodeferry-node-join.sh 的 cmd_verify）只做自洽性比对——"kubelet.conf 里的 CA
// 指纹 == 节点 ca.crt 的指纹"——那只能证明节点自己前后一致，证明不了它信的是**目标集群**：
// 一台还挂在旧集群上的节点，这两处也一致。本实现改成拿 args.Expect 比，这才是要改的重点。
//
// **OK=false 是数据，不是异常**：验收不通过时返回的是逐条 CheckResult，error 保持 nil——
// hub 要拿到每一条的实际观测值（哪个指纹、哪个 server、命令输出是什么）自己判"该不该算通过"。
// 只有"这次动作根本没跑起来"才返回 error，例如事实采集本身失败（文件在、但不是合法 PEM，
// 或 Deps.ToolsDir 还是未展开的 `~`）。这条规则有专门用例：
// TestVerifyReturnsErrorOnlyWhenFactsCollectionFails。
//
// 只读：本动作不改节点上任何文件，测试里对整棵假树做动作前后的逐字节比对。
// 唯一的例外是 PullImages=true 时的镜像拉取（会写 containerd 的内容存储），所以它默认关闭：
// 不可逆窗口之后再让节点联网拉镜像，是拿"窗口内只能向前"换一个可选检查，不值得。
// 字段真的在 contract.VerifyArgs 里，不是文档里的口头约定。
package actions

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// verifyHealthzWait 与 verifyHealthzInterval 是"入口刚起来"的等待预算：
// join 刚重启过本机代理与 kubelet，入口要过几秒才 listen，而 verify 紧跟在 join 后面。
// 等待**有界**：预算用完仍然不通就是真的不通（真机 2026-11-14：join 12:11:41 成功、
// verify 同一秒跑，curl 退出 7；一分钟后再探是 `ok`——典型的"刚起来被当成不可达"假 FAIL）。
//
// 是变量而不是常量，只为了让"树都缺"那类用例不必真的等 30 秒；本包的用例不并行，
// 用例覆盖它不会有竞态。
var (
	verifyHealthzWait     = 30 * time.Second
	verifyHealthzInterval = 2 * time.Second
)

// verify 用到的节点路径与工具参数。与 nodefacts / joinspec 同源（同一台节点上的同一批文件），
// 集中在这里是为了改的时候一眼看全，而不是散在十几处判据里。
const (
	verifyKubeletConfPath = "/etc/kubernetes/kubelet.conf"
	verifyCACertPath      = "/etc/kubernetes/ssl/ca.crt"
	verifyClientCertPath  = "/var/lib/kubelet/pki/kubelet-client-current.pem"
	verifyCRISocket       = "unix:///run/containerd/containerd.sock"

	// verifyHealthzMaxTime 是 curl 的 --max-time（秒）。healthz 是本地探针，5 秒足够；
	// 探不通就该尽快给结论，不该让整个 verify 卡在网络超时上。
	verifyHealthzMaxTime = "5"

	// verifyDetailSnippetMax 是 Detail 里放原始输出的字符上限：Detail 是给人读的，
	// 整份输出（几十行 ss 表）会把结论淹掉。
	verifyDetailSnippetMax = 120
)

// verify 检查项的稳定短标识。hub 侧报告与测试断言都引用它们，不要随手改。
const (
	verifyCheckKubeletActive    = "kubelet-active"
	verifyCheckKubeletConf      = "kubelet-conf"
	verifyCheckCAFingerprint    = "ca-fingerprint"
	verifyCheckKubeletServer    = "kubelet-server"
	verifyCheckClientCertCN     = "client-cert-cn"
	verifyCheckKubeletPort      = "kubelet-port"
	verifyCheckContainerdActive = "containerd-active"
	verifyCheckAPIHealthz       = "api-healthz"
	verifyCheckImagesPulled     = "images-pulled"
)

// Verify 逐项比对节点现状与 hub 给的期望，返回每一条的结论。
//
// 先采一遍事实（nodefacts.CollectFacts）再判，而不是自己读一遍文件：同一件事只该有一条
// 读取路径，否则判据会与 facts 动作、与 cutover/join 的本地门禁漂移（这个仓库已经为这类
// 漂移付过一次代价，见 contract-actions.md §5）。采集失败是"动作没跑起来"，返回 error；
// 采集成功之后的任何"不通过"都是 CheckResult 里的 OK=false。
func Verify(ctx context.Context, d Deps, args contract.VerifyArgs) (contract.VerifyResult, error) {
	if d.Node == nil {
		return contract.VerifyResult{}, fmt.Errorf("verify 没有节点环境（Deps.Node 为空），无法采集事实")
	}
	facts, err := nodefacts.CollectFacts(ctx, d.Node.Env, nodefacts.Options{
		Host:     d.Host,
		ToolsDir: d.ToolsDir,
	})
	if err != nil {
		// 注意措辞：这是 error，不是"验收不通过"。调用方（hub）据 error 判"结果未知"，
		// 据 OK=false 判"明确不通过"——两者在对账时的处理完全不同。
		return contract.VerifyResult{}, fmt.Errorf("verify 无法采集节点事实（动作没跑起来，不是验收不通过）: %w", err)
	}

	checks := []contract.CheckResult{
		verifyKubeletActiveCheck(d, facts),
		verifyKubeletConfCheck(d),
		verifyCAFingerprintCheck(facts, args.Expect),
		verifyKubeletServerCheck(facts, args.Expect),
		verifyClientCertCNCheck(d, facts),
		verifyKubeletPortCheck(ctx, d),
		verifyContainerdActiveCheck(d, facts),
		verifyAPIHealthzCheck(ctx, d, args.Expect),
	}
	if args.PullImages {
		// 默认关闭（contract.VerifyArgs.PullImages）：走到 verify 时不可逆窗口通常已经关上，
		// 此刻让节点联网是额外风险；要开就得知道拿什么换什么。
		checks = append(checks, verifyImagesCheck(ctx, d, facts))
	}
	return contract.VerifyResult{Checks: checks}, nil
}

// verifyKubeletActiveCheck 判 kubelet 是否在运行。
func verifyKubeletActiveCheck(d Deps, facts nodefacts.Facts) contract.CheckResult {
	const name = verifyCheckKubeletActive
	if !d.Node.HasCommand("systemctl") {
		return contract.CheckResult{Name: name, Detail: "节点上没有 systemctl，无法判定 kubelet 是否在运行"}
	}
	if facts.KubeletState == "active" {
		return contract.CheckResult{Name: name, OK: true,
			Detail: "kubelet 正在运行（systemctl is-active kubelet = active）"}
	}
	return contract.CheckResult{Name: name,
		Detail: fmt.Sprintf("kubelet 未在运行：systemctl is-active kubelet = %s（期望 active）", facts.KubeletState)}
}

// verifyKubeletConfCheck 判 /etc/kubernetes/kubelet.conf 存在且非空。
//
// 为什么要单独判"非空"：kubelet.conf 是 kubeadm join 写完身份的标志，一个 0 字节的同名文件
// 会被 FileExists 判成"在"，而 kubelet 读它会直接起不来。旧脚本用的 `-s` 正是这个意思。
func verifyKubeletConfCheck(d Deps) contract.CheckResult {
	const name = verifyCheckKubeletConf
	data, ok := d.Node.ReadFile(verifyKubeletConfPath)
	if !ok {
		return contract.CheckResult{Name: name,
			Detail: verifyKubeletConfPath + " 不存在：kubelet 还没有集群身份（kubeadm join 尚未写完它）"}
	}
	if strings.TrimSpace(string(data)) == "" {
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("%s 存在但内容为空（%d 字节），等同于没有身份", verifyKubeletConfPath, len(data))}
	}
	return contract.CheckResult{Name: name, OK: true,
		Detail: fmt.Sprintf("%s 存在且非空（%d 字节）", verifyKubeletConfPath, len(data))}
}

// verifyCAFingerprintCheck 判节点 ca.crt 的公钥 sha256 是否等于 hub 给的期望指纹。
//
// 这是"hub 给期望，agent 只比对"最要紧的一条：比的是**目标集群**的 CA，而不是节点自己
// 前后是否自洽。两侧都归一成裸 hex 再比（注册表里是裸 hex，kubeadm 的
// --discovery-token-ca-cert-hash 带 sha256: 前缀），否则同一个 CA 会因为一个前缀被报成
// "串了集群"。
func verifyCAFingerprintCheck(facts nodefacts.Facts, expect contract.VerifyExpect) contract.CheckResult {
	const name = verifyCheckCAFingerprint
	actual := nodefacts.NormalizeFingerprint(facts.CAFingerprint)
	want := nodefacts.NormalizeFingerprint(expect.CAFingerprint)
	switch {
	case want == "":
		return contract.CheckResult{Name: name,
			Detail: "hub 没有给出期望的 CA 指纹（Expect.CAFingerprint 为空），无法比对"}
	case actual == "":
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("节点上没有可读的 %s，取不到它信任的 CA，无法与期望指纹 %s 比对",
				verifyCACertPath, want)}
	case actual == want:
		return contract.CheckResult{Name: name, OK: true,
			Detail: fmt.Sprintf("节点 %s 的 CA 公钥 sha256 = %s，与 hub 给的期望一致",
				verifyCACertPath, actual)}
	default:
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("节点 %s 的 CA 公钥 sha256 = %s，hub 给的期望 = %s：节点信任的不是这套集群的 CA",
				verifyCACertPath, actual, want)}
	}
}

// verifyKubeletServerCheck 判 kubelet.conf 里的 server: 是否与 hub 给的期望 API 入口一致。
//
// 比对前把**两侧都归一成端点形态**（`host:port`）：节点文件里写的是 URL
// （`https://localhost:6443`，kubelet 要的就是 URL），而 hub 给的期望是端点
// （`localhost:6443`，与 JoinSpec.URL / healthz 探针同一个写法）。不归一的话，
// 一台完全健康的节点会被报成“kubelet 连的不是期望的 API 入口”——2026-11-14 真机
// 第一次跑 verify 就是这个假 FAIL。
//
// 归一之后仍是字面比对（不做“host 不同但指向同一集群”的推断）：契约说 hub 给期望、
// agent 只比对。hub 下发前要按目标节点的 kubelet 约定填这个值（kubespray worker 会被
// join 改写为 localhost:6443，控制面则是自己的地址），填错了这里就该报不通过。
func verifyKubeletServerCheck(facts nodefacts.Facts, expect contract.VerifyExpect) contract.CheckResult {
	const name = verifyCheckKubeletServer
	want := strings.TrimSpace(expect.APIServer)
	got := strings.TrimSpace(facts.KubeletServer)
	switch {
	case want == "":
		return contract.CheckResult{Name: name,
			Detail: "hub 没有给出期望的 API 入口（Expect.APIServer 为空），无法比对"}
	case got == "":
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("读不到 %s 里的 server:（文件不存在或没有该字段），期望 %s",
				verifyKubeletConfPath, want)}
	case joinEndpoint(got) == joinEndpoint(want):
		return contract.CheckResult{Name: name, OK: true,
			Detail: fmt.Sprintf("%s 的 server: = %s，与 hub 给的期望一致（端点 %s）",
				verifyKubeletConfPath, got, joinEndpoint(want))}
	default:
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("%s 的 server: = %s（端点 %s），hub 给的期望 = %s：kubelet 连的不是期望的 API 入口",
				verifyKubeletConfPath, got, joinEndpoint(got), want)}
	}
}

// verifyClientCertCNCheck 判 kubelet 用的客户端证书 CN 是否为 system:node:<hostname>。
//
// 优先用事实里的 ClientCertCN（来自 /var/lib/kubelet/pki/kubelet-client-current.pem，
// kubelet 真正加载的那张）。取不到时退一步读 kubelet.conf 里内嵌的 client-certificate-data：
// 有些节点 pki 目录被清过，证书只留在 kubeconfig 里。两个来源都没有就报 OK=false 并说清
// "判不了"，而不是静默通过。
func verifyClientCertCNCheck(d Deps, facts nodefacts.Facts) contract.CheckResult {
	const name = verifyCheckClientCertCN
	want := ""
	if hostname := strings.TrimSpace(facts.Hostname); hostname != "" {
		want = "system:node:" + hostname
	}

	cn := strings.TrimSpace(facts.ClientCertCN)
	source := verifyClientCertPath
	if cn == "" {
		if embedded, err := verifyCertCNFromKubeletConf(d); err == nil && embedded != "" {
			cn, source = embedded, verifyKubeletConfPath
		}
	}

	switch {
	case want == "":
		return contract.CheckResult{Name: name,
			Detail: "取不到节点主机名（hostname 为空），无法判定客户端证书 CN 是否正确"}
	case cn == "":
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("读不到 kubelet 客户端证书（%s 与 %s 都没有可用证书），无法判定 CN，期望 %s",
				verifyClientCertPath, verifyKubeletConfPath, want)}
	case cn == want:
		return contract.CheckResult{Name: name, OK: true,
			Detail: fmt.Sprintf("客户端证书 CN = %s，与主机名一致（来源 %s）", cn, source)}
	default:
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("客户端证书 CN = %s，期望 %s（来源 %s）：节点身份用的不是本机名",
				cn, want, source)}
	}
}

// verifyCertCNFromKubeletConf 从 kubelet.conf 内嵌的 client-certificate-data 里读客户端证书 CN。
//
// 只认 kubeconfig 里内嵌的 base64 PEM；引外部文件（client-certificate:）的情况由
// /var/lib/kubelet/pki 那条路径覆盖，这里不再解析 YAML。
func verifyCertCNFromKubeletConf(d Deps) (string, error) {
	data, ok := d.Node.ReadFile(verifyKubeletConfPath)
	if !ok {
		return "", fmt.Errorf("读不到 %s", verifyKubeletConfPath)
	}
	var b64 string
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "client-certificate-data:") {
			continue
		}
		b64 = strings.TrimSpace(strings.TrimPrefix(t, "client-certificate-data:"))
		break
	}
	if b64 == "" {
		return "", fmt.Errorf("%s 里没有 client-certificate-data", verifyKubeletConfPath)
	}
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", fmt.Errorf("解码 %s 的 client-certificate-data: %w", verifyKubeletConfPath, err)
	}
	block, _ := pem.Decode(der)
	if block == nil {
		return "", fmt.Errorf("%s 的 client-certificate-data 不是合法 PEM", verifyKubeletConfPath)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("解析 %s 的客户端证书: %w", verifyKubeletConfPath, err)
	}
	return cert.Subject.CommonName, nil
}

// verifyKubeletPortCheck 判 `ss -lnt` 里有没有 :10250（kubelet 的只读端口）。
func verifyKubeletPortCheck(ctx context.Context, d Deps) contract.CheckResult {
	const name = verifyCheckKubeletPort
	if !d.Node.HasCommand("ss") {
		return contract.CheckResult{Name: name,
			Detail: "节点上没有 ss 工具，无法判定 10250 是否在监听"}
	}
	out := d.Node.Output(ctx, "ss", "-lnt")
	if strings.TrimSpace(out) == "" {
		return contract.CheckResult{Name: name, Detail: "ss -lnt 没有输出，无法判定 10250 是否在监听"}
	}
	if line := verifyLineContaining(out, ":10250"); line != "" {
		return contract.CheckResult{Name: name, OK: true,
			Detail: fmt.Sprintf("ss -lnt 里有 :10250 的监听：%s", snippet(line, verifyDetailSnippetMax))}
	}
	return contract.CheckResult{Name: name,
		Detail: "ss -lnt 里没有 :10250 的监听：kubelet 的只读端口没开"}
}

// verifyContainerdActiveCheck 判 containerd 是否在运行（复用事实里的 ContainerdActive）。
func verifyContainerdActiveCheck(d Deps, facts nodefacts.Facts) contract.CheckResult {
	const name = verifyCheckContainerdActive
	if !d.Node.HasCommand("systemctl") {
		return contract.CheckResult{Name: name,
			Detail: "节点上没有 systemctl，无法判定 containerd 是否在运行"}
	}
	if facts.Env.ContainerdActive {
		return contract.CheckResult{Name: name, OK: true,
			Detail: "containerd 正在运行（systemctl is-active containerd = active）"}
	}
	return contract.CheckResult{Name: name,
		Detail: "containerd 未在运行：systemctl is-active containerd 不是 active（期望 active）"}
}

// verifyAPIHealthzCheck 探本机 API 入口 `https://<Expect.APIServer>/healthz`，**带有限的等待**。
//
// 用 RunOK 而不是 Output：这里要的正是退出码（Output 会把它丢掉）。探不通只是这一条
// OK=false，不是动作失败。
//
// 为什么要等：verify 紧跟在 join 后面跑，而节点上的本机代理（kubespray 的 nginx-proxy）
// 与 kubelet 都是刚被重启的，入口要过几秒才 listen。2026-11-14 真机一次 move 就是被这
// 个卡住的：join 12:11:41 成功、verify 同一秒跑，curl 退出 7（连接被拒）；一分钟后再探是 `ok`。
// 这是**同一类假 FAIL**：把“刚起来”当成“不可达”。等待是有界的（服务真不起来仍然报 FAIL），
// 且只读（不发任何写操作）。
func verifyAPIHealthzCheck(ctx context.Context, d Deps, expect contract.VerifyExpect) contract.CheckResult {
	const name = verifyCheckAPIHealthz
	url, err := verifyHealthzURL(expect.APIServer)
	if err != nil {
		return contract.CheckResult{Name: name, Detail: err.Error()}
	}
	if !d.Node.HasCommand("curl") {
		return contract.CheckResult{Name: name,
			Detail: "节点上没有 curl 工具，无法探测 " + url}
	}
	deadline := time.Now().Add(verifyHealthzWait)
	var lastErr error
	var out string
	for {
		out, lastErr = d.Node.RunOK(ctx, "curl", "-sk", "--max-time", verifyHealthzMaxTime, url)
		if lastErr == nil {
			break
		}
		if !time.Now().Before(deadline) {
			// 等待预算为 0 时（用例里会这么设）不写"等了 0s"这种废话。
			waited := ""
			if verifyHealthzWait > 0 {
				waited = fmt.Sprintf("；等了 %s 仍未起来", verifyHealthzWait)
			}
			return contract.CheckResult{Name: name,
				Detail: fmt.Sprintf("%s 不可达：curl 退出非 0（%v）%s", url, lastErr, waited)}
		}
		select {
		case <-ctx.Done():
			return contract.CheckResult{Name: name,
				Detail: fmt.Sprintf("%s 不可达：等待被取消（%v）", url, ctx.Err())}
		case <-time.After(verifyHealthzInterval):
		}
	}
	return contract.CheckResult{Name: name, OK: true,
		Detail: fmt.Sprintf("%s 可通（curl 退出码 0，响应 %q）", url, snippet(out, verifyDetailSnippetMax))}
}

// verifyImagesCheck 拉取"这台机器上真的会被用到的镜像"，逐条报到同一条结论里。
//
// 只在 args.PullImages=true 时被调用（见 Verify）。判不了就报 OK=false：没有 crictl、
// 或者连沙箱/代理镜像都取不到时，"拉过了"这句话无从证明。
func verifyImagesCheck(ctx context.Context, d Deps, facts nodefacts.Facts) contract.CheckResult {
	const name = verifyCheckImagesPulled
	images := verifyPullImages(facts)
	if !d.Node.HasCommand("crictl") {
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("节点上没有 crictl 工具，无法完成镜像拉取检查（需要拉取的镜像：%s）",
				orNone(images))}
	}
	if len(images) == 0 {
		return contract.CheckResult{Name: name,
			Detail: "取不到需要拉取的镜像（containerd 没配 sandbox 镜像、也没有代理镜像清单），无法判定"}
	}

	var failed, pulled []string
	for _, image := range images {
		if _, err := d.Node.RunOK(ctx, "crictl", "-r", verifyCRISocket, "pull", image); err != nil {
			failed = append(failed, fmt.Sprintf("%s（%v）", image, err))
			continue
		}
		pulled = append(pulled, image)
	}
	if len(failed) > 0 {
		return contract.CheckResult{Name: name,
			Detail: fmt.Sprintf("镜像拉取失败：%s；已成功：%s",
				strings.Join(failed, "、"), orNone(pulled))}
	}
	return contract.CheckResult{Name: name, OK: true,
		Detail: fmt.Sprintf("镜像拉取完成（%s）", strings.Join(pulled, "、"))}
}

// verifyPullImages 返回这台机器上真的会被拉取的镜像：沙箱镜像与本地代理镜像，去重保序。
//
// 与 nodefacts 的 registryMirrorReady 取同一组镜像（那边的注释解释了为什么只查这两个：
// 别的镜像不在这台机器的关键路径上）。
func verifyPullImages(facts nodefacts.Facts) []string {
	var out []string
	seen := map[string]bool{}
	for _, image := range []string{facts.Env.ContainerdSandbox, facts.Env.ProxyImage} {
		image = strings.TrimSpace(image)
		if image == "" || seen[image] {
			continue
		}
		seen[image] = true
		out = append(out, image)
	}
	return out
}

// verifyHealthzURL 把 hub 给的 API 入口拼成 healthz 探测地址。
func verifyHealthzURL(apiServer string) (string, error) {
	s := strings.TrimSpace(apiServer)
	if s == "" {
		return "", fmt.Errorf("hub 没有给出期望的 API 入口（Expect.APIServer 为空），无法探测 healthz")
	}
	if !strings.Contains(s, "://") {
		// 注册表里的入口通常是 `<ip>:6443` 这种裸地址；curl 需要 scheme。
		s = "https://" + s
	}
	return strings.TrimRight(s, "/") + "/healthz", nil
}

// verifyLineContaining 返回第一行包含子串的行（去掉首尾空白）。
func verifyLineContaining(text, sub string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, sub) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}
