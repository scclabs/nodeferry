package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/wire"
)

// dispatch 是运维手上最常敲的那条命令，它的解析规则值得钉住：
// 逗号列表（含中文逗号、多余空格）、--action 与 --actions 互斥、
// 什么都不给 = hub 的默认流水线（而不是"什么都不跑"）。

func TestSplitListToleratesRealWorldInput(t *testing.T) {
	got := splitList(" 10.0.0.1，10.0.0.2 ,, node-a ,")
	want := []string{"10.0.0.1", "10.0.0.2", "node-a"}
	if len(got) != len(want) {
		t.Fatalf("splitList = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("splitList[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if len(splitList("")) != 0 {
		t.Fatalf("an empty string should parse to an empty list: %v", splitList(""))
	}
}

func TestDispatchActions(t *testing.T) {
	// 1) 单动作。
	got, err := dispatchActions("join", "")
	if err != nil || len(got) != 1 || got[0] != contract.ActionJoin {
		t.Fatalf("single action parse error: %v %v", got, err)
	}
	// 2) 序列，顺序必须原样保留（动作是有序的：窗口内只能向前）。
	got, err = dispatchActions("", "prep, cutover ,join,verify")
	if err != nil {
		t.Fatalf("sequence parse failed: %v", err)
	}
	want := []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}
	if len(got) != len(want) {
		t.Fatalf("sequence = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sequence item %d = %v, want %v (order is information)", i, got[i], want[i])
		}
	}
	// 3) 两个都不给 = 默认流水线（空列表交给 hub 展开）。
	if got, err = dispatchActions("", ""); err != nil || got != nil {
		t.Fatalf("default should be an empty list (the hub expands to prep/cutover/join/verify): %v %v", got, err)
	}
	// 4) 同时给两个 → 用法错误（码 2）。
	if _, err = dispatchActions("facts", "facts,verify"); err == nil {
		t.Fatal("--action and --actions together should be a usage error")
	}
	// 5) 未知动作 → 用法错误。
	if _, err = dispatchActions("fly", ""); err == nil {
		t.Fatal("an unknown action should be a usage error")
	}
	// 6) 只给了逗号 → 用法错误（而不是"跑个空批次"）。
	if _, err = dispatchActions("", " , "); err == nil {
		t.Fatal("an empty sequence should be a usage error")
	}
}

func TestActionsTextOfSpellsOutDefault(t *testing.T) {
	// 默认流水线必须印出来：空白会让人以为自己漏写了动作。
	if got := actionsTextOf(nil); !strings.Contains(got, "default pipeline") {
		t.Fatalf("empty action list should print the default-pipeline note, got %q", got)
	}
	if got := actionsTextOf([]contract.Action{contract.ActionFacts, contract.ActionPrep}); got != "facts,prep" {
		t.Fatalf("actionsTextOf = %q", got)
	}
}

// exitCodeFor 与 Execute 的分类同口径：跳过 = 3，其余取错误携带的码，取不到 = 1。
func exitCodeFor(err error) int {
	if err == nil {
		return exitcode.OK
	}
	if isSkipErr(err) {
		return exitcode.NotRun
	}
	code, _ := exitcode.Of(err)
	return code
}

// submitError：gRPC 错误 → 退出码（契约 contract-cli-errors.md §1、contract-submit.md §6）。
// 这里锁住现状：Unavailable（提交面不可达）→ 4；其余 gRPC 码与非 gRPC 错误 → 1。
func TestSubmitErrorMapsToExitCodes(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantExit int
		wantMsg  string
	}{
		{"Unavailable：提交面不可达 → 4", status.Error(codes.Unavailable, "connection refused"), exitcode.HubUnreachable, "submit surface unreachable: connection refused"},
		{"FailedPrecondition：版本不等 → 1", status.Error(codes.FailedPrecondition, "version skew"), exitcode.Failure, "version skew"},
		// 现状是 1；契约 §6 的 2 写的是“参数写错”，hub 侧 InvalidArgument 是否也归 2 待人确认（见汇报），此处不改。
		{"InvalidArgument：现状 → 1", status.Error(codes.InvalidArgument, "bad action"), exitcode.Failure, "bad action"},
		{"PermissionDenied → 1", status.Error(codes.PermissionDenied, "peer uid mismatch"), exitcode.Failure, "peer uid mismatch"},
		{"NotFound → 1", status.Error(codes.NotFound, "no batch"), exitcode.Failure, "no batch"},
		{"非 gRPC 错误原样 → 1", errors.New("boom"), exitcode.Failure, "boom"},
	}
	for _, c := range cases {
		got := submitError(c.err)
		if code := exitCodeFor(got); code != c.wantExit {
			t.Errorf("%s: exit %d, want %d (err=%v)", c.name, code, c.wantExit, got)
		}
		if got == nil || !strings.Contains(got.Error(), c.wantMsg) {
			t.Errorf("%s: message %v should contain %q", c.name, got, c.wantMsg)
		}
	}
}

