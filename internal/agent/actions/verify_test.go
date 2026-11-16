package actions

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// verifyCallNode 在 newFakeNode 之上多记一件事：**真的跑过哪些命令**。
//
// fakeNode 的命令表只回答"这条命令回什么"，回答不了"这条命令有没有被调用"；而
// "PullImages=false 时不拉镜像"这类要求断言的恰恰是"没调用"。这里包一层 Run、不改
// newFakeNode（那个是包内共用的，别重定义）。reset 的测试也复用它（同样是"有没有停
// kubelet / 有没有跑 kubeadm reset"这类断言）。
type verifyCallNode struct {
	*fakeNode
	calls []string
}

func newVerifyCallNode(t *testing.T) *verifyCallNode {
	t.Helper()
	// healthz 探针带 30 秒的有界等待（见 verify.go）。用例里的假节点本来就不会 listen，
	// 让每个用例都空等 30 秒毫无价值——这里把预算压到"只探一次"。
	restore := shortenHealthzWait(t)
	t.Cleanup(restore)
	return &verifyCallNode{fakeNode: newFakeNode(t)}
}

// shortenHealthzWait 把 healthz 的等待预算压到零（只探一次），返回恢复函数。
func shortenHealthzWait(t *testing.T) func() {
	t.Helper()
	oldWait, oldInterval := verifyHealthzWait, verifyHealthzInterval
	verifyHealthzWait, verifyHealthzInterval = 0, time.Millisecond
	return func() { verifyHealthzWait, verifyHealthzInterval = oldWait, oldInterval }
}

func (n *verifyCallNode) node() *nodeio.Env {
	env := n.fakeNode.node()
	inner := env.Run
	env.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		n.calls = append(n.calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		return inner(ctx, name, args...)
	}
	// 换掉 Run 之后捕获接缝也要跟着换，否则 kubeadm 这类走 RunCapture 的命令不会进 n.calls。
	env.CaptureRun = env.Run
	return env
}

// callsContaining 返回跑过的、包含某个子串的命令行（按发生顺序）。
func (n *verifyCallNode) callsContaining(sub string) []string {
	var out []string
	for _, c := range n.calls {
		if strings.Contains(c, sub) {
			out = append(out, c)
		}
	}
	return out
}

const (
	verifyTestHostname    = "gpu-a1"
	verifyTestAPIServer   = "https://10.0.0.1:6443"
	verifyTestKubeletConf = "server: https://10.0.0.1:6443\n"
	// 下面两行是一条真实的 `ss -lnt` 模样：表头 + 一条 10250 监听。
	verifyTestSSOutput     = "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\nLISTEN 0 4096 *:10250 *:*\n"
	verifyTestSandboxImage = "registry.k8s.io/pause:3.9"
	verifyTestProxyImage   = "nginx:1.25"
	verifyTestToolsDir     = "/var/lib/nodeferry/tools"
	verifyTestHealthzLine  = "curl -sk --max-time 5 https://10.0.0.1:6443/healthz"
)

// verifyHealthyTree 造一棵"刚 join 完、一切都对"的树。
//
// 用真证书而不是假字符串：CA 指纹那条判据比的正是证书公钥的 sha256，喂假 PEM 只会
// 让采集自己先失败（那反而是另一条用例要钉的行为）。
func verifyHealthyTree(t *testing.T) (n *verifyCallNode, deps Deps, expect contract.VerifyExpect, caFingerprint string) {
	t.Helper()
	n = newVerifyCallNode(t)
	n.hasPath("systemctl", "/usr/bin/systemctl")
	n.hasPath("ss", "/usr/bin/ss")
	n.hasPath("curl", "/usr/bin/curl")
	n.cmd("hostname", verifyTestHostname+"\n")
	n.cmd("systemctl is-active kubelet", "active\n")
	n.cmd("systemctl is-active containerd", "active\n")
	n.cmd("ss -lnt", verifyTestSSOutput)
	n.cmd(verifyTestHealthzLine, "ok\n")

	caPEM, caFP := verifyTestCert(t, "kubernetes-ca")
	clientPEM, _ := verifyTestCert(t, "system:node:"+verifyTestHostname)
	n.write(verifyCACertPath, string(caPEM))
	n.write(verifyClientCertPath, string(clientPEM))
	n.write(verifyKubeletConfPath, verifyTestKubeletConf)
	n.write("/etc/containerd/config.toml", "sandbox = \""+verifyTestSandboxImage+"\"\n")
	n.write("/etc/kubernetes/manifests/nginx-proxy.yml",
		"spec:\n  containers:\n  - image: "+verifyTestProxyImage+"\n")

	deps = Deps{Node: n.node(), Host: "192.0.2.31", ToolsDir: verifyTestToolsDir}
	expect = contract.VerifyExpect{CAFingerprint: caFP, APIServer: verifyTestAPIServer}
	return n, deps, expect, caFP
}

