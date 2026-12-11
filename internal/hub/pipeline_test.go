package hub

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 这个文件跑的是切片2 的出口条件：**完整批次**（prep → cutover → join → verify）
// 在 fake agent 下走通，且 hub 装配出来的参数在节点侧解码后与契约一致。
//
// 为什么要在节点侧解码再断言：只断言 hub 里的结构体是"自己证明自己"。
// 这条链路上真正会出错的是编解码两头（proto 的 message 类型、payload 是否为空），
// 所以断言点放在**解出来的 `contract.XxxArgs`** 上。

// testClusterBFingerprint 是 fixture 注册表里 cluster-b 的 CA 指纹（hub_test.go 的 newFixtureWith）。
const testClusterBFingerprint = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// recordingAgent 是记录 + 应答的假 agent：
// 它把收到的每个 Envelope 的 action 与解码后的参数记下来，然后按动作回一个合法结果。
//
// 用真解码（contract.DecodeArgs）而不是"看 payload 长度"：参数装配错了（比如
// verify 下发了控制面 IP）只有解码之后才看得出来。
type recordingAgent struct {
	mu       sync.Mutex
	payloads map[contract.Action]any
	order    []contract.Action

	// failOn 让指定动作返回失败，用于熔断与"一台失败不拖累别台"的用例。
	failOn map[contract.Action]error
	// calls 记录每个动作被调用的次数（幂等重跑/熔断的用例要看它）。
	calls map[contract.Action]int
	// facts 是 facts 动作要回的事实（默认零值 = 一台"什么都没有"的干净机器）。
	facts nodefacts.Facts
	// hook 在每次动作**执行前**被调用（测试用它卡住某个动作、观察此刻的批次状态）。
	hook func(contract.Action)
	// verify 是 verify 动作要回的验收结论（默认零值 = 一条检查项都没有）。
	verify contract.VerifyResult
}

func newRecordingAgent() *recordingAgent {
	return &recordingAgent{
		payloads: map[contract.Action]any{},
		failOn:   map[contract.Action]error{},
		calls:    map[contract.Action]int{},
	}
}

func (a *recordingAgent) RunAction(_ context.Context, req contract.Envelope) ([]byte, error) {
	args, err := contract.DecodeArgs(req.Action, req.Payload)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.payloads[req.Action] = args
	a.order = append(a.order, req.Action)
	a.calls[req.Action]++
	failErr := a.failOn[req.Action]
	hook := a.hook
	a.mu.Unlock()
	if hook != nil {
		hook(req.Action)
	}
	if failErr != nil {
		return nil, failErr
	}
	switch req.Action {
	case contract.ActionFacts:
		return contract.EncodeResult(req.Action, a.facts)
	case contract.ActionPrep:
		return contract.EncodeResult(req.Action, contract.PrepResult{})
	case contract.ActionCutover:
		return contract.EncodeResult(req.Action, contract.CutoverResult{})
	case contract.ActionJoin:
		return contract.EncodeResult(req.Action, contract.JoinResult{})
	case contract.ActionVerify:
		return contract.EncodeResult(req.Action, a.verify)
	case contract.ActionReset:
		return contract.EncodeResult(req.Action, contract.ResetResult{})
	default:
		return nil, errors.New("unknown action")
	}
}

func (a *recordingAgent) got(action contract.Action) (any, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.payloads[action]
	return v, ok
}

func (a *recordingAgent) callCount(action contract.Action) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[action]
}

// fakeTokenWriter 是集群里"签发/删除引导 token + 交出目标集群 CA"的替身。
type fakeTokenWriter struct {
	mu      sync.Mutex
	created []string
	deleted []string
	err     error
	// caPEM 是替身交出的目标集群 CA。默认空 = "登记凭据里没读到"——那是合法形态
	//（处置是留痕并继续，见 args.go joinSpecFor）；要测自愈材料下放的用例显式赋值。
	caPEM []byte
}

// CACertPEM 见 caPEM 的说明：空是合法形态，不是错误。
func (f *fakeTokenWriter) CACertPEM() []byte { return f.caPEM }

func (f *fakeTokenWriter) CreateBootstrapToken(_ context.Context, _ time.Duration, description string) (cluster.BootstrapToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return cluster.BootstrapToken{}, f.err
	}
	id := "tok" + string(rune('a'+len(f.created)))
	f.created = append(f.created, description)
	return cluster.BootstrapToken{ID: id, Secret: "0123456789abcdef", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *fakeTokenWriter) DeleteBootstrapToken(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeTokenWriter) tokens() (created, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.created...), append([]string(nil), f.deleted...)
}

