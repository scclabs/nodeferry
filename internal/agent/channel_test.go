package agent

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件测的是「hub 推来的动作帧，agent 怎么办」——契约 §3.3/§3.4/§3.5 的落地。
//
// 与 internal/contract/channel_contract_test.go 的分工：那里测的是搬运层（帧怎么进出、
// 外壳不合法怎么办），这里测 agent 侧的**动作分发**（谁执行、结果与错误怎么回、断流之后怎么办）。

// TestActionDispatchAndReceipt 验证一次正常动作的完整往返：
// hub 推帧 → agent 解参数执行 → 回执里带结果 → 本地账本记为 succeeded。
//
// 参数与结果都走**真实的 contract 编解码**（不是手搓字节），因此这条用例同时钉住了
// "Dispatcher 交给动作实现的是解码后的领域结构"这件事。
func TestActionDispatchAndReceipt(t *testing.T) {
	const actionID = "reset-node-a"
	wantArgs := contract.ResetArgs{Targets: []string{"/etc/nodeferry", "/var/lib/nodeferry"}}
	wantResult := contract.ResetResult{
		Removed:   []string{"/etc/nodeferry"},
		Remaining: []string{"/var/lib/nodeferry"},
	}

	var gotArgs atomic.Value
	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionReset: func(_ context.Context, args any) (any, error) {
			gotArgs.Store(args)
			return wantResult, nil
		},
	})
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	ag, cancel, done := startAgent(t, env.defaults())
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	env.hub.sendActionFrame(t, actionID, contract.ActionReset, wantArgs)
	receipt := env.hub.waitReceipt(t, actionID)

	if receipt.GetError() != "" {
		t.Fatalf("a normal action should not return an error: %s", receipt.GetError())
	}
	got, err := contract.DecodeResult(contract.ActionReset, receipt.GetPayload())
	if err != nil {
		t.Fatalf("failed to decode the result in the receipt: %v", err)
	}
	if diff := diffReset(got.(contract.ResetResult), wantResult); diff != "" {
		t.Fatalf("receipt result differs from what the action returned: %s", diff)
	}

	// 动作实现拿到的必须是解码后的参数，且与 hub 发来的一致。
	args, _ := gotArgs.Load().(contract.ResetArgs)
	if diff := diffResetArgs(args, wantArgs); diff != "" {
		t.Fatalf("action implementation received wrong arguments: %s", diff)
	}

	// 账本：succeeded，且结果就是回执里那份。
	stated, found, err := ag.Journal().Lookup(context.Background(), actionID)
	if err != nil || !found {
		t.Fatalf("journal should contain %s (found=%v err=%v)", actionID, found, err)
	}
	if stated.State != contract.StateSucceeded {
		t.Fatalf("journal state should be succeeded, got %s", stated.State)
	}
	if string(stated.Result) != string(receipt.GetPayload()) {
		t.Fatal("result recorded in the journal differs from the receipt: what is reported to the hub must be the actual local record")
	}
}

// TestActionErrorKeepsStream 验证"动作失败只体现在回执的 error 里，不能断流"（契约 §3.4）。
//
// 断言分两半：失败动作的回执带 error；同一条流上的下一个动作照常成功。
// 只断言前半句是不够的——把流断掉同样能满足"带 error"，但那会让后面所有动作失败。
func TestActionErrorKeepsStream(t *testing.T) {
	const (
		badID  = "reset-will-fail"
		goodID = "reset-after-failure"
	)
	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionReset: func(_ context.Context, args any) (any, error) {
			a := args.(contract.ResetArgs)
			if len(a.Targets) > 0 && a.Targets[0] == "/boom" {
				return nil, errString("target directory does not exist")
			}
			return contract.ResetResult{Removed: a.Targets}, nil
		},
	})
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	_, cancel, done := startAgent(t, env.defaults())
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	env.hub.sendActionFrame(t, badID, contract.ActionReset, contract.ResetArgs{Targets: []string{"/boom"}})
	bad := env.hub.waitReceipt(t, badID)
	if !strings.Contains(bad.GetError(), "target directory does not exist") {
		t.Fatalf("failed action receipt should carry the reason, got %q", bad.GetError())
	}
	if bad.GetPayload() != nil {
		t.Fatal("failed receipt should not carry a result: only one of result or error may be set")
	}

	// 同一条流上的下一个动作必须照常执行——这就是"不断流"的可观测含义。
	env.hub.sendActionFrame(t, goodID, contract.ActionReset, contract.ResetArgs{Targets: []string{"/data"}})
	good := env.hub.waitReceipt(t, goodID)
	if good.GetError() != "" {
		t.Fatalf("failure of the previous action should not affect the next one: %s", good.GetError())
	}
	// 用 Hello 次数证明"没有重建会话"：流被断掉会走重连，重连必然重新 Hello。
	// （不用 ReportState 计数：本地没有未完成动作时 agent 根本不发这次 RPC，见
	// TestReportStateSkippedWhenNothingPending。）
	if helos, _, _, _, _ := env.hub.counters(); helos != 1 {
		t.Fatalf("the whole run should have exactly 1 Hello, got %d; more than one means the stream was dropped and reconnected", helos)
	}
}

