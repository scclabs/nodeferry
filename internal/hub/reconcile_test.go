package hub

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 断连对账与"验收不占窗口"这两条的判据测试。
//
// 它们都属于"平时看不出来、出事时决定下一步做什么"的那一类：对账错了，未知会永久停在
// 未知（人只能猜）；窗口该关不关，护栏就变成"多开几台也无所谓"。

func TestReconcileUnknownByReportedState(t *testing.T) {
	// hub 派发了动作但流断了 → unknown；agent 重连补报 succeeded → 必须被改过来。
	f := newFixture(t)
	// 走 batches.create：对账的第一步是"按 actionId 找到批次"，手工拼的 batch 不在注册表里。
	b, err := f.srv.batches.create(BatchSpec{ID: "b-rec", Concurrency: 1,
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}}})
	if err != nil {
		t.Fatalf("failed to create batch: %v", err)
	}
	actionID := contract.ActionID("b-rec", contract.Node{Name: testName, MachineID: testMachineID}, contract.ActionCutover)
	b.recordAction(f.srv.batches, TaskResult{
		BatchID: "b-rec", MachineID: testMachineID, Name: testName, Action: contract.ActionCutover,
		State: contract.StateUnknown, Reason: "action stream broke while awaiting receipt", Started: f.now, Finished: f.now,
	})

	// 节点补报：那个动作其实成功了。
	updated, mismatched, orphan := f.srv.batches.reconcile(testMachineID, []contract.ActionState{
		contract.NewActionState(actionID, contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
	})
	if updated != 1 || mismatched != 0 || orphan != 0 {
		t.Fatalf("reconcile result = updated %d / mismatched %d / orphan %d, expected 1/0/0", updated, mismatched, orphan)
	}
	b.mu.Lock()
	got := b.progress[0].actions[0].State
	nodeState := b.progress[0].state
	b.mu.Unlock()
	if got != contract.StateSucceeded {
		t.Fatalf("action state = %q, expected succeeded (the node is the authority on whether it acted)", got)
	}
	if nodeState != "done" {
		t.Fatalf("node state = %q, expected done", nodeState)
	}
}

func TestReconcileMismatchIsVisible(t *testing.T) {
	// 两侧都是终态但不同（重放、或归属理解不同）：以节点为准，但要能被当成线索看到。
	f := newFixture(t)
	b, err := f.srv.batches.create(BatchSpec{ID: "b-rec2", Concurrency: 1,
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}}})
	if err != nil {
		t.Fatalf("failed to create batch: %v", err)
	}
	actionID := contract.ActionID("b-rec2", contract.Node{Name: testName, MachineID: testMachineID}, contract.ActionJoin)
	b.recordAction(f.srv.batches, TaskResult{
		BatchID: "b-rec2", MachineID: testMachineID, Name: testName, Action: contract.ActionJoin,
		State: contract.StateSucceeded, Value: contract.JoinResult{}, Started: f.now, Finished: f.now,
	})
	updated, mismatched, _ := f.srv.batches.reconcile(testMachineID, []contract.ActionState{
		contract.NewActionState(actionID, contract.ActionJoin, f.now).Failed("kubeadm join error", f.now),
	})
	if updated != 0 || mismatched != 1 {
		t.Fatalf("reconcile result = updated %d / mismatched %d, expected 0/1", updated, mismatched)
	}
	b.mu.Lock()
	got := b.progress[0].actions[0]
	b.mu.Unlock()
	if got.State != contract.StateFailed || got.FailureReason() != "kubeadm join error" {
		t.Fatalf("on mismatch the node must be authoritative: %+v", got)
	}
}

func TestReconcileOrphansDoNotFail(t *testing.T) {
	// hub 重启过 / 批次已经不在内存里：补报对不上任何记录。它们只能是孤儿，不能报错
	//（报错会让 agent 每次重连都重报，而节点视图里那份进度其实是对的）。
	f := newFixture(t)
	states := []contract.ActionState{
		contract.NewActionState("b-unknown/e/"+string(contract.ActionFacts), contract.ActionFacts, f.now),
		contract.NewActionState("no-slash", contract.ActionFacts, f.now),
	}
	updated, mismatched, orphan := f.srv.batches.reconcile(testMachineID, states)
	if updated != 0 || mismatched != 0 || orphan != len(states) {
		t.Fatalf("all orphan reports should count as orphan: %d/%d/%d", updated, mismatched, orphan)
	}
}

