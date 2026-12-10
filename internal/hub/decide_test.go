package hub

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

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
			name:     "already a target cluster member: trim all window actions and prep",
			loc:      contract.LocateResult{Path: contract.PathVerifyOnly, NextAction: contract.ActionVerify, Reason: "already a member"},
			wantDrop: []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin},
		},
		{
			// 完整成员 + 本地还留着窗口凭据：join 必须保住（它负责删凭据），cutover/prep 照裁。
			name:     "full member but credentials not cleared: keep join to finish",
			loc:      contract.LocateResult{Path: contract.PathVerifyOnly, NextAction: contract.ActionJoin, Reason: "credentials still present"},
			wantDrop: []contract.Action{contract.ActionPrep, contract.ActionCutover},
		},
		{
			name:     "interrupted inside the window: trim only cutover (move forward to finish join)",
			loc:      contract.LocateResult{Path: contract.PathNoSource, NextAction: contract.ActionJoin, Reason: "proxy already repointed"},
			wantDrop: []contract.Action{contract.ActionCutover},
		},
		{
			name:     "has a source cluster: trim nothing",
			loc:      contract.LocateResult{Path: contract.PathSource, NextAction: contract.ActionCutover, Reason: "belongs to the source cluster"},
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
					t.Fatalf("action %s trimmed = %v, expected %v (%v)", a, got, want, drop)
				}
			}
		})
	}
}

func TestDropForDecisionOnlyTouchesPresentActions(t *testing.T) {
	// 动作序列里没有的动作不该出现在裁剪表里：裁剪表是"这批不派发什么"，
	// 凭空多一条会让审计日志里的人以为"hub 考虑过这个动作"。
	drop := dropForDecision(
		contract.LocateResult{Path: contract.PathVerifyOnly, NextAction: contract.ActionVerify, Reason: "already a member"},
		[]contract.Action{contract.ActionCutover, contract.ActionVerify})
	if len(drop) != 1 {
		t.Fatalf("trim table = %v, expected only cutover", drop)
	}
	if _, ok := drop[contract.ActionJoin]; ok {
		t.Fatal("no join in the sequence; join must not appear")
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
		t.Fatalf("batch state should be skipped when all nodes are skipped, got %q (%+v)", snap.GetState(), snap.GetNodes())
	}
	n := snap.GetNodes()[0]
	if n.GetState() != "skipped" {
		t.Fatalf("node state = %q, expected skipped", n.GetState())
	}
	if !contains(n.GetReason(), "not in the registry") {
		t.Fatalf("the skip reason must be self-explanatory: %q", n.GetReason())
	}
	// 关键：**一个写入类动作都不许派发**（判不了就不许动手）。
	for _, a := range []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin} {
		if got := agent.callCount(a); got != 0 {
			t.Fatalf("%s was dispatched %d times: do not act when the outcome cannot be determined", a, got)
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
	f.srv.gateFails = func(nodefacts.Facts, string, string) []string {
		return []string{"containerd on the node is not active", "missing /etc/cni/net.d"}
	}
	stubSourceCluster(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail when the gate is not satisfied, got %q", snap.GetState())
	}
	n := snap.GetNodes()[0]
	if !contains(n.GetReason(), "containerd on the node is not active") || !contains(n.GetReason(), "/etc/cni/net.d") {
		t.Fatalf("the failure reason must list every problem: %q", n.GetReason())
	}
	if got := agent.callCount(contract.ActionCutover); got != 0 {
		t.Fatalf("do not dispatch cutover when the gate is not satisfied, got %d times", got)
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
		t.Fatalf("a verify-only machine should finish verify and succeed, got %q (%+v)", snap.GetState(), snap.GetNodes())
	}
	// 裁掉的动作一次都不该被派发，verify 必须跑。
	for _, a := range []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin} {
		if got := agent.callCount(a); got != 0 {
			t.Fatalf("%s was dispatched %d times: a machine that is already a target cluster member must not be split again", a, got)
		}
	}
	if got := agent.callCount(contract.ActionVerify); got != 1 {
		t.Fatalf("verify should run once, got %d times", got)
	}
}