// connectAgent 让假 agent 拨入并开出动作流。
func (f *fixture) connectAgent(t *testing.T, ctx context.Context, h contract.ActionHandler) wire.NodeAgentClient {
	t.Helper()
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := wire.NewNodeAgentClient(conn)
	if _, err := client.Hello(ctx, helloRequest()); err != nil {
		t.Fatalf("Hello failed: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("open action stream failed: %v", err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, h) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "waiting for action stream")
	return client
}

// submit 提交一个批次并等它跑完，返回批次快照。
func (f *fixture) submitAndWait(t *testing.T, ctx context.Context, req *wire.SubmitRequest) *wire.BatchStatus {
	t.Helper()
	req.ClientVersion = version.Version
	req.ProtocolVersion = version.CurrentProtocol().String()
	resp, err := f.srv.Submit(ctx, req)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if resp.GetAccepted() == 0 {
		t.Fatalf("batch not accepted: %+v", resp.GetSkipped())
	}
	waitFor(t, func() bool {
		b, ok := f.srv.batches.get(resp.GetBatchId())
		return ok && !b.isRunning()
	}, "batch should finish")
	b, _ := f.srv.batches.get(resp.GetBatchId())
	return b.snapshot()
}

// TestVerifyFailureFailsTheBatch 钉住"验收结论由 hub 判"。
//
// 真机来由（2026-11-14）：verify 有一条检查项不通过，而批次照样报"全部成功"、退出码 0——
// agent 只报比对结论（CheckResult.OK=false），判"这台算不算过关"是 hub 的事。
// 不判的话，验收这个动作等于没有出口：没人看得到 FAIL，也没人因此停下。
func TestVerifyFailureFailsTheBatch(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agent := newRecordingAgent()
	agent.verify = contract.VerifyResult{Checks: []contract.CheckResult{
		{Name: "ca-fingerprint", OK: true, Detail: "matches"},
		{Name: "kubelet-server", OK: false, Detail: "kubelet is not connected to the expected API entry"},
	}}
	f.connectAgent(t, ctx, agent)
	stubSourceCluster(f)
	stubGatePasses(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_FACTS, wire.Action_VERIFY},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch state = %q, want failed (a FAIL check must not be reported as success: %+v)", snap.GetState(), snap)
	}
	node := snap.GetNodes()[0]
	if node.GetState() != "failed" {
		t.Fatalf("node state = %q, want failed", node.GetState())
	}
	reason := node.GetReason()
	if !strings.Contains(reason, "kubelet-server") || !strings.Contains(reason, "acceptance did not pass") {
		t.Fatalf("failure reason must name the check that failed, got: %q", reason)
	}
	if strings.Contains(reason, "ca-fingerprint") {
		t.Fatalf("passed checks must not appear in the failure reason, got: %q", reason)
	}
	// 动作进度里那一条 verify 也必须记成 failed（不是 succeeded）。
	var sawVerifyFailed bool
	for _, a := range node.GetActions() {
		if a.GetAction() == wire.Action_VERIFY && a.GetState() == "failed" {
			sawVerifyFailed = true
		}
	}
	if !sawVerifyFailed {
		t.Fatalf("verify progress state should be failed, got: %+v", node.GetActions())
	}
}

func TestFullPipelineArgsReachTheAgent(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)

	// 目标集群的 token 签发替身：cutover 会现场签一张（窗口凭据）。
	tw := stubTokenWriter(f)
	// 现取运行时配置的替身：单测里没有真集群控制面。返回"控制面上没有 certs.d"这一种，
	// 也就是 prep 的 Runtime 为 nil（见 runtimeconfig.go 的 runtimeSnapshot 注释）。
	stubRuntimeFetch(f)
	// 含 cutover/join 的批次要过冷却，判据读的是源集群里的 Node 年龄。
	stubSourceCluster(f)
	stubGatePasses(f)

	pipeline := []wire.Action{wire.Action_FACTS, wire.Action_PREP, wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY}
	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: pipeline,
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("batch state = %q, want succeeded (%+v)", snap.GetState(), snap)
	}
	if len(snap.GetNodes()) != 1 || snap.GetNodes()[0].GetState() != "done" {
		t.Fatalf("node progress = %+v", snap.GetNodes())
	}

	// 顺序必须是定的：窗口内只能向前。
	wantOrder := []contract.Action{contract.ActionFacts, contract.ActionPrep,
		contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}
	agent.mu.Lock()
	gotOrder := append([]contract.Action(nil), agent.order...)
	agent.mu.Unlock()
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("action order = %v, want %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("action %d = %v, want %v (order is information)", i, gotOrder[i], wantOrder[i])
		}
	}

	// 参数逐条核对（解出来的领域结构体）。
	// prep：运行时配置取不到集群文件，但**不该**因此失败——目标集群没有 certs.d 时
	// 是 nil（"本批次不带运行时配置"），见 runtimeconfig.go 与 prep 的契约。
	if args, ok := agent.got(contract.ActionPrep); !ok {
		t.Fatal("prep args did not reach the node")
	} else if _, ok := args.(contract.PrepArgs); !ok {
		t.Fatalf("prep args type = %T, want contract.PrepArgs", args)
	}
	// cutover：目标集群引用 + 源集群 API 主机 + 一张完整的 JoinSpec。
	cut, ok := agent.got(contract.ActionCutover)
	if !ok {
		t.Fatal("cutover args did not reach the node")
	}
	cargs, ok := cut.(contract.CutoverArgs)
	if !ok {
		t.Fatalf("cutover args type = %T", cut)
	}
	if cargs.To.Name != "cluster-b" || cargs.To.APIServer != "192.0.2.2" || len(cargs.To.ControlPlanes) != 1 {
		t.Fatalf("To = %+v", cargs.To)
	}
	if cargs.OldCP != "192.0.2.1" {
		t.Fatalf("OldCP = %q, want the source cluster apiserver (the gate uses it to check 'am I connected to the source cluster')", cargs.OldCP)
	}
	if cargs.Join == nil {
		t.Fatal("cutover must carry Join credentials (the only time credentials are handed to the node inside the window)")
	}
	// URL 是 kubeadm 的端点形态（host:port）；带 scheme 会被 kubeadm 判非法。
	if cargs.Join.URL != "192.0.2.2:6443" || cargs.Join.ServerOverride != "localhost:6443" {
		t.Fatalf("Join = %+v", *cargs.Join)
	}
	if cargs.Join.CACertHash != "sha256:"+testClusterBFingerprint {
		t.Fatalf("CACertHash = %q", cargs.Join.CACertHash)
	}
	// token 必须是 kubeadm 的 <id>.<secret> 形态（两段都非空）。
	if parts := strings.Split(cargs.Join.Token, "."); len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		t.Fatalf("token format is wrong: %q", cargs.Join.Token)
	}
	// join：同批次有 cutover → **不带凭据**（节点本地 0600 的 join-spec.json 就是来源）。
	jn, ok := agent.got(contract.ActionJoin)
	if !ok {
		t.Fatal("join args did not reach the node")
	}
	jargs, _ := jn.(contract.JoinArgs)
	if jargs.Spec.Token != "" || jargs.Spec.URL != "" {
		t.Fatalf("join must not re-send credentials (one fewer transfer = one fewer chance to leak): %+v", jargs.Spec)
	}
	// verify：只带期望值，且 API 入口必须是**节点本地**入口。
	ver, ok := agent.got(contract.ActionVerify)
	if !ok {
		t.Fatal("verify args did not reach the node")
	}
	vargs, _ := ver.(contract.VerifyArgs)
	if vargs.Expect.APIServer != nodeLocalAPIServer {
		t.Fatalf("verify expected API entry = %q, want %q (sending a control-plane IP would produce a false failure)",
			vargs.Expect.APIServer, nodeLocalAPIServer)
	}
	if vargs.Expect.CAFingerprint != testClusterBFingerprint {
		t.Fatalf("verify expected CA fingerprint = %q", vargs.Expect.CAFingerprint)
	}
	if vargs.PullImages {
		t.Fatal("PullImages must default to false")
	}

	// 整批只签一张 token，批次结束后删掉（窗口凭据的存活范围就是窗口）。
	created, deleted := tw.tokens()
	if len(created) != 1 {
		t.Fatalf("the whole batch should issue only one token, got %d: %v", len(created), created)
	}
	if len(deleted) != 1 {
		t.Fatalf("batch end must delete the token, deleted %d: %v", len(deleted), deleted)
	}
	if !contains(created[0], "nodeferry batch") {
		t.Fatalf("token description must identify which batch issued it: %q", created[0])
	}
}