// verifyTestCert 生成一张自签证书，返回 PEM 与"节点侧事实会用到的"公钥 sha256。
func verifyTestCert(t *testing.T, cn string) (pemBytes []byte, fingerprint string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate test private key failed: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("generate test certificate %s failed: %v", cn, err)
	}
	pemBytes = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	fingerprint, err = nodefacts.FingerprintFromCertPEM(pemBytes)
	if err != nil {
		t.Fatalf("compute fingerprint of test certificate %s failed: %v", cn, err)
	}
	return pemBytes, fingerprint
}

// TestVerifyHealthyTreeReportsEveryCheckOK 把"健康树"上每条结论的 OK 与 Detail 写死。
//
// 写死 Detail 是有意的：Detail 是 hub 报告里唯一的人话，它退化成 "失败" / "ok" 这种
// 没有观测值的句子时，现场排障就只剩猜。
func TestVerifyHealthyTreeReportsEveryCheckOK(t *testing.T) {
	_, deps, expect, caFP := verifyHealthyTree(t)

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err != nil {
		t.Fatalf("a failed verification should not be an error (OK=false is data): %v", err)
	}
	want := []contract.CheckResult{
		{Name: verifyCheckKubeletActive, OK: true,
			Detail: "kubelet is running (systemctl is-active kubelet = active)"},
		{Name: verifyCheckKubeletConf, OK: true,
			Detail: "/etc/kubernetes/kubelet.conf exists and is non-empty (30 bytes)"},
		{Name: verifyCheckCAFingerprint, OK: true,
			Detail: "CA public key sha256 of node /etc/kubernetes/ssl/ca.crt = " + caFP + ", matches the expectation from the hub"},
		{Name: verifyCheckKubeletServer, OK: true,
			Detail: "server: in /etc/kubernetes/kubelet.conf = https://10.0.0.1:6443, matches the expectation from the hub (endpoint 10.0.0.1:6443)"},
		{Name: verifyCheckClientCertCN, OK: true,
			Detail: "client certificate CN = system:node:gpu-a1, matches the hostname (source /var/lib/kubelet/pki/kubelet-client-current.pem)"},
		{Name: verifyCheckKubeletPort, OK: true,
			Detail: "ss -lnt shows a listener on :10250: LISTEN 0 4096 *:10250 *:*"},
		{Name: verifyCheckContainerdActive, OK: true,
			Detail: "containerd is running (systemctl is-active containerd = active)"},
		{Name: verifyCheckAPIHealthz, OK: true,
			Detail: `https://10.0.0.1:6443/healthz is reachable (curl exit code 0, response "ok")`},
	}
	verifyAssertChecks(t, res, want)
}

