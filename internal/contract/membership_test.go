package contract

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 归属判定是"这台现在算谁的"的唯一实现，也是 `nodes` 与 `status` 那一列的直接来源——
// 它错了不会有任何运行时报错，只会让运维按错的结论去动机器。所以它要有一张逐形态的表。
//
// 这张表与 locate_test.go 用**同一批样本**（sampleClusterA/B、两个 CA 指纹）：Locate 回答
// "为了搬到 to 该做什么"，DeriveMembership 回答"不用搬，它现在在哪"。同一台机器在两条
// 路径上必须得到同一个故事，共用样本是让这件事可核对的最小手段。

// membershipID 造一份"已上报"的身份摘要（CollectedAt 非零 = 上报过）。
func membershipID(mut func(*nodefacts.Identity)) nodefacts.Identity {
	v := nodefacts.Identity{CollectedAt: sampleCollectedAt}
	if mut != nil {
		mut(&v)
	}
	return v
}

// stableMember 造一台"某套集群的完整成员"（身份齐全 + 代理指向该集群）。
func stableMember(cluster registry.Cluster, cn string) nodefacts.Identity {
	return membershipID(func(v *nodefacts.Identity) {
		v.CAFingerprint = cluster.CAFingerprint
		v.KubeletConf = true
		v.ClientCertCN = cn
		v.ProxyUpstreams = cluster.ControlPlanes
	})
}

func TestDeriveMembership(t *testing.T) {
	reg := testRegistry(t)
	unknownCA := "ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00"

	cases := []struct {
		name  string
		in    nodefacts.Identity
		state MembershipState
		// cluster / pointsTo / from / to 是要断言的字段（空 = 断言为空）。
		cluster, pointsTo, from, to string
	}{
		{
			name:  "没上报：未知（不是未接入）",
			in:    nodefacts.Identity{},
			state: MembershipUnknown,
		},
		{
			name:    "稳定成员：cluster-a",
			in:      stableMember(sampleClusterA, "system:node:gpu-a1"),
			state:   MembershipAssigned,
			cluster: sampleClusterA.Name, pointsTo: sampleClusterA.Name,
		},
		{
			// kubelet 在跑就说明身份已经加载成功过：证书文件读不到不该判成"身份不齐"
			// （真机上证书权限收紧时就是这个样子）。
			name: "证书读不到但 kubelet 在跑：仍算完整成员",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf, v.KubeletActive = sampleClusterA.CAFingerprint, true, true
				v.ProxyUpstreams = sampleClusterA.ControlPlanes
			}),
			state:   MembershipAssigned,
			cluster: sampleClusterA.Name, pointsTo: sampleClusterA.Name,
		},
		{
			name: "CA 在、没有 kubelet.conf：join 半途",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint = sampleClusterA.CAFingerprint
			}),
			state:   MembershipIncomplete,
			cluster: sampleClusterA.Name,
		},
		{
			name: "有 kubelet.conf 但缺客户端证书、kubelet 不在跑：join 半途",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf = sampleClusterA.CAFingerprint, true
			}),
			state:   MembershipIncomplete,
			cluster: sampleClusterA.Name,
		},
		{
			name: "完整身份 + 不认识的 CA：位置不明",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf, v.ClientCertCN = unknownCA, true, "system:node:gpu-x9"
			}),
			state: MembershipUnconfirmed,
		},
		{
			name:  "没有身份也没有窗口凭据：未接入",
			in:    membershipID(nil),
			state: MembershipUnassigned,
		},
		{
			name: "没有身份、代理指向某集群：仍然是未接入（不猜）",
			in: membershipID(func(v *nodefacts.Identity) {
				v.ProxyUpstreams = sampleClusterA.ControlPlanes
			}),
			state: MembershipUnassigned, pointsTo: sampleClusterA.Name,
		},
		{
			name: "没有身份但有窗口凭据：搬家中（窗口内）",
			in: membershipID(func(v *nodefacts.Identity) {
				v.JoinSpecPresent = true
				v.ProxyUpstreams = sampleClusterB.ControlPlanes
			}),
			state: MembershipMigrating, pointsTo: sampleClusterB.Name, to: sampleClusterB.Name,
		},
		{
			// 收尾没走完（reset/清理失败）留下的形态：身份还是 A 的，窗口凭据还在。
			// 两头都写 A：这是"在 A 的窗口里"而不是"A→B"。
			name: "完整成员但留着窗口凭据：搬家中（join 未收尾）",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf, v.ClientCertCN = sampleClusterA.CAFingerprint, true, "system:node:gpu-a1"
				v.ProxyUpstreams = sampleClusterA.ControlPlanes
				v.JoinSpecPresent = true
			}),
			state: MembershipMigrating, cluster: sampleClusterA.Name, pointsTo: sampleClusterA.Name,
			from: sampleClusterA.Name, to: sampleClusterA.Name,
		},
		{
			name: "身份在 A、代理已指向 B：搬了一半",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf, v.ClientCertCN = sampleClusterA.CAFingerprint, true, "system:node:gpu-a2"
				v.ProxyUpstreams = sampleClusterB.ControlPlanes
			}),
			state: MembershipMigrating, cluster: sampleClusterA.Name, pointsTo: sampleClusterB.Name,
			from: sampleClusterA.Name, to: sampleClusterB.Name,
		},
		{
			// 集合完全一致才算"指向"：少一个控制面就是"半改"，不能算指向 A。
			name: "代理 upstream 与注册表不完全一致：不算指向",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf, v.ClientCertCN = sampleClusterA.CAFingerprint, true, "system:node:gpu-a3"
				v.ProxyUpstreams = sampleClusterA.ControlPlanes[:1]
			}),
			state:   MembershipAssigned,
			cluster: sampleClusterA.Name,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveMembership(tc.in, reg)
			if got.State != tc.state {
				t.Fatalf("State = %q，期望 %q（原因：%s）", got.State, tc.state, got.Reason)
			}
			for _, f := range []struct{ name, got, want string }{
				{"Cluster", got.Cluster, tc.cluster},
				{"PointsTo", got.PointsTo, tc.pointsTo},
				{"MigratingFrom", got.MigratingFrom, tc.from},
				{"MigratingTo", got.MigratingTo, tc.to},
			} {
				if f.got != f.want {
					t.Errorf("%s = %q，期望 %q", f.name, f.got, f.want)
				}
			}
			if strings.TrimSpace(got.Reason) == "" {
				t.Error("每个结论都要有一句原因：展示层与日志都靠它说清\"为什么\"")
			}
			// Known 只对"完整成员"成立：可迁移与"能下发动作"都以它为前提。
			if want := tc.state == MembershipAssigned; got.Known() != want {
				t.Errorf("Known() = %v，期望 %v", got.Known(), want)
			}
		})
	}
}

