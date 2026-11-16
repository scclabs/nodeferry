package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/wire"
)

// move 的薄客户端行为测试：受理怎么报、跳过怎么打、进度怎么显示、退出码怎么定。
//
// 为什么不去连一个真 socket：这一层要测的判据全是"拿到 hub 的回答之后怎么处理"，
// 而"能不能连上 socket"是环境问题（真连的话，测试会同时依赖 hub 的构造、PKI 与
// socket 路径长度，失败原因反而看不清）。真链路的端到端在 internal/hub 的测试与
// 实机冒烟里覆盖。

// fakeSubmitHub 是一个按剧本回答的提交面：Submit 给固定受理结果，Watch 放一串事件，
// Status 给最终批次状态。
type fakeSubmitHub struct {
	submitResp *wire.SubmitResponse
	submitErr  error
	events     []*wire.Event
	statusResp *wire.StatusResponse
	statusErr  error

	gotRequest *wire.SubmitRequest
	watchErr   error
}

func (f *fakeSubmitHub) Submit(_ context.Context, req *wire.SubmitRequest, _ ...grpc.CallOption) (*wire.SubmitResponse, error) {
	f.gotRequest = req
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	return f.submitResp, nil
}

func (f *fakeSubmitHub) Status(_ context.Context, _ *wire.StatusRequest, _ ...grpc.CallOption) (*wire.StatusResponse, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return f.statusResp, nil
}

func (f *fakeSubmitHub) Watch(_ context.Context, _ *wire.StatusRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[wire.Event], error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	return &fakeEventStream{events: f.events}, nil
}

// fakeEventStream 按顺序吐出事件，吐完返回 io.EOF。
type fakeEventStream struct {
	grpc.ClientStream
	events []*wire.Event
	i      int
}

func (s *fakeEventStream) Recv() (*wire.Event, error) {
	if s.i >= len(s.events) {
		return nil, errEOF
	}
	ev := s.events[s.i]
	s.i++
	return ev, nil
}

var errEOF = errors.New("EOF")

func batchStatus(id, state string, nodes ...*wire.NodeProgress) *wire.StatusResponse {
	return &wire.StatusResponse{Batches: []*wire.BatchStatus{{BatchId: id, State: state, Nodes: nodes}}}
}

func nodeStatus(name, state, reason string) *wire.NodeProgress {
	return &wire.NodeProgress{Node: name, State: state, Reason: reason}
}

// moveApp 造一个把输出收进 buffer 的 App。
func moveApp() (*App, *bytes.Buffer, *bytes.Buffer) {
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	app := NewApp()
	app.Out, app.ErrOut = out, errOut
	return app, out, errOut
}

func TestMoveWithSubmitsTheDefaultPipeline(t *testing.T) {
	// move 不填动作序列 = hub 的默认流水线：这样"半条流水线"这种现场在搬运命令上不存在。
	app, out, _ := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-1", Accepted: 1},
		events: []*wire.Event{
			{BatchId: "b-1", Node: "cn-1", Action: "facts", State: "running", Unix: 100},
			{BatchId: "b-1", Node: "cn-1", Action: "facts", State: "succeeded", Unix: 101},
			{BatchId: "b-1", State: "succeeded", Unix: 102},
		},
		statusResp: batchStatus("b-1", "succeeded", nodeStatus("cn-1", "done", "")),
	}
	err := app.moveWith(context.Background(), hub, moveRequest{
		nodes: []string{"cn-1"}, from: "cluster-a", to: "cluster-b",
	}, 0)
	if err != nil {
		t.Fatalf("move should succeed: %v", err)
	}
	if hub.gotRequest.GetActions() != nil {
		t.Fatalf("move must not pick the action sequence itself (got %v)", hub.gotRequest.GetActions())
	}
	if hub.gotRequest.GetFromCluster() != "cluster-a" || hub.gotRequest.GetToCluster() != "cluster-b" {
		t.Fatalf("direction was not passed correctly: %+v", hub.gotRequest)
	}
	got := out.String()
	for _, want := range []string{"accepted", "cn-1", "facts", stateText(string(contract.StateSucceeded)),
		batchStateText("succeeded"), "succeeded 1"} {
		if !strings.Contains(got, want) {
			t.Errorf("output should contain %q, got:\n%s", want, got)
		}
	}
}

func TestMoveWithWholeBatchRejectedIsNotExecuted(t *testing.T) {
	// 整批被就绪核对拒绝 = 未执行（退出码 3），逐条原因打在 stderr。
	app, out, errOut := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{
			Accepted: 0,
			Skipped:  []*wire.NodeSkip{{Node: "cn-1", Reason: "no online agent on IP 10.0.0.9"}},
		},
	}
	err := app.moveWith(context.Background(), hub, moveRequest{nodes: []string{"cn-1"}, from: "a", to: "b"}, 0)
	if err == nil {
		t.Fatal("a whole-batch rejection should return an error")
	}
	if !isSkipErr(err) {
		t.Fatalf("a whole-batch rejection must be \"not executed\" (exit 3), got %v", err)
	}
	if !strings.Contains(errOut.String(), "no online agent") {
		t.Fatalf("per-item reasons must be printed, stderr:\n%s", errOut.String())
	}
	if strings.Contains(out.String(), "accepted:") {
		t.Fatal("a whole-batch rejection must not print accepted")
	}
}