// TestReportStateSkippedWhenNothingPending 验证"本地没有未完成动作时不发 ReportState"。
//
// 这是刻意选择：ReportState 的意义是"告诉 hub 我刚重连、我手上还有哪些没做完"，
// 空报文对 hub 没有任何信息量，却会让每次重连都多一次 RPC 与一条日志。
func TestReportStateSkippedWhenNothingPending(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	_, cancel, done := startAgent(t, env.defaults())
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	if _, _, _, _, reports := env.hub.counters(); reports != 0 {
		t.Fatalf("ReportState should not be sent when there are no pending local actions; sent %d times", reports)
	}
}

// TestUnimplementedActionIsExplicitError 验证"白名单内但本机没实现"的动作
// 回一句明确的错误，而不是断流、也不是静默跳过。
func TestUnimplementedActionIsExplicitError(t *testing.T) {
	const (
		missingID = "join-not-implemented"
		nextID    = "reset-implemented"
	)
	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionReset: func(_ context.Context, args any) (any, error) {
			return contract.ResetResult{Removed: args.(contract.ResetArgs).Targets}, nil
		},
	})
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	_, cancel, done := startAgent(t, env.defaults())
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	env.hub.sendActionFrame(t, missingID, contract.ActionJoin, contract.JoinArgs{})
	missing := env.hub.waitReceipt(t, missingID)
	if !strings.Contains(missing.GetError(), "does not implement action join") {
		t.Fatalf("an unimplemented action should return a clear error (containing the action name), got %q", missing.GetError())
	}

	// 关键：流还在。未实现不等于断流。
	env.hub.sendActionFrame(t, nextID, contract.ActionReset, contract.ResetArgs{Targets: []string{"/etc/nodeferry"}})
	next := env.hub.waitReceipt(t, nextID)
	if next.GetError() != "" {
		t.Fatalf("an unimplemented action should not affect later actions: %s", next.GetError())
	}
}

// TestActionReplayIsIdempotent 验证契约 §3.3 的幂等：同一个 actionId 重复下发只回上次结果，不重复执行。
//
// 为什么这条在节点侧是硬要求：hub 在"回执没收到"时唯一能做的就是重发。如果 agent 每次都重做，
// 一次网络抖动就会让 join 跑两遍。
func TestActionReplayIsIdempotent(t *testing.T) {
	const actionID = "reset-replayed"
	var runs atomic.Int32

	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionReset: func(_ context.Context, args any) (any, error) {
			runs.Add(1)
			return contract.ResetResult{Removed: args.(contract.ResetArgs).Targets}, nil
		},
	})
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	_, cancel, done := startAgent(t, env.defaults())
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	args := contract.ResetArgs{Targets: []string{"/etc/nodeferry"}}
	env.hub.sendActionFrame(t, actionID, contract.ActionReset, args)
	first := env.hub.waitReceipt(t, actionID)

	env.hub.sendActionFrame(t, actionID, contract.ActionReset, args)
	second := env.hub.waitReceipt(t, actionID)

	if got := runs.Load(); got != 1 {
		t.Fatalf("re-dispatching the same actionId should execute only once, executed %d times", got)
	}
	if string(first.GetPayload()) != string(second.GetPayload()) {
		t.Fatal("the receipt for a re-dispatch should be byte-identical to the first one (it replays the persisted result)")
	}
}