// TestMembershipAgreesWithLocate 盯住两份判据最容易分叉的那一处：**同一台机器**，
// "它现在在哪"（DeriveMembership）与"要搬到 B 该走哪条路"（Locate）必须是同一批事实推出来的。
//
// 两套词汇不同（一个是归属状态，一个是路径），所以这里不断言词相等，而是断言**方向一致**：
//
//	认得出归属的（Known）→ Locate 一定给出可执行的路（source / verify-only），
//	                    不能是"停下问人"（ambiguous）——那是"清单说它在 A、提交却说认不出"。
//	认不出归属的 → Locate 绝不能是 verify-only（那意味着会对一台位置不明的机器做只读验收就完事）。
func TestMembershipAgreesWithLocate(t *testing.T) {
	reg := testRegistry(t)
	to := sampleClusterB

	cases := []struct {
		name  string
		in    nodefacts.Identity
		state MembershipState
		// path 是这一形态在 Locate 里应有的路（同一批事实）。
		path Path
	}{
		{
			name:  "完整成员（A）：开窗口搬走",
			in:    stableMember(sampleClusterA, "system:node:gpu-a1"),
			state: MembershipAssigned,
			path:  PathSource,
		},
		{
			name:  "已是目标集群的完整成员：只做验收",
			in:    stableMember(sampleClusterB, "system:node:gpu-b1"),
			state: MembershipAssigned,
			path:  PathVerifyOnly,
		},
		{
			// 身份不齐：归属说"不是完整成员"，Locate 说"按 CA 认源集群、要开窗口"。
			// 两边都不把它当完整成员，这一点必须一致（当成完整成员就只剩只读验收，节点停在半途）。
			name: "身份不齐（CA=A 无客户端证书）：两边都不算完整成员",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf = sampleClusterA.CAFingerprint, true
			}),
			state: MembershipIncomplete,
			path:  PathSource,
		},
		{
			name: "认不出的 CA：两边都停下问人",
			in: membershipID(func(v *nodefacts.Identity) {
				v.CAFingerprint, v.KubeletConf, v.ClientCertCN = "ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00", true, "system:node:gpu-x9"
			}),
			state: MembershipUnconfirmed,
			path:  PathAmbiguous,
		},
		{
			name:  "干净机器：可以直接向前",
			in:    membershipID(nil),
			state: MembershipUnassigned,
			path:  PathNoSource,
		},
		{
			name: "窗口内（没有身份、留着窗口凭据）：只能向前走完",
			in: membershipID(func(v *nodefacts.Identity) {
				v.JoinSpecPresent = true
				v.ProxyUpstreams = to.ControlPlanes
			}),
			state: MembershipMigrating,
			path:  PathNoSource,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := DeriveMembership(tc.in, reg)
			if m.State != tc.state {
				t.Fatalf("DeriveMembership = %q，期望 %q", m.State, tc.state)
			}
			// Locate 吃 Facts：把同一份摘要映射回它读的那几个字段（映射关系本身也是契约）。
			facts := nodefacts.Facts{
				CollectedAt:     tc.in.CollectedAt,
				CAFingerprint:   tc.in.CAFingerprint,
				KubeletConf:     tc.in.KubeletConf,
				ClientCertCN:    tc.in.ClientCertCN,
				KubeletState:    activeIf(tc.in.KubeletActive),
				ProxyUpstreams:  tc.in.ProxyUpstreams,
				JoinSpecPresent: tc.in.JoinSpecPresent,
			}
			dec := Locate(facts, reg, to)
			if dec.Path != tc.path {
				t.Errorf("Locate.Path = %q，期望 %q（归属结论是 %q）", dec.Path, tc.path, m.State)
			}
			// 方向一致性（不依赖词汇映射的两条硬不变式）。
			if m.Known() && dec.Path == PathAmbiguous {
				t.Error("归属认得出（完整成员），却要人工确认：清单会说它在 A，提交却认不出——两边必须同源")
			}
			if !m.Known() && dec.Path == PathVerifyOnly {
				t.Error("归属认不出，却给出「只做验收」的路：那会对一台位置不明的机器当没事一样放过")
			}
		})
	}
}

