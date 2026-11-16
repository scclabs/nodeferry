package actions

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// 本文件钉 join 动作的**行为契约**：凭据优先级、kubeadm 命令行逐字、幂等判据、
// 凭据的删除时机、失败时的日志与错误表达。姿势与 actions_test.go 一致：
// 真实临时文件系统 + 假命令表，断言写死期望值（不与旧 bash 脚本做对照）。
//
// 两个刻意的取舍：
//   - 60s 等 kubelet.conf 与 healthz 探针在测试里换成毫秒级/可改地址的接缝（见 join.go 的
//     接缝说明），但轮询与探测**代码路径本身**照跑，不 mock；
//   - 证书用 ECDSA 现造：CA 指纹（公钥 SPKI 的 sha256）与密钥类型无关，
//     而在测试里钉住"同一个 CA → 同一个指纹、不同 CA → 不同指纹"才是幂等判据的要害。

// joinTestSpec 是多数用例的基线凭据：URL/Token/CACertHash 齐全，ServerOverride 用 kubespray 约定值。
func joinTestSpec() contract.JoinSpec {
	return contract.JoinSpec{
		URL:            "192.0.2.11:6443",
		Token:          "abcdef.0123456789abcdef",
		CACertHash:     "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		ServerOverride: "localhost:6443",
	}
}

// joinNormalizeTimeouts 把等待类接缝压到毫秒级，并在用例结束时还原。
//
// 还原必须做：这些是包级变量，用例之间会互相影响（并发跑 `go test ./...` 时更是如此）。
func joinNormalizeTimeouts(t *testing.T) {
	t.Helper()
	timeout, interval := joinKubeletConfTimeout, joinKubeletConfInterval
	joinKubeletConfTimeout, joinKubeletConfInterval = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { joinKubeletConfTimeout, joinKubeletConfInterval = timeout, interval })
}

// joinCmdRecorder 记录**实际执行过**的每一条命令行。
//
// 为什么不用 fakeNode.cmds 的键来判"跑没跑过 kubeadm"：那张表是"允许跑什么"的清单，
// 不是执行记录；查它会把"没登记的 unauthorized 报错"当成"没跑"。日志文件名带时间戳，
// 也无法预先登记，所以这里必须记录真实调用。
type joinCmdRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *joinCmdRecorder) record(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
}

