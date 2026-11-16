package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 参数装配里最贵的错误是"看起来跑通了但下发了错的值"：
// verify 下发了控制面 IP（节点连不上 → 假失败）、join 下发了不带 sha256: 前缀的
// hash（kubeadm 报指纹不匹配，人去怀疑集群）、TargetRef 漏了 ControlPlanes
// （节点只认一台控制面）。每一条都钉在测试里。

const testCAFingerprint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testCluster() registry.Cluster {
	return registry.Cluster{
		Name:          "cluster-a",
		APIServer:     "10.0.0.11",
		ControlPlanes: []string{"10.0.0.11", "10.0.0.12"},
		CAFingerprint: testCAFingerprint,
	}
}

func TestJoinTokenHashFromFingerprint(t *testing.T) {
	got, err := joinTokenHashFromFingerprint(testCAFingerprint)
	if err != nil {
		t.Fatalf("conversion failed: %v", err)
	}
	if got != "sha256:"+testCAFingerprint {
		t.Fatalf("hash = %q, expected sha256: prefix + original fingerprint", got)
	}
	// 大小写与前缀都要容忍：这个值在配置里被人手抄过一遍，形态不该决定成败。
	if got, err := joinTokenHashFromFingerprint("  SHA256:" + strings.ToUpper(testCAFingerprint) + " "); err != nil || got != "sha256:"+testCAFingerprint {
		t.Fatalf("uppercase/prefixed input should be normalized: %q %v", got, err)
	}
	// 坏形态必须拦住：短的、非 hex 的、空的。
	for _, bad := range []string{"", "abc", strings.Repeat("z", 64), strings.Repeat("a", 62)} {
		if _, err := joinTokenHashFromFingerprint(bad); err == nil {
			t.Errorf("fingerprint %q should be rejected", bad)
		}
	}
}

func TestJoinURLFor(t *testing.T) {
	// 期望值是 **kubeadm 的端点形态**（host:port），不是带 scheme 的 URL：
	// kubeadm 自己会补 https://，带 scheme 的地址会让它死在
	// "too many colons in address"——2026-11-14 真机验收里 join 就是这样全挂的。
	for _, tc := range []struct{ in, want string }{
		{"10.0.0.11", "10.0.0.11:6443"},
		{"10.0.0.11:6443", "10.0.0.11:6443"},
		{"https://10.0.0.11:6443", "10.0.0.11:6443"},
		{"https://10.0.0.11", "10.0.0.11:6443"},
		{"10.0.0.11/", "10.0.0.11:6443"},
	} {
		if got := joinURLFor(tc.in); got != tc.want {
			t.Errorf("joinURLFor(%q) = %q, expected %q", tc.in, got, tc.want)
		}
	}
}

func TestJoinSpecForRejectsHalfCredentials(t *testing.T) {
	to := testCluster()
	// 半份凭据比没有凭据更糟：agent 会拿着它去 join，然后在半个窗口之后失败。
	for _, tok := range []cluster.BootstrapToken{
		{Secret: "0123456789abcdef"},
		{ID: "abc123"},
		{},
	} {
		if _, err := joinSpecFor(to, tok, nil); err == nil {
			t.Errorf("token %+v should be rejected", tok)
		}
	}
	spec, err := joinSpecFor(to, cluster.BootstrapToken{ID: "abc123", Secret: "0123456789abcdef"}, nil)
	if err != nil {
		t.Fatalf("valid token must not fail: %v", err)
	}
	if spec.Token != "abc123.0123456789abcdef" {
		t.Fatalf("malformed token: %q", spec.Token)
	}
	if spec.CACertHash != "sha256:"+testCAFingerprint {
		t.Fatalf("malformed CA hash: %q", spec.CACertHash)
	}
	// ServerOverride 必须显式下发 localhost:6443（空 = 不改写 kubelet.conf 的 server）。
	if spec.ServerOverride != nodeLocalAPIServer {
		t.Fatalf("ServerOverride = %q; the contract requires the hub to explicitly dispatch the node-local entry point", spec.ServerOverride)
	}
	// 没有 CA 材料（旧 hub 形态）不该被拒绝：它是自愈材料，不是凭据。
	if spec.CACertPEM != "" {
		t.Fatalf("CACertPEM must be empty when no CA is handed out, got %d bytes", len(spec.CACertPEM))
	}
	// 端点形态（kubeadm 直接可用），不是 https:// 开头的 URL：见 TestJoinURLFor 的理由。
	if spec.URL != "10.0.0.11:6443" {
		t.Fatalf("URL = %q, expected the kubeadm endpoint form", spec.URL)
	}
}

func TestVerifyArgsUseNodeLocalEntry(t *testing.T) {
	args := verifyArgsFor(testCluster())
	if args.Expect.APIServer != nodeLocalAPIServer {
		t.Fatalf("Expect.APIServer = %q: contract §2.5 requires the node-local entry point; dispatching the control-plane IP would cause false failures", args.Expect.APIServer)
	}
	if args.Expect.CAFingerprint != testCAFingerprint {
		t.Fatalf("Expect.CAFingerprint = %q", args.Expect.CAFingerprint)
	}
	if args.PullImages {
		t.Fatal("PullImages must default to false")
	}
}

