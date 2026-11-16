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
			t.Errorf("%s 应当属于 %s: %v", cidr, pool, err)
		}
	}
	cases := map[string]string{
		"10.255.8.0/24":  "不属于池（落在池外，例如 Service CIDR 一侧）",
		"172.32.0.0/24":  "超出池上界",
		"10.244.11.0/16": "掩码不是 24（比池内块大）",
		"10.244.11.0/28": "掩码不是 24（过小）",
	}
	for cidr, why := range cases {
		if err := PoolContains(pool, 24, cidr); err == nil {
			t.Errorf("%s 应当被拒绝：%s", cidr, why)
		}
	}
	if err := PoolContains("not-a-cidr", 24, "10.244.0.0/24"); err == nil {
		t.Error("非法池网段应报错")
	}
	if err := PoolContains(pool, 24, ""); err == nil {
		t.Error("空节点网段必须报错（取不到值 = 失败）")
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
			t.Errorf("maskSize=%d 必须报错（不得静默跳过掩码核对）", mask)
		}
	}
}

func TestPoolContainsCrossClusterResidue(t *testing.T) {
	err := PoolContains("10.244.0.0/13", 24, "10.255.5.0/24")
	if err == nil || !strings.Contains(err.Error(), "is not inside cluster pool") {
		t.Fatalf("跨池残留必须被拒绝，实际: %v", err)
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
		{name: "照配的来", qps: 80, burst: 160, wantQPS: 80, wantBurst: 160},
		{name: "没配用兜底", qps: 0, burst: 0, wantQPS: defaultQPS, wantBurst: defaultBurst},
		{name: "只有 QPS", qps: 7, burst: 0, wantQPS: 7, wantBurst: defaultBurst},
		// 只配 Burst 且小于默认 QPS：先取默认 QPS，再被"Burst 不得小于 QPS"对齐上去。
		{name: "只有 Burst", qps: 0, burst: 12, wantQPS: defaultQPS, wantBurst: defaultQPS},
		{name: "配反了对齐到 QPS", qps: 30, burst: 5, wantQPS: 30, wantBurst: 30},
		{name: "负数当没配", qps: -1, burst: -5, wantQPS: defaultQPS, wantBurst: defaultBurst},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := &rest.Config{}
			applyRateLimits(rc, tc.qps, tc.burst)
			if int(rc.QPS) != tc.wantQPS || rc.Burst != tc.wantBurst {
				t.Fatalf("QPS/Burst = %v/%d，期望 %d/%d", rc.QPS, rc.Burst, tc.wantQPS, tc.wantBurst)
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
		t.Fatalf("只有一个 context 时应当回退到它：%v", err)
	}
	if rc.Host != "https://192.0.2.21:6443" {
		t.Errorf("回退后应当拿到这个集群的 server，得到 %q", rc.Host)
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
		t.Fatalf("按名字选 context 失败: %v", err)
	}
	if rc.Host != "https://192.0.2.21:6443" {
		t.Errorf("选中的 context 应当是这个集群的 server，得到 %q", rc.Host)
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
		t.Fatal("两个 context 都不叫 maas 时必须报错（猜错 = 动作打到别的集群上）")
	}
	for _, want := range []string{"maas", "admin@cluster-a", "admin@cluster-b", "rename-context"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里要说清怎么修（缺 %q）：%v", want, err)
		}
	}
}