func (r *joinCmdRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

// joinFirstWithPrefix 返回第一条以 prefix 开头的命令行（没跑过则返回空串）。
func joinFirstWithPrefix(lines []string, prefix string) string {
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// joinKubeadmCalled 判命令表里有没有 kubeadm join（幂等用例的核心断言）。
func joinKubeadmCalled(lines []string) bool {
	return joinFirstWithPrefix(lines, "kubeadm join") != ""
}

// depsWithNode 换掉 Deps 里的节点环境（记录层就装在这里），其余字段不变。
func depsWithNode(deps Deps, node *nodeio.Env) Deps {
	deps.Node = node
	return deps
}

// joinRecordedNode 在 fakeNode 之上包一层执行记录。
//
// handle 先试：返回 (out, err, true) 表示它就是这条命令的结果。返回 false 时回落到原命令表
// （没登记的命令仍旧报 execNotFound，与真实节点上没装那个工具同形）。
func joinRecordedNode(n *fakeNode, handle func(line string) (string, error, bool)) (*nodeio.Env, *joinCmdRecorder) {
	rec := &joinCmdRecorder{}
	base := n.node()
	// 采集与捕获走同一张命令表：动作侧会按命令挑 Run(只要 stdout) 或 RunCapture
	// (连 stderr)，两个接缝必须看到同一份假命令，否则用例会去 exec 真程序。
	run := func(ctx context.Context, name string, args ...string) (string, error) {
		line := strings.TrimSpace(name + " " + strings.Join(args, " "))
		rec.record(line)
		if handle != nil {
			if out, err, ok := handle(line); ok {
				return out, err
			}
		}
		return base.Run(ctx, name, args...)
	}
	return &nodeio.Env{
		Env: &nodefacts.Env{
			Root:     n.root,
			Run:      run,
			LookPath: base.LookPath,
		},
		CaptureRun: run,
	}, rec
}

// joinKubeadmWritesConf 是"kubeadm join 成功"的假实现：顺手把 kubelet.conf 写出来
// （真机上这是 kubelet 收到 bootstrap kubeconfig 之后自己做的）。
func joinKubeadmWritesConf(n *fakeNode, conf string) func(string) (string, error, bool) {
	return func(line string) (string, error, bool) {
		if !strings.HasPrefix(line, "kubeadm join") {
			return "", nil, false
		}
		if err := n.node().WriteFile("/etc/kubernetes/kubelet.conf", []byte(conf), 0o600); err != nil {
			return "", err, true
		}
		return "", nil, true
	}
}

// joinKubeadmFails 是"kubeadm join failed"的假实现：stdout 里带一段结论，用于钉住日志与错误表达。
func joinKubeadmFails(out string) func(string) (string, error, bool) {
	return func(line string) (string, error, bool) {
		if !strings.HasPrefix(line, "kubeadm join") {
			return "", nil, false
		}
		return out, fmt.Errorf("exit status 1"), true
	}
}

// joinDefaults 登记正常路径会跑到的命令与工具路径。
func joinDefaults(n *fakeNode) {
	n.cmd("hostname", "exec-01")
	n.cmd("systemctl is-active containerd", "active")
	n.cmd("systemctl is-active kubelet", "active")
	n.cmd("systemctl daemon-reload", "")
	n.cmd("systemctl enable kubelet", "")
	n.cmd("systemctl restart kubelet", "")
	n.cmd("kubeadm version -o short", "v1.30.0")
	n.hasPath("kubeadm", "/usr/bin/kubeadm")
}

// joinWriteClientCert 造出 kubelet 的客户端证书文件，表示"join 真的走完了"。
// 它只是一个存在性证据：本动作只判"在不在"，不解析内容（解析在 verify 的 client-cert-cn 那条）。
func joinWriteClientCert(t *testing.T, deps Deps) {
	t.Helper()
	if err := deps.Node.WriteFile(joinClientCertPath, []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// joinNewCA 现造一张自签 CA，返回 PEM 与它的公钥 sha256（裸 hex，不带 sha256: 前缀）。
func joinNewCA(t *testing.T) ([]byte, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA private key failed: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kubernetes"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("sign CA certificate failed: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	fp, err := nodefacts.FingerprintFromCertPEM(pemBytes)
	if err != nil {
		t.Fatalf("compute CA fingerprint failed: %v", err)
	}
	return pemBytes, fp
}

// joinClientCert 造一张 kubelet 客户端证书（只有 CN 是被断言的东西）。
func joinClientCert(t *testing.T, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate client private key failed: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("sign client certificate failed: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// joinLogFiles 列出 LogsDir 下的 join 日志文件名（宿主机路径，用于 os.Stat 查权限）。
// 日志统一在 ~/.nodeferry/logs（运维约定），不再在 toolsDir/logs。
func joinLogFiles(t *testing.T, n *fakeNode, logsDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(n.root, strings.TrimPrefix(logsDir, "/")))
	if err != nil {
		t.Fatalf("read join log directory failed: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// ---- 凭据优先级 ----

// TestJoinPrefersHubSpecOverLocalFile 是"凭据来源优先 hub 的新值"。
//
// 本地文件是**上一轮窗口**留下的（旧 token），hub 这次带了新值：用旧值去 join 会以一条
// 与真实原因无关的鉴权报错结束，还会让"重开窗口"这个动作白做。
// TestJoinEndpointIsKubeadmDialect 钉住"喂给 kubeadm 的地址不能带 scheme"。
//
// 真机来由（2026-11-14）：hub 曾下发 `https://192.0.2.10:6443`，kubeadm 直接拒绝：
//
//	discovery.bootstrapToken.apiServerEndpoint: Invalid value: "https://192.0.2.10:6443":
//	address https://192.0.2.10:6443: too many colons in address
//
// 结果每一次 join 都失败，而失败日志又是空的（那时只收 stdout）。这条用例把两件事都钉住：
// 参数里的端点形态，以及"旧凭据里的 scheme 仍被归一"（窗口内已经落盘的文件不能作废）。
func TestJoinEndpointIsKubeadmDialect(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"192.0.2.10:6443", "192.0.2.10:6443"},
		{"https://192.0.2.10:6443", "192.0.2.10:6443"},
		{"http://192.0.2.10:6443", "192.0.2.10:6443"},
		{"  https://192.0.2.10:6443/  ", "192.0.2.10:6443"},
	} {
		if got := joinEndpoint(tc.in); got != tc.want {
			t.Errorf("joinEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	spec := contract.JoinSpec{URL: "https://192.0.2.10:6443", Token: "aaa.bbb", CACertHash: "sha256:cc"}
	args := joinKubeadmArgs(spec)
	if len(args) < 2 || args[0] != "join" || args[1] != "192.0.2.10:6443" {
		t.Fatalf("endpoint in kubeadm args = %v, want join 192.0.2.10:6443", args)
	}
	if line := strings.Join(args, " "); strings.Contains(line, "https://") {
		t.Fatalf("kubeadm args must not contain an address with a scheme: %s", line)
	}
}

func TestJoinPrefersHubSpecOverLocalFile(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)

	stale := joinTestSpec()
	stale.Token = "stale1.0000000000000000"
	stale.CACertHash = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	stale.ServerOverride = "stale.example:6443"
	if err := writeJoinSpec(deps, stale); err != nil {
		t.Fatalf("create stale local credential failed: %v", err)
	}

	hub := joinTestSpec()
	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))

	res, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{Spec: hub})
	if err != nil {
		t.Fatalf("join should not fail: %v", err)
	}

	got := joinFirstWithPrefix(rec.all(), "kubeadm join")
	if !strings.Contains(got, "--token "+hub.Token) {
		t.Fatalf("command line should use the new token issued by hub, got: %s", got)
	}
	if strings.Contains(got, stale.Token) {
		t.Fatalf("command line must not contain the old token from the local file, got: %s", got)
	}
	if !strings.Contains(got, "--discovery-token-ca-cert-hash "+hub.CACertHash) {
		t.Fatalf("command line should use the CA hash issued by hub, got: %s", got)
	}
	// server 改写用的一定是 hub 的 ServerOverride，不是本地文件里的。
	conf, _ := node.ReadFile(joinKubeletConfPath)
	if !strings.Contains(string(conf), "server: https://localhost:6443") {
		t.Fatalf("server should be rewritten per hub's ServerOverride, file contents:\n%s", conf)
	}
	if !res.KubeletConfGenerated {
		t.Fatal("kubelet.conf was generated; result should report true")
	}
}

// TestJoinUsesLocalSpecWhenHubSendsNone 是正常路径：凭据在 cutover 时已经落在节点上了。
func TestJoinUsesLocalSpecWhenHubSendsNone(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)

	local := joinTestSpec()
	local.Token = "local1.1111111111111111"
	if err := writeJoinSpec(deps, local); err != nil {
		t.Fatalf("create local credential failed: %v", err)
	}
	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))

	if _, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{}); err != nil {
		t.Fatalf("join should not fail: %v", err)
	}
	got := joinFirstWithPrefix(rec.all(), "kubeadm join")
	if !strings.Contains(got, "--token "+local.Token) {
		t.Fatalf("command line should use the token from the local credential, got: %s", got)
	}
	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("local credential must be deleted after a successful join")
	}
}

// TestJoinWithoutAnyCredentials 是"两边都没有"：错误必须说清是**没收到过 cutover 下发的凭据**，
// 而不是"token 为空"——后者会把人引去查 hub 的签发，前者才是真相。
func TestJoinWithoutAnyCredentials(t *testing.T) {
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	node, rec := joinRecordedNode(n, nil)

	_, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{})
	if err == nil {
		t.Fatal("must error when there is no credential on either side")
	}
	for _, want := range []string{"never received credentials issued by cutover", joinSpecFile, deps.Host} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should contain %q, got: %v", want, err)
		}
	}
	if joinKubeadmCalled(rec.all()) {
		t.Fatal("kubeadm must not run without a credential")
	}
}