func TestJoinWithoutCutoverCarriesCredentials(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	tw := stubTokenWriter(f)
	stubSourceCluster(f)
	stubGatePasses(f)

	// 单独下发 join（批次里没有 cutover）：本地那份凭据可能已经不在，必须现场补发。
	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_JOIN},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("batch state = %q", snap.GetState())
	}
	jn, _ := agent.got(contract.ActionJoin)
	jargs, _ := jn.(contract.JoinArgs)
	if jargs.Spec.Token == "" || jargs.Spec.CACertHash == "" || jargs.Spec.URL == "" {
		t.Fatalf("standalone join must carry full credentials: %+v", jargs.Spec)
	}
	created, deleted := tw.tokens()
	if len(created) != 1 || len(deleted) != 1 {
		t.Fatalf("standalone join must also issue one and delete it at batch end: created=%v deleted=%v", created, deleted)
	}
}

// TestJoinCarriesCredentialsWhenCutoverIsTrimmed 钉住"谁裁掉 cutover，谁就补上凭据"。
//
// 真机来由（2026-11-14，§7 一次 move）：reset 过的节点代理仍指向目标，决策拍据此裁掉 cutover
// 并只下发 join；而 joinArgs 当时只看"批次里有没有 cutover"，于是既不带凭据、节点本地那份也早被
// reset 清掉——join 只能失败："节点没收到过 cutover 下发的凭据"。裁剪是逐台的，
// "批次里有 cutover"不等于"这一台会跑 cutover"。
func TestJoinCarriesCredentialsWhenCutoverIsTrimmed(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agent := newRecordingAgent()
	// 完整成员 + 本地还留着窗口凭据：Locate 保留 join（收尾要删凭据），裁掉 cutover。
	agent.facts = nodefacts.Facts{CAFingerprint: testClusterBFingerprint, KubeletConf: true,
		KubeletState: "active", JoinSpecPresent: true}
	f.connectAgent(t, ctx, agent)
	tw := stubTokenWriter(f)
	stubRuntimeFetch(f)
	stubSourceCluster(f)
	stubGatePasses(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_FACTS, wire.Action_CUTOVER, wire.Action_JOIN},
	})
	if snap.GetState() != "succeeded" {
		t.Fatalf("batch should succeed (cutover trimmed, join carries its own credentials), got %q (%+v)", snap.GetState(), snap)
	}
	if got := agent.callCount(contract.ActionCutover); got != 0 {
		t.Fatalf("cutover was trimmed and must not be dispatched, dispatched %d times", got)
	}
	jn, ok := agent.got(contract.ActionJoin)
	if !ok {
		t.Fatal("join args did not reach the node")
	}
	jargs, _ := jn.(contract.JoinArgs)
	if jargs.Spec.Token == "" || jargs.Spec.URL == "" {
		t.Fatalf("when cutover is trimmed the hub must hand the credentials to join itself, got %+v", jargs.Spec)
	}
	if !strings.Contains(jargs.Spec.URL, ":") {
		t.Fatalf("the URL in the credentials must be a kubeadm endpoint, got %q", jargs.Spec.URL)
	}
	tw.mu.Lock()
	created := len(tw.created)
	tw.mu.Unlock()
	if created == 0 {
		t.Fatal("should issue a window credential on the spot")
	}
}

func TestCutoverFailsWithoutTokenCapability(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	// 目标集群的 kubeconfig 不可用（真实世界里最常见：忘了登记 / 登记的是别的机器）。
	f.srv.tokenWriter = func(string) (clusterTokenWriter, error) {
		return nil, errors.New("registered kubeconfig for cluster cluster-b is not at /tmp/kubeconfig/cluster-b.conf")
	}
	stubSourceCluster(f)
	stubGatePasses(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_CUTOVER},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail when the window credential cannot be obtained, got %q", snap.GetState())
	}
	// 关键：**没有派发**（不拿半份凭据去开窗口），失败原因说清是谁的问题。
	if n := agent.callCount(contract.ActionCutover); n != 0 {
		t.Fatalf("cutover must not be dispatched when assembly fails, dispatched %d times", n)
	}
	reason := snap.GetNodes()[0].GetReason()
	if !contains(reason, "kubeconfig") {
		t.Fatalf("failure reason must point to the missing credential: %q", reason)
	}
}