func TestReportStateReconcilesOverTheWire(t *testing.T) {
	// 端到端（走 mTLS + 真 RPC）：hub 侧记下一条不是"成功"的动作记录，
	// agent 补报"其实成功了"，批次进度被改过来。
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	client := f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	stubTokenWriter(f)

	// 先让 cutover 失败，制造一条 hub 侧记录（真实世界里断连那一条会是 unknown）。
	agent.failOn[contract.ActionCutover] = context.DeadlineExceeded
	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_CUTOVER},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("preparation phase should fail, got %q", snap.GetState())
	}
	batchID := snap.GetBatchId()

	// agent 补报：那个动作其实成功了（它做完了，只是回执没送达）。
	actionID := contract.ActionID(batchID, contract.Node{Name: testName, MachineID: testMachineID}, contract.ActionCutover)
	payload, err := contract.EncodeStates([]contract.ActionState{
		contract.NewActionState(actionID, contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
	})
	if err != nil {
		t.Fatalf("failed to encode late report: %v", err)
	}
	if _, err := client.ReportState(ctx, &wire.ReportStateRequest{MachineId: testMachineID, States: payload}); err != nil {
		t.Fatalf("ReportState failed: %v", err)
	}

	b, _ := f.srv.batches.get(batchID)
	b.mu.Lock()
	got := b.progress[0].actions[0].State
	state := b.progress[0].state
	b.mu.Unlock()
	if got != contract.StateSucceeded {
		t.Fatalf("action state after late report = %q, expected succeeded", got)
	}
	if state != "done" {
		t.Fatalf("node state after late report = %q, expected done", state)
	}
}

func TestWindowClosesAtJoinNotAtVerify(t *testing.T) {
	// 窗口许可必须在 **join 成功**时归还，而不是等整条流水线跑完：否则"同时开着的
	// 窗口数"会被后面的只读验收拖长，护栏就松了（计划里"验收不阻塞窗口"的落点）。
	//
	// 判据：让 verify 卡住，此刻窗口许可必须已经归还。
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	stubRuntimeFetch(f)
	stubTokenWriter(f)

	verifyStarted := make(chan struct{})
	verifyRelease := make(chan struct{})
	var once sync.Once
	agent.hook = func(a contract.Action) {
		if a != contract.ActionVerify {
			return
		}
		once.Do(func() { close(verifyStarted) })
		<-verifyRelease
	}

	b, err := f.srv.batches.create(BatchSpec{
		ID: "b-win", FromCluster: "cluster-a", ToCluster: "cluster-b", Concurrency: 1,
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}},
		Actions: []contract.Action{contract.ActionFacts, contract.ActionPrep, contract.ActionCutover,
			contract.ActionJoin, contract.ActionVerify},
	})
	if err != nil {
		t.Fatalf("failed to create batch: %v", err)
	}
	var outcome nodeOutcome
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		outcome = f.srv.runNodePipeline(ctx, b, b.spec.Nodes[0], b.spec.Actions)
	}()

	select {
	case <-verifyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("verify did not start: the pipeline never reached acceptance")
	}
	if held := len(b.window.slots); held != 0 {
		t.Fatalf("after a successful join the window permit should be released, but %d are still held (acceptance would stretch the window)", held)
	}
	close(verifyRelease)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline did not finish")
	}
	if outcome != outcomeDone {
		t.Fatalf("this machine's outcome = %v, expected done", outcome)
	}
	if got := agent.callCount(contract.ActionVerify); got != 1 {
		t.Fatalf("verify should run once, got %d times", got)
	}
}