// TestJoinRejectsHalfSpecFromHub 锁住"半份凭据拦在窗口之前"：只给一个字段既不是没给、
// 也不是给了，本动作不许猜（猜错的方向只有拿半个 token 去连集群）。
// TestJoinClearsKubeadmsLeftoverBootstrapConf 钉住"失败的 join 之后还能重试"。
//
// 真机来由（2026-11-14 §8 带外恢复 drill）：第一次 recover 的 join 在 kubelet-start 阶段失败
// （目标集群里还有同名 Ready Node），kubeadm 把 /etc/kubernetes/bootstrap-kubelet.conf 留在了
// 节点上——里面是**明文 token**。第二次 recover 于是连 preflight 都过不去：
//
//	[ERROR FileAvailable--etc-kubernetes-bootstrap-kubelet.conf]: ... already exists
//
// 也就是说"重跑 join 是安全的"这条承诺被 kubeadm 自己的残留打破了。
func TestJoinClearsKubeadmsLeftoverBootstrapConf(t *testing.T) {
	n := newFakeNode(t)
	joinDefaults(n)
	caPEM, caHash := joinNewCA(t)
	n.write(joinCACertPath, string(caPEM))
	// 上一次失败的 join 留下的东西：bootstrap kubeconfig（明文 token）。
	n.write(joinBootstrapConfPath, "apiVersion: v1\nkind: Config\nusers:\n- user:\n    token: abcdef.0123456789abcdef\n")
	spec := joinTestSpec()
	spec.CACertHash = "sha256:" + caHash

	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))
	if _, err := Join(context.Background(), depsWithNode(specDeps(n), node), contract.JoinArgs{Spec: spec}); err != nil {
		t.Fatalf("a leftover bootstrap kubeconfig must not block this join: %v", err)
	}
	if _, ok := node.ReadFile(joinBootstrapConfPath); ok {
		t.Fatal("join cleanup must delete kubeadm's bootstrap kubeconfig (it holds a plaintext token)")
	}
	if !joinKubeadmCalled(rec.all()) {
		t.Fatal("kubeadm should actually run this time")
	}
}

// TestJoinReportsWhenLeftoverBootstrapCannotBeRemoved 锁住"删不掉要说出来"：
// join 已经成了，但节点上还留着一份明文 token——这不能静默。
func TestJoinReportsWhenLeftoverBootstrapCannotBeRemoved(t *testing.T) {
	n := newFakeNode(t)
	joinDefaults(n)
	caPEM, caHash := joinNewCA(t)
	n.write(joinCACertPath, string(caPEM))
	spec := joinTestSpec()
	spec.CACertHash = "sha256:" + caHash

	n.write(joinBootstrapConfPath, "token: abcdef.0123456789abcdef\n")
	node, _ := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))
	// 让"删不掉"这件事真的发生：把父目录设成只读（删目录项需要写权限）。
	dir := filepath.Dir(filepath.Join(n.root, joinBootstrapConfPath))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("change directory permissions failed: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	_, err := Join(context.Background(), depsWithNode(specDeps(n), node), contract.JoinArgs{Spec: spec})
	if err == nil {
		t.Fatal("must error when a leftover credential cannot be deleted (the plaintext token would still be on the node)")
	}
	if !strings.Contains(err.Error(), joinBootstrapConfPath) {
		t.Fatalf("error must name the file: %v", err)
	}
}

func TestJoinRejectsHalfSpecFromHub(t *testing.T) {
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	node, rec := joinRecordedNode(n, nil)

	half := contract.JoinSpec{URL: "192.0.2.11:6443"} // missing token and CA hash
	_, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{Spec: half})
	if err == nil {
		t.Fatal("a half-complete credential must error")
	}
	for _, want := range []string{"the join credentials issued by the hub are incomplete", "token", "caCertHash"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should contain %q, got: %v", want, err)
		}
	}
	if joinKubeadmCalled(rec.all()) {
		t.Fatal("kubeadm must not run with an incomplete credential")
	}
}

// ---- 正常 join：命令行、日志、收尾 ----

// TestJoinKubeadmCommandLineIsExact 逐字钉 kubeadm 命令行。
//
// 这里刻意**不用** --ignore-preflight-errors 的名字做"包含"断言，而是整行相等：
// 四个名字、顺序、逗号分隔都是 kubeadm 的解析输入，少一个就会在真机上以 preflight
// 失败结束，而那一步正好落在"身份已经删了"的窗口里。
func TestJoinKubeadmCommandLineIsExact(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))

	if _, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{}); err != nil {
		t.Fatalf("join should not fail: %v", err)
	}
	got := joinFirstWithPrefix(rec.all(), "kubeadm join")
	want := "kubeadm join 192.0.2.11:6443" +
		" --token abcdef.0123456789abcdef" +
		" --discovery-token-ca-cert-hash sha256:1111111111111111111111111111111111111111111111111111111111111111" +
		" --cri-socket unix:///run/containerd/containerd.sock" +
		" --ignore-preflight-errors=DirAvailable--etc-kubernetes-manifests," +
		"FileAvailable--etc-kubernetes-kubelet.conf," +
		"FileAvailable--etc-kubernetes-pki-ca.crt," +
		"Port-10250"
	if got != want {
		t.Fatalf("kubeadm command line wrong:\n got=%s\nwant=%s", got, want)
	}
}