func TestRunNodePipelineSkipsWhenBreakerTripped(t *testing.T) {
	// 熔断是**批次内**的：这里直接把计数器推到阈值，再看一台新机器会怎么被对待。
	// 它必须是"跳过"而不是"失败"——没轮到的机器不该污染成功率，也不该继续推高计数。
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	b := &batch{
		spec:     BatchSpec{ID: "b-brk", FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []batchNode{{Entry: testName, MachineID: testMachineID}}},
		window:   newSemaphore(1),
		creds:    newBatchCreds(),
		breaker:  newBreaker(),
		progress: []nodeProgress{{node: batchNode{Entry: testName, MachineID: testMachineID}, state: "pending"}},
	}
	for i := 0; i < breakerThreshold; i++ {
		b.breaker.recordB("node-"+string(rune('a'+i)), false, f.now)
	}
	got := f.srv.runNodePipeline(ctx, b, b.spec.Nodes[0], []contract.Action{contract.ActionCutover})
	if got != outcomeSkipped {
		t.Fatalf("new machines should be skipped while the breaker is open, got %v", got)
	}
	snap := b.snapshot()
	if snap.GetNodes()[0].GetState() != "skipped" {
		t.Fatalf("node state = %q, want skipped", snap.GetNodes()[0].GetState())
	}
	if !contains(snap.GetNodes()[0].GetReason(), "circuit breaker tripped") {
		t.Fatalf("the reason must say the breaker blocked it: %q", snap.GetNodes()[0].GetReason())
	}
	// 决策拍采的 facts 是一条**真发生过的**动作（记在进度里是对的）；
	// 被熔断拦下的 cutover 则不该有任何记录。
	for _, a := range snap.GetNodes()[0].GetActions() {
		if a.GetAction() == wire.Action_CUTOVER {
			t.Fatal("a cutover blocked by the breaker must have no action record (it was never dispatched)")
		}
	}
	// 窗口许可必须还回去：跳过的机器若占着许可，后面的机器会被它锁死。
	if len(b.window.slots) != 0 {
		t.Fatalf("window slots must be returned when skipping, still holding %d", len(b.window.slots))
	}
	if n, _, _ := b.breaker.state(); n != breakerThreshold {
		t.Fatalf("skipping must not change the breaker count, got %d", n)
	}
}

// stubTokenWriter 把"向目标集群签发/删除引导 token"换成替身。
func stubTokenWriter(f *fixture) *fakeTokenWriter {
	tw := &fakeTokenWriter{}
	f.srv.tokenWriter = func(string) (clusterTokenWriter, error) { return tw, nil }
	return tw
}

// stubGatePasses 让门禁这一关在单测里放行。
//
// 门禁本身（20 多条形态判据）在 internal/gate 里有自己的测试；这一层要测的是
// "门禁说有问题的机器不许往前"，那条用一个假的问题清单来测（见 decide_test.go）。
func stubGatePasses(f *fixture) {
	f.srv.gateFails = func(nodefacts.Facts, string, string) []string { return nil }
}

// stubRuntimeFetch 把"现取运行时配置"换成"控制面上没有 certs.d"这一种结果。
func stubRuntimeFetch(f *fixture) {
	f.srv.runtimeFetch = func(context.Context, string) (runtimeSnapshot, error) {
		return runtimeSnapshot{Runtime: nil, Ignored: []string{"etc/containerd/certs.d (absent on the control plane)"}}, nil
	}
}

// stubSourceCluster 让"读源集群 Node"这条判据可用：夹具里没有真集群 API，
// 而含 cutover/join 的批次**必须**过冷却（判据是源集群里 Node 的年龄）。
// 这里给一台"5 小时前就加入源集群"的 Node，于是冷却放行。
func stubSourceCluster(f *fixture) {
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		return fakeNodes{nodes: map[string]*corev1.Node{
			testName: nodeAt(testName, "192.0.2.9", f.now, 5*time.Hour),
		}}, nil
	}
}

func TestBatchBreakerSkipsInsteadOfFailing(t *testing.T) {
	// 直接驱动批次内的熔断：第 3 台机器应当被"跳过"（不是失败），
	// 且跳过不增加熔断计数（否则熔断一旦触发就自我强化）。
	b := &batch{spec: BatchSpec{ID: "b-brk"}, creds: newBatchCreds(), breaker: newBreaker()}
	b.progress = []nodeProgress{{node: batchNode{Entry: "node-a"}, state: "pending"}, {node: batchNode{Entry: "node-b"}, state: "pending"}}
	f := newFixture(t)
	for i := 0; i < breakerThreshold; i++ {
		b.breaker.recordB("node-"+string(rune('a'+i)), false, f.now)
	}
	if ok, _ := b.breaker.allowWindow(); ok {
		t.Fatal("must pause admission after 2 consecutive failures")
	}
	f.srv.recordSyntheticSkip(b, batchNode{Entry: "node-c", MachineID: testMachineID}, "circuit breaker tripped")
	snap := b.snapshot()
	for _, n := range snap.GetNodes() {
		if n.GetNode() == "node-c" && n.GetState() != "skipped" {
			t.Fatalf("a machine blocked by the breaker should be skipped: %+v", n)
		}
	}
	if n, _, _ := b.breaker.state(); n != breakerThreshold {
		t.Fatalf("skipping must not change the breaker count, got %d", n)
	}
	// 跳过的机器**不产生动作记录**（那个动作压根没被派发）。
	for _, n := range snap.GetNodes() {
		if n.GetNode() == "node-c" && len(n.GetActions()) != 0 {
			t.Fatalf("skipping must not create action records: %+v", n.GetActions())
		}
	}
}

// TestCiliumIPAMFailureMarksVerifyFailed：verify 动作本身通过之后，hub 还要判目标集群侧
// 的 Cilium IPAM 归属。地址块不在目标池内时，验收必须失败，而不是报"全部成功"。
func TestCiliumIPAMFailureMarksVerifyFailed(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	agent.facts = nodeFactsTargetMember()
	agent.verify = contract.VerifyResult{Checks: []contract.CheckResult{
		{Name: "ca-fingerprint", OK: true, Detail: "matches"},
	}}
	f.srv.ciliumCheck = func(context.Context, string, string) []string {
		return []string{"Cilium IPAM block 10.244.11.0/24 is not inside cluster pool 10.244.0.0/13"}
	}

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_VERIFY},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail when the Cilium IPAM check fails, got %q", snap.GetState())
	}
	n := snap.GetNodes()[0]
	if !contains(n.GetReason(), "Cilium IPAM") {
		t.Fatalf("failure reason must name the Cilium IPAM problem: %q", n.GetReason())
	}
}

