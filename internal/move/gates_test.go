package move

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// gates_test.go 锁住"节点现状 → 能不能走"的全部判据。
//
// 这段逻辑是整个工具里后果最严重的一段：判松了会串集群（把活在别的集群里的节点清掉），
// 判紧了会让重跑永远被自己的门禁挡住（一次中断就要人工介入）。因此这里穷举编排。

var (
	gateTo   = registry.Cluster{Name: "maas", APIServer: "192.168.3.21", CAFingerprint: "bbbb2222"}
	gateFrom = registry.Cluster{Name: "mlops", APIServer: "192.168.3.31", CAFingerprint: "aaaa1111"}
)

type gateCase struct {
	name         string
	facts        nodefacts.Facts
	path         Path
	reset        bool
	wantProblems int
	wantWarnSub  string // 期望某条警告包含的子串（空 = 不检查）
	wantNoteSub  string // 期望某条 preflight 通过记录包含的子串（空 = 不检查）
}

func TestNodeStateGate(t *testing.T) {
	cases := []gateCase{
		{
			// 这是最要紧的一条：干净新节点的 kubelet 本来就不该在跑。
			// 曾经这里被"必须 active"的检查误判为硬失败，导致无源路径永远走不通。
			name:        "无源-干净节点(kubelet 未运行)必须放行",
			facts:       nodefacts.Facts{Hostname: "cn-1", KubeletState: "inactive"},
			path:        PathNoSource,
			wantNoteSub: "干净节点",
		},
		{
			name: "无源-只有引导残留也是放行+提示",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "inactive",
				BootstrapKubeletConf: true},
			path:        PathNoSource,
			wantWarnSub: "残留",
		},
		{
			name: "无源-半成品(有目标 CA 但没 kubelet.conf)自动清理",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "inactive",
				CAFingerprint: gateTo.CAFingerprint},
			path:        PathNoSource,
			wantWarnSub: "上一次尝试的残留",
		},
		{
			name: "无源-半成品且 kubelet 空转：两条提示，都不是失败",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "active",
				CAFingerprint: gateTo.CAFingerprint},
			path:        PathNoSource,
			wantWarnSub: "会先停掉它",
		},
		{
			name: "无源-外来完整身份必须要求 --reset",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "active",
				CAFingerprint: gateFrom.CAFingerprint, KubeletConf: true},
			path:         PathNoSource,
			wantProblems: 1,
		},
		{
			name: "无源-外来完整身份 + --reset 放行",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "inactive",
				CAFingerprint: gateFrom.CAFingerprint, KubeletConf: true},
			path:        PathNoSource,
			reset:       true,
			wantWarnSub: "直接删除它（节点上不留副本）",
		},
		{
			name: "无源-未注册的 CA 且带 kubelet.conf 也要求 --reset",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "active",
				CAFingerprint: "cccc3333", KubeletConf: true},
			path:         PathNoSource,
			wantProblems: 1,
		},
		{
			name: "有源-活成员",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "active",
				CAFingerprint: gateFrom.CAFingerprint, KubeletConf: true},
			path:        PathSource,
			wantNoteSub: "活成员",
		},
		{
			// detach 中途被中断（身份已被归档、kubelet 已停）后重跑必须能继续，
			// 否则"一次中断就要人工介入"，与幂等目标相反。
			name: "有源-半摘除状态(上次 detach 中断)放行并提示",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "inactive",
				CAFingerprint: gateFrom.CAFingerprint},
			path:        PathSource,
			wantWarnSub: "半摘除",
		},
		{
			name: "有源-kubelet 没在跑但身份文件还在：硬失败",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "inactive",
				CAFingerprint: gateFrom.CAFingerprint, KubeletConf: true},
			path:         PathSource,
			wantProblems: 1,
		},
		{
			name: "有源-kubelet 在跑却没有 kubelet.conf：自相矛盾，硬失败",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "active",
				CAFingerprint: gateFrom.CAFingerprint},
			path:         PathSource,
			wantProblems: 1,
		},
		{
			name: "有源-读不到 CA：硬失败",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "active",
				KubeletConf: true},
			path:         PathSource,
			wantProblems: 1,
		},
		{
			name: "只做验收-已是目标成员",
			facts: nodefacts.Facts{Hostname: "cn-1", KubeletState: "active",
				CAFingerprint: gateTo.CAFingerprint, KubeletConf: true},
			path:        PathVerifyOnly,
			wantNoteSub: "完整成员",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := nodeStateGate(c.facts, c.path, gateFrom, gateTo, c.reset)
			if len(g.Problems) != c.wantProblems {
				t.Fatalf("problems=%d(%v)，期望 %d", len(g.Problems), g.Problems, c.wantProblems)
			}
			if c.wantWarnSub != "" && !anyContains(g.Warnings, c.wantWarnSub) {
				t.Fatalf("警告里应包含 %q，实际 %v", c.wantWarnSub, g.Warnings)
			}
			if c.wantNoteSub != "" && !anyContains(g.Notes, c.wantNoteSub) {
				t.Fatalf("通过记录里应包含 %q，实际 %v", c.wantNoteSub, g.Notes)
			}
		})
	}
}

// TestNodeStateGateNeverRequiresKubeletActiveOnNoSource 是一条定向回归：
// 无源路径下 kubelet 未运行是**期望状态**，任何 facts 组合都不该因此产生硬失败。
func TestNodeStateGateNeverRequiresKubeletActiveOnNoSource(t *testing.T) {
	for _, state := range []string{"inactive", "failed", "unknown", ""} {
		for _, ca := range []string{"", gateTo.CAFingerprint} {
			f := nodefacts.Facts{Hostname: "cn-1", KubeletState: state, CAFingerprint: ca}
			g := nodeStateGate(f, PathNoSource, gateFrom, gateTo, false)
			for _, p := range g.Problems {
				if strings.Contains(p, "kubelet") {
					t.Fatalf("无源路径不该因 kubelet 状态报错: state=%q ca=%q problem=%s", state, ca, p)
				}
			}
		}
	}
}

func TestNeedsExplicitReset(t *testing.T) {
	foreign := nodefacts.Facts{CAFingerprint: gateFrom.CAFingerprint, KubeletConf: true}
	cases := []struct {
		name  string
		facts nodefacts.Facts
		reset bool
		want  bool
	}{
		{"完整外来身份需要确认", foreign, false, true},
		{"已显式 --reset 就不再要求", foreign, true, false},
		{"半成品（没有 kubelet.conf）不算外来身份", nodefacts.Facts{CAFingerprint: gateFrom.CAFingerprint}, false, false},
		{"目标集群自己的身份不需要确认", nodefacts.Facts{CAFingerprint: gateTo.CAFingerprint, KubeletConf: true}, false, false},
		{"没有 CA 就不需要确认", nodefacts.Facts{KubeletConf: true}, false, false},
	}
	for _, c := range cases {
		if got := needsExplicitReset(c.facts, gateTo, c.reset); got != c.want {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestHasResidue(t *testing.T) {
	if hasResidue(nodefacts.Facts{KubeletState: "inactive"}) {
		t.Fatal("干净节点不应被判为有残留")
	}
	for _, f := range []nodefacts.Facts{
		{CAFingerprint: "x"}, {KubeletConf: true}, {BootstrapKubeletConf: true}, {KubeletState: "active"},
	} {
		if !hasResidue(f) {
			t.Fatalf("%+v 应被判为有残留", f)
		}
	}
}

func anyContains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