// TestJoinAnnouncesTheSilentStep 钉住"开始一件会安静很久的事"必须自己说一声。
//
// 真机来由（2026-11-14）：hub 在批次结束时回收了引导 token，节点上的凭据还在，于是 kubeadm
// 在发现阶段以 5 秒一档重试、默认最长 5 分钟；这段时间里 `agent recover` 一个字都不打，
// 带外通道上只能看到"命令卡住不动"——那一次被我们误判成了死锁。
func TestJoinAnnouncesTheSilentStep(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}

	var lines []string
	announcedBeforeKubeadm := false
	node, _ := joinRecordedNode(n, func(line string) (string, error, bool) {
		if strings.HasPrefix(line, "kubeadm join") {
			announcedBeforeKubeadm = len(lines) > 0
		}
		return joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n")(line)
	})
	deps = depsWithNode(deps, node)
	deps.Logf = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }

	if _, err := Join(context.Background(), deps, contract.JoinArgs{}); err != nil {
		t.Fatalf("join should not fail: %v", err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "kubeadm join") {
		t.Fatalf("a slow step should produce exactly one hint that names the step, got: %v", lines)
	}
	if !announcedBeforeKubeadm {
		t.Fatal("the hint must be printed before kubeadm actually starts, otherwise it cannot explain the silence")
	}
	// 提示里不能出现 token：这类日志会被人原样贴进工单。
	if strings.Contains(lines[0], joinTestSpec().Token) {
		t.Fatalf("token must not appear in the progress log: %s", lines[0])
	}
}

// TestJoinDoesNotPassUnverifiedKubeadmFlags 钉住"不往 kubeadm 上挂没在真机验过的旗标"。
//
// 2026-11-14 真机教训：为了把发现阶段的重试从 5 分钟收短，加过一个 `--discovery-timeout=90s`；
// 这台 kubeadm（目标集群的版本）没有这个旗标，直接 `unknown flag` 退出——于是**每一次 join
// 都失败**，连事后把节点还原回原集群那一趟也失败。发现阶段的上限只能由 kubeadm 自己决定，
// nodeferry 能做的是把这一步说出来（TestJoinAnnouncesTheSilentStep）并把真因讲清
// （TestJoinFailureHintNamesTheReclaimedToken）。
func TestJoinDoesNotPassUnverifiedKubeadmFlags(t *testing.T) {
	line := strings.Join(joinKubeadmArgs(joinTestSpec()), " ")
	for _, banned := range []string{"--discovery-timeout", "--timeout"} {
		if strings.Contains(line, banned) {
			t.Fatalf("kubeadm args contain a flag not verified on real hardware %s: %s", banned, line)
		}
	}
}

// TestJoinFailureHintNamesTheReclaimedToken 钉住"报错措辞与真因不符"时补的那句人话。
func TestJoinFailureHintNamesTheReclaimedToken(t *testing.T) {
	kubeadmOut := "error execution phase preflight: couldn't validate the identity of the API Server: " +
		"could not find a JWS signature in the cluster-info ConfigMap for token ID \"29bexn\""
	if got := joinFailureHint(kubeadmOut); !strings.Contains(got, "bootstrap token") {
		t.Fatalf("the meaning of this error should be explained (token no longer valid), but got %q", got)
	}
	for _, other := range []string{"", "connection refused", "permission denied"} {
		if got := joinFailureHint(other); got != "" {
			t.Fatalf("unrecognized failures must not be guessed; input %q produced %q", other, got)
		}
	}
}

// TestJoinPassesKubeadmOutputToTheHint 钉住提示的"管道"：kubeadm 的输出真的递到了 joinFailureHint。
//
// 纯函数有用例还不够：如果哪次重构把 out 清空（或只留 stdout），提示会静默消失，
// 而失败信息看上去一切正常。
func TestJoinPassesKubeadmOutputToTheHint(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	const kubeadmOut = "[preflight] Running pre-flight checks\n" +
		"error execution phase preflight: couldn't validate the identity of the API Server: " +
		"could not find a JWS signature in the cluster-info ConfigMap for token ID \"29bexn\""
	node, _ := joinRecordedNode(n, joinKubeadmFails(kubeadmOut))

	_, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{Spec: joinTestSpec()})
	if err == nil {
		t.Fatal("Join must error when kubeadm join fails")
	}
	if !strings.Contains(err.Error(), "bootstrap token") {
		t.Fatalf("the root cause of this error should be added to the error (token no longer valid), got: %v", err)
	}
}

// TestJoinRequiresContainerdActive 钉住前置判据：containerd 没起来就先 prep。
//
// 不拦的话 kubeadm 的报错指向 CRI socket，读的人会去查 socket 文件，而真相是"还没 prep"。
func TestJoinRequiresContainerdActive(t *testing.T) {
	n := newFakeNode(t)
	joinDefaults(n)
	delete(n.cmds, "systemctl is-active containerd")
	deps := specDeps(n)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	node, rec := joinRecordedNode(n, nil)

	_, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{})
	if err == nil {
		t.Fatal("must error when containerd is not active")
	}
	for _, want := range []string{"containerd", "active", "prep", joinCRISocket} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should contain %q, got: %v", want, err)
		}
	}
	if joinKubeadmCalled(rec.all()) {
		t.Fatal("kubeadm must not run when containerd is not up")
	}
}

// TestJoinRequiresKubeadm 钉住"kubeadm 不在 PATH"的后果说明：节点停在窗口里。
func TestJoinRequiresKubeadm(t *testing.T) {
	n := newFakeNode(t)
	joinDefaults(n)
	delete(n.paths, "kubeadm")
	deps := specDeps(n)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	node, rec := joinRecordedNode(n, nil)

	_, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{})
	if err == nil {
		t.Fatal("must error when kubeadm is not in PATH")
	}
	for _, want := range []string{"kubeadm not found", "old cluster", "target cluster"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should contain %q, got: %v", want, err)
		}
	}
	if joinKubeadmCalled(rec.all()) {
		t.Fatal("must not try to run kubeadm when it is not in PATH")
	}
	// 失败路径必须保留凭据（重试要用）。
	if !deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("local credential must be kept on failure")
	}
}