func TestReadOnlyBatchSkipsTheDecisionPass(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	// 门禁**故意**判不合格：只读批次不做决策拍，因此这道门禁根本不该被问到。
	f.srv.gateFails = func(nodefacts.Facts, string, string) []string { return []string{"should not be asked"} }

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_FACTS},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("read-only batch should succeed, got %q", snap.GetState())
	}
	if got := agent.callCount(contract.ActionFacts); got != 1 {
		t.Fatalf("facts should run only once (the decision phase does not take part in read-only batches), got %d times", got)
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
		t.Fatalf("batch should succeed, got %q (%+v)", snap.GetState(), snap.GetNodes())
	}
	var factsEntries int
	for _, a := range snap.GetNodes()[0].GetActions() {
		if a.GetAction() == wire.Action_FACTS {
			factsEntries++
		}
	}
	if factsEntries != 1 {
		t.Fatalf("facts appeared %d times in progress, expected 1", factsEntries)
	}
	// 节点侧也只该被派发一次 facts（同一个 actionId）。
	if got := agent.callCount(contract.ActionFacts); got != 1 {
		t.Fatalf("facts dispatched %d times, expected 1", got)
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
		t.Fatalf("Submit must not fail with an RPC error: %v", err)
	}
	if resp.GetAccepted() != 0 || resp.GetBatchId() != "" {
		t.Fatalf("the whole batch should be rejected when the target cluster is not in the registry: %+v", resp)
	}
	if !contains(resp.GetSkipped()[0].GetReason(), "unknown cluster") {
		t.Fatalf("the rejection reason must point to the registry: %q", resp.GetSkipped()[0].GetReason())
	}
	if len(f.srv.batches.list()) != 0 {
		t.Fatal("a whole-batch rejection must not create a batch")
	}
	if got := agent.callCount(contract.ActionFacts); got != 0 {
		t.Fatalf("a whole-batch rejection must not dispatch any action, facts dispatched %d times", got)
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

// TestTargetVersionReadFailureStopsBeforeWindow：hub 读不到目标集群版本时失败关闭，
// 不许开窗口。这是"取不到值 = 失败"的底线，不能拿空值当通过。
func TestTargetVersionReadFailureStopsBeforeWindow(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	f.srv.targetVersion = func(string) (string, error) {
		return "", errors.New("apiserver version request failed")
	}
	agent.facts = nodeFactsTargetMember()

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail when the target version cannot be read, got %q", snap.GetState())
	}
	n := snap.GetNodes()[0]
	if !contains(n.GetReason(), "cannot read target cluster apiserver version") {
		t.Fatalf("failure reason must name the target-version read failure: %q", n.GetReason())
	}
	if got := agent.callCount(contract.ActionCutover); got != 0 {
		t.Fatalf("do not dispatch cutover when the target version cannot be read, got %d times", got)
	}
}

// nodeFactsSourceMember 是仍属于源集群 cluster-a 的事实（定位为 PathSource，才会走到负载判据）。
func nodeFactsSourceMember() nodefacts.Facts {
	return nodefacts.Facts{CAFingerprint: strings.Repeat("a", 64), KubeletConf: true,
		ClientCertCN: "system:node:" + testName, KubeletState: "active"}
}

// TestSourceWorkloadGateIsWiredIntoDecision（T7）：workloadStop 的判据有单测，但决策拍是否真的在 cutover 前问它、
// 结论是否真的拦住派发，此前无人执行。这里走完整 Submit 路径，只看可观察结果。
func TestSourceWorkloadGateIsWiredIntoDecision(t *testing.T) {
	web := podNamed("app", "web-1", corev1.PodRunning, "ReplicaSet")
	ds := podNamed("kube-system", "kube-proxy", corev1.PodRunning, "DaemonSet")
	done := podNamed("batch", "job-1", corev1.PodSucceeded, "Job")
	cases := []struct {
		name, batch, node, reason string
		pods                      []corev1.Pod
		listErr                   error
		allow                     bool
		cutovers                  int
	}{
		{name: "busy, no override: skipped before any window", pods: []corev1.Pod{web, ds}, batch: "skipped", node: "skipped", reason: "app/web-1"},
		{name: "DaemonSet and finished pods are not workloads", pods: []corev1.Pod{ds, done}, batch: "succeeded", node: "done", cutovers: 1},
		{name: "no pods: cutover runs", batch: "succeeded", node: "done", cutovers: 1},
		{name: "busy but --allow-workloads: not blocked", pods: []corev1.Pod{web}, allow: true, batch: "succeeded", node: "done", cutovers: 1},
		{name: "listing fails: fail closed, nothing dispatched", listErr: errors.New("apiserver unreachable (test)"), batch: "failed", node: "failed", reason: "fail closed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			agent := newRecordingAgent()
			f.connectAgent(t, ctx, agent)
			agent.facts = nodeFactsSourceMember()
			stubGatePasses(f)
			stubTokenWriter(f)
			stubSourceCluster(f)
			f.srv.sourcePods = func(string) (podReader, error) { return fakePods{pods: tc.pods, err: tc.listErr}, nil }
			snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
				FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName},
				Actions: []wire.Action{wire.Action_CUTOVER, wire.Action_JOIN}, AllowWorkloads: tc.allow,
			})
			node := snap.GetNodes()[0]
			if got := agent.callCount(contract.ActionCutover); snap.GetState() != tc.batch || node.GetState() != tc.node ||
				got != tc.cutovers || !contains(node.GetReason(), tc.reason) {
				t.Fatalf("batch=%q node=%q cutover=%d reason=%q; want batch=%q node=%q cutover=%d reason containing %q",
					snap.GetState(), node.GetState(), got, node.GetReason(), tc.batch, tc.node, tc.cutovers, tc.reason)
			}
		})
	}
}