// TestGPUWarningAppearsInBatchReport：GPU 风险必须进报告，而不是只留在日志里。
// 目标集群没有 GPU 供给方时，搬完节点会静默降级为无 GPU——这条警告要让读报告的人看见。
func TestGPUWarningAppearsInBatchReport(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	agent.facts = nodeFactsTargetMember()
	f.srv.gpuWarnings = func(context.Context, string, nodefacts.Facts) []string {
		return []string{"target cluster has no GPU provider: nvidia.com/gpu will not return after the move"}
	}

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_CUTOVER, wire.Action_JOIN, wire.Action_VERIFY},
	})
	n := snap.GetNodes()[0]
	if !contains(strings.Join(n.GetWarnings(), "; "), "no GPU provider") {
		t.Fatalf("GPU warning must be in the batch report, got: %v", n.GetWarnings())
	}
}

// ── P4：窗口许可归还（T6）、多机熔断（T8）、批次 skipped（T9） ──

func (a *recordingAgent) failWith(action contract.Action, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failOn[action] = err
}

func (a *recordingAgent) setHook(fn func(contract.Action)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hook = fn
}

// assertWindowPoolFree 断言许可池满额可用：无残留占用，且真的能再取到一张（超时 2 秒，不挂死）。
// 容量为 width 的通道里一个都没有 = 全部空闲，所以 len == 0 即满额。
func assertWindowPoolFree(t *testing.T, b *batch) {
	t.Helper()
	if held := len(b.window.slots); held != 0 {
		t.Fatalf("window permits still held: %d of %d", held, b.window.width)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !b.window.acquire(ctx) {
		t.Fatal("pool is free but a permit cannot be taken")
	}
	b.window.release()
}

// TestWindowPermitReturnedAfterPhaseBFailure（T6）：B 段失败、装配失败或 ctx 取消后，窗口许可必须归还。
// 防的是 runNodePipeline 里那道 defer 被挪走：一台卡住就锁死整批（既有测试只覆盖了"跳过"路径）。
func TestWindowPermitReturnedAfterPhaseBFailure(t *testing.T) {
	cut, jn := contract.ActionCutover, contract.ActionJoin
	refuse := errors.New("refused by node (test)")
	failAt := func(act contract.Action) func(*fixture, *recordingAgent, context.CancelFunc) {
		return func(_ *fixture, a *recordingAgent, _ context.CancelFunc) { a.failWith(act, refuse) }
	}
	healAt := func(act contract.Action) func(*fixture, *recordingAgent) {
		return func(_ *fixture, a *recordingAgent) { a.failWith(act, nil) }
	}
	noCred := func(f *fixture, _ *recordingAgent, _ context.CancelFunc) {
		f.srv.tokenWriter = func(string) (clusterTokenWriter, error) { return nil, refuse }
	}
	healCred := func(f *fixture, _ *recordingAgent) { stubTokenWriter(f) }
	both := []contract.Action{cut, jn}
	cases := []struct {
		name           string
		actions        []contract.Action
		arrange        func(*fixture, *recordingAgent, context.CancelFunc)
		heal           func(*fixture, *recordingAgent)
		watch          contract.Action
		wantDispatched int
		wantNode       string
	}{
		{"cutover refused by the node", both, failAt(cut), healAt(cut), cut, 1, "failed"},
		{"join refused after cutover succeeded", both, failAt(jn), healAt(jn), jn, 1, "failed"},
		{"cutover assembly fails (no window credential): nothing dispatched", both, noCred, healCred, cut, 0, "failed"},
		{"standalone join assembly fails: nothing dispatched", []contract.Action{jn}, noCred, healCred, jn, 0, "failed"},
		{"batch ctx cancelled while cutover is in flight", both,
			func(_ *fixture, a *recordingAgent, cancelRun context.CancelFunc) {
				a.failWith(cut, refuse)
				a.setHook(func(act contract.Action) {
					if act == cut {
						cancelRun()
					}
				})
			},
			func(_ *fixture, a *recordingAgent) { a.failWith(cut, nil); a.setHook(nil) },
			cut, 1, "unknown"}, // 派发途中取消 = 结果未知（契约 §3.5），不是失败
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			agent := newRecordingAgent()
			f.connectAgent(t, ctx, agent)
			stubGatePasses(f)
			stubTokenWriter(f)
			runCtx, cancelRun := context.WithCancel(ctx)
			defer cancelRun()
			node := batchNode{Entry: testName, MachineID: testMachineID, Name: testName}
			// Concurrency 1：窗口只有一个许可，任何一次漏还都会让下一次取许可卡住。
			b, err := f.srv.batches.create(BatchSpec{ID: "b-t6", FromCluster: "cluster-a", ToCluster: "cluster-b",
				Nodes: []batchNode{node}, Actions: c.actions, Concurrency: 1})
			if err != nil {
				t.Fatalf("create batch: %v", err)
			}
			c.arrange(f, agent, cancelRun)
			if got := f.srv.runNodePipeline(runCtx, b, node, c.actions); got != outcomeFailed {
				t.Fatalf("first run = %v, want outcomeFailed", got)
			}
			if n := agent.callCount(c.watch); n != c.wantDispatched {
				t.Fatalf("%s dispatched %d times, want %d", c.watch, n, c.wantDispatched)
			}
			if st := b.snapshot().GetNodes()[0].GetState(); st != c.wantNode {
				t.Fatalf("node state = %q, want %q", st, c.wantNode)
			}
			assertWindowPoolFree(t, b)
			// 撤掉故障后同一台再跑：许可若漏还，这里会在 5 秒超时后失败，而不是悄悄通过。
			c.heal(f, agent)
			ctx2, cancel2 := context.WithTimeout(ctx, 5*time.Second)
			defer cancel2()
			if got := f.srv.runNodePipeline(ctx2, b, node, c.actions); got != outcomeDone {
				t.Fatalf("run after healing = %v, want outcomeDone", got)
			}
		})
	}
}