// TestJoinSuccessFinalizesAndDropsCredentials 是成功路径的完整出口状态。
func TestJoinSuccessFinalizesAndDropsCredentials(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, "apiVersion: v1\nclusters:\n- cluster:\n    server: https://192.0.2.11:6443\n"))

	res, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{})
	if err != nil {
		t.Fatalf("join should not fail: %v", err)
	}

	conf, ok := node.ReadFile(joinKubeletConfPath)
	if !ok {
		t.Fatal("kubelet.conf should exist")
	}
	// ServerOverride 为空之外的默认路径在另一个用例里钉；这里给的是显式的 localhost:6443。
	if !strings.Contains(string(conf), "    server: https://localhost:6443") {
		t.Fatalf("server should be rewritten to https://localhost:6443, got:\n%s", conf)
	}
	if strings.Contains(string(conf), "192.0.2.11") {
		t.Fatalf("control-plane IP must not remain after the rewrite, got:\n%s", conf)
	}

	// 备份存在且内容是被改写**之前**的原件。
	entries, err := os.ReadDir(filepath.Join(n.root, "etc/kubernetes"))
	if err != nil {
		t.Fatal(err)
	}
	var backup string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "kubelet.conf.bak-") {
			backup = e.Name()
		}
	}
	if backup == "" {
		t.Fatalf("a backup must be kept before rewriting, directory contents: %v", entries)
	}
	backupData, _ := node.ReadFile(filepath.Join("/etc/kubernetes", backup))
	if !strings.Contains(string(backupData), "server: https://192.0.2.11:6443") {
		t.Fatalf("the backup should be the original before the rewrite, got:\n%s", backupData)
	}

	// 收尾三条命令都要跑到，且顺序是 daemon-reload → enable → restart。
	//
	// **daemon-reload 不带单元名**：`systemctl daemon-reload kubelet` 在真机上被 systemd
	// 判 "Too many arguments." 并返回 1，2026-11-14 的 join 就是被它记成失败的（此前的
	// 假节点把这条非法命令行登记成成功，于是用例反而钉住了 bug）。
	lines := rec.all()
	var unitLines []string
	for _, l := range lines {
		// 只挑收尾那三条：is-active 与 cat 是采集用的只读命令，不算收尾。
		if l == "systemctl daemon-reload" ||
			(strings.HasPrefix(l, "systemctl ") && strings.HasSuffix(l, " kubelet") &&
				!strings.Contains(l, "is-active") && !strings.Contains(l, "cat")) {
			unitLines = append(unitLines, l)
		}
	}
	wantUnits := []string{"systemctl daemon-reload", "systemctl enable kubelet", "systemctl restart kubelet"}
	if strings.Join(unitLines, "|") != strings.Join(wantUnits, "|") {
		t.Fatalf("cleanup commands wrong:\n got=%v\nwant=%v", unitLines, wantUnits)
	}
	if strings.Contains(strings.Join(lines, "|"), "systemctl daemon-reload kubelet") {
		t.Fatal("daemon-reload must not take unit names: systemd fails with \"Too many arguments.\"")
	}

	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("local credential must be deleted after success (plaintext token must not persist)")
	}
	if !res.KubeletConfGenerated {
		t.Fatal("kubelet.conf is in place; result should report true")
	}
}

// TestJoinLeavesServerAloneWhenOverrideEmpty：ServerOverride 为空 = hub 说"不要动"，不是回落默认值。
//
// 这条钉的是与契约 §2.4、旧脚本（`if [[ -n "$SERVER_OVERRIDE" ]]`）一致的语义：值由 hub 显式给。
// 断言同时检查"没留备份"——只检查 server 没变的话，一个"备份了再写回原值"的实现也能通过，
// 那在节点上会留下一个没人要的 kubelet.conf.bak-*。
func TestJoinLeavesServerAloneWhenOverrideEmpty(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	spec := joinTestSpec()
	spec.ServerOverride = ""
	if err := writeJoinSpec(deps, spec); err != nil {
		t.Fatal(err)
	}
	const original = "server: https://192.0.2.11:6443\n"
	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, original))

	res, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{})
	if err != nil {
		t.Fatalf("join should not fail: %v", err)
	}
	conf, _ := node.ReadFile(joinKubeletConfPath)
	if string(conf) != original {
		t.Fatalf("server must not be changed when ServerOverride is empty, want %q got %q", original, string(conf))
	}
	// 该重启还是要重启：kubelet 得加载新身份，这与"改不改 server"是两件事。
	if joinFirstWithPrefix(rec.all(), "systemctl restart kubelet") == "" {
		t.Fatal("kubelet must be restarted after join even when server is not changed")
	}
	// 没改写就不该留备份（只查 server 没变会放过"备份完又写回原值"的实现）。
	entries, err := os.ReadDir(filepath.Join(n.root, "etc/kubernetes"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "kubelet.conf.bak-") {
			t.Fatalf("no backup should be kept without a rewrite, but %s exists", e.Name())
		}
	}
	if !res.KubeletConfGenerated {
		t.Fatal("kubelet.conf is in place; result should report true")
	}
}

// TestJoinUsesExplicitServerOverride：非空时必须用它的值。
func TestJoinUsesExplicitServerOverride(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	spec := joinTestSpec()
	spec.ServerOverride = "127.0.0.1:7443"
	if err := writeJoinSpec(deps, spec); err != nil {
		t.Fatal(err)
	}
	node, _ := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))

	if _, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{}); err != nil {
		t.Fatalf("join should not fail: %v", err)
	}
	conf, _ := node.ReadFile(joinKubeletConfPath)
	if !strings.Contains(string(conf), "server: https://127.0.0.1:7443") {
		t.Fatalf("server should use the ServerOverride value, got:\n%s", conf)
	}
}

// ---- 日志 ----

// TestJoinWrites0600Log 钉日志的存在性、权限与"不泄漏 token"。
func TestJoinWrites0600Log(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	node, _ := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))

	if _, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{}); err != nil {
		t.Fatalf("join should not fail: %v", err)
	}
	names := joinLogFiles(t, n, deps.LogsDir)
	if len(names) != 1 {
		t.Fatalf("expected exactly one join log, got: %v", names)
	}
	if !strings.HasPrefix(names[0], "kubeadm-join-") || !strings.HasSuffix(names[0], ".log") {
		t.Fatalf("wrong log file name: %s", names[0])
	}
	st, err := os.Stat(filepath.Join(n.root, "var/lib/nodeferry/logs", names[0]))
	if err != nil {
		t.Fatalf("log file should exist: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log permissions should be 600 (it contains the join command with the token printed by kubeadm), got %o", perm)
	}
}