func TestVerifyKubeletServerAcceptsEndpointAndURLForms(t *testing.T) {
	// 节点文件里是 URL（kubelet 要的就是 URL），hub 给的期望是端点（与 JoinSpec.URL /
	// healthz 探针同一个写法）。真机第一次 verify 就是在这个差别上报了假 FAIL：
	//   server: = https://localhost:6443，hub 给的期望 = localhost:6443 → 不通过
	tests := []struct {
		name      string
		nodeValue string
		expect    string
		wantOK    bool
	}{
		{"hub gives endpoint, node writes URL (real-world form)", "https://localhost:6443", "localhost:6443", true},
		{"both sides are endpoints", "localhost:6443", "localhost:6443", true},
		{"both sides are URLs", "https://10.0.0.1:6443", "https://10.0.0.1:6443", true},
		{"entry points really differ: must report failure", "https://10.0.0.1:6443", "localhost:6443", false},
		{"ports differ: must report failure", "https://localhost:6444", "localhost:6443", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := verifyKubeletServerCheck(nodefacts.Facts{KubeletServer: tc.nodeValue},
				contract.VerifyExpect{APIServer: tc.expect})
			if res.OK != tc.wantOK {
				t.Fatalf("OK = %v, want %v (detail: %s)", res.OK, tc.wantOK, res.Detail)
			}
		})
	}
}

// TestVerifyMissingTreeReportsEveryCheckFailed 把"缺文件的树"上每条结论同样写死。
//
// 这棵树代表最糟的现场：没 join 过（没有 ca.crt / kubelet.conf / 客户端证书）、
// kubelet 与 containerd 都没起来、10250 没监听、healthz 探不到。
// TestVerifyHealthzWaitsForAFreshlyStartedEntry 钉住"刚起来"与"不可达"的区别。
//
// 真机来由（2026-11-14 一次 move）：join 与 verify 同一秒跑，本机代理还没 listen，
// curl 退出 7 就被判成 FAIL；一分钟后再探是 ok。探针必须带**有界**等待：
// 前几次失败不急着下结论，预算用完仍然不通就是真不通。
func TestVerifyHealthzWaitsForAFreshlyStartedEntry(t *testing.T) {
	n := newVerifyCallNode(t)
	// 预算给足：第一次探失败、第二次成功（newVerifyCallNode 会把预算压到 0，所以要在它之后设）。
	verifyHealthzWait, verifyHealthzInterval = time.Second, time.Millisecond
	n.hasPath("curl", "/usr/bin/curl")
	deps := Deps{Node: n.node(), Host: verifyTestHostname, ToolsDir: verifyTestToolsDir}
	fails := 0
	alwaysFail := false
	n.fakeNode.runFunc = func(line string) (string, error, bool) {
		if !strings.HasPrefix(line, "curl ") {
			return "", nil, false
		}
		fails++
		if fails == 1 || alwaysFail {
			return "", errors.New("exit status 7"), true
		}
		return "ok", nil, true
	}

	res := verifyAPIHealthzCheck(context.Background(), deps, contract.VerifyExpect{APIServer: "localhost:6443"})
	if !res.OK {
		t.Fatalf("if the second probe succeeds it should pass (the first failure was just startup timing), got %+v", res)
	}
	if fails != 2 {
		// 两次 = 第一次失败后重试了一次：这正是"刚起来"该有的行为。
		t.Fatalf("should probe twice (first fails, second succeeds), probed %d times", fails)
	}

	// 预算为零时不再重试：一次不通就是不通。
	verifyHealthzWait, alwaysFail = 0, true
	res = verifyAPIHealthzCheck(context.Background(), deps, contract.VerifyExpect{APIServer: "localhost:6443"})
	if res.OK || !strings.Contains(res.Detail, "unreachable") {
		t.Fatalf("still unreachable after the budget is spent must report FAIL, got %+v", res)
	}
}