// activeIf 把布尔转成 kubelet 的状态字（Locate 的判据是字符串）。
func activeIf(active bool) string {
	if active {
		return "active"
	}
	return ""
}

// TestDeriveMembershipWithoutRegistry 验证"注册表缺失"不会 panic，也不会把节点判成有归属。
//
// hub 的注册表来自配置，配置坏掉时 New 会失败、根本起不来；但 DeriveMembership 是纯函数、
// 可以被别处直接调用，所以空注册表必须有明确行为。
func TestDeriveMembershipWithoutRegistry(t *testing.T) {
	m := DeriveMembership(stableMember(sampleClusterA, "system:node:gpu-a1"), nil)
	if m.State != MembershipUnconfirmed {
		t.Fatalf("没有注册表时 State = %q，期望 unconfirmed（有身份但认不出归属）", m.State)
	}
}

// TestRegistryLookupsAreFunctions 验证两张反查表都是"0 或 1"的函数。
//
// 这条不变式是 DeriveMembership 敢直接取第一个命中的全部理由：注册表加载期已经拒绝重复，
// 这里再确认一次"查得到/查不到"的两个方向。
func TestRegistryLookupsAreFunctions(t *testing.T) {
	reg := testRegistry(t)
	if c, ok := reg.ClusterByFingerprint(sampleClusterB.CAFingerprint); !ok || c.Name != sampleClusterB.Name {
		t.Fatalf("按指纹查 %s 失败: %q %v", sampleClusterB.Name, c.Name, ok)
	}
	if _, ok := reg.ClusterByFingerprint(strings.Repeat("ff", 32)); ok {
		t.Error("不认识的指纹不该命中任何集群")
	}
	// 形态归一化：kubeadm 的 `sha256:` 前缀与大写不该导致查不到。
	if c, ok := reg.ClusterByFingerprint("SHA256:" + strings.ToUpper(sampleClusterA.CAFingerprint)); !ok || c.Name != sampleClusterA.Name {
		t.Errorf("带前缀/大写的指纹应当归一化后命中 %s，实际 %q %v", sampleClusterA.Name, c.Name, ok)
	}
	if c, ok := reg.ClusterByControlPlane(sampleClusterA.ControlPlanes[1]); !ok || c.Name != sampleClusterA.Name {
		t.Errorf("按控制面 IP 查 %s 失败: %q %v", sampleClusterA.Name, c.Name, ok)
	}
	if _, ok := reg.ClusterByControlPlane("192.0.2.99"); ok {
		t.Error("未登记的控制面 IP 不该命中任何集群")
	}
}