// TestJoinFailureKeepsCredentialsAndReportsLog 是失败路径的表达：
// 日志尾部进错误、错误里有完整日志路径、**凭据保留**（否则重试要等 hub 再开一次窗口）。
func TestJoinFailureKeepsCredentialsAndReportsLog(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	// 刻意不在 stdout 里放 token：本用例还要断言错误信息里没有它。
	const kubeadmOut = "[preflight] Running pre-flight checks\n" +
		"error execution phase preflight: couldn't validate the identity of the API Server\n" +
		"	x509: certificate signed by unknown authority"
	node, _ := joinRecordedNode(n, joinKubeadmFails(kubeadmOut))

	_, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{})
	if err == nil {
		t.Fatal("Join must error when kubeadm join fails")
	}
	names := joinLogFiles(t, n, deps.LogsDir)
	if len(names) != 1 {
		t.Fatalf("a failure must also leave a log, got: %v", names)
	}
	logPath := filepath.Join(deps.LogsDir, names[0])
	if !strings.Contains(err.Error(), logPath) {
		t.Fatalf("the failure error should contain the full log path %s, got: %v", logPath, err)
	}
	if !strings.Contains(err.Error(), "certificate signed by unknown authority") {
		t.Fatalf("the failure error should include the log tail (the conclusion is there), got: %v", err)
	}
	if !strings.Contains(err.Error(), "kubeadm join failed") {
		t.Fatalf("error should state that kubeadm join failed, got: %v", err)
	}
	// 认不出来的失败不该被补上"token 已不可用"那句人话：宁可少说，不要瞎猜。
	if strings.Contains(err.Error(), "bootstrap token") {
		t.Fatalf("this failure is unrelated to the token; the error must not contain a token hint: %v", err)
	}
	// 明文 token 不许出现在错误信息里。
	if strings.Contains(err.Error(), joinTestSpec().Token) {
		t.Fatalf("plaintext token appeared in the error message: %v", err)
	}
	// 日志里有 kubeadm 的输出，但没有我们的命令行回显（token 不进日志）。
	logData, _ := node.ReadFile(logPath)
	if !strings.Contains(string(logData), "certificate signed by unknown authority") {
		t.Fatalf("the log should capture kubeadm output, got:\n%s", logData)
	}
	if strings.Contains(string(logData), joinTestSpec().Token) {
		t.Fatalf("plaintext token appeared in the log:\n%s", logData)
	}
	if !deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("the failure path **must** keep the credential, otherwise a retry has no second half to continue")
	}
}

// TestJoinLogTailIsTruncatedToTail 钉错误信息里的日志截断：保留**尾部**（结论在最后），
// 不然几十 KB 的 kubeadm 日志会把真正的结论淹掉。
func TestJoinLogTailIsTruncatedToTail(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)
	node := n.node()

	head := strings.Repeat("long preflight-phase output\n", 5000)
	tail := "error execution phase preflight: token invalid"
	if err := node.WriteFile("/var/lib/nodeferry/logs/kubeadm-join-1.log", []byte(head+tail), 0o600); err != nil {
		t.Fatal(err)
	}
	got := joinTail(depsWithNode(deps, node), "/var/lib/nodeferry/logs/kubeadm-join-1.log")
	if !strings.HasSuffix(got, tail) {
		t.Fatalf("truncation must keep the tail, got ending: %.80q", got)
	}
	if !strings.HasPrefix(got, "…(earlier output omitted)") {
		t.Fatalf("truncation should have an elision marker, got beginning: %.40q", got)
	}
	if len(got) > joinLogTailMax+64 {
		t.Fatalf("still too long after truncation: %d bytes", len(got))
	}
	// 日志读不到时要说明白，不能静默给空串。
	if got := joinTail(depsWithNode(deps, node), "/var/lib/nodeferry/logs/missing.log"); !strings.Contains(got, "could not be read") {
		t.Fatalf("an unreadable log should be stated explicitly, got: %q", got)
	}
}

// ---- 幂等 ----

// TestJoinIdempotentWhenAlreadyTargetClusterMember 是本次要改掉旧行为的那一条：
// 已有**目标集群**的 kubelet.conf 时不再跑 kubeadm，直接收尾并报 KubeletConfGenerated=true。
// TestJoinRerunsKubeadmWhenIdentityIsHalfDone 钉住"半程状态必须重跑 kubeadm"。
//
// 真机来由（2026-11-14，cn-54）：kubeadm join 先写 kubelet.conf、再启动 kubelet 自举拿客户端
// 证书；在两步之间失败时，节点上留着 kubelet.conf 而没有 /var/lib/kubelet/pki/
// kubelet-client-current.pem。此时 kubelet 每次启动都失败（NRestarts 涨到 75），而幂等判据
// 只看 kubelet.conf 就会**跳过 kubeadm**——重试永远补不上那半程，还会把节点报成 join 成功。
func TestJoinRerunsKubeadmWhenIdentityIsHalfDone(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	caPEM, fp := joinNewCA(t)
	if err := deps.Node.WriteFile(joinCACertPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	// 半程现场：kubelet.conf 在（上一次失败的 join 留下的），客户端证书不在。
	if err := deps.Node.WriteFile(joinKubeletConfPath, []byte("server: https://192.0.2.11:6443\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	spec := joinTestSpec()
	spec.CACertHash = "sha256:" + fp
	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))

	if _, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{Spec: spec}); err != nil {
		t.Fatalf("retrying a half-done state must be able to finish the join: %v", err)
	}
	if !joinKubeadmCalled(rec.all()) {
		t.Fatal("with only kubelet.conf and no client certificate, kubeadm **must** rerun and must not be skipped")
	}
}

