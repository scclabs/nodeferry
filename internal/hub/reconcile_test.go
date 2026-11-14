package hub

import (
	"context"
	"sync"
	"testing"
	"time"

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
		t.Fatalf("建批次失败: %v", err)
	}
	actionID := contract.ActionID("b-rec", contract.Node{Name: testName, MachineID: testMachineID}, contract.ActionCutover)
	b.recordAction(f.srv.batches, TaskResult{
		BatchID: "b-rec", MachineID: testMachineID, Name: testName, Action: contract.ActionCutover,
		State: contract.StateUnknown, Reason: "等待回执时动作流中断", Started: f.now, Finished: f.now,
	})

	// 节点补报：那个动作其实成功了。
	updated, mismatched, orphan := f.srv.batches.reconcile(testMachineID, []contract.ActionState{
		contract.NewActionState(actionID, contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
	})
	if updated != 1 || mismatched != 0 || orphan != 0 {
		t.Fatalf("对账结果 = updated %d / mismatched %d / orphan %d，期望 1/0/0", updated, mismatched, orphan)
	}
	b.mu.Lock()
	got := b.progress[0].actions[0].State
	nodeState := b.progress[0].state
	b.mu.Unlock()
	if got != contract.StateSucceeded {
		t.Fatalf("动作状态 = %q，期望 succeeded（节点是「它自己动没动手」的权威）", got)
	}
	if nodeState != "done" {
		t.Fatalf("节点状态 = %q，期望 done", nodeState)
	}
}

func TestReconcileMismatchIsVisible(t *testing.T) {
	// 两侧都是终态但不同（重放、或归属理解不同）：以节点为准，但要能被当成线索看到。
	f := newFixture(t)
	b, err := f.srv.batches.create(BatchSpec{ID: "b-rec2", Concurrency: 1,
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName}}})
	if err != nil {
		t.Fatalf("建批次失败: %v", err)
	}
	actionID := contract.ActionID("b-rec2", contract.Node{Name: testName, MachineID: testMachineID}, contract.ActionJoin)
	b.recordAction(f.srv.batches, TaskResult{
		BatchID: "b-rec2", MachineID: testMachineID, Name: testName, Action: contract.ActionJoin,
		State: contract.StateSucceeded, Value: contract.JoinResult{}, Started: f.now, Finished: f.now,
	})
	updated, mismatched, _ := f.srv.batches.reconcile(testMachineID, []contract.ActionState{
		contract.NewActionState(actionID, contract.ActionJoin, f.now).Failed("kubeadm join 报错", f.now),
	})
	if updated != 0 || mismatched != 1 {
		t.Fatalf("对账结果 = updated %d / mismatched %d，期望 0/1", updated, mismatched)
	}
	b.mu.Lock()
	got := b.progress[0].actions[0]
	b.mu.Unlock()
	if got.State != contract.StateFailed || got.FailureReason() != "kubeadm join 报错" {
		t.Fatalf("不一致时应当以节点为准: %+v", got)
	}
}

func TestReconcileOrphansDoNotFail(t *testing.T) {
	// hub 重启过 / 批次已经不在内存里：补报对不上任何记录。它们只能是孤儿，不能报错
	//（报错会让 agent 每次重连都重报，而节点视图里那份进度其实是对的）。
	f := newFixture(t)
	states := []contract.ActionState{
		contract.NewActionState("b-unknown/e/"+string(contract.ActionFacts), contract.ActionFacts, f.now),
		contract.NewActionState("没有斜杠", contract.ActionFacts, f.now),
	}
	updated, mismatched, orphan := f.srv.batches.reconcile(testMachineID, states)
	if updated != 0 || mismatched != 0 || orphan != len(states) {
		t.Fatalf("孤儿补报应当全部计入 orphan: %d/%d/%d", updated, mismatched, orphan)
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
		t.Fatalf("准备阶段应当失败，实际 %q", snap.GetState())
	}
	batchID := snap.GetBatchId()

	// agent 补报：那个动作其实成功了（它做完了，只是回执没送达）。
	actionID := contract.ActionID(batchID, contract.Node{Name: testName, MachineID: testMachineID}, contract.ActionCutover)
	payload, err := contract.EncodeStates([]contract.ActionState{
		contract.NewActionState(actionID, contract.ActionCutover, f.now).Succeeded([]byte{}, f.now),
	})
	if err != nil {
		t.Fatalf("编码补报失败: %v", err)
	}
	if _, err := client.ReportState(ctx, &wire.ReportStateRequest{MachineId: testMachineID, States: payload}); err != nil {
		t.Fatalf("ReportState 失败: %v", err)
	}

	b, _ := f.srv.batches.get(batchID)
	b.mu.Lock()
	got := b.progress[0].actions[0].State
	state := b.progress[0].state
	b.mu.Unlock()
	if got != contract.StateSucceeded {
		t.Fatalf("补报后动作状态 = %q，期望 succeeded", got)
	}
	if state != "done" {
		t.Fatalf("补报后节点状态 = %q，期望 done", state)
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
		t.Fatalf("建批次失败: %v", err)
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
		t.Fatal("verify 没有开始：流水线没走到验收")
	}
	if held := len(b.window.slots); held != 0 {
		t.Fatalf("join 成功后窗口许可应当已经归还，实际还占着 %d 个（验收会把窗口拖长）", held)
	}
	close(verifyRelease)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("流水线没有结束")
	}
	if outcome != outcomeDone {
		t.Fatalf("这台机器的结局 = %v，期望 done", outcome)
	}
	if got := agent.callCount(contract.ActionVerify); got != 1 {
		t.Fatalf("verify 应当跑 1 次，实际 %d 次", got)
	}
}