func TestVerifyMissingTreeReportsEveryCheckFailed(t *testing.T) {
	n := newVerifyCallNode(t)
	n.hasPath("systemctl", "/usr/bin/systemctl")
	n.hasPath("ss", "/usr/bin/ss")
	n.hasPath("curl", "/usr/bin/curl")
	n.cmd("hostname", verifyTestHostname+"\n")
	n.cmd("systemctl is-active kubelet", "inactive\n")
	n.cmd("systemctl is-active containerd", "failed\n")
	n.cmd("ss -lnt", "State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\nLISTEN 0 4096 *:22 *:*\n")
	// curl 装了但没登记 healthz 那条命令 → 假的"探不通"（假命令表里没登记就是命令失败）。
	_, wantFP := verifyTestCert(t, "other-cluster-ca")

	deps := Deps{Node: n.node(), Host: "192.0.2.31", ToolsDir: verifyTestToolsDir}
	expect := contract.VerifyExpect{CAFingerprint: wantFP, APIServer: verifyTestAPIServer}

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err != nil {
		t.Fatalf("even when no check passes it should not be an error (OK=false is data): %v", err)
	}
	want := []contract.CheckResult{
		{Name: verifyCheckKubeletActive,
			Detail: "kubelet is not running: systemctl is-active kubelet = inactive (expected active)"},
		{Name: verifyCheckKubeletConf,
			Detail: "/etc/kubernetes/kubelet.conf does not exist: kubelet has no cluster identity yet (kubeadm join has not finished writing it)"},
		{Name: verifyCheckCAFingerprint,
			Detail: "no readable /etc/kubernetes/ssl/ca.crt on the node, cannot get the CA it trusts, cannot compare with expected fingerprint " + wantFP},
		{Name: verifyCheckKubeletServer,
			Detail: "cannot read server: in /etc/kubernetes/kubelet.conf (file missing or without that field), expected https://10.0.0.1:6443"},
		{Name: verifyCheckClientCertCN,
			Detail: "cannot read the kubelet client certificate (neither /var/lib/kubelet/pki/kubelet-client-current.pem nor " +
				"/etc/kubernetes/kubelet.conf has a usable certificate), cannot determine CN, expected system:node:gpu-a1"},
		{Name: verifyCheckKubeletPort,
			Detail: "ss -lnt shows no listener on :10250: kubelet read-only port is not open"},
		{Name: verifyCheckContainerdActive,
			Detail: "containerd is not running: systemctl is-active containerd is not active (expected active)"},
		{Name: verifyCheckAPIHealthz,
			Detail: "https://10.0.0.1:6443/healthz unreachable: curl exited non-zero (executable file not found in $PATH: curl)"},
	}
	verifyAssertChecks(t, res, want)
}

// TestVerifyCAFingerprintMustMatchHubExpectation 是本次要改的重点：
//
// 节点上 ca.crt 与 kubelet.conf 可以自洽（旧脚本只判这个），但它信任的 CA 必须等于
// hub 给的期望——否则这台机器还活在别的集群里，而旧的"自洽性比对"会放它过去。
func TestVerifyCAFingerprintMustMatchHubExpectation(t *testing.T) {
	n, deps, expect, nodeFP := verifyHealthyTree(t)
	_, otherFP := verifyTestCert(t, "kubernetes-ca")
	if otherFP == nodeFP {
		t.Fatal("the two test certificates must have different public-key fingerprints")
	}

	deps.Node = n.node()
	expect.CAFingerprint = otherFP
	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err != nil {
		t.Fatalf("a fingerprint mismatch is a failed verification (data), not an error: %v", err)
	}
	got := verifyFindCheck(t, res, verifyCheckCAFingerprint)
	if got.OK {
		t.Fatalf("node CA differing from hub expectation must give OK=false, got: %+v", got)
	}
	if !strings.Contains(got.Detail, nodeFP) || !strings.Contains(got.Detail, otherFP) {
		t.Fatalf("Detail must give both the node's actual fingerprint and hub's expected fingerprint, got: %s", got.Detail)
	}
}

