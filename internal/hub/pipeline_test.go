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
		return nil, errors.New("未知动作")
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
		t.Fatalf("拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := wire.NewNodeAgentClient(conn)
	if _, err := client.Hello(ctx, helloRequest()); err != nil {
		t.Fatalf("Hello 失败: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("开动作流失败: %v", err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, h) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel
	}, "等待动作流建立")
	return client
}

// submit 提交一个批次并等它跑完，返回批次快照。
func (f *fixture) submitAndWait(t *testing.T, ctx context.Context, req *wire.SubmitRequest) *wire.BatchStatus {
	t.Helper()
	req.ClientVersion = version.Version
	req.ProtocolVersion = version.CurrentProtocol().String()
	resp, err := f.srv.Submit(ctx, req)
	if err != nil {
		t.Fatalf("Submit 失败: %v", err)
	}
	if resp.GetAccepted() == 0 {
		t.Fatalf("批次未被受理: %+v", resp.GetSkipped())
	}
	waitFor(t, func() bool {
		b, ok := f.srv.batches.get(resp.GetBatchId())
		return ok && !b.isRunning()
	}, "批次应当跑完")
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
		{Name: "ca-fingerprint", OK: true, Detail: "对得上"},
		{Name: "kubelet-server", OK: false, Detail: "kubelet 连的不是期望的 API 入口"},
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
		t.Fatalf("批次状态 = %q，期望 failed（一条 FAIL 的验收不能被报成成功：%+v）", snap.GetState(), snap)
	}
	node := snap.GetNodes()[0]
	if node.GetState() != "failed" {
		t.Fatalf("节点状态 = %q，期望 failed", node.GetState())
	}
	reason := node.GetReason()
	if !strings.Contains(reason, "kubelet-server") || !strings.Contains(reason, "acceptance did not pass") {
		t.Fatalf("失败原因要点明是哪一条检查项没过，实际: %q", reason)
	}
	if strings.Contains(reason, "ca-fingerprint") {
		t.Fatalf("通过了的检查项不该进失败原因，实际: %q", reason)
	}
	// 动作进度里那一条 verify 也必须记成 failed（不是 succeeded）。
	var sawVerifyFailed bool
	for _, a := range node.GetActions() {
		if a.GetAction() == wire.Action_VERIFY && a.GetState() == "failed" {
			sawVerifyFailed = true
		}
	}
	if !sawVerifyFailed {
		t.Fatalf("verify 的进度状态应当是 failed，实际: %+v", node.GetActions())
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
		t.Fatalf("批次状态 = %q，期望 succeeded（%+v）", snap.GetState(), snap)
	}
	if len(snap.GetNodes()) != 1 || snap.GetNodes()[0].GetState() != "done" {
		t.Fatalf("节点进度 = %+v", snap.GetNodes())
	}

	// 顺序必须是定的：窗口内只能向前。
	wantOrder := []contract.Action{contract.ActionFacts, contract.ActionPrep,
		contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}
	agent.mu.Lock()
	gotOrder := append([]contract.Action(nil), agent.order...)
	agent.mu.Unlock()
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("动作序列 = %v，期望 %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("第 %d 个动作 = %v，期望 %v（顺序是信息）", i, gotOrder[i], wantOrder[i])
		}
	}

	// 参数逐条核对（解出来的领域结构体）。
	// prep：运行时配置取不到集群文件，但**不该**因此失败——目标集群没有 certs.d 时
	// 是 nil（"本批次不带运行时配置"），见 runtimeconfig.go 与 prep 的契约。
	if args, ok := agent.got(contract.ActionPrep); !ok {
		t.Fatal("prep 参数没到节点")
	} else if _, ok := args.(contract.PrepArgs); !ok {
		t.Fatalf("prep 参数类型 = %T，期望 contract.PrepArgs", args)
	}
	// cutover：目标集群引用 + 源集群 API 主机 + 一张完整的 JoinSpec。
	cut, ok := agent.got(contract.ActionCutover)
	if !ok {
		t.Fatal("cutover 参数没到节点")
	}
	cargs, ok := cut.(contract.CutoverArgs)
	if !ok {
		t.Fatalf("cutover 参数类型 = %T", cut)
	}
	if cargs.To.Name != "cluster-b" || cargs.To.APIServer != "192.0.2.2" || len(cargs.To.ControlPlanes) != 1 {
		t.Fatalf("To = %+v", cargs.To)
	}
	if cargs.OldCP != "192.0.2.1" {
		t.Fatalf("OldCP = %q，期望源集群的 apiserver（门禁用它判「我现在连的是不是源集群」）", cargs.OldCP)
	}
	if cargs.Join == nil {
		t.Fatal("cutover 必须带 Join 凭据（窗口内唯一一次把凭据交给节点的方式）")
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
		t.Fatalf("token 形态不对: %q", cargs.Join.Token)
	}
	// join：同批次有 cutover → **不带凭据**（节点本地 0600 的 join-spec.json 就是来源）。
	jn, ok := agent.got(contract.ActionJoin)
	if !ok {
		t.Fatal("join 参数没到节点")
	}
	jargs, _ := jn.(contract.JoinArgs)
	if jargs.Spec.Token != "" || jargs.Spec.URL != "" {
		t.Fatalf("join 不该重复下发凭据（少一次传输 = 少一次泄露机会）：%+v", jargs.Spec)
	}
	// verify：只带期望值，且 API 入口必须是**节点本地**入口。
	ver, ok := agent.got(contract.ActionVerify)
	if !ok {
		t.Fatal("verify 参数没到节点")
	}
	vargs, _ := ver.(contract.VerifyArgs)
	if vargs.Expect.APIServer != nodeLocalAPIServer {
		t.Fatalf("verify 期望的 API 入口 = %q，期望 %q（下发控制面 IP 会得到假失败）",
			vargs.Expect.APIServer, nodeLocalAPIServer)
	}
	if vargs.Expect.CAFingerprint != testClusterBFingerprint {
		t.Fatalf("verify 期望的 CA 指纹 = %q", vargs.Expect.CAFingerprint)
	}
	if vargs.PullImages {
		t.Fatal("PullImages 默认必须是 false")
	}

	// 整批只签一张 token，批次结束后删掉（窗口凭据的存活范围就是窗口）。
	created, deleted := tw.tokens()
	if len(created) != 1 {
		t.Fatalf("整批应当只签一张 token，实际 %d 张：%v", len(created), created)
	}
	if len(deleted) != 1 {
		t.Fatalf("批次结束必须删掉 token，实际删了 %d 张：%v", len(deleted), deleted)
	}
	if !contains(created[0], "nodeferry 批次") {
		t.Fatalf("token 描述要能认领是哪一批留下的: %q", created[0])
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
		t.Fatalf("批次状态 = %q", snap.GetState())
	}
	jn, _ := agent.got(contract.ActionJoin)
	jargs, _ := jn.(contract.JoinArgs)
	if jargs.Spec.Token == "" || jargs.Spec.CACertHash == "" || jargs.Spec.URL == "" {
		t.Fatalf("单独下发 join 必须带完整凭据: %+v", jargs.Spec)
	}
	created, deleted := tw.tokens()
	if len(created) != 1 || len(deleted) != 1 {
		t.Fatalf("单独 join 也要签一张并在批次结束删掉：created=%v deleted=%v", created, deleted)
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
		t.Fatalf("批次应当成功（cutover 被裁、join 自带凭据），实际 %q（%+v）", snap.GetState(), snap)
	}
	if got := agent.callCount(contract.ActionCutover); got != 0 {
		t.Fatalf("cutover 被裁掉了，不该被派发，实际派发 %d 次", got)
	}
	jn, ok := agent.got(contract.ActionJoin)
	if !ok {
		t.Fatal("join 参数没到节点")
	}
	jargs, _ := jn.(contract.JoinArgs)
	if jargs.Spec.Token == "" || jargs.Spec.URL == "" {
		t.Fatalf("cutover 被裁掉时 hub 必须自己把凭据交给 join，实际 %+v", jargs.Spec)
	}
	if !strings.Contains(jargs.Spec.URL, ":") {
		t.Fatalf("凭据里的 URL 要是 kubeadm 端点形态，实际 %q", jargs.Spec.URL)
	}
	tw.mu.Lock()
	created := len(tw.created)
	tw.mu.Unlock()
	if created == 0 {
		t.Fatal("应当现场签发一张窗口凭据")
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
		return nil, errors.New("集群 cluster-b 的登记 kubeconfig 不在 /tmp/kubeconfig/cluster-b.conf")
	}
	stubSourceCluster(f)
	stubGatePasses(f)

	snap := f.submitAndWait(t, ctx, &wire.SubmitRequest{
		FromCluster: "cluster-a", ToCluster: "cluster-b",
		Nodes:   []string{testName},
		Actions: []wire.Action{wire.Action_CUTOVER},
	})
	if snap.GetState() != "failed" {
		t.Fatalf("拿不到窗口凭据时批次必须失败，实际 %q", snap.GetState())
	}
	// 关键：**没有派发**（不拿半份凭据去开窗口），失败原因说清是谁的问题。
	if n := agent.callCount(contract.ActionCutover); n != 0 {
		t.Fatalf("装配失败时不该派发 cutover，实际派发 %d 次", n)
	}
	reason := snap.GetNodes()[0].GetReason()
	if !contains(reason, "kubeconfig") {
		t.Fatalf("失败原因要指向缺失的凭据: %q", reason)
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
		t.Fatalf("熔断打开时新机器应当是 skipped，实际 %v", got)
	}
	snap := b.snapshot()
	if snap.GetNodes()[0].GetState() != "skipped" {
		t.Fatalf("节点状态 = %q，期望 skipped", snap.GetNodes()[0].GetState())
	}
	if !contains(snap.GetNodes()[0].GetReason(), "熔断已触发") {
		t.Fatalf("原因要说明是熔断拦下的: %q", snap.GetNodes()[0].GetReason())
	}
	// 决策拍采的 facts 是一条**真发生过的**动作（记在进度里是对的）；
	// 被熔断拦下的 cutover 则不该有任何记录。
	for _, a := range snap.GetNodes()[0].GetActions() {
		if a.GetAction() == wire.Action_CUTOVER {
			t.Fatal("被熔断拦下的 cutover 不该有动作记录（那个动作压根没被派发）")
		}
	}
	// 窗口许可必须还回去：跳过的机器若占着许可，后面的机器会被它锁死。
	if len(b.window.slots) != 0 {
		t.Fatalf("跳过时窗口许可必须归还，实际占着 %d 个", len(b.window.slots))
	}
	if n, _, _ := b.breaker.state(); n != breakerThreshold {
		t.Fatalf("跳过不该改变熔断计数，实际 %d", n)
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
	f.srv.gateFails = func(nodefacts.Facts, string) []string { return nil }
}