// dispatchPollHub 只实现 Status：每次按剧本返回批次状态并计数。其余 RPC 不实现
// （嵌入的接口为 nil，误调会直接 panic，不会悄悄通过）。
type dispatchPollHub struct {
	wire.HubSubmitClient
	states []string
	nodes  []*wire.NodeProgress
	delay  time.Duration
	polls  int
}

func (h *dispatchPollHub) Status(_ context.Context, _ *wire.StatusRequest, _ ...grpc.CallOption) (*wire.StatusResponse, error) {
	i := min(h.polls, len(h.states)-1)
	h.polls++
	time.Sleep(h.delay)
	return batchStatus("b-d", h.states[i], h.nodes...), nil
}

// waitBatch 的终态：succeeded → 0；failed → 1（逐台原因在表里）；超时 → 1 且文案写明“未结束”。
func TestWaitBatchTerminalStates(t *testing.T) {
	t.Run("succeeded → 0", func(t *testing.T) {
		app, _, _ := moveApp()
		h := &dispatchPollHub{states: []string{"succeeded"}}
		if err := app.waitBatch(context.Background(), h, "b-d", time.Minute); err != nil {
			t.Fatalf("succeeded batch should exit 0, got %v", err)
		}
	})
	t.Run("failed → 1", func(t *testing.T) {
		app, _, _ := moveApp()
		h := &dispatchPollHub{
			states: []string{"failed"},
			nodes:  []*wire.NodeProgress{nodeStatus("cn-1", "failed", "kubeadm join timed out")},
		}
		err := app.waitBatch(context.Background(), h, "b-d", time.Minute)
		if code := exitCodeFor(err); code != exitcode.Failure {
			t.Fatalf("failed batch should exit 1, got %d (%v)", code, err)
		}
	})
	t.Run("超时 → 1 且写明未结束", func(t *testing.T) {
		// 1ms 超时 + 5ms 的轮询耗时：第一次轮询后即已超期，不会进入 2 秒的轮询间隔。
		app, _, _ := moveApp()
		h := &dispatchPollHub{states: []string{"running"}, delay: 5 * time.Millisecond}
		err := app.waitBatch(context.Background(), h, "b-d", time.Millisecond)
		if code := exitCodeFor(err); code != exitcode.Failure {
			t.Fatalf("timeout should exit 1, got %d (%v)", code, err)
		}
		if err == nil || !strings.Contains(err.Error(), "has not ended after") {
			t.Fatalf("timeout message changed: %v", err)
		}
	})
}

// 缺陷：批次 skipped（全部节点被熔断/冷却拦下）必须立即以未执行退出 3，不等超时（修复前会轮询到超时后退 1）。
// 契约：contract-cli-errors.md §1 纪律 2、§6；contract-submit.md §3.4。
func TestWaitBatchSkippedIsNotExecutedAndDoesNotWait(t *testing.T) {
	app, out, errOut := moveApp()
	h := &dispatchPollHub{
		states: []string{"skipped"},
		nodes: []*wire.NodeProgress{
			nodeStatus("cn-1", "skipped", "circuit breaker tripped: first check why the previous batch failed"),
		},
	}
	start := time.Now()
	err := app.waitBatch(context.Background(), h, "b-d", time.Second)
	elapsed := time.Since(start)

	if code := exitCodeFor(err); code != exitcode.NotRun {
		t.Fatalf("skipped batch should exit %d (not executed), got %d (err=%v, polls=%d, elapsed=%s)",
			exitcode.NotRun, code, err, h.polls, elapsed)
	}
	if elapsed >= time.Second || h.polls > 1 {
		t.Fatalf("skipped batch must return at once, not wait for the timeout: polls=%d elapsed=%s", h.polls, elapsed)
	}
	if !strings.Contains(err.Error(), "未执行") {
		t.Errorf("message should say 未执行 (not executed): %v", err)
	}
	if !strings.Contains(errOut.String(), "circuit breaker tripped") {
		t.Errorf("per-node reasons must be printed to stderr, got:\n%s", errOut.String())
	}
	if !strings.Contains(out.String(), "skipped") {
		t.Errorf("the batch table should show skipped, got:\n%s", out.String())
	}
}