// TestReconcilePrunesSourceOrphanAfterCutover：断连后 agent 补报"cutover 其实成功了"，
// hub 必须补删源集群里这台机器的旧登记。否则搬回时 kubeadm join 会撞同名对象。
func TestReconcilePrunesSourceOrphanAfterCutover(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, clusterBMember) // 会话前提：机器已在 cluster-b（正常搬走之后的样子）
	b, err := f.srv.batches.create(BatchSpec{
		ID: "b-rec-prune", FromCluster: "cluster-a", ToCluster: "cluster-b", Concurrency: 1,
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}},
	})
	if err != nil {
		t.Fatalf("failed to create batch: %v", err)
	}
	pruner := &fakePruner{objs: map[string]*corev1.Node{
		testName: pruneNodeObj(testName, testMachineID, true),
	}}
	f.srv.nodePruner = func(string) (nodePruneClient, error) { return pruner, nil }

	actionID := contract.ActionID("b-rec-prune", contract.Node{Name: testName, MachineID: testMachineID}, contract.ActionCutover)
	b.recordAction(f.srv.batches, TaskResult{
		BatchID: "b-rec-prune", MachineID: testMachineID, Name: testName, Action: contract.ActionCutover,
		State: contract.StateUnknown, Reason: "action stream broke while awaiting receipt", Started: f.now, Finished: f.now,
	})
	states := []contract.ActionState{
		contract.NewActionState(actionID, contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
	}
	f.srv.batches.reconcile(testMachineID, states)
	f.srv.pruneOrphansAfterReconcile(context.Background(), testMachineID, states)
	if len(pruner.deleted) != 1 || pruner.deleted[0] != testName {
		t.Fatalf("source cluster orphan must be deleted after a late cutover success, deleted=%v", pruner.deleted)
	}
}

// 以下几条是对账的现状测试。契约明确规定的只有两条（contract-submit §3.3.2）：补报覆盖 unknown；
// 两侧都是终态且不同则以节点为准并 Warn。凡契约没写的分支，只锁现状（注释写"锁定现状，契约未规定"）。

// reconcileBatch 走 batches.create 建单节点批次，再把 hub 侧记录按 recordAction 落下。
func reconcileBatch(t *testing.T, f *fixture, id string, recs ...TaskResult) *batch {
	t.Helper()
	b, err := f.srv.batches.create(BatchSpec{ID: id, Concurrency: 1,
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}}})
	if err != nil {
		t.Fatalf("failed to create batch: %v", err)
	}
	for _, r := range recs {
		r.BatchID, r.MachineID, r.Name, r.Started, r.Finished = id, testMachineID, testName, f.now, f.now
		b.recordAction(f.srv.batches, r)
		// 前置条件：记下的状态必须就是想要的（成功结果编码失败会被记成 unknown，那是夹具错了）。
		if _, _, acts := reconcileView(b); actionStateOf(acts, reconcileActionID(id, r.Action)) != r.State {
			t.Fatalf("fixture: hub did not record %s as %q", r.Action, r.State)
		}
	}
	return b
}

func reconcileActionID(batchID string, a contract.Action) string {
	return contract.ActionID(batchID, contract.Node{Name: testName, MachineID: testMachineID}, a)
}

// reconcileView 在锁内拷出这台节点的进度：节点状态、节点原因、动作记录。
func reconcileView(b *batch) (string, string, []contract.ActionState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.progress[0]
	return p.state, p.reason, append([]contract.ActionState(nil), p.actions...)
}

// actionStateOf 按 actionId 取动作记录的状态；没有这条记录返回 ""。
func actionStateOf(acts []contract.ActionState, actionID string) contract.State {
	for _, a := range acts {
		if a.ActionID == actionID {
			return a.State
		}
	}
	return ""
}

// reconcileCounts 断言一次对账的计数。
func reconcileCounts(t *testing.T, bs *batches, report []contract.ActionState, wantUpdated, wantMismatched, wantOrphan int) {
	t.Helper()
	u, m, o := bs.reconcile(testMachineID, report)
	if u != wantUpdated || m != wantMismatched || o != wantOrphan {
		t.Fatalf("reconcile result = updated %d / mismatched %d / orphan %d, expected %d/%d/%d",
			u, m, o, wantUpdated, wantMismatched, wantOrphan)
	}
}