// pipelineNodes 是多机用例的三台机器（node-a 复用 testMachineID）。
var pipelineNodes = []struct{ id, name string }{
	{testMachineID, testName},
	{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "node-b"},
	{"cccccccccccccccccccccccccccccccc", "node-c"},
}

// connectNode 是 connectAgent 的多机版（connectAgent 只认 testMachineID）。
func (f *fixture) connectNode(t *testing.T, ctx context.Context, machineID string, h contract.ActionHandler) {
	t.Helper()
	if _, _, err := f.srv.IssueEnrollmentToken(machineID, false); err != nil {
		t.Fatalf("issue credential for %s: %v", machineID, err)
	}
	kp := f.newKeyPair(t, machineID)
	pre, err := f.dialNoCert(ctx)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	enr, err := wire.NewNodeAgentClient(pre).Enroll(ctx, &wire.EnrollRequest{
		MachineId: machineID, Token: mustTokenFile(t, f.tokensDir, machineID).Token, CsrPem: kp.csrPEM})
	_ = pre.Close()
	if err != nil {
		t.Fatalf("Enroll(%s) failed: %v", machineID, err)
	}
	conn, err := f.dialWithCert(ctx, enr.GetClientCertPem(), kp)
	if err != nil {
		t.Fatalf("dial with cert failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := wire.NewNodeAgentClient(conn)
	req := helloRequest()
	req.MachineId = machineID
	if _, err := client.Hello(ctx, req); err != nil {
		t.Fatalf("Hello(%s) failed: %v", machineID, err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("open action stream (%s): %v", machineID, err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, h) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(machineID)
		return ok && v.HasChannel
	}, "waiting for action stream of "+machineID)
}

// newMultiNodeFixture 上线三台假 agent（node-b / node-c 也登记进预入网名单），按节点名返回。
func newMultiNodeFixture(t *testing.T, ctx context.Context) (*fixture, map[string]*recordingAgent) {
	t.Helper()
	f := newFixtureWith(t, func(c *rolecfg.Hub) {
		for _, nd := range pipelineNodes[1:] {
			c.Identity.Enrolled = append(c.Identity.Enrolled, rolecfg.Node{MachineID: nd.id, Name: nd.name})
		}
	})
	agents := map[string]*recordingAgent{}
	for _, nd := range pipelineNodes {
		agents[nd.name] = newRecordingAgent()
		f.connectNode(t, ctx, nd.id, agents[nd.name])
	}
	return f, agents
}

// stubSourceMembers 让源集群里登记着这些 Node（5 小时前加入，冷却放行）。
func stubSourceMembers(f *fixture, names ...string) {
	nodes := map[string]*corev1.Node{}
	for _, n := range names {
		nodes[n] = nodeAt(n, "192.0.2.9", f.now, 5*time.Hour)
	}
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodes{nodes: nodes}, nil }
}

// TestTwoRealCutoverFailuresTripBreakerAndSkipThird（T8）：不预埋熔断计数，三台真的走 Submit → 窗口。
// cutover 在每台上都回失败：前两台是真失败，第三台被熔断拦下（skipped、无 B 段记录、cutover 不到它），
// 熔断计数停在 2（跳过不加计数）。窗口宽 1，结局与谁先拿到许可无关。
func TestTwoRealCutoverFailuresTripBreakerAndSkipThird(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f, agents := newMultiNodeFixture(t, ctx)
	for _, a := range agents {
		a.failWith(contract.ActionCutover, errors.New("cutover refused by node (test)"))
	}
	stubGatePasses(f)
	stubTokenWriter(f)
	stubSourceMembers(f, testName, "node-b", "node-c")

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b", Nodes: []string{testName, "node-b", "node-c"},
		Actions: []wire.Action{wire.Action_CUTOVER, wire.Action_JOIN}, Concurrency: 1,
	})
	if snap.GetState() != "failed" {
		t.Fatalf("batch state = %q, want failed", snap.GetState())
	}
	var skipped *wire.NodeProgress
	failed := 0
	for _, n := range snap.GetNodes() {
		switch n.GetState() {
		case "failed":
			failed++
		case "skipped":
			skipped = n
		default:
			t.Fatalf("node %s state = %q, want failed or skipped", n.GetNode(), n.GetState())
		}
	}
	if failed != breakerThreshold || skipped == nil {
		t.Fatalf("want %d failed and 1 skipped, got %d failed (skipped: %v): %+v", breakerThreshold, failed, skipped != nil, snap.GetNodes())
	}
	if !contains(skipped.GetReason(), "circuit breaker tripped") {
		t.Fatalf("skipped reason must name the breaker: %q", skipped.GetReason())
	}
	for _, a := range skipped.GetActions() {
		if a.GetAction() == wire.Action_CUTOVER || a.GetAction() == wire.Action_JOIN {
			t.Fatalf("a breaker-blocked node must have no phase-B record: %+v", a)
		}
	}
	if n := agents[skipped.GetNode()].callCount(contract.ActionCutover); n != 0 {
		t.Fatalf("skipped node %s received cutover %d times, want 0", skipped.GetNode(), n)
	}
	total := 0
	for _, a := range agents {
		total += a.callCount(contract.ActionCutover)
	}
	if total != breakerThreshold {
		t.Fatalf("cutover dispatched %d times in total, want %d", total, breakerThreshold)
	}
	b, ok := f.srv.batches.get(snap.GetBatchId())
	if !ok {
		t.Fatal("batch missing from registry")
	}
	if n, tripped, _ := b.breaker.state(); n != breakerThreshold || !tripped {
		t.Fatalf("breaker consecutive=%d tripped=%v, want %d/true (a skip must not add to the count)", n, tripped, breakerThreshold)
	}
	assertWindowPoolFree(t, b)
}

