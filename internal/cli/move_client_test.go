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
		t.Fatalf("搬运应当成功: %v", err)
	}
	if hub.gotRequest.GetActions() != nil {
		t.Fatalf("move 不该自己指定动作序列（收到 %v）", hub.gotRequest.GetActions())
	}
	if hub.gotRequest.GetFromCluster() != "cluster-a" || hub.gotRequest.GetToCluster() != "cluster-b" {
		t.Fatalf("方向没传对: %+v", hub.gotRequest)
	}
	got := out.String()
	for _, want := range []string{"accepted", "cn-1", "facts", stateText(string(contract.StateSucceeded)),
		batchStateText("succeeded"), "succeeded 1"} {
		if !strings.Contains(got, want) {
			t.Errorf("输出里应含 %q，实际:\n%s", want, got)
		}
	}
}

func TestMoveWithWholeBatchRejectedIsNotExecuted(t *testing.T) {
	// 整批被就绪核对拒绝 = 未执行（退出码 3），逐条原因打在 stderr。
	app, out, errOut := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{
			Accepted: 0,
			Skipped:  []*wire.NodeSkip{{Node: "cn-1", Reason: "IP 10.0.0.9 上没有在线的 agent"}},
		},
	}
	err := app.moveWith(context.Background(), hub, moveRequest{nodes: []string{"cn-1"}, from: "a", to: "b"}, 0)
	if err == nil {
		t.Fatal("整批拒绝应当报错")
	}
	if !isSkipErr(err) {
		t.Fatalf("整批拒绝必须是「未执行」（退出码 3），实际 %v", err)
	}
	if !strings.Contains(errOut.String(), "没有在线的 agent") {
		t.Fatalf("逐条原因必须打出来，实际 stderr:\n%s", errOut.String())
	}
	if strings.Contains(out.String(), "已受理") {
		t.Fatal("整批拒绝时不该打印已受理")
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
			nodeStatus("cn-2", "failed", "kubeadm join 超时")),
	}
	err := app.moveWith(context.Background(), hub, moveRequest{nodes: []string{"cn-1", "cn-2"}, from: "a", to: "b"}, 0)
	if err == nil || isSkipErr(err) {
		t.Fatalf("有节点失败应当是失败（退 1），实际 %v", err)
	}
	if !strings.Contains(errOut.String(), "kubeadm join 超时") {
		t.Fatalf("失败原因必须打出来，实际 stderr:\n%s", errOut.String())
	}
	if !strings.Contains(out.String(), "succeeded 1, failed 1") {
		t.Fatalf("汇总要能一眼看出哪几台成了，实际:\n%s", out.String())
	}
}

func TestMoveWithAllSkippedIsNotExecuted(t *testing.T) {
	// 全部被跳过（熔断/冷却）→ 没有任何东西被改动，退 3。
	app, _, _ := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-3", Accepted: 1},
		events:     []*wire.Event{{BatchId: "b-3", State: "skipped", Unix: 100}},
		statusResp: batchStatus("b-3", "skipped", nodeStatus("cn-1", "skipped", "熔断已触发：先查上一批为什么失败")),
	}
	err := app.moveWith(context.Background(), hub, moveRequest{nodes: []string{"cn-1"}, from: "a", to: "b"}, 0)
	if err == nil || !isSkipErr(err) {
		t.Fatalf("全部跳过应当是「未执行」（退 3），实际 %v", err)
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
		t.Fatal("取不到最终状态应当报错")
	}
	if !strings.Contains(err.Error(), "result unknown") {
		t.Fatalf("错误信息必须说清是「结果未知」而不是失败，实际 %v", err)
	}
}

func TestMoveWithDetachDoesNotFollow(t *testing.T) {
	// --detach：提交就返回，不订阅事件流（Watch 会返回错误，一旦被调用测试就会失败）。
	app, out, _ := moveApp()
	hub := &fakeSubmitHub{
		submitResp: &wire.SubmitResponse{BatchId: "b-5", Accepted: 1},
		watchErr:   errors.New("不该被调用"),
	}
	if err := app.moveWith(context.Background(), hub, moveRequest{
		nodes: []string{"cn-1"}, from: "a", to: "b", detach: true,
	}, 0); err != nil {
		t.Fatalf("--detach 应当成功返回: %v", err)
	}
	if !strings.Contains(out.String(), "nodeferry status --batch b-5") {
		t.Fatalf("应当告诉人怎么看进度，实际:\n%s", out.String())
	}
}