func TestJoinIdempotentWhenAlreadyTargetClusterMember(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)

	caPEM, fp := joinNewCA(t)
	if err := deps.Node.WriteFile(joinCACertPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	// 现场：kubelet.conf 与客户端证书都已就位（上一次 join 真的走完了，只是没来得及回报），
	// server 还是控制面 IP。**两份都要写**：只有 kubelet.conf 是"join 半程"的状态，
	// 那种状态必须重跑 kubeadm（见 join.go 的 confBefore 注释）。
	existing := "apiVersion: v1\nclusters:\n- cluster:\n    server: https://192.0.2.11:6443\n"
	if err := deps.Node.WriteFile(joinKubeletConfPath, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	joinWriteClientCert(t, deps)
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	// CA hash 与凭据一致（sha256: + 裸 hex 同一份值）。
	spec := joinTestSpec()
	spec.CACertHash = "sha256:" + fp
	node, rec := joinRecordedNode(n, nil)

	res, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{Spec: spec})
	if err != nil {
		t.Fatalf("already a member of the target cluster must not error (the old implementation died here): %v", err)
	}
	if joinKubeadmCalled(rec.all()) {
		t.Fatalf("already a member of the target cluster must not rerun kubeadm, commands run: %v", rec.all())
	}
	if !res.KubeletConfGenerated {
		t.Fatal("kubelet.conf already present; result should report KubeletConfGenerated=true")
	}
	// 仍然做了收尾：server 被改写（幂等路径也要对齐代理入口）。
	conf, _ := node.ReadFile(joinKubeletConfPath)
	if !strings.Contains(string(conf), "server: https://localhost:6443") {
		t.Fatalf("the idempotent path should also rewrite server, got:\n%s", conf)
	}
	if deps.Node.FileExists(joinSpecPath(deps)) {
		t.Fatal("the idempotent success path must also delete the credential")
	}
}

// TestJoinRejectsForeignClusterIdentity 是幂等判据的另一半：已有身份但 CA 不是目标集群的。
//
// 不拦的话节点会**停在旧集群里**而 hub 以为搬完了——那比一次失败的 join 危险得多。
func TestJoinRejectsForeignClusterIdentity(t *testing.T) {
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)

	// 两种现场：CA 存在但是另一个集群的；CA 干脆不存在（身份半途）。
	caPEM, fp := joinNewCA(t)
	cases := []struct {
		name    string
		writeCA bool
	}{
		{name: "CA belongs to another cluster", writeCA: true},
		{name: "CA does not exist", writeCA: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.writeCA {
				if err := deps.Node.WriteFile(joinCACertPath, caPEM, 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := deps.Node.Remove(joinCACertPath); err != nil {
					t.Fatal(err)
				}
			}
			if err := deps.Node.WriteFile(joinKubeletConfPath, []byte("server: https://10.0.0.9:6443\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// 现场是"一个**完整**的外来身份"：kubelet.conf 与客户端证书都在。
			// 只有 kubelet.conf 属于"join 半程"，那种现场走的是重跑 kubeadm 的路。
			joinWriteClientCert(t, deps)
			spec := joinTestSpec() // its CA hash differs from the CA above
			if tc.writeCA {
				if spec.CACertHash == "sha256:"+fp {
					t.Fatal("test fixture is self-contradictory: the two CA fingerprints must differ")
				}
			}
			if err := writeJoinSpec(deps, spec); err != nil {
				t.Fatal(err)
			}
			node, rec := joinRecordedNode(n, nil)

			_, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{Spec: spec})
			if err == nil {
				t.Fatal("must error when the identity does not belong to the target cluster; cleanup must not run directly")
			}
			// 两种现场的错误正文不同，但都必须点明"需要先 reset/cutover"。
			wants := []string{"reset/cutover"}
			if tc.writeCA {
				wants = append(wants, "another cluster")
			} else {
				wants = append(wants, "does not belong to the target cluster")
			}
			for _, want := range wants {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error should contain %q, got: %v", want, err)
				}
			}
			if joinKubeadmCalled(rec.all()) {
				t.Fatalf("kubeadm must not run when the identity does not belong to the target cluster (it would overwrite the state), got: %v", rec.all())
			}
			// 凭据保留：人工 reset/cutover 之后重试还要用。
			if !deps.Node.FileExists(joinSpecPath(deps)) {
				t.Fatal("credential must be kept on failure")
			}
		})
	}
}

