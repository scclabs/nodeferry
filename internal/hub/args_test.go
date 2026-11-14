package hub

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/cluster"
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
		t.Fatalf("换算失败: %v", err)
	}
	if got != "sha256:"+testCAFingerprint {
		t.Fatalf("hash = %q，期望 sha256: 前缀 + 原指纹", got)
	}
	// 大小写与前缀都要容忍：这个值在配置里被人手抄过一遍，形态不该决定成败。
	if got, err := joinTokenHashFromFingerprint("  SHA256:" + strings.ToUpper(testCAFingerprint) + " "); err != nil || got != "sha256:"+testCAFingerprint {
		t.Fatalf("大写/带前缀的输入应当归一化: %q %v", got, err)
	}
	// 坏形态必须拦住：短的、非 hex 的、空的。
	for _, bad := range []string{"", "abc", strings.Repeat("z", 64), strings.Repeat("a", 62)} {
		if _, err := joinTokenHashFromFingerprint(bad); err == nil {
			t.Errorf("指纹 %q 应当被拒绝", bad)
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
			t.Errorf("joinURLFor(%q) = %q，期望 %q", tc.in, got, tc.want)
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
		if _, err := joinSpecFor(to, tok); err == nil {
			t.Errorf("token %+v 应当被拒绝", tok)
		}
	}
	spec, err := joinSpecFor(to, cluster.BootstrapToken{ID: "abc123", Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatalf("正常 token 不该失败: %v", err)
	}
	if spec.Token != "abc123.0123456789abcdef" {
		t.Fatalf("token 形态错: %q", spec.Token)
	}
	if spec.CACertHash != "sha256:"+testCAFingerprint {
		t.Fatalf("CA hash 形态错: %q", spec.CACertHash)
	}
	// ServerOverride 必须显式下发 localhost:6443（空 = 不改写 kubelet.conf 的 server）。
	if spec.ServerOverride != nodeLocalAPIServer {
		t.Fatalf("ServerOverride = %q，契约要求 hub 显式下发节点本地入口", spec.ServerOverride)
	}
	// 端点形态（kubeadm 直接可用），不是 https:// 开头的 URL：见 TestJoinURLFor 的理由。
	if spec.URL != "10.0.0.11:6443" {
		t.Fatalf("URL = %q，期望 kubeadm 的端点形态", spec.URL)
	}
}

func TestVerifyArgsUseNodeLocalEntry(t *testing.T) {
	args := verifyArgsFor(testCluster())
	if args.Expect.APIServer != nodeLocalAPIServer {
		t.Fatalf("Expect.APIServer = %q：契约 §2.5 要求节点本地入口，下发控制面 IP 会假失败", args.Expect.APIServer)
	}
	if args.Expect.CAFingerprint != testCAFingerprint {
		t.Fatalf("Expect.CAFingerprint = %q", args.Expect.CAFingerprint)
	}
	if args.PullImages {
		t.Fatal("PullImages 默认必须是 false")
	}
}

func TestTargetRefCarriesControlPlanes(t *testing.T) {
	ref := targetRefFor(testCluster())
	if len(ref.ControlPlanes) != 2 {
		t.Fatalf("ControlPlanes = %v：丢了它，agent 只会把 nginx 代理指向一台控制面", ref.ControlPlanes)
	}
	// 拷贝而不是共享底层数组：调用方改动这份 slice 不该改到注册表。
	ref.ControlPlanes[0] = "0.0.0.0"
	if to := testCluster(); to.ControlPlanes[0] == "0.0.0.0" {
		t.Fatal("targetRefFor 与注册表共享了底层数组")
	}
	if ref.Name != "cluster-a" || ref.APIServer != "10.0.0.11" || ref.CAFingerprint != testCAFingerprint {
		t.Fatalf("TargetRef 字段错: %+v", ref)
	}
}

func TestOldCPForAbsentSourceCluster(t *testing.T) {
	if got := oldCPFor(registry.Cluster{}, false); got != "" {
		t.Fatalf("取不到源集群时 OldCP 必须是空串（门禁会把它当作不阻断的形态偏离），得到 %q", got)
	}
	if got := oldCPFor(testCluster(), true); got != "10.0.0.11" {
		t.Fatalf("OldCP = %q", got)
	}
}

func TestMachineIDEntryNormalizes(t *testing.T) {
	if got := machineIDEntry("0123456789ABCDEF0123456789ABCDEF"); got != strings.ToLower("0123456789ABCDEF0123456789ABCDEF") {
		t.Fatalf("machine-id 应当被规范成小写: %q", got)
	}
	if got := machineIDEntry("node-a"); got != "node-a" {
		t.Fatalf("非 machine-id 原样返回: %q", got)
	}
}