// T2a：终态被非终态覆盖。锁定现状，契约未规定：当前实现照覆盖，并计为 mismatch（Warn）。
func TestReconcileTerminalOverwrittenByNonTerminal(t *testing.T) {
	cases := []struct {
		name     string
		hub      TaskResult
		report   func(id string, now time.Time) contract.ActionState
		wantSt   contract.State
		wantNode string
	}{
		{
			name: "succeeded 被补报 running",
			hub:  TaskResult{Action: contract.ActionJoin, State: contract.StateSucceeded, Value: contract.JoinResult{}},
			report: func(id string, now time.Time) contract.ActionState {
				return contract.NewActionState(id, contract.ActionJoin, now).Running(now)
			},
			wantSt: contract.StateRunning, wantNode: "running",
		},
		{
			name: "failed 被补报 unknown（isFinalState 把 unknown 算终态）",
			hub:  TaskResult{Action: contract.ActionJoin, State: contract.StateFailed, Reason: "kubeadm join error"},
			report: func(id string, now time.Time) contract.ActionState {
				return contract.NewActionState(id, contract.ActionJoin, now).Unknown("agent lost track", now)
			},
			wantSt: contract.StateUnknown, wantNode: "unknown",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			b := reconcileBatch(t, f, "b-t2a", c.hub)
			id := reconcileActionID("b-t2a", contract.ActionJoin)
			reconcileCounts(t, f.srv.batches, []contract.ActionState{c.report(id, f.now)}, 0, 1, 0)
			nodeState, _, acts := reconcileView(b)
			if got := actionStateOf(acts, id); got != c.wantSt {
				t.Fatalf("action state = %q, expected %q (current behavior: the report overwrites a terminal record)", got, c.wantSt)
			}
			if nodeState != c.wantNode {
				t.Fatalf("node state = %q, expected %q", nodeState, c.wantNode)
			}
		})
	}
}