// TestVerifyCAFingerprintToleratesKubeadmHashPrefix 锁住归一化：注册表给裸 hex、
// kubeadm 的 --discovery-token-ca-cert-hash 带 `sha256:`，同一个 CA 不该因为前缀被判串集群。
func TestVerifyCAFingerprintToleratesKubeadmHashPrefix(t *testing.T) {
	_, deps, expect, caFP := verifyHealthyTree(t)
	expect.CAFingerprint = "sha256:" + strings.ToUpper(caFP)

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err != nil {
		t.Fatalf("should not fail: %v", err)
	}
	got := verifyFindCheck(t, res, verifyCheckCAFingerprint)
	if !got.OK {
		t.Fatalf("the same CA with only a sha256: prefix must pass, got: %+v", got)
	}
}

// TestVerifySSMissingIsAFailedCheckNotAnError 钉住"工具不存在"的处理：
// 节点上没装 ss 时该条 OK=false 且 Detail 说清"判不了"，而不是静默跳过或让整个动作报错。
func TestVerifySSMissingIsAFailedCheckNotAnError(t *testing.T) {
	n, deps, expect, _ := verifyHealthyTree(t)
	delete(n.paths, "ss")
	deps.Node = n.node()

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err != nil {
		t.Fatalf("a missing tool is not an action failure: %v", err)
	}
	got := verifyFindCheck(t, res, verifyCheckKubeletPort)
	if got.OK {
		t.Fatalf("cannot pass without ss: %+v", got)
	}
	if got.Detail != "no ss tool on the node, cannot determine whether 10250 is listening" {
		t.Fatalf("Detail must state that the check could not be made because the tool is missing, got: %s", got.Detail)
	}
}

// TestVerifyPullImagesOffSkipsCrictl 钉住默认值：PullImages=false 时一次 crictl 都不该跑。
func TestVerifyPullImagesOffSkipsCrictl(t *testing.T) {
	n, deps, expect, _ := verifyHealthyTree(t)
	n.hasPath("crictl", "/usr/bin/crictl")
	n.cmd("crictl -r unix:///run/containerd/containerd.sock pull "+verifyTestSandboxImage, "")
	n.cmd("crictl -r unix:///run/containerd/containerd.sock pull "+verifyTestProxyImage, "")
	deps.Node = n.node()

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err != nil {
		t.Fatalf("should not fail: %v", err)
	}
	// 注意：CollectFacts 自己会用 `crictl inspecti/images` 探"代理镜像在不在本地"（只读探测），
	// 所以这里断言的是**没有 pull**，而不是"没碰过 crictl"。
	for _, c := range n.calls {
		if strings.Contains(c, "pull") {
			t.Fatalf("PullImages=false must not pull images, but called: %s", c)
		}
	}
	for _, c := range res.Checks {
		if c.Name == verifyCheckImagesPulled {
			t.Fatal("PullImages=false must not produce an image pull result")
		}
	}
}

// TestVerifyPullImagesOnPullsSandboxAndProxy 钉住开了开关之后"拉了什么"：
// 只有沙箱镜像与本地代理镜像这两个真的会被用到（与 nodefacts 的镜像加速判据同一组）。
func TestVerifyPullImagesOnPullsSandboxAndProxy(t *testing.T) {
	n, deps, expect, _ := verifyHealthyTree(t)
	n.hasPath("crictl", "/usr/bin/crictl")
	sandboxPull := "crictl -r unix:///run/containerd/containerd.sock pull " + verifyTestSandboxImage
	proxyPull := "crictl -r unix:///run/containerd/containerd.sock pull " + verifyTestProxyImage
	n.cmd(sandboxPull, "Image is up to date\n")
	n.cmd(proxyPull, "Image is up to date\n")
	deps.Node = n.node()

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect, PullImages: true})
	if err != nil {
		t.Fatalf("should not fail: %v", err)
	}
	got := verifyFindCheck(t, res, verifyCheckImagesPulled)
	if !got.OK {
		t.Fatalf("must pass when both images can be pulled, got: %+v", got)
	}
	wantDetail := "image pull completed (" + verifyTestSandboxImage + ", " + verifyTestProxyImage + ")"
	if got.Detail != wantDetail {
		t.Fatalf("Detail wrong:\n got=%s\nwant=%s", got.Detail, wantDetail)
	}
	if calls := n.callsContaining("pull"); !reflect.DeepEqual(calls, []string{sandboxPull, proxyPull}) {
		t.Fatalf("pull command table wrong:\n got=%v\nwant=%v", calls, []string{sandboxPull, proxyPull})
	}
}

