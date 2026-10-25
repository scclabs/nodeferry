package move

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
)

const testSelfIP = "192.0.2.54"

// residueNode 造一个目标集群里的同名节点对象。
func residueNode(ip string, ready bool) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cn-192-0-2-54"}}
	if ip != "" {
		n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	return n
}

// TestClassifyResidue 锁定"目标集群同名对象"的判定：只有确认是本机的死记录才自动清理，
// 其余一律拒绝。
//
// 这是把"授权式开关"（--clean-target）换成"按事实判定"之后的核心判据：授权开关忘掉时
// 是失败开放（继续执行、带着旧 podCIDR 加入），按事实判定则天然幂等且失败关闭。
func TestClassifyResidue(t *testing.T) {
	cilium := cluster.CiliumNodeInfo{Exists: true, IPAMPodCIDRs: []string{"10.244.11.0/24"}}
	cases := []struct {
		name    string
		node    *corev1.Node
		cilium  cluster.CiliumNodeInfo
		selfIP  string
		want    ResidueAction
		whyWord string // 拒绝理由里必须出现的关键词
	}{
		{
			name: "无任何对象：全新加入",
			want: ResidueNone,
		},
		{
			// 就是这台机器上一次生命周期的死记录 → 自动清理
			name: "同机 IP 且 NotReady：清理",
			node: residueNode(testSelfIP, false), cilium: cilium, selfIP: testSelfIP,
			want: ResidueClean,
		},
		{
			// 活成员可能承载业务 Pod，绝不自动删
			name: "Ready 的活成员：拒绝",
			node: residueNode(testSelfIP, true), selfIP: testSelfIP,
			want: ResidueRefuse, whyWord: "Ready 的活成员",
		},
		{
			// 名字被另一台机器占用
			name: "IP 不是本机：拒绝",
			node: residueNode("192.0.2.99", false), selfIP: testSelfIP,
			want: ResidueRefuse, whyWord: "另一台机器",
		},
		{
			// 取不到值 = 失败：判定不了就不动
			name: "读不到 InternalIP：拒绝",
			node: residueNode("", false), selfIP: testSelfIP,
			want: ResidueRefuse, whyWord: "读不到 InternalIP",
		},
		{
			// 连本机 IP 都没有，就没有可比较的基准
			name: "本机 IP 为空：拒绝",
			node: residueNode(testSelfIP, false),
			want: ResidueRefuse, whyWord: "无法确定本机 IP",
		},
		{
			// 只有 CiliumNode：无主的 IPAM 记账
			name:   "只剩 CiliumNode：清理",
			cilium: cilium, selfIP: testSelfIP,
			want: ResidueClean,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := classifyResidue("cluster-b", c.node, c.cilium, c.selfIP)
			if d.Action != c.want {
				t.Fatalf("判定 = %v，期望 %v（detail=%q reason=%q）", d.Action, c.want, d.Detail, d.Reason)
			}
			if d.HasNode != (c.node != nil) || d.HasCiliumNode != c.cilium.Exists {
				t.Fatalf("对象存在性记录不对: %+v", d)
			}
			if c.want == ResidueClean && d.Detail == "" {
				t.Fatal("清理类判定必须带上事实（要写进日志让人看懂为什么清）")
			}
			if c.want == ResidueRefuse {
				if !strings.Contains(d.Reason, c.whyWord) {
					t.Fatalf("拒绝理由应包含 %q，实际 %q", c.whyWord, d.Reason)
				}
				// 拒绝理由必须能被操作者直接执行：说清"为什么不动"。
				if !strings.Contains(d.Reason, "cluster-b") {
					t.Fatalf("拒绝理由应指明是哪个集群，实际 %q", d.Reason)
				}
			}
		})
	}
}

// TestClassifyResidueIsIdempotent 锁定"判定只看集群事实"：同一份事实判多少次都一样。
// 这是不需要任何记忆机制的前提（续跑时预检可能被跳过，动作点必须能自己重判）。
func TestClassifyResidueIsIdempotent(t *testing.T) {
	node := residueNode("192.0.2.99", false)
	cilium := cluster.CiliumNodeInfo{Exists: true}
	first := classifyResidue("cluster-b", node, cilium, testSelfIP)
	for i := 0; i < 3; i++ {
		if got := classifyResidue("cluster-b", node, cilium, testSelfIP); got != first {
			t.Fatalf("第 %d 次判定与第一次不同: %+v vs %+v", i+2, got, first)
		}
	}
}