// T2b：同一节点多个动作，节点状态只由"被补报的那个动作"决定；其余动作记录不被改动。
// 锁定现状，契约未规定节点状态如何汇总多个动作。
func TestReconcileNodeStateFollowsOnlyReportedAction(t *testing.T) {
	t.Run("cutover 失败不改动已成功的 join", func(t *testing.T) {
		f := newFixture(t)
		b := reconcileBatch(t, f, "b-t2b",
			TaskResult{Action: contract.ActionJoin, State: contract.StateSucceeded, Value: contract.JoinResult{}},
			TaskResult{Action: contract.ActionCutover, State: contract.StateUnknown, Reason: "stream broke"})
		reconcileCounts(t, f.srv.batches, []contract.ActionState{
			contract.NewActionState(reconcileActionID("b-t2b", contract.ActionCutover), contract.ActionCutover, f.now).Failed("cutover broke", f.now),
		}, 1, 0, 0)
		nodeState, nodeReason, acts := reconcileView(b)
		if actionStateOf(acts, reconcileActionID("b-t2b", contract.ActionJoin)) != contract.StateSucceeded {
			t.Fatal("a cutover report must not touch the join record")
		}
		if actionStateOf(acts, reconcileActionID("b-t2b", contract.ActionCutover)) != contract.StateFailed {
			t.Fatal("cutover record should be failed after the report")
		}
		if nodeState != "failed" || nodeReason != "cutover broke" {
			t.Fatalf("node = %q/%q, expected failed/cutover broke", nodeState, nodeReason)
		}
	})
	t.Run("cutover 成功把节点标 done，未决的 join 仍是 unknown", func(t *testing.T) {
		f := newFixture(t)
		b := reconcileBatch(t, f, "b-t2b",
			TaskResult{Action: contract.ActionCutover, State: contract.StateUnknown, Reason: "stream broke"},
			TaskResult{Action: contract.ActionJoin, State: contract.StateUnknown, Reason: "stream broke"})
		reconcileCounts(t, f.srv.batches, []contract.ActionState{
			contract.NewActionState(reconcileActionID("b-t2b", contract.ActionCutover), contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
		}, 1, 0, 0)
		nodeState, _, acts := reconcileView(b)
		if actionStateOf(acts, reconcileActionID("b-t2b", contract.ActionJoin)) != contract.StateUnknown {
			t.Fatal("a cutover report must not touch the unknown join record")
		}
		// 锁定现状：节点状态取被补报的 cutover，即使 join 仍未决。
		if nodeState != "done" {
			t.Fatalf("node state = %q, expected done (current behavior: node state follows the last reconciled action)", nodeState)
		}
	})
}

// T2c：同一条补报发两次。状态幂等：第二次不改记录、不再 mismatch / Warn。
// 锁定现状，契约未规定计数语义：完全一致的补报仍计为 updated（reconcileAction 的"一致"分支）。
func TestReconcileDuplicateReportIsIdempotent(t *testing.T) {
	t.Run("unknown 补报 succeeded 两次", func(t *testing.T) {
		f := newFixture(t)
		b := reconcileBatch(t, f, "b-t2c", TaskResult{Action: contract.ActionCutover, State: contract.StateUnknown, Reason: "stream broke"})
		report := []contract.ActionState{contract.NewActionState(reconcileActionID("b-t2c", contract.ActionCutover), contract.ActionCutover, f.now).Succeeded([]byte{}, f.now)}
		reconcileCounts(t, f.srv.batches, report, 1, 0, 0)
		reconcileCounts(t, f.srv.batches, report, 1, 0, 0)
		nodeState, _, acts := reconcileView(b)
		if got := actionStateOf(acts, reconcileActionID("b-t2c", contract.ActionCutover)); got != contract.StateSucceeded || nodeState != "done" {
			t.Fatalf("after duplicate report: action %q node %q, expected succeeded/done", got, nodeState)
		}
	})
	t.Run("终态不一致的补报发两次：只有第一次 mismatch（Warn 不重复）", func(t *testing.T) {
		f := newFixture(t)
		b := reconcileBatch(t, f, "b-t2c-m", TaskResult{Action: contract.ActionJoin, State: contract.StateSucceeded, Value: contract.JoinResult{}})
		report := []contract.ActionState{contract.NewActionState(reconcileActionID("b-t2c-m", contract.ActionJoin), contract.ActionJoin, f.now).Failed("kubeadm join error", f.now)}
		reconcileCounts(t, f.srv.batches, report, 0, 1, 0)
		reconcileCounts(t, f.srv.batches, report, 1, 0, 0)
		_, nodeReason, acts := reconcileView(b)
		if got := actionStateOf(acts, reconcileActionID("b-t2c-m", contract.ActionJoin)); got != contract.StateFailed || nodeReason != "kubeadm join error" {
			t.Fatalf("after duplicate report: action %q reason %q, expected failed/kubeadm join error", got, nodeReason)
		}
	})
}

// T3a：补报到达时节点已在做新动作。补报只覆盖它自己对应的记录；hub 没有记录的新动作计入孤儿，
// 不凭空生成记录。锁定现状，契约未规定：别的动作仍在进行时节点状态被置为 done（待人确认）。
func TestReconcileReportInterleavedWithNewAction(t *testing.T) {
	f := newFixture(t)
	b := reconcileBatch(t, f, "b-t3a", TaskResult{Action: contract.ActionCutover, State: contract.StateUnknown, Reason: "stream broke"})
	reconcileCounts(t, f.srv.batches, []contract.ActionState{
		contract.NewActionState(reconcileActionID("b-t3a", contract.ActionCutover), contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
		contract.NewActionState(reconcileActionID("b-t3a", contract.ActionJoin), contract.ActionJoin, f.now).Running(f.now),
	}, 1, 0, 1)
	nodeState, _, acts := reconcileView(b)
	if actionStateOf(acts, reconcileActionID("b-t3a", contract.ActionCutover)) != contract.StateSucceeded {
		t.Fatal("cutover record should be succeeded after the report")
	}
	if got := actionStateOf(acts, reconcileActionID("b-t3a", contract.ActionJoin)); got != "" {
		t.Fatalf("an in-flight action without a hub record must not get one from a report, got %q", got)
	}
	if nodeState != "done" {
		t.Fatalf("node state = %q, expected done (current behavior)", nodeState)
	}
}

// T3b：hub 重启后批次不在内存（注册表是新的）。补报只计孤儿，不改旧批次，不触发源 Node 补删，不 panic。
func TestReconcileAfterHubRestartOnlyOrphans(t *testing.T) {
	f := newFixture(t)
	old := reconcileBatch(t, f, "b-t3b", TaskResult{Action: contract.ActionCutover, State: contract.StateUnknown, Reason: "stream broke"})
	f.srv.batches = newBatches(func() time.Time { return f.now }) // 重启：批次清单只在内存
	pruner := &fakePruner{objs: map[string]*corev1.Node{testName: pruneNodeObj(testName, testMachineID, true)}}
	f.srv.nodePruner = func(string) (nodePruneClient, error) { return pruner, nil }
	states := []contract.ActionState{
		contract.NewActionState(reconcileActionID("b-t3b", contract.ActionCutover), contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
	}
	reconcileCounts(t, f.srv.batches, states, 0, 0, 1)
	f.srv.pruneOrphansAfterReconcile(context.Background(), testMachineID, states)
	if len(pruner.deleted) != 0 {
		t.Fatalf("after a hub restart a report must not prune the source Node, deleted=%v", pruner.deleted)
	}
	_, _, acts := reconcileView(old)
	if got := actionStateOf(acts, reconcileActionID("b-t3b", contract.ActionCutover)); got != contract.StateUnknown {
		t.Fatalf("the detached old batch must not be touched, got %q", got)
	}
}

// ---- 补删前核对机器当前归属 ----
//
// 核心回归：A→B 搬完后机器又搬回 A，之后重连补报旧的 A→B cutover 成功。源集群 A 上这台机器的
// Node 是现役的，补删必须跳过（Node、CiliumNode、CSR 一样不许碰）。

// moveCutoverFixture 建一个 cluster-a → cluster-b 的单节点批次，hub 侧 cutover 记为 unknown
// （断连时的典型记录），并造出源集群 A 上这台机器的三样墓碑：Node、CiliumNode、CSR。
func moveCutoverFixture(t *testing.T, f *fixture, id string) *fakePruner {
	t.Helper()
	b, err := f.srv.batches.create(BatchSpec{
		ID: id, FromCluster: "cluster-a", ToCluster: "cluster-b", Concurrency: 1,
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}},
	})
	if err != nil {
		t.Fatalf("failed to create batch: %v", err)
	}
	b.recordAction(f.srv.batches, TaskResult{
		BatchID: id, MachineID: testMachineID, Name: testName, Action: contract.ActionCutover,
		State: contract.StateUnknown, Reason: "action stream broke while awaiting receipt", Started: f.now, Finished: f.now,
	})
	pruner := &fakePruner{
		objs:   map[string]*corev1.Node{testName: pruneNodeObj(testName, testMachineID, true)},
		cilium: map[string]bool{testName: true},
		csrs: []certv1.CertificateSigningRequest{{
			ObjectMeta: metav1.ObjectMeta{Name: "csr-" + testName},
			Spec:       certv1.CertificateSigningRequestSpec{Username: "system:node:" + testName},
		}},
	}
	f.srv.nodePruner = func(string) (nodePruneClient, error) { return pruner, nil }
	return pruner
}

// reportLateCutover 走与 ReportState 相同的两步：对账，再补删。补报内容是"cutover 其实成功了"。
func reportLateCutover(f *fixture, batchID string) {
	states := []contract.ActionState{
		contract.NewActionState(reconcileActionID(batchID, contract.ActionCutover), contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
	}
	f.srv.batches.reconcile(testMachineID, states)
	f.srv.pruneOrphansAfterReconcile(context.Background(), testMachineID, states)
}

// assertSourceKept 断言源集群那三样一样都没被删。
func assertSourceKept(t *testing.T, p *fakePruner) {
	t.Helper()
	if len(p.deleted) != 0 || len(p.deletedCilium) != 0 || len(p.deletedCSRs) != 0 {
		t.Fatalf("source registration must be kept: Node=%v CiliumNode=%v CSR=%v", p.deleted, p.deletedCilium, p.deletedCSRs)
	}
}

// assertSourceDeleted 断言源集群那三样都被删了（正路径）。
func assertSourceDeleted(t *testing.T, p *fakePruner) {
	t.Helper()
	if len(p.deleted) != 1 || p.deleted[0] != testName || len(p.deletedCilium) != 1 || len(p.deletedCSRs) != 1 {
		t.Fatalf("source registration must be deleted: Node=%v CiliumNode=%v CSR=%v", p.deleted, p.deletedCilium, p.deletedCSRs)
	}
}

// TestReconcileSkipsPruneAfterCrossBackMove：机器已搬回 A（现身份是 A 的完整成员），补报旧的 A→B cutover。
func TestReconcileSkipsPruneAfterCrossBackMove(t *testing.T) {
	f := newFixture(t)
	pruner := moveCutoverFixture(t, f, "b-cross")
	f.onlineWithIdentity(t, nil) // 默认成员 = cluster-a 的完整成员
	reportLateCutover(f, "b-cross")
	assertSourceKept(t, pruner)
}

// TestReconcilePrunesWhenMachineIsInTarget：机器现在在 B，A 上的墓碑照删（F-4 正路径）。
func TestReconcilePrunesWhenMachineIsInTarget(t *testing.T) {
	f := newFixture(t)
	pruner := moveCutoverFixture(t, f, "b-target")
	f.onlineWithIdentity(t, clusterBMember)
	reportLateCutover(f, "b-target")
	assertSourceDeleted(t, pruner)
}

// TestReconcileGuardTable：归属判据的边界。"删"只在机器明确不在源集群时发生；拿不准一律不删。
func TestReconcileGuardTable(t *testing.T) {
	cases := []struct {
		name       string
		noSession  bool
		member     func(*nodefacts.Identity) // nil = cluster-a 的完整成员
		wantPruned bool
	}{
		{name: "unassigned：全新机器或搬离后已清身份", member: func(id *nodefacts.Identity) {
			*id = nodefacts.Identity{CollectedAt: id.CollectedAt}
		}, wantPruned: true},
		{name: "migrating 且无归属：窗口内、身份已抹、join 未装", member: func(id *nodefacts.Identity) {
			*id = nodefacts.Identity{CollectedAt: id.CollectedAt, JoinSpecPresent: true}
		}, wantPruned: true},
		{name: "assigned 在 cluster-b（正路径）", member: clusterBMember, wantPruned: true},
		{name: "incomplete 在第三个集群 C", member: func(id *nodefacts.Identity) {
			id.CAFingerprint = strings.Repeat("c", 64)
			id.ClientCertCN = ""
		}, wantPruned: true},
		{name: "assigned 在 cluster-a：机器就在源集群（现役）", member: nil},
		{name: "incomplete 在 cluster-a：join 半途，CA 仍是源集群", member: func(id *nodefacts.Identity) {
			id.ClientCertCN = ""
		}},
		{name: "migrating 在 cluster-a：身份仍在源、代理已指向 B", member: func(id *nodefacts.Identity) {
			id.ProxyUpstreams = []string{"192.0.2.2"}
		}},
		{name: "unknown：没有身份摘要（Cluster 为空，不能靠 Cluster≠源 放行）", member: func(id *nodefacts.Identity) {
			*id = nodefacts.Identity{}
		}},
		{name: "unconfirmed：完整身份但 CA 不在注册表（Cluster 为空）", member: func(id *nodefacts.Identity) {
			id.CAFingerprint = strings.Repeat("d", 64)
		}},
		{name: "没有在线会话", noSession: true},
		{name: "migrating 且归属在 cluster-b：本地窗口凭据未收尾，归属已是 B", member: func(id *nodefacts.Identity) {
			clusterBMember(id)
			id.JoinSpecPresent = true
		}, wantPruned: true},
		{name: "migrating 且归属在 cluster-c：本地窗口凭据未收尾，归属已是 C", member: func(id *nodefacts.Identity) {
			id.CAFingerprint = strings.Repeat("c", 64)
			id.JoinSpecPresent = true
		}, wantPruned: true},
		{name: "assigned 在第三个集群 C（完整成员，代理指向 C）", member: func(id *nodefacts.Identity) {
			id.CAFingerprint = strings.Repeat("c", 64)
			id.ProxyUpstreams = []string{"192.0.2.3"}
		}, wantPruned: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			reg, err := registry.New([]registry.Cluster{
				{Name: "cluster-a", ControlPlanes: []string{"192.0.2.1"}, CAFingerprint: strings.Repeat("a", 64)},
				{Name: "cluster-b", ControlPlanes: []string{"192.0.2.2"}, CAFingerprint: strings.Repeat("b", 64)},
				{Name: "cluster-c", ControlPlanes: []string{"192.0.2.3"}, CAFingerprint: strings.Repeat("c", 64)},
			})
			if err != nil {
				t.Fatalf("failed to build registry: %v", err)
			}
			f.srv.reg = reg
			pruner := moveCutoverFixture(t, f, "b-guard")
			if !c.noSession {
				f.onlineWithIdentity(t, c.member)
			}
			reportLateCutover(f, "b-guard")
			if c.wantPruned {
				assertSourceDeleted(t, pruner)
			} else {
				assertSourceKept(t, pruner)
			}
		})
	}
}

// TestReconcileRepeatedCutoverReportIsSafe：同一条补报发两次。第一次删完，第二次 Node 已不在，
// nodeprune 直接返回：不再 Delete，不报错。
func TestReconcileRepeatedCutoverReportIsSafe(t *testing.T) {
	f := newFixture(t)
	pruner := moveCutoverFixture(t, f, "b-repeat")
	f.onlineWithIdentity(t, clusterBMember)
	reportLateCutover(f, "b-repeat")
	reportLateCutover(f, "b-repeat")
	assertSourceDeleted(t, pruner)
}