func TestMoveWithFailedNodesExitOne(t *testing.T) {
	// 有节点失败 → 退 1；没成功的必须逐台列出来（报告要能回答"哪几台成了"）。
	app, out, errOut := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-2", Accepted: 2},
		events:     []*wire.Event{{BatchId: "b-2", State: "failed", Unix: 100}},
		statusResp: batchStatus("b-2", "failed",
			nodeStatus("cn-1", "done", ""),
			nodeStatus("cn-2", "failed", "kubeadm join timed out")),
	}
	err := app.moveWith(context.Background(), hub, moveRequest{nodes: []string{"cn-1", "cn-2"}, from: "a", to: "b"}, 0)
	if err == nil || isSkipErr(err) {
		t.Fatalf("a node failure should be a failure (exit 1), got %v", err)
	}
	if !strings.Contains(errOut.String(), "kubeadm join timed out") {
		t.Fatalf("failure reasons must be printed, stderr:\n%s", errOut.String())
	}
	if !strings.Contains(out.String(), "succeeded 1, failed 1") {
		t.Fatalf("the summary must show at a glance which nodes succeeded, got:\n%s", out.String())
	}
}

func TestMoveWithAllSkippedIsNotExecuted(t *testing.T) {
	// 全部被跳过（熔断/冷却）→ 没有任何东西被改动，退 3。
	app, _, _ := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-3", Accepted: 1},
		events:     []*wire.Event{{BatchId: "b-3", State: "skipped", Unix: 100}},
		statusResp: batchStatus("b-3", "skipped", nodeStatus("cn-1", "skipped", "circuit breaker tripped: first check why the previous batch failed")),
	}
	err := app.moveWith(context.Background(), hub, moveRequest{nodes: []string{"cn-1"}, from: "a", to: "b"}, 0)
	if err == nil || !isSkipErr(err) {
		t.Fatalf("all skipped should be \"not executed\" (exit 3), got %v", err)
	}
}

func TestMoveWithUnknownFinalStateIsNotFailure(t *testing.T) {
	// 拿不到最终状态 = 结果未知。既不能当成功，也不能当失败：退 1 会把"不知道"
	// 写成"搬坏了"，而运维的下一步动作完全不同（契约 §3.5）。
	app, _, _ := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-4", Accepted: 1},
		events:     []*wire.Event{{BatchId: "b-4", State: "succeeded", Unix: 100}},
		statusErr:  errors.New("unavailable"),
	}
	err := app.moveWith(context.Background(), hub, moveRequest{nodes: []string{"cn-1"}, from: "a", to: "b"}, 0)
	if err == nil {
		t.Fatal("an unavailable final state should return an error")
	}
	if !strings.Contains(err.Error(), "result unknown") {
		t.Fatalf("the error must say the result is unknown rather than failed, got %v", err)
	}
}

func TestMoveWithDetachDoesNotFollow(t *testing.T) {
	// --detach：提交就返回，不订阅事件流（Watch 会返回错误，一旦被调用测试就会失败）。
	app, out, _ := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-5", Accepted: 1},
		watchErr:   errors.New("must not be called"),
	}
	if err := app.moveWith(context.Background(), hub, moveRequest{
		nodes: []string{"cn-1"}, from: "a", to: "b", detach: true,
	}, 0); err != nil {
		t.Fatalf("--detach should return successfully: %v", err)
	}
	if !strings.Contains(out.String(), "nodeferry status --batch b-5") {
		t.Fatalf("should tell the user how to follow progress, got:\n%s", out.String())
	}
}