// TestBatchIsSkippedWhenEveryNodeIsHeldBack（T9）：全部节点被熔断拦下、一台都没进窗口 → 批次 skipped（契约 §3.4）。
// 负载门禁那一路的批次级 skipped 已由 TestSourceWorkloadGateIsWiredIntoDecision 断言，这里不重复。
func TestBatchIsSkippedWhenEveryNodeIsHeldBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f, agents := newMultiNodeFixture(t, ctx)
	stubGatePasses(f)
	both := []contract.Action{contract.ActionCutover, contract.ActionJoin}
	b, err := f.srv.batches.create(BatchSpec{ID: "b-t9", FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes: []batchNode{{Entry: testName, MachineID: testMachineID, Name: testName},
			{Entry: "node-b", MachineID: pipelineNodes[1].id, Name: "node-b"}},
		Actions: both, Concurrency: 1})
	if err != nil {
		t.Fatalf("create batch: %v", err)
	}
	// 直接打开熔断：本用例只关心"全部被拦下"时的批次结论。
	for i := 0; i < breakerThreshold; i++ {
		b.breaker.recordB("node-prev", false, f.now)
	}
	f.srv.runBatch(b, both)
	snap := b.snapshot()
	if snap.GetState() != "skipped" {
		t.Fatalf("batch state = %q, want skipped (nothing entered the window, nothing failed): %+v", snap.GetState(), snap.GetNodes())
	}
	for _, n := range snap.GetNodes() {
		if n.GetState() != "skipped" {
			t.Fatalf("node %s state = %q, want skipped", n.GetNode(), n.GetState())
		}
	}
	for name, a := range agents {
		if got := a.callCount(contract.ActionCutover); got != 0 {
			t.Fatalf("%s received cutover %d times while the breaker is open", name, got)
		}
	}
}

// ── verify 的 Cilium 判据：等待 cilium-agent 注册 CiliumNode（只对"尚未注册"等待） ──

// fakeCilium 是 Cilium 判据的假读取器：
//   - notFoundFor：前 N 次读 CiliumNode 返回"对象不存在"（= cilium-agent 尚未注册）；
//   - err：非 nil 时每次读 CiliumNode 都返回它（例如 RBAC 拒绝）；
//   - node / pool：之后返回的合法值；onRead 在每次读取时调用（用来在某一次读取时取消 ctx）。
type fakeCilium struct {
	mu          sync.Mutex
	notFoundFor int
	err         error
	node        cluster.CiliumNodeInfo
	pool        cluster.CiliumPool
	reads       int
	onRead      func()
}

func (f *fakeCilium) CiliumNode(_ context.Context, _ string) (cluster.CiliumNodeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.onRead != nil {
		f.onRead()
	}
	if f.err != nil {
		return cluster.CiliumNodeInfo{}, f.err
	}
	if f.reads <= f.notFoundFor {
		return cluster.CiliumNodeInfo{}, nil
	}
	return f.node, nil
}

func (f *fakeCilium) CiliumPool(context.Context) (cluster.CiliumPool, error) { return f.pool, nil }

func (f *fakeCilium) reader(string) (ciliumReader, error) { return f, nil }

func (f *fakeCilium) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// healthyCilium 是一台落在池内、掩码一致的合法 CiliumNode 与池（真机形态：/13 池、每节点 /24）。
func healthyCilium() (cluster.CiliumNodeInfo, cluster.CiliumPool) {
	return cluster.CiliumNodeInfo{Exists: true, IPAMPodCIDRs: []string{"10.244.11.0/24"}},
		cluster.CiliumPool{IPAM: "cluster-pool", CIDR: "10.244.0.0/13", MaskSize: 24}
}

// shortenCiliumWait 把等待上限与间隔换成测试用的短值（包内变量，测试结束还原；本包不并行）。
func shortenCiliumWait(t *testing.T, wait, poll time.Duration) {
	t.Helper()
	oldWait, oldPoll := ciliumRegisterWait, ciliumRegisterPoll
	ciliumRegisterWait, ciliumRegisterPoll = wait, poll
	t.Cleanup(func() { ciliumRegisterWait, ciliumRegisterPoll = oldWait, oldPoll })
}

// runCiliumVerify 跑一台"只有 verify"的批次，接上假读取器与真实判据，返回批次快照。
func runCiliumVerify(t *testing.T, f *fixture, cil *fakeCilium) *wire.BatchStatus {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	agent := newRecordingAgent()
	f.connectAgent(t, ctx, agent)
	stubGatePasses(f)
	stubSourceCluster(f)
	agent.facts = nodeFactsTargetMember()
	agent.verify = contract.VerifyResult{Checks: []contract.CheckResult{
		{Name: "ca-fingerprint", OK: true, Detail: "matches"},
	}}
	f.srv.ciliumReaders = cil.reader
	f.srv.ciliumCheck = f.srv.cachedCiliumCheck
	return f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_VERIFY},
	})
}

// TestVerifyWaitsForCiliumNodeRegistration：join 后 cilium-agent 还没注册 CiliumNode 是常态，
// 前几次读"不存在"不能判死；它出现之后验收应当通过。
func TestVerifyWaitsForCiliumNodeRegistration(t *testing.T) {
	shortenCiliumWait(t, 5*time.Second, 2*time.Millisecond)
	f := newFixture(t)
	node, pool := healthyCilium()
	cil := &fakeCilium{notFoundFor: 3, node: node, pool: pool}
	snap := runCiliumVerify(t, f, cil)
	if snap.GetState() != "succeeded" {
		t.Fatalf("batch must succeed once cilium-agent registers the node, got %q", snap.GetState())
	}
	if n := snap.GetNodes()[0]; n.GetState() != "done" {
		t.Fatalf("node must be done, got %+v", n)
	}
	if got := cil.readCount(); got != 4 {
		t.Fatalf("verify must re-read CiliumNode until it appears: want 4 reads (3 not yet + 1 registered), got %d", got)
	}
}