// TestReportStateCarriesPendingActions 验证重连后的 ReportState 上报的是"本地还没做完的动作"。
//
// 用一条 pending 记录预置账本：会话一建立就应当上报它；成功的 reset 是终态且不是 cutover，
// 不该出现在上报里（补报只带非终态与最近成功的 cutover，见 TestReportStateCarriesLatestSucceededCutover）。
func TestReportStateCarriesPendingActions(t *testing.T) {
	const pendingID = "join-half-done"

	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	opts := env.defaults()
	ag, err := New(opts)
	if err != nil {
		t.Fatalf("failed to construct agent: %v", err)
	}
	// 预置：一条还在跑的 join，一条已经成功的 reset。
	if err := ag.Journal().Record(context.Background(),
		contract.NewActionState(pendingID, contract.ActionJoin, time.Now()).Running(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := ag.Journal().Record(context.Background(),
		contract.NewActionState("reset-done", contract.ActionReset, time.Now()).Succeeded([]byte{}, time.Now())); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	states := env.hub.reportedStates()
	if len(states) != 1 {
		t.Fatalf("should report only the pending action, reported %d: %v", len(states), states)
	}
	if states[0].GetActionId() != pendingID || states[0].GetAction() != wireActionFor(t, contract.ActionJoin) {
		t.Fatalf("should report %s/join, got %s/%s", pendingID, states[0].GetActionId(), states[0].GetAction())
	}
	decoded, err := contract.DecodeStates(states)
	if err != nil {
		t.Fatalf("failed to decode the reported progress: %v", err)
	}
	if decoded[0].State != contract.StateRunning {
		t.Fatalf("reported state should be running (the actual local record), got %s", decoded[0].State)
	}
}

// TestStreamDropReconnectsAndReHandshakes 验证契约 §3.5：动作流断开后退避重连，
// 并且**重连后重新 Hello + 重新 ReportState**。
//
// 为什么要重 Hello：新连接是一条全新的会话，hub 侧对这条连接一无所知；
// 不重新报一次身份与进度，hub 会一直以为这台节点"还在旧连接上"。
func TestStreamDropReconnectsAndReHandshakes(t *testing.T) {
	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionReset: func(_ context.Context, args any) (any, error) {
			return contract.ResetResult{Removed: args.(contract.ResetArgs).Targets}, nil
		},
	})
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	opts := env.defaults()
	ag, err := New(opts)
	if err != nil {
		t.Fatalf("failed to construct agent: %v", err)
	}
	// 预置一条未完成动作：否则 agent 不会发 ReportState（空报文对 hub 没有信息量），
	// "重连后重新上报"这件事就无从观测。
	if err := ag.Journal().Record(context.Background(),
		contract.NewActionState("join-half-done", contract.ActionJoin, time.Now()).Running(time.Now())); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	env.hub.waitStream(t)

	// 先确认第一个会话已经完成它的 Hello + ReportState。
	if helos, _, _, _, reports := env.hub.counters(); helos != 1 || reports != 1 {
		t.Fatalf("the first session should be 1 Hello + 1 ReportState, got %d/%d", helos, reports)
	}

	env.hub.dropStream(t) // 掐断：模拟网络中断
	waitFor(t, 10*time.Second, "Hello and ReportState again after reconnect", func() bool {
		helos, _, _, _, reports := env.hub.counters()
		return helos >= 2 && reports >= 2
	})

	// 重连后动作照样能下发（说明新会话的动作流真的建立了）。
	env.hub.waitStream(t)
	env.hub.sendActionFrame(t, "reset-after-reconnect", contract.ActionReset, contract.ResetArgs{Targets: []string{"/etc/nodeferry"}})
	receipt := env.hub.waitReceipt(t, "reset-after-reconnect")
	if receipt.GetError() != "" {
		t.Fatalf("the action after reconnect should not fail: %s", receipt.GetError())
	}

	// 身份没有被重造：重连不重新入网（证书还在、还没到 70%）。
	if _, _, enrolls, renews, _ := env.hub.counters(); enrolls != 0 || renews != 0 {
		t.Fatalf("reconnecting with a valid certificate should not enroll or renew, got enroll=%d renew=%d", enrolls, renews)
	}
}