func TestFollowBatchIgnoresOtherBatches(t *testing.T) {
	// 订阅模型允许推别的批次：混进这次搬运的输出会让人以为"我的机器在动"。
	app, out, _ := moveApp()
	hub := &fakeSubmitHub{events: []*wire.Event{
		{BatchId: "other", Node: "cn-9", Action: "cutover", State: "failed", Unix: 100, Message: "别的批次"},
		{BatchId: "b-6", Node: "cn-1", Action: "cutover", State: "succeeded", Unix: 101},
		{BatchId: "b-6", State: "succeeded", Unix: 102},
	}}
	client := wire.HubSubmitClient(hub)
	if err := app.followBatch(context.Background(), client, "b-6", out, 0); err != nil {
		t.Fatalf("followBatch 失败: %v", err)
	}
	if strings.Contains(out.String(), "别的批次") || strings.Contains(out.String(), "cn-9") {
		t.Fatalf("别的批次的事件不该出现在输出里:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "cn-1  cutover "+stateText(string(contract.StateSucceeded))) {
		t.Fatalf("本批次的事件应当逐行打出来:\n%s", out.String())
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
		{"动作成功不是批批次结束", &wire.Event{Action: "join", State: "succeeded"}, false},
		{"动作失败不是批次结束", &wire.Event{Action: "cutover", State: "failed"}, false},
		{"批次成功是结束", &wire.Event{State: "succeeded"}, true},
		{"批次失败是结束", &wire.Event{State: "failed"}, true},
		{"批次跳过是结束", &wire.Event{State: "skipped"}, true},
		{"批次级 running 不是结束", &wire.Event{State: "running"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isBatchDoneEvent(tc.ev); got != tc.want {
				t.Fatalf("isBatchDoneEvent = %v，期望 %v", got, tc.want)
			}
		})
	}
}

func TestReadNodeListToleratesRealWorldInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nodes.txt")
	content := "# 这一批是 8 卡的\n10.0.0.9\n\ncn-2   # 第二台\n0123456789abcdef0123456789abcdef\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("写清单失败: %v", err)
	}
	nodes, err := readNodeList(path)
	if err != nil {
		t.Fatalf("读清单失败: %v", err)
	}
	want := []string{"10.0.0.9", "cn-2", "0123456789abcdef0123456789abcdef"}
	if len(nodes) != len(want) {
		t.Fatalf("节点 = %v，期望 %v", nodes, want)
	}
	for i := range want {
		if nodes[i] != want[i] {
			t.Fatalf("第 %d 个 = %q，期望 %q", i, nodes[i], want[i])
		}
	}
}

func TestMoveNodeInput(t *testing.T) {
	if _, err := moveNodeInput([]string{"cn-1"}, "f.txt"); err == nil || !isUsageErr(err) {
		t.Fatalf("--node 与 --nodes 同时给应当是用法错误，实际 %v", err)
	}
	if _, err := moveNodeInput(nil, ""); err == nil || !isUsageErr(err) {
		t.Fatalf("没给机器应当是用法错误，实际 %v", err)
	}
	if _, err := moveNodeInput([]string{"  ", ""}, ""); err == nil || !isUsageErr(err) {
		t.Fatalf("只给空白应当是用法错误，实际 %v", err)
	}
	got, err := moveNodeInput([]string{" cn-1 ", "cn-2"}, "")
	if err != nil {
		t.Fatalf("正常输入不该报错: %v", err)
	}
	if len(got) != 2 || got[0] != "cn-1" {
		t.Fatalf("节点 = %v（应当去掉空白）", got)
	}
}

func TestMoveFollowPrintsOnlyContractStates(t *testing.T) {
	// 进度行的状态字必须来自契约的取值域（actions.go 的 State），而不是自由文本：
	// 人读的是运维口径，而脚本可能 grep 它。
	app, out, _ := moveApp()
	started := map[string]time.Time{}
	app.printEvent(&wire.Event{Node: "cn-1", Action: "join", State: string(contract.StateRunning), Unix: 100}, out, started)
	app.printEvent(&wire.Event{Node: "cn-1", Action: "join", State: string(contract.StateFailed), Unix: 130, Message: "kubeadm 报错"}, out, started)
	got := out.String()
	if !strings.Contains(got, "join …") {
		t.Errorf("进行中应当打成一行省略号:\n%s", got)
	}
	if !strings.Contains(got, "kubeadm 报错") {
		t.Errorf("失败原因应当显示:\n%s", got)
	}
	if !strings.Contains(got, "30s") {
		t.Errorf("耗时应当从进行中那一刻算起（30s）:\n%s", got)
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
		watchErr:   errors.New("--detach 不该订阅事件流"),
	}
	if err := app.moveWith(context.Background(), hub, moveRequest{
		nodes: []string{"cn-1"}, to: "cluster-b", detach: true, reportFile: report,
	}, 0); err != nil {
		t.Fatalf("--detach 应当成功返回: %v", err)
	}
	if got := hub.gotRequest.GetFromCluster(); got != "" {
		t.Errorf("--from 缺省时请求里必须留空（推断在 hub 侧），实际 %q", got)
	}
	if !strings.Contains(out.String(), "direction: cluster-a → cluster-b (source cluster inferred from machine membership)") {
		t.Errorf("方向要用 hub 推断出来的值并标明是推断，实际:\n%s", out.String())
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("读报告失败: %v", err)
	}
	if !strings.Contains(string(raw), `"from": "cluster-a"`) {
		t.Errorf("报告里记的方向必须是推断值，实际:\n%s", raw)
	}
}