// stubRuntimeFetch 把"现取运行时配置"换成"控制面上没有 certs.d"这一种结果。
func stubRuntimeFetch(f *fixture) {
	f.srv.runtimeFetch = func(context.Context, string) (runtimeSnapshot, error) {
		return runtimeSnapshot{Runtime: nil, Ignored: []string{"etc/containerd/certs.d（控制面上不存在）"}}, nil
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
		t.Fatal("连续 2 台失败后必须暂停放行")
	}
	f.srv.recordSyntheticSkip(b, batchNode{Entry: "node-c", MachineID: testMachineID}, "熔断已触发")
	snap := b.snapshot()
	for _, n := range snap.GetNodes() {
		if n.GetNode() == "node-c" && n.GetState() != "skipped" {
			t.Fatalf("被熔断拦下的机器状态应当是 skipped: %+v", n)
		}
	}
	if n, _, _ := b.breaker.state(); n != breakerThreshold {
		t.Fatalf("跳过不该改变熔断计数，实际 %d", n)
	}
	// 跳过的机器**不产生动作记录**（那个动作压根没被派发）。
	for _, n := range snap.GetNodes() {
		if n.GetNode() == "node-c" && len(n.GetActions()) != 0 {
			t.Fatalf("跳过不该造动作记录: %+v", n.GetActions())
		}
	}
}