func TestTargetRefCarriesControlPlanes(t *testing.T) {
	ref := targetRefFor(testCluster())
	if len(ref.ControlPlanes) != 2 {
		t.Fatalf("ControlPlanes = %v: without it the agent would only point the nginx proxy at a single control plane", ref.ControlPlanes)
	}
	// 拷贝而不是共享底层数组：调用方改动这份 slice 不该改到注册表。
	ref.ControlPlanes[0] = "0.0.0.0"
	if to := testCluster(); to.ControlPlanes[0] == "0.0.0.0" {
		t.Fatal("targetRefFor shares its backing array with the registry")
	}
	if ref.Name != "cluster-a" || ref.APIServer != "10.0.0.11" || ref.CAFingerprint != testCAFingerprint {
		t.Fatalf("TargetRef field wrong: %+v", ref)
	}
}

func TestOldCPForAbsentSourceCluster(t *testing.T) {
	if got := oldCPFor(registry.Cluster{}, false); got != "" {
		t.Fatalf("OldCP must be empty when the source cluster cannot be read (the gate treats it as a non-blocking shape deviation), got %q", got)
	}
	if got := oldCPFor(testCluster(), true); got != "10.0.0.11" {
		t.Fatalf("OldCP = %q", got)
	}
}

func TestMachineIDEntryNormalizes(t *testing.T) {
	if got := machineIDEntry("0123456789ABCDEF0123456789ABCDEF"); got != strings.ToLower("0123456789ABCDEF0123456789ABCDEF") {
		t.Fatalf("machine-id should be normalized to lowercase: %q", got)
	}
	if got := machineIDEntry("node-a"); got != "node-a" {
		t.Fatalf("non-machine-id returned unchanged: %q", got)
	}
}

// TestJoinSpecCarriesTheCACertForSelfHealing 钉住 CA 这份自愈材料的下放与自检。
//
// 为什么下放：kubespray 约定 /etc/kubernetes/pki 软链到 /etc/kubernetes/ssl，一旦那是真目录，
// kubeadm 写的 ca.crt 就不是 kubelet 读的那一个，节点会以一句看不出病因的话失败 4 分钟
// （真机 2026-11-14）。agent 见"两个目录不是同一个"就把这份 PEM 落到 kubelet 读的路径上。
//
// 为什么 hou 自己先对一遍指纹：这份材料会被写到 kubelet 真正读的位置，等于让节点信任一个
// 来源说不清的 CA。对不上就拒绝整批（窗口还没开，比开完窗口再失败便宜）。
func TestJoinSpecCarriesTheCACertForSelfHealing(t *testing.T) {
	caPEM, fp := testCAPEM(t)
	to := testCluster()
	to.CAFingerprint = fp
	tok := cluster.BootstrapToken{ID: "abc123", Secret: "0123456789abcdef"}

	spec, err := joinSpecFor(to, tok, caPEM)
	if err != nil {
		t.Fatalf("normal assembly with a CA must not fail: %v", err)
	}
	if spec.CACertPEM != string(caPEM) {
		t.Fatalf("CA PEM was not carried (%d bytes vs %d)", len(spec.CACertPEM), len(caPEM))
	}
	if spec.CACertHash != "sha256:"+fp {
		t.Fatalf("CA hash does not match this CA's fingerprint: %q vs %s", spec.CACertHash, fp)
	}

	// 指纹对不上：拒绝整批（登记凭据与注册表打架）。
	bad := testCluster()
	bad.CAFingerprint = strings.Repeat("a", 64)
	if _, err := joinSpecFor(bad, tok, caPEM); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("must reject when the CA fingerprint does not match the registry, got err=%v", err)
	}

	// 读不出来的"CA"：同样是拒绝，而不是把它下放给节点。
	if _, err := joinSpecFor(to, tok, []byte("not a certificate")); err == nil {
		t.Fatalf("a CA that is not valid PEM must be rejected")
	}
}

// testCAPEM 造一份真 CA 并给出它的指纹（与节点侧同一个算法）。
func testCAPEM(t *testing.T) ([]byte, string) {
	t.Helper()
	ca, err := identity.NewCA("nodeferry-test-cluster-ca")
	if err != nil {
		t.Fatalf("failed to create CA: %v", err)
	}
	dir := t.TempDir()
	certPath := filepath.Join(dir, "ca.crt")
	if err := ca.SaveNew(certPath, filepath.Join(dir, "ca.key")); err != nil {
		t.Fatalf("failed to write CA to disk: %v", err)
	}
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("failed to read CA: %v", err)
	}
	fp, err := cluster.FingerprintFromCertPEM(pemBytes)
	if err != nil {
		t.Fatalf("failed to compute CA fingerprint: %v", err)
	}
	return pemBytes, fp
}