// TestVerifyPullImagesWithoutCrictlIsAFailedCheck 钉住"判不了就说判不了"。
func TestVerifyPullImagesWithoutCrictlIsAFailedCheck(t *testing.T) {
	_, deps, expect, _ := verifyHealthyTree(t)

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect, PullImages: true})
	if err != nil {
		t.Fatalf("missing crictl is not an action failure: %v", err)
	}
	got := verifyFindCheck(t, res, verifyCheckImagesPulled)
	if got.OK {
		t.Fatalf("cannot pass without crictl: %+v", got)
	}
	wantDetail := "no crictl tool on the node, cannot complete the image pull check (images to pull: " +
		verifyTestSandboxImage + ", " + verifyTestProxyImage + ")"
	if got.Detail != wantDetail {
		t.Fatalf("Detail wrong:\n got=%s\nwant=%s", got.Detail, wantDetail)
	}
}

// TestVerifyReturnsErrorOnlyWhenFactsCollectionFails 是"数据不是异常"的另一半：
// 采集本身失败（文件在、但不是合法 PEM）才是动作没跑起来，这时必须返回 error 且不带结论。
func TestVerifyReturnsErrorOnlyWhenFactsCollectionFails(t *testing.T) {
	n, deps, expect, _ := verifyHealthyTree(t)
	n.write(verifyCACertPath, "this is not PEM\n")
	deps.Node = n.node()

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err == nil {
		t.Fatal("fact collection failure (ca.crt is not valid PEM) must return an error")
	}
	if !strings.Contains(err.Error(), "verify could not collect node facts") {
		t.Fatalf("error must state why collection failed, got: %v", err)
	}
	if len(res.Checks) != 0 {
		t.Fatalf("no per-check results should be returned when the action did not run, got: %+v", res.Checks)
	}
}

// TestVerifyIsReadOnly 逐字节比对动作前后的整棵树：verify 只读，不许改节点上任何文件。
func TestVerifyIsReadOnly(t *testing.T) {
	n, deps, expect, _ := verifyHealthyTree(t)
	before := verifySnapshotTree(t, n.root)

	res, err := Verify(context.Background(), deps, contract.VerifyArgs{Expect: expect})
	if err != nil {
		t.Fatalf("should not fail: %v", err)
	}
	if len(res.Checks) == 0 {
		t.Fatal("should return a conclusion")
	}
	after := verifySnapshotTree(t, n.root)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("verify changed files on the node:\n before=%v\n after=%v", before, after)
	}
}

// verifyAssertChecks 逐字段比对整份结论表（顺序也算：顺序稳定才方便人对着报告读）。
func verifyAssertChecks(t *testing.T, res contract.VerifyResult, want []contract.CheckResult) {
	t.Helper()
	if len(res.Checks) != len(want) {
		t.Fatalf("wrong number of results: got=%d want=%d\n%+v", len(res.Checks), len(want), res.Checks)
	}
	for i := range want {
		if res.Checks[i] != want[i] {
			t.Fatalf("result %d wrong:\n got=%+v\nwant=%+v", i, res.Checks[i], want[i])
		}
	}
}

// verifyFindCheck 取某一条结论（缺失即测试失败：检查项少了也是一种回归）。
func verifyFindCheck(t *testing.T, res contract.VerifyResult, name string) contract.CheckResult {
	t.Helper()
	for _, c := range res.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check named %q in results: %+v", name, res.Checks)
	return contract.CheckResult{}
}

// verifySnapshotTree 把一棵树读成 相对路径 → 内容 的映射，用于"逐字节未变"的断言。
func verifySnapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s failed: %v", root, err)
	}
	return out
}