// TestJoinTreatsEmptyKubeletConfAsMissing 钉住"非空"这个判据：
// 0 字节的 kubelet.conf 是半途现场，不能当成"已经有身份了"。
func TestJoinTreatsEmptyKubeletConfAsMissing(t *testing.T) {
	joinNormalizeTimeouts(t)
	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	if err := deps.Node.WriteFile(joinKubeletConfPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJoinSpec(deps, joinTestSpec()); err != nil {
		t.Fatal(err)
	}
	node, rec := joinRecordedNode(n, joinKubeadmWritesConf(n, "server: https://192.0.2.11:6443\n"))

	if _, err := Join(context.Background(), depsWithNode(deps, node), contract.JoinArgs{}); err != nil {
		t.Fatalf("join should not fail: %v", err)
	}
	if !joinKubeadmCalled(rec.all()) {
		t.Fatal("an empty kubelet.conf must be treated as no identity; kubeadm must rerun")
	}
}

// ---- NodeRegistered 的代理判据 ----

// TestJoinNodeRegisteredProxyCriteria 逐条钉三条判据：kubelet active + CN 对 + healthz 通。
func TestJoinNodeRegisteredProxyCriteria(t *testing.T) {
	joinNormalizeTimeouts(t)
	originalURL := joinHealthzURL
	t.Cleanup(func() { joinHealthzURL = originalURL })

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	// 接缝换成测试服务器：协议仍是 https + 自签证书，走的仍是 joinHealthzOK 那段代码。
	joinHealthzURL = srv.URL + "/healthz"

	cases := []struct {
		name     string
		kubelet  string
		hostname string
		cn       string
		want     bool
	}{
		{name: "all three conditions met", kubelet: "active", hostname: "exec-01", cn: "system:node:exec-01", want: true},
		{name: "kubelet not running", kubelet: "inactive", hostname: "exec-01", cn: "system:node:exec-01", want: false},
		{name: "certificate CN is not this node name", kubelet: "active", hostname: "exec-01", cn: "system:node:other-node", want: false},
		{name: "node name cannot be read", kubelet: "active", hostname: "", cn: "system:node:exec-01", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := newFakeNode(t)
			joinDefaults(n)
			// 逐条改命令表：没登记的命令等同于"工具不存在"，于是 hostname 为空。
			n.cmds["systemctl is-active kubelet"] = tc.kubelet + "\n"
			if tc.hostname == "" {
				delete(n.cmds, "hostname")
			} else {
				n.cmds["hostname"] = tc.hostname + "\n"
			}
			deps := specDeps(n)
			if tc.cn != "" {
				node := n.node()
				if err := node.WriteFile("/var/lib/kubelet/pki/kubelet-client-current.pem", joinClientCert(t, tc.cn), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := joinCheckRegistered(context.Background(), deps); got != tc.want {
				t.Fatalf("NodeRegistered proxy check: got=%v want=%v (kubelet=%s hostname=%s cn=%s)",
					got, tc.want, tc.kubelet, tc.hostname, tc.cn)
			}
		})
	}
}

// TestJoinNodeRegisteredFalseWhenHealthzBad 单独钉 healthz 那一环：链路不通就不是"已注册"。
func TestJoinNodeRegisteredFalseWhenHealthzBad(t *testing.T) {
	joinNormalizeTimeouts(t)
	originalURL := joinHealthzURL
	t.Cleanup(func() { joinHealthzURL = originalURL })

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("not ok"))
	}))
	defer srv.Close()
	joinHealthzURL = srv.URL + "/healthz"

	n := newFakeNode(t)
	joinDefaults(n)
	deps := specDeps(n)
	if err := n.node().WriteFile("/var/lib/kubelet/pki/kubelet-client-current.pem",
		joinClientCert(t, "system:node:exec-01"), 0o644); err != nil {
		t.Fatal(err)
	}
	if joinCheckRegistered(context.Background(), deps) {
		t.Fatal("NodeRegistered must be false when healthz is unreachable")
	}
}

// TestJoinHealthzOKProbesHTTPSWithSelfSignedCert 钉探针本身：https + 自签也要能判通。
//
// 不钉这一条的话，把 InsecureSkipVerify 去掉会造成"探针永远 false"——生产里表现为
// NodeRegistered 恒为 false，而 join 其他部分全绿，很难查。
func TestJoinHealthzOKProbesHTTPSWithSelfSignedCert(t *testing.T) {
	originalURL := joinHealthzURL
	t.Cleanup(func() { joinHealthzURL = originalURL })

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer srv.Close()
	joinHealthzURL = srv.URL + "/healthz"
	if !joinHealthzOK(context.Background()) {
		t.Fatal("healthz=ok over self-signed https must count as passing")
	}

	// 指向一个没在监听的端口：探针必须给出 false，而不是卡住（超时由 joinHTTPTimeout 兜）。
	joinHealthzURL = "https://127.0.0.1:1/healthz"
	if joinHealthzOK(context.Background()) {
		t.Fatal("must be false when the probe fails")
	}
}

// ---- server 改写（纯函数）----

// TestJoinReplaceServerLine 穷举 server 行的形态：只动这一行，其余字节原样。
func TestJoinReplaceServerLine(t *testing.T) {
	cases := []struct {
		name        string
		content     string
		want        string
		wantChanged bool
		wantOut     string
	}{
		{
			name:        "plain line",
			content:     "apiVersion: v1\nclusters:\n- cluster:\n    server: https://192.0.2.11:6443\n",
			want:        "https://localhost:6443",
			wantChanged: true,
			wantOut:     "apiVersion: v1\nclusters:\n- cluster:\n    server: https://localhost:6443\n",
		},
		{
			name:        "already the target value: not a single byte changes",
			content:     "    server: https://localhost:6443\n",
			want:        "https://localhost:6443",
			wantChanged: false,
			wantOut:     "    server: https://localhost:6443\n",
		},
		{
			name:        "no server line: returned unchanged",
			content:     "apiVersion: v1\nkind: Config\n",
			want:        "https://localhost:6443",
			wantChanged: false,
			wantOut:     "apiVersion: v1\nkind: Config\n",
		},
		{
			name:        "no indentation",
			content:     "server: https://10.0.0.1:6443\n",
			want:        "https://localhost:6443",
			wantChanged: true,
			wantOut:     "server: https://localhost:6443\n",
		},
		{
			name:        "only the server line is changed among many",
			content:     "server: https://10.0.0.1:6443\ncertificate-authority-data: AAA\n",
			want:        "https://localhost:6443",
			wantChanged: true,
			wantOut:     "server: https://localhost:6443\ncertificate-authority-data: AAA\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := joinReplaceServerLine(tc.content, tc.want)
			if changed != tc.wantChanged {
				t.Fatalf("changed: got=%v want=%v", changed, tc.wantChanged)
			}
			if got != tc.wantOut {
				t.Fatalf("content wrong:\n got=%q\nwant=%q", got, tc.wantOut)
			}
		})
	}
}

// TestJoinRewriteServerIsIdempotent 钉"已经是目标值时不写文件、不留备份"：
// 重发动作不该在节点上堆一串 kubelet.conf.bak-*。
func TestJoinRewriteServerIsIdempotent(t *testing.T) {
	n := newFakeNode(t)
	deps := specDeps(n)
	node := n.node()
	content := "server: https://localhost:6443\n"
	if err := node.WriteFile(joinKubeletConfPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := joinRewriteServer(depsWithNode(deps, node), "localhost:6443"); err != nil {
		t.Fatalf("rewrite should be idempotent: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(n.root, "etc/kubernetes"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "kubelet.conf.bak-") {
			t.Fatalf("no backup should be kept when the value is already correct, got: %v", entries)
		}
	}
}