// TestIdentityRedeclaredOnlyAfterIdentityChangingActions 钉住"改了就重新声明"（R2）。
//
// 为什么这件事必须有用例：身份被动作改写之后，hub 手里那份归属就过期了，而 Hello 只在连接建立时
// 报一次——真机 2026-11-15 的表现是"刚搬走的机器在 status/nodes 里仍属于旧集群、冷却判据因此没有
// 输入"。这里盯住两件事：改身份的动作会声明（成败都声明），只读动作不会。
func TestIdentityRedeclaredOnlyAfterIdentityChangingActions(t *testing.T) {
	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionFacts: func(context.Context, any) (any, error) {
			return nodefacts.Facts{}, nil
		},
		contract.ActionReset: func(context.Context, any) (any, error) {
			// 刻意失败：cutover/reset 停在半路时身份同样已经变了，
			// 那正是最需要让 hub 知道现状的时候，所以失败也必须声明。
			return nil, errString("deliberate failure: cleanup half done")
		},
	})
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	opts := env.defaults()
	// 身份采集要先展开节点工作目录（窗口凭据判据就在里面）：给一个真实存在的目录，
	// 采集才会走完并真的声明一次。目录内容与本用例无关——测的是"有没有声明、带上采集时刻没有"。
	opts.ToolsDir = t.TempDir()

	_, cancel, done := startAgent(t, opts)
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	// 只读动作：不改任何东西，也就不该白白多采一遍身份、多发一次 RPC。
	env.hub.sendActionFrame(t, "facts-1", contract.ActionFacts, contract.FactsArgs{})
	if receipt := env.hub.waitReceipt(t, "facts-1"); receipt.GetError() != "" {
		t.Fatalf("facts should not fail: %s", receipt.GetError())
	}
	if n := env.hub.identityReportCount(); n != 0 {
		t.Fatalf("a read-only action should not trigger identity re-declaration, received %d times", n)
	}

	// 改身份的动作（这里让它失败）：回执之后必须有一次重新声明。
	env.hub.sendActionFrame(t, "reset-1", contract.ActionReset, contract.ResetArgs{Targets: []string{"/etc/nodeferry"}})
	if receipt := env.hub.waitReceipt(t, "reset-1"); receipt.GetError() == "" {
		t.Fatal("this action is supposed to fail, so the receipt should carry an error")
	}
	report := env.hub.waitIdentityReport(t)
	if report.GetMachineId() != testMachine {
		t.Fatalf("machine-id in the declaration = %q, expected %q", report.GetMachineId(), testMachine)
	}
	if report.GetIdentity().GetCollectedAtUnix() == 0 {
		// 采集时刻是 hub 侧"旧摘要不许盖新摘要"的唯一依据（见 sessions.updateIdentity）。
		t.Fatal("the declaration must carry the collection time: the hub relies on it for monotonic merging, and without it the data is garbage in, garbage out")
	}
}

// recordSucceeded 预置一条已经成功落地的动作记录（模拟断连前已经完成的动作）。
func recordSucceeded(t *testing.T, ag *Agent, id string, a contract.Action, result any, at time.Time) {
	t.Helper()
	payload, err := contract.EncodeResult(a, result)
	if err != nil {
		t.Fatalf("failed to encode result of %s: %v", id, err)
	}
	if err := ag.Journal().Record(context.Background(), contract.NewActionState(id, a, at).Succeeded(payload, at)); err != nil {
		t.Fatal(err)
	}
}