func TestFollowBatchIgnoresOtherBatches(t *testing.T) {
	// 订阅模型允许推别的批次：混进这次搬运的输出会让人以为"我的机器在动"。
	app, out, _ := moveApp()
	hub := &fakeSubmitHub{events: []*wire.Event{
		{BatchId: "other", Node: "cn-9", Action: "cutover", State: "failed", Unix: 100, Message: "another batch"},
		{BatchId: "b-6", Node: "cn-1", Action: "cutover", State: "succeeded", Unix: 101},
		{BatchId: "b-6", State: "succeeded", Unix: 102},
	}}
	client := wire.HubSubmitClient(hub)
	if err := app.followBatch(context.Background(), client, "b-6", out, 0); err != nil {
		t.Fatalf("followBatch failed: %v", err)
	}
	if strings.Contains(out.String(), "another batch") || strings.Contains(out.String(), "cn-9") {
		t.Fatalf("events from another batch must not appear in the output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "cn-1  cutover "+stateText(string(contract.StateSucceeded))) {
		t.Fatalf("this batch's events should be printed line by line:\n%s", out.String())
	}
}

func TestIsBatchDoneEvent(t *testing.T) {
	// 只有"批次级 + 终态"才算结束：把某个动作的成功当成整批结束，会在窗口中途
	// 返回一个"成功"。
	cases := []struct {
		name string
		ev   *wire.Event
		want bool
	}{
		{"an action succeeding is not the batch ending", &wire.Event{Action: "join", State: "succeeded"}, false},
		{"an action failing is not the batch ending", &wire.Event{Action: "cutover", State: "failed"}, false},
		{"batch succeeded is the end", &wire.Event{State: "succeeded"}, true},
		{"batch failed is the end", &wire.Event{State: "failed"}, true},
		{"batch skipped is the end", &wire.Event{State: "skipped"}, true},
		{"batch-level running is not the end", &wire.Event{State: "running"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isBatchDoneEvent(tc.ev); got != tc.want {
				t.Fatalf("isBatchDoneEvent = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReadNodeListToleratesRealWorldInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nodes.txt")
	content := "# this batch is the 8-GPU ones\n10.0.0.9\n\ncn-2   # second node\n0123456789abcdef0123456789abcdef\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing the manifest failed: %v", err)
	}
	nodes, err := readNodeList(path)
	if err != nil {
		t.Fatalf("reading the manifest failed: %v", err)
	}
	want := []string{"10.0.0.9", "cn-2", "0123456789abcdef0123456789abcdef"}
	if len(nodes) != len(want) {
		t.Fatalf("nodes = %v, want %v", nodes, want)
	}
	for i := range want {
		if nodes[i] != want[i] {
			t.Fatalf("entry %d = %q, want %q", i, nodes[i], want[i])
		}
	}
}

func TestMoveNodeInput(t *testing.T) {
	if _, err := moveNodeInput([]string{"cn-1"}, "f.txt"); err == nil || !isUsageErr(err) {
		t.Fatalf("--node and --nodes together should be a usage error, got %v", err)
	}
	if _, err := moveNodeInput(nil, ""); err == nil || !isUsageErr(err) {
		t.Fatalf("no machine given should be a usage error, got %v", err)
	}
	if _, err := moveNodeInput([]string{"  ", ""}, ""); err == nil || !isUsageErr(err) {
		t.Fatalf("whitespace-only input should be a usage error, got %v", err)
	}
	got, err := moveNodeInput([]string{" cn-1 ", "cn-2"}, "")
	if err != nil {
		t.Fatalf("valid input must not fail: %v", err)
	}
	if len(got) != 2 || got[0] != "cn-1" {
		t.Fatalf("nodes = %v (whitespace should be stripped)", got)
	}
}

func TestMoveFollowPrintsOnlyContractStates(t *testing.T) {
	// 进度行的状态字必须来自契约的取值域（actions.go 的 State），而不是自由文本：
	// 人读的是运维口径，而脚本可能 grep 它。
	app, out, _ := moveApp()
	started := map[string]time.Time{}
	app.printEvent(&wire.Event{Node: "cn-1", Action: "join", State: string(contract.StateRunning), Unix: 100}, out, started)
	app.printEvent(&wire.Event{Node: "cn-1", Action: "join", State: string(contract.StateFailed), Unix: 130, Message: "kubeadm error"}, out, started)
	got := out.String()
	if !strings.Contains(got, "join …") {
		t.Errorf("in-progress should be printed as a single ellipsis line:\n%s", got)
	}
	if !strings.Contains(got, "kubeadm error") {
		t.Errorf("the failure reason should be shown:\n%s", got)
	}
	if !strings.Contains(got, "30s") {
		t.Errorf("elapsed time should count from the in-progress moment (30s):\n%s", got)
	}
}

// TestMoveWithOmitsFromAndEchoesTheInferredOne 钉住 `--from` 缺省时的两件事：
//
//   - 请求里 `from_cluster` **留空**：推断是 hub 的判断（在线视图在它那边，客户端看不到），
//     客户端自己猜一个就等于把"推不出来"变成一句编出来的方向；
//   - 打印与报告里的方向用 **hub 回答的那个值**并标明是推断——推断值才是批次真正的方向，
//     而冷却判据读的正是它。
func TestMoveWithOmitsFromAndEchoesTheInferredOne(t *testing.T) {
	app, out, _ := moveApp()
	report := filepath.Join(t.TempDir(), "move.json")
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-9", Accepted: 1, FromCluster: "cluster-a"},
		watchErr:   errors.New("--detach must not subscribe to the event stream"),
	}
	if err := app.moveWith(context.Background(), hub, moveRequest{
		nodes: []string{"cn-1"}, to: "cluster-b", detach: true, reportFile: report,
	}, 0); err != nil {
		t.Fatalf("--detach should return successfully: %v", err)
	}
	if got := hub.gotRequest.GetFromCluster(); got != "" {
		t.Errorf("when --from is omitted the request must leave it empty (inference is on the hub side), got %q", got)
	}
	if !strings.Contains(out.String(), "direction: cluster-a → cluster-b (source cluster inferred from machine membership)") {
		t.Errorf("the direction must use the hub-inferred value and be labelled as inferred, got:\n%s", out.String())
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("reading the report failed: %v", err)
	}
	if !strings.Contains(string(raw), `"from": "cluster-a"`) {
		t.Errorf("the direction recorded in the report must be the inferred value, got:\n%s", raw)
	}
}
