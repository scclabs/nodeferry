package hub

import (
	"context"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 决策拍这一层的判据测试：门禁说有问题的机器不许往前、判不了的机器跳过，
// 以及"结论会把动作序列裁成什么样"。
//
// 为什么这些用例值得单写：裁剪错了的后果不是报错，而是**把一台已经搬到位的机器再拆一遍**，
// 或者反过来——对着一个"窗口已经开着"的节点重跑 cutover。这两种都不会在日志里显眼。

func TestDropForDecisionTrimsActions(t *testing.T) {
	pipeline := []contract.Action{contract.ActionFacts, contract.ActionPrep,
		contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}

	cases := []struct {
		name     string
		loc      contract.LocateResult
		wantDrop []contract.Action
	}{
		{
			name:     "已是目标集群成员：窗口动作与 prep 全部裁掉",
			loc:      contract.LocateResult{Path: contract.PathVerifyOnly, NextAction: contract.ActionVerify, Reason: "已是成员"},
			wantDrop: []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin},
		},
		{
			// 完整成员 + 本地还留着窗口凭据：join 必须保住（它负责删凭据），cutover/prep 照裁。
			name:     "完整成员但凭据未清：保住 join 收尾",
			loc:      contract.LocateResult{Path: contract.PathVerifyOnly, NextAction: contract.ActionJoin, Reason: "凭据还在"},
			wantDrop: []contract.Action{contract.ActionPrep, contract.ActionCutover},
		},
		{
			name:     "中断在窗口内：只裁掉 cutover（向前走完 join）",
			loc:      contract.LocateResult{Path: contract.PathNoSource, NextAction: contract.ActionJoin, Reason: "代理已改指"},
			wantDrop: []contract.Action{contract.ActionCutover},
		},
		{
			name:     "有源集群：什么都不裁",
			loc:      contract.LocateResult{Path: contract.PathSource, NextAction: contract.ActionCutover, Reason: "属于源集群"},
			wantDrop: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drop := dropForDecision(tc.loc, pipeline)
			for _, a := range pipeline {
				_, got := drop[a]
				want := false
				for _, w := range tc.wantDrop {
					if w == a {
						want = true
					}
				}
				if got != want {
					t.Fatalf("动作 %s 是否被裁 = %v，期望 %v（%v）", a, got, want, drop)
				}
			}
		})
	}
}

func TestDropForDecisionOnlyTouchesPresentActions(t *testing.T) {
	// 动作序列里没有的动作不该出现在裁剪表里：裁剪表是"这批不派发什么"，
	// 凭空多一条会让审计日志里的人以为"hub 考虑过这个动作"。
	drop := dropForDecision(
		contract.LocateResult{Path: contract.PathVerifyOnly, NextAction: contract.ActionVerify, Reason: "已是成员"},
		[]contract.Action{contract.ActionCutover, contract.ActionVerify})
	if len(drop) != 1 {
		t.Fatalf("裁剪表 = %v，期望只有 cutover", drop)
	}
	if _, ok := drop[contract.ActionJoin]; ok {
		t.Fatal("序列里没有 join，不该出现 join")
	}
}

func TestLocateAmbiguousIsSkippedNotGuessed(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	// 让 facts 回一个"带着完整身份、但那个 CA 不在注册表里"的节点事实：
	// 这就是 Locate 的 PathAmbiguous，必须跳过并留痕，不许猜一条路走。
	agent.facts = nodeFactsAmbiguous()

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "skipped" {
		t.Fatalf("全部节点被跳过时批次状态应当是 skipped，实际 %q（%+v）", snap.GetState(), snap.GetNodes())
	}
	n := snap.GetNodes()[0]
	if n.GetState() != "skipped" {
		t.Fatalf("节点状态 = %q，期望 skipped", n.GetState())
	}
	if !contains(n.GetReason(), "not in the registry") {
		t.Fatalf("跳过原因要能自解释: %q", n.GetReason())
	}
	// 关键：**一个写入类动作都不许派发**（判不了就不许动手）。
	for _, a := range []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin} {
		if got := agent.callCount(a); got != 0 {
			t.Fatalf("%s 被派发了 %d 次：判不了的时候不许动手", a, got)
		}
	}
}

func TestGateProblemsStopBeforeAnyWindow(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	// 门禁给出两条问题：这台机器的形态不合格，必须失败并说清问题，且不许开窗口。
	f.srv.gateFails = func(nodefacts.Facts, string) []string {
		return []string{"节点上 containerd 不是 active", "缺少 /etc/cni/net.d"}
	}
	stubSourceCluster(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("门禁不合格时批次必须失败，实际 %q", snap.GetState())
	}
	n := snap.GetNodes()[0]
	if !contains(n.GetReason(), "containerd 不是 active") || !contains(n.GetReason(), "/etc/cni/net.d") {
		t.Fatalf("失败原因必须列出全部问题: %q", n.GetReason())
	}
	if got := agent.callCount(contract.ActionCutover); got != 0 {
		t.Fatalf("门禁不合格时不许派发 cutover，实际 %d 次", got)
	}
}