// TestVerifyFailsWhenCiliumNodeNeverRegisters：等满上限仍未注册，才判失败，且原因写明等了多久。
func TestVerifyFailsWhenCiliumNodeNeverRegisters(t *testing.T) {
	shortenCiliumWait(t, 60*time.Millisecond, 2*time.Millisecond)
	f := newFixture(t)
	node, pool := healthyCilium()
	cil := &fakeCilium{notFoundFor: 1 << 30, node: node, pool: pool}
	snap := runCiliumVerify(t, f, cil)
	if snap.GetState() != "failed" {
		t.Fatalf("batch must fail when the node never registers, got %q", snap.GetState())
	}
	reason := snap.GetNodes()[0].GetReason()
	if !contains(reason, "not registered") || !contains(reason, "after waiting 60ms") {
		t.Fatalf("reason must say the node stayed unregistered for the whole wait: %q", reason)
	}
	if got := cil.readCount(); got < 2 {
		t.Fatalf("must poll more than once before giving up, got %d read(s)", got)
	}
}

// TestVerifyDoesNotWaitOnRealMismatch：块不在池内、掩码不一致是真的不一致，立即失败，不等待。
func TestVerifyDoesNotWaitOnRealMismatch(t *testing.T) {
	cases := []struct{ name, block string }{
		{"block outside pool", "10.50.11.0/24"},
		{"mask mismatch", "10.244.11.0/25"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shortenCiliumWait(t, 5*time.Second, 2*time.Millisecond)
			f := newFixture(t)
			node, pool := healthyCilium()
			node.IPAMPodCIDRs = []string{c.block}
			cil := &fakeCilium{node: node, pool: pool}
			snap := runCiliumVerify(t, f, cil)
			if snap.GetState() != "failed" {
				t.Fatalf("a real mismatch must fail the batch, got %q", snap.GetState())
			}
			if reason := snap.GetNodes()[0].GetReason(); !contains(reason, "does not belong to target pool") {
				t.Fatalf("reason must name the IPAM mismatch: %q", reason)
			}
			if got := cil.readCount(); got != 1 {
				t.Fatalf("a real mismatch must not be re-read: want 1 read, got %d", got)
			}
		})
	}
}

// TestVerifyLogsCiliumFailureReason：Cilium 判据让节点失败时，hub 日志必须写出节点、批次与原因。
// 真机来由：verify 节点侧已 succeeded，hub 改判失败却没有任何日志，运维只能从批次报告里猜。
func TestVerifyLogsCiliumFailureReason(t *testing.T) {
	cases := []struct {
		name string
		cil  func() *fakeCilium
		want string
	}{
		{"never registered", func() *fakeCilium {
			node, pool := healthyCilium()
			return &fakeCilium{notFoundFor: 1 << 30, node: node, pool: pool}
		}, "not registered"},
		{"real mismatch", func() *fakeCilium {
			node, pool := healthyCilium()
			node.IPAMPodCIDRs = []string{"10.50.11.0/24"}
			return &fakeCilium{node: node, pool: pool}
		}, "does not belong to target pool"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shortenCiliumWait(t, 60*time.Millisecond, 2*time.Millisecond)
			f := newFixture(t)
			lg := &levelLog{}
			f.srv.log = lg
			snap := runCiliumVerify(t, f, c.cil())
			var hit *logRecord
			for _, r := range lg.snapshot() {
				if r.level == "warn" && r.kv["batchId"] == snap.GetBatchId() {
					r := r
					hit = &r
					break
				}
			}
			if hit == nil {
				t.Fatalf("a Cilium failure must leave a warn log naming the batch; got %+v", lg.snapshot())
			}
			if hit.kv["node"] != testName {
				t.Fatalf("warn log must name the node: %+v", hit.kv)
			}
			if reason, _ := hit.kv["reason"].(string); !contains(reason, c.want) {
				t.Fatalf("warn log must carry the failure reason %q: %+v", c.want, hit.kv)
			}
		})
	}
}

// TestVerifyDoesNotWaitOnUnreadableCilium：读取出错（非"不存在"）不属于"尚未注册"，立即失败。
func TestVerifyDoesNotWaitOnUnreadableCilium(t *testing.T) {
	shortenCiliumWait(t, 5*time.Second, 2*time.Millisecond)
	cil := &fakeCilium{err: errors.New("forbidden: cannot get resource ciliumnodes in API group cilium.io")}
	s := &Server{log: &levelLog{}, ciliumReaders: cil.reader}
	problems := s.cachedCiliumCheck(context.Background(), "cluster-b", testName)
	if len(problems) != 1 || !contains(problems[0], "cannot read CiliumNode") {
		t.Fatalf("an unreadable CiliumNode must fail with a read error: %v", problems)
	}
	if got := cil.readCount(); got != 1 {
		t.Fatalf("a read error must not be retried: want 1 read, got %d", got)
	}
}

// TestVerifyStopsWaitingWhenContextCancelled：ctx 取消后等待立即结束，不再读、不报"未注册"。
func TestVerifyStopsWaitingWhenContextCancelled(t *testing.T) {
	shortenCiliumWait(t, 10*time.Second, 2*time.Millisecond) // 若不响应取消，这里会等满 10 秒
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node, pool := healthyCilium()
	cil := &fakeCilium{notFoundFor: 1 << 30, node: node, pool: pool, onRead: cancel}
	s := &Server{log: &levelLog{}, ciliumReaders: cil.reader}
	start := time.Now()
	problems := s.cachedCiliumCheck(ctx, "cluster-b", testName)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancellation must end the wait at once, took %s", elapsed)
	}
	if len(problems) != 1 || !contains(problems[0], "context canceled") || contains(problems[0], "after waiting") {
		t.Fatalf("a cancelled wait must surface the ctx error, not claim the wait ran out: %v", problems)
	}
	if got := cil.readCount(); got != 1 {
		t.Fatalf("no read after cancellation: want 1 read, got %d", got)
	}
}
