package hub

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/contract"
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
