package cluster

import (
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

// 判据来自真机形态：池 /13、每节点掩码 24（下面的取值是文档地址，只要求形态一致）。
func TestPoolContainsRealWorldValues(t *testing.T) {
	const pool = "10.244.0.0/13"
	for _, cidr := range []string{
		"10.244.0.0/24", "10.244.11.0/24", "10.244.4.0/24", "10.247.255.0/24", // 池内取值（最后一个是池的上边界 /24）
	} {
		if err := PoolContains(pool, 24, cidr); err != nil {
			t.Errorf("%s should belong to %s: %v", cidr, pool, err)
		}
	}
	cases := map[string]string{
		"10.255.8.0/24":  "not in the pool (outside it, e.g. on the Service CIDR side)",
		"172.32.0.0/24":  "above the pool upper bound",
		"10.244.11.0/16": "mask is not 24 (larger than the in-pool block)",
		"10.244.11.0/28": "mask is not 24 (too small)",
	}
	for cidr, why := range cases {
		if err := PoolContains(pool, 24, cidr); err == nil {
			t.Errorf("%s should be rejected: %s", cidr, why)
		}
	}
	if err := PoolContains("not-a-cidr", 24, "10.244.0.0/24"); err == nil {
		t.Error("an invalid pool CIDR should be an error")
	}
	if err := PoolContains(pool, 24, ""); err == nil {
		t.Error("an empty node CIDR must be an error (no value = failure)")
	}
}

// TestPoolContainsCrossClusterResidue 覆盖"带着另一套集群的旧块加入"这一真实故障：
// 两套集群池相同，因此必须靠掩码与池边界判定，而不是靠"和 Node.spec.podCIDR 相等"。
// TestPoolContainsRequiresMaskSize 锁定"取不到掩码 = 失败"。
//
// 早期实现用 `maskSize > 0 && ...` 的条件，掩码缺失（=0）时静默跳过掩码比较，
// 而 design.md 把"掩码一致"列为验收判据之一——静默降级就是假绿灯。
func TestPoolContainsRequiresMaskSize(t *testing.T) {
	for _, mask := range []int{0, -1} {
		if err := PoolContains("10.244.0.0/13", mask, "10.244.11.0/24"); err == nil {
			t.Errorf("maskSize=%d must be an error (the mask check must not be silently skipped)", mask)
		}
	}
}

func TestPoolContainsCrossClusterResidue(t *testing.T) {
	err := PoolContains("10.244.0.0/13", 24, "10.255.5.0/24")
	if err == nil || !strings.Contains(err.Error(), "is not inside cluster pool") {
		t.Fatalf("a cross-pool leftover must be rejected, got: %v", err)
	}
}

func TestApplyRateLimits(t *testing.T) {
	// 限速的三条判据：配了就照配的来；没配用兜底；配反了（Burst < QPS）对齐而不是报错。
	// 为什么值得钉住：这一段的后果是"看起来卡住"或"把 apiserver 顶满"，
	// 两者都不会在日志里显眼，只会在批次跑得慢的时候变成一个说不清的现象。
	cases := []struct {
		name               string
		qps, burst         int
		wantQPS, wantBurst int
	}{
		{name: "use configured values", qps: 80, burst: 160, wantQPS: 80, wantBurst: 160},
		{name: "fall back when unset", qps: 0, burst: 0, wantQPS: defaultQPS, wantBurst: defaultBurst},
		{name: "QPS only", qps: 7, burst: 0, wantQPS: 7, wantBurst: defaultBurst},
		// 只配 Burst 且小于默认 QPS：先取默认 QPS，再被"Burst 不得小于 QPS"对齐上去。
		{name: "Burst only", qps: 0, burst: 12, wantQPS: defaultQPS, wantBurst: defaultQPS},
		{name: "swapped, aligned to QPS", qps: 30, burst: 5, wantQPS: 30, wantBurst: 30},
		{name: "negative treated as unset", qps: -1, burst: -5, wantQPS: defaultQPS, wantBurst: defaultBurst},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := &rest.Config{}
			applyRateLimits(rc, tc.qps, tc.burst)
			if int(rc.QPS) != tc.wantQPS || rc.Burst != tc.wantBurst {
				t.Fatalf("QPS/Burst = %v/%d, want %d/%d", rc.QPS, rc.Burst, tc.wantQPS, tc.wantBurst)
			}
		})
	}
}

// kubeconfigFor 造一份最小 kubeconfig：contexts 决定"有几个 context、分别叫什么"。
func kubeconfigFor(contexts ...string) []byte {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nkind: Config\nclusters:\n- name: cluster.local\n  cluster:\n    server: https://192.0.2.21:6443\nusers:\n- name: kubernetes-admin\n  user: {}\ncontexts:\n")
	for _, c := range contexts {
		b.WriteString("- name: " + c + "\n  context:\n    cluster: cluster.local\n    user: kubernetes-admin\n")
	}
	b.WriteString("current-context: " + contexts[0] + "\n")
	return []byte(b.String())
}

// TestRestConfigFallsBackToSingleContext 钉住真机上暴露的矛盾（2026-11-15）：
// 集群短名是从**文件路径**推导的（kubeadm 的 `cluster.local` 是通用名，不能用），
// 而 context 名（`kubernetes-admin@cluster.local`）与文件路径毫无关系。要求两者相等，
// 等于让最普通的 kubeconfig 永远构造不出客户端。
func TestRestConfigFallsBackToSingleContext(t *testing.T) {
	rc, err := restConfig(Options{
		Name:       "maas",
		Kubeconfig: kubeconfigFor("kubernetes-admin@cluster.local"),
		Context:    "maas",
	})
	if err != nil {
		t.Fatalf("with only one context it should fall back to it: %v", err)
	}
	if rc.Host != "https://192.0.2.21:6443" {
		t.Errorf("after fallback it should get this cluster's server, got %q", rc.Host)
	}
}

// TestRestConfigPrefersNamedContext 钉住主判据没被动过：名字对得上就用它（回退只是兜底）。
func TestRestConfigPrefersNamedContext(t *testing.T) {
	rc, err := restConfig(Options{
		Name:       "maas",
		Kubeconfig: kubeconfigFor("kubernetes-admin@cluster.local", "maas"),
		Context:    "maas",
	})
	if err != nil {
		t.Fatalf("failed to select context by name: %v", err)
	}
	if rc.Host != "https://192.0.2.21:6443" {
		t.Errorf("the selected context should be this cluster's server, got %q", rc.Host)
	}
}

// TestRestConfigRejectsAmbiguousMultiContext 钉住"有歧义时必须报错"：
// 多个 context 且没有同名的那一个，就得让人来指定，不能让程序去猜 current-context。
func TestRestConfigRejectsAmbiguousMultiContext(t *testing.T) {
	_, err := restConfig(Options{
		Name:       "maas",
		Kubeconfig: kubeconfigFor("admin@cluster-a", "admin@cluster-b"),
		Context:    "maas",
	})
	if err == nil {
		t.Fatal("with two contexts and none named maas, an error must be returned (a wrong guess sends the action to another cluster)")
	}
	for _, want := range []string{"maas", "admin@cluster-a", "admin@cluster-b", "rename-context"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must say how to fix it (missing %q): %v", want, err)
		}
	}
}