// TestReportStateCarriesLatestSucceededCutover 验证断连补报会带上最近成功的 cutover：
// hub 靠它识别断连期间已完成的搬迁，从而补删孤儿源 Node（F-4）。reset 这类其它终态不报。
func TestReportStateCarriesLatestSucceededCutover(t *testing.T) {
	const cutoverID = "cutover-done"
	wantCutover := contract.CutoverResult{OldIdentityRemoved: true, ProxyRepointed: true}

	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)
	ag, err := New(env.defaults())
	if err != nil {
		t.Fatalf("failed to construct agent: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	recordSucceeded(t, ag, cutoverID, contract.ActionCutover, wantCutover, now)
	recordSucceeded(t, ag, "reset-done", contract.ActionReset, contract.ResetResult{Removed: []string{"/etc/nodeferry"}}, now.Add(time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	states := env.hub.reportedStates()
	if len(states) != 1 {
		t.Fatalf("should report exactly the succeeded cutover (reset is terminal and not a cutover), reported %d", len(states))
	}
	if states[0].GetActionId() != cutoverID || states[0].GetAction() != wireActionFor(t, contract.ActionCutover) {
		t.Fatalf("should report %s/cutover, got %s/%s", cutoverID, states[0].GetActionId(), states[0].GetAction())
	}
	if states[0].GetState() != string(contract.StateSucceeded) {
		t.Fatalf("reported state should be succeeded, got %s", states[0].GetState())
	}
	decoded, err := contract.DecodeStates(states)
	if err != nil {
		t.Fatalf("failed to decode the reported progress: %v", err)
	}
	gotResult, err := contract.DecodeResult(contract.ActionCutover, decoded[0].Result)
	if err != nil {
		t.Fatalf("failed to decode the reported cutover result: %v", err)
	}
	if gotResult.(contract.CutoverResult) != wantCutover {
		t.Fatalf("reported cutover result = %+v, want %+v: must be the actual local record", gotResult, wantCutover)
	}
}

// TestReportStateSkippedWhenOnlyOtherTerminal 验证：只有成功的 reset 与失败的 cutover 时不发 ReportState。
// 失败的 cutover 不补报：hub 的验收可能否决 agent 侧的结论，补报会覆盖 hub 的判断。
func TestReportStateSkippedWhenOnlyOtherTerminal(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)
	ag, err := New(env.defaults())
	if err != nil {
		t.Fatalf("failed to construct agent: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	recordSucceeded(t, ag, "reset-done", contract.ActionReset, contract.ResetResult{}, now)
	if err := ag.Journal().Record(context.Background(),
		contract.NewActionState("cutover-failed", contract.ActionCutover, now).Failed("boom", now)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	if states := env.hub.reportedStates(); len(states) != 0 {
		t.Fatalf("nothing reportable (only a succeeded reset and a failed cutover), but reported %d", len(states))
	}
}

// TestReportStateBoundedByCutoverCap 验证补报的 cutover 有上限，且取的是更新时间最近的那几条。
// 上限只为有界：断连窗口内的搬迁数量远小于 ReportCutoverCap 之外的历史，取最近的已足够。
func TestReportStateBoundedByCutoverCap(t *testing.T) {
	const total = 40
	limit := contract.ReportCutoverCap
	if total <= limit {
		t.Fatalf("test precondition: total (%d) must exceed the cap (%d)", total, limit)
	}

	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)
	ag, err := New(env.defaults())
	if err != nil {
		t.Fatalf("failed to construct agent: %v", err)
	}
	base := time.Unix(1_700_000_000, 0)
	for i := 0; i < total; i++ {
		recordSucceeded(t, ag, fmt.Sprintf("cutover-%02d", i), contract.ActionCutover,
			contract.CutoverResult{OldIdentityRemoved: true}, base.Add(time.Duration(i)*time.Second))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	states := env.hub.reportedStates()
	if len(states) > limit {
		t.Fatalf("reported %d cutovers, must not exceed ReportCutoverCap=%d", len(states), limit)
	}
	if len(states) != limit {
		t.Fatalf("%d succeeded cutovers exist, should report the newest %d, reported %d", total, limit, len(states))
	}
	want := make(map[string]bool, limit)
	for i := total - limit; i < total; i++ {
		want[fmt.Sprintf("cutover-%02d", i)] = true
	}
	for _, s := range states {
		if !want[s.GetActionId()] {
			t.Fatalf("reported %s, which is not among the %d most recent cutovers", s.GetActionId(), limit)
		}
	}
}

// TestReportStateOnlyAfterHelloOnReconnect 验证补报的时机（契约 §3.5）：
// 每次（重）连恰好补报一次，且顺序是 Hello → ReportState → 动作流。
// 补报若被挪到 Hello 之前或动作流之后，hub 会在身份未知时收到进度，hub 的归属核对就失去依据。
func TestReportStateOnlyAfterHelloOnReconnect(t *testing.T) {
	env := newTestEnv(t, nil)
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)
	ag, err := New(env.defaults())
	if err != nil {
		t.Fatalf("failed to construct agent: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	recordSucceeded(t, ag, "cutover-done", contract.ActionCutover, contract.CutoverResult{ProxyRepointed: true}, now)
	if err := ag.Journal().Record(context.Background(),
		contract.NewActionState("join-half-done", contract.ActionJoin, now).Running(now)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()
	env.hub.waitStream(t)

	env.hub.dropStream(t) // 掉断动作流：触发重连
	waitFor(t, 10*time.Second, "second session to finish Hello and ReportState", func() bool {
		hellos, _, _, _, reports := env.hub.counters()
		return hellos >= 2 && reports >= 2
	})
	env.hub.waitStream(t)
	cancel()
	_ = waitRun(t, done)

	if _, _, _, _, reports := env.hub.counters(); reports != 2 {
		t.Fatalf("two sessions should produce exactly two ReportState calls, got %d", reports)
	}
	got := env.hub.sessionOrderLog()
	want := []string{"hello", "report", "stream", "hello", "report", "stream"}
	if len(got) < len(want) || !reflect.DeepEqual(got[:len(want)], want) {
		t.Fatalf("per-session order should be hello -> report -> stream, got %v", got)
	}
}

// disconnectTestPipe 包装真实 Pipe：捕获每次 ActionChannel 的 sessionCtx，
// 并按开关注入 Heartbeat 失败，从而在动作执行中途确定性地触发单次会话取消。
type disconnectTestPipe struct {
	Pipe
	failHeartbeats *atomic.Bool
	streamCtxCh    chan context.Context
}

func (p *disconnectTestPipe) Heartbeat(ctx context.Context, in *wire.HeartbeatRequest, opts ...grpc.CallOption) (*wire.HeartbeatResponse, error) {
	if p.failHeartbeats.Load() {
		return nil, status.Error(codes.Unavailable, "simulated network disconnect")
	}
	return p.Pipe.Heartbeat(ctx, in, opts...)
}

func (p *disconnectTestPipe) ActionChannel(ctx context.Context, opts ...grpc.CallOption) (wire.NodeAgent_ActionChannelClient, error) {
	select {
	case p.streamCtxCh <- ctx:
	default:
	}
	return p.Pipe.ActionChannel(ctx, opts...)
}

// TestSessionDisconnectAllowsInFlightCutoverToFinishAndReport 验证缺陷 C（契约 §3.5）：
// 单次会话因心跳失败断连、取消 sessionCtx 时（Agent 进程级 ctx 仍存活），
// 正在执行的 cutover 动作的 ctx 不被取消，继续跑到收尾并将 StateSucceeded 落盘，
// 跳过已断旧会话上的 declareIdentity，重连后的第二次会话经 ReportState 补报给 hub。
func TestSessionDisconnectAllowsInFlightCutoverToFinishAndReport(t *testing.T) {
	const actionID = "cutover-across-disconnect"
	wantCutover := contract.CutoverResult{OldIdentityRemoved: true, ProxyRepointed: true}

	cutoverStarted := make(chan struct{})
	releaseCutover := make(chan struct{})
	cutoverCtxCh := make(chan context.Context, 1)
	streamCtxCh := make(chan context.Context, 4)
	var failHeartbeats atomic.Bool

	env := newTestEnv(t, map[contract.Action]ActionFunc{
		contract.ActionCutover: func(ctx context.Context, _ any) (any, error) {
			cutoverCtxCh <- ctx
			close(cutoverStarted)
			select {
			case <-releaseCutover:
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return wantCutover, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	env.trustHubCA(t)
	env.writeEnrolledCert(t, 0)

	opts := env.defaults()
	opts.Config.Heartbeat = rolecfg.Duration(time.Second)
	opts.ToolsDir = t.TempDir()
	opts.Dial = func(ctx context.Context, cfg dialConfig) (Pipe, error) {
		p, err := env.hub.dial(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return &disconnectTestPipe{
			Pipe:           p,
			failHeartbeats: &failHeartbeats,
			streamCtxCh:    streamCtxCh,
		}, nil
	}

	ag, cancel, done := startAgent(t, opts)
	defer func() { cancel(); _ = waitRun(t, done) }()
	env.hub.waitStream(t)

	var firstSessionCtx context.Context
	select {
	case firstSessionCtx = <-streamCtxCh:
	case <-time.After(5 * time.Second):
		t.Fatal("did not capture first session ActionChannel context")
	}

	env.hub.sendActionFrame(t, actionID, contract.ActionCutover, contract.CutoverArgs{})
	waitSignal(t, cutoverStarted, "cutover action started")
	cutoverCtx := <-cutoverCtxCh

	// 触发连续 3 次心跳失败，令 runHeartbeat 退出并取消 firstSessionCtx。
	failHeartbeats.Store(true)
	select {
	case <-firstSessionCtx.Done():
	case <-time.After(8 * time.Second):
		t.Fatal("first session context was not cancelled after consecutive heartbeat failures")
	}

	// 单次会话断连绝不能取消正在执行的 cutover 上下文。
	if err := cutoverCtx.Err(); err != nil {
		t.Fatalf("session disconnect must not cancel in-flight cutover ctx, got %v", err)
	}
	waitFor(t, 2*time.Second, "pipe cleared when session ends", func() bool {
		return ag.pipeSnapshot() == nil
	})

	// 恢复网络并放行 cutover 收尾。
	failHeartbeats.Store(false)
	close(releaseCutover)

	// 重连后第二次会话应当完成 Hello + ReportState 补报。
	waitFor(t, 10*time.Second, "second session Hello and ReportState after cutover finishes", func() bool {
		hellos, _, _, _, reports := env.hub.counters()
		return hellos >= 2 && reports >= 1
	})

	// 本地进度账必须已落盘为 StateSucceeded。
	stated, found, err := ag.Journal().Lookup(context.Background(), actionID)
	if err != nil || !found {
		t.Fatalf("journal should contain %s (found=%v err=%v)", actionID, found, err)
	}
	if stated.State != contract.StateSucceeded {
		t.Fatalf("journal state should be succeeded, got %s (err=%q)", stated.State, stated.FailureReason())
	}

	// hub 在重连补报里必须收到这条刚完成的 cutover。
	states := env.hub.reportedStates()
	if len(states) != 1 {
		t.Fatalf("expected 1 reported state on reconnect, got %d: %v", len(states), states)
	}
	if states[0].GetActionId() != actionID || states[0].GetAction() != wireActionFor(t, contract.ActionCutover) {
		t.Fatalf("reported state = %s/%s, want %s/cutover", states[0].GetActionId(), states[0].GetAction(), actionID)
	}
	if states[0].GetState() != string(contract.StateSucceeded) {
		t.Fatalf("reported state should be succeeded, got %s", states[0].GetState())
	}
	decoded, err := contract.DecodeStates(states)
	if err != nil {
		t.Fatalf("decode reported states: %v", err)
	}
	gotResult, err := contract.DecodeResult(contract.ActionCutover, decoded[0].Result)
	if err != nil {
		t.Fatalf("decode reported cutover result: %v", err)
	}
	if gotResult.(contract.CutoverResult) != wantCutover {
		t.Fatalf("reported cutover result = %+v, want %+v", gotResult, wantCutover)
	}

	// 已断旧会话上不应阻塞调用 declareIdentity（重连后的 Hello 已上报最新身份）。
	if n := env.hub.identityReportCount(); n != 0 {
		t.Fatalf("disconnected session should skip identity re-declaration, got %d reports", n)
	}
}

// TestParentContextCancelStillInterruptsActionAsUnknown 验证兼容性约束：
// 1. 直接调用 Dispatcher.RunAction(cancelledCtx, ...) 仍使用传入 ctx 并记 StateUnknown；
// 2. Agent 进程级父 ctx 取消时，在途动作立即被取消、记 StateUnknown，且不发送错误回执。
func TestParentContextCancelStillInterruptsActionAsUnknown(t *testing.T) {
	t.Run("direct_dispatcher", func(t *testing.T) {
		journal := NewMemoryJournal()
		disp, err := NewDispatcher(journal, map[contract.Action]ActionFunc{
			contract.ActionReset: func(ctx context.Context, _ any) (any, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})
		if err != nil {
			t.Fatalf("NewDispatcher: %v", err)
		}
		payload, err := contract.EncodeArgs(contract.ActionReset, contract.ResetArgs{})
		if err != nil {
			t.Fatalf("EncodeArgs: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, runErr := disp.RunAction(ctx, contract.Envelope{
			ActionID: "direct-cancelled",
			Action:   contract.ActionReset,
			Payload:  payload,
		})
		if runErr == nil {
			t.Fatal("expected error when RunAction receives a cancelled context")
		}
		stated, found, err := journal.Lookup(context.Background(), "direct-cancelled")
		if err != nil || !found {
			t.Fatalf("journal should contain direct-cancelled (found=%v err=%v)", found, err)
		}
		if stated.State != contract.StateUnknown {
			t.Fatalf("journal state should be unknown, got %s", stated.State)
		}
	})

	t.Run("agent_parent_ctx", func(t *testing.T) {
		started := make(chan struct{})
		env := newTestEnv(t, map[contract.Action]ActionFunc{
			contract.ActionReset: func(ctx context.Context, _ any) (any, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})
		env.trustHubCA(t)
		env.writeEnrolledCert(t, 0)

		ag, cancel, done := startAgent(t, env.defaults())
		env.hub.waitStream(t)

		env.hub.sendActionFrame(t, "parent-cancelled", contract.ActionReset, contract.ResetArgs{})
		waitSignal(t, started, "reset action started")

		cancel()
		_ = waitRun(t, done)

		stated, found, err := ag.Journal().Lookup(context.Background(), "parent-cancelled")
		if err != nil || !found {
			t.Fatalf("journal should contain parent-cancelled (found=%v err=%v)", found, err)
		}
		if stated.State != contract.StateUnknown {
			t.Fatalf("journal state should be unknown when parent ctx is cancelled, got %s", stated.State)
		}
		select {
		case env := <-env.hub.receipts:
			t.Fatalf("parent ctx cancellation must not send an error receipt, got %+v", env)
		default:
		}
	})
}

// errString 是最小的 error 实现，让用例里的失败原因写起来直接可读。
type errString string

func (e errString) Error() string { return string(e) }

func diffReset(got, want contract.ResetResult) string {
	if strings.Join(got.Removed, ",") != strings.Join(want.Removed, ",") {
		return "Removed " + strings.Join(got.Removed, ",") + " != " + strings.Join(want.Removed, ",")
	}
	if strings.Join(got.Remaining, ",") != strings.Join(want.Remaining, ",") {
		return "Remaining " + strings.Join(got.Remaining, ",") + " != " + strings.Join(want.Remaining, ",")
	}
	return ""
}

func diffResetArgs(got, want contract.ResetArgs) string {
	if strings.Join(got.Targets, ",") != strings.Join(want.Targets, ",") {
		return "Targets " + strings.Join(got.Targets, ",") + " != " + strings.Join(want.Targets, ",")
	}
	return ""
}

// waitFor 轮询一个条件直到成立或超时。等待一律写成"等条件成立"，不写固定 sleep：
// 固定 sleep 在慢机器上会偶发失败，在快机器上又白等。
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: still not satisfied after waiting %s", what, d)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