func TestVerifyOnlyBatchRunsNoWindowAction(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	// 节点已经是目标集群的完整成员（CA 与 kubelet.conf 都对上了目标集群）。
	agent.facts = nodeFactsTargetMember()

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("只该验收的机器应当走完 verify 并成功，实际 %q（%+v）", snap.GetState(), snap.GetNodes())
	}
	// 裁掉的动作一次都不该被派发，verify 必须跑。
	for _, a := range []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin} {
		if got := agent.callCount(a); got != 0 {
			t.Fatalf("%s 被派发了 %d 次：已是目标集群成员的机器不该再被拆一遍", a, got)
		}
	}
	if got := agent.callCount(contract.ActionVerify); got != 1 {
		t.Fatalf("verify 应当跑 1 次，实际 %d 次", got)
	}
}

func TestReadOnlyBatchSkipsTheDecisionPass(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	// 门禁**故意**判不合格：只读批次不做决策拍，因此这道门禁根本不该被问到。
	f.srv.gateFails = func(nodefacts.Facts, string) []string { return []string{"不该被问到"} }

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_FACTS},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("只读批次应当成功，实际 %q", snap.GetState())
	}
	if got := agent.callCount(contract.ActionFacts); got != 1 {
		t.Fatalf("facts 应当只跑 1 次（决策拍不参与只读批次），实际 %d 次", got)
	}
}

func TestDecisionDoesNotDoubleCountFacts(t *testing.T) {
	// 动作序列里本来就有 facts：决策拍采的那一次就是它，进度里只能有一条。
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubRuntimeFetch(f)
	stubSourceCluster(f)
	stubTokenWriter(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_FACTS, wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("批次应当成功，实际 %q（%+v）", snap.GetState(), snap.GetNodes())
	}
	var factsEntries int
	for _, a := range snap.GetNodes()[0].GetActions() {
		if a.GetAction() == wire.Action_FACTS {
			factsEntries++
		}
	}
	if factsEntries != 1 {
		t.Fatalf("facts 在进度里出现了 %d 条，期望 1 条", factsEntries)
	}
	// 节点侧也只该被派发一次 facts（同一个 actionId）。
	if got := agent.callCount(contract.ActionFacts); got != 1 {
		t.Fatalf("facts 派发 %d 次，期望 1 次", got)
	}
}

func TestUnregisteredTargetClusterIsRejectedAtSubmit(t *testing.T) {
	// 目标集群不在注册表里：**受理之前**就该拒（比"受理了再发现装配不出参数"早一步），
	// 整批 rejected、accepted=0，一个动作都不派发。
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)

	resp, err := f.srv.Submit(ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-not-registered",
		Nodes:         []string{testName},
		Actions:       []wire.Action{wire.Action_FACTS, wire.Action_CUTOVER},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 不该以 RPC 错误失败: %v", err)
	}
	if resp.GetAccepted() != 0 || resp.GetBatchId() != "" {
		t.Fatalf("目标集群不在注册表里时应当整批拒绝: %+v", resp)
	}
	if !contains(resp.GetSkipped()[0].GetReason(), "unknown cluster") {
		t.Fatalf("拒绝原因要指向注册表: %q", resp.GetSkipped()[0].GetReason())
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("整批拒绝不该产生批次")
	}
	if got := agent.callCount(contract.ActionFacts); got != 0 {
		t.Fatalf("整批拒绝时不该派发任何动作，实际 facts %d 次", got)
	}
}

// nodeFactsTargetMember 是"节点已经是目标集群完整成员"的事实：
// CA 是目标集群的指纹、kubelet.conf 已写好、而且 kubelet 的客户端证书也在
// （ClientCertCN 就是从那文件读的）——Locate 第一条判据要的三样。
//
// 少了客户端证书那一样就不再是"完整"：真机 2026-11-14 上 kubeadm 起 kubelet 失败、
// 只留下 kubelet.conf 时，把它判成完整成员会让决策拍裁掉 join，节点停在半途没人能修。
func nodeFactsTargetMember() nodefacts.Facts {
	return nodefacts.Facts{CAFingerprint: testClusterBFingerprint, KubeletConf: true,
		ClientCertCN: "system:node:" + testName, KubeletState: "active"}
}

// nodeFactsAmbiguous 是"带着完整身份，但那个 CA 谁都不认识"的事实：
// Locate 的 PathAmbiguous（判不了就不许猜）。
func nodeFactsAmbiguous() nodefacts.Facts {
	return nodefacts.Facts{CAFingerprint: strings.Repeat("c", 64), KubeletConf: true}
}
