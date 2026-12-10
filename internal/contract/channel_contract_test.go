package contract

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是 U1 「真 / 假两个实现」的同一套契约用例。
//
// 为什么同一套要跑两遍：hub（U2）的批次、并发、熔断、断连对账全部跑在替身上，
// 如果替身比真实现"宽容"或"严格"一点点，那么 U2 的绿是在替身上绿，真机上一个都不会成立。
// 所以这里只做一件事：把六个动作的完整往返用例同时钉在两个实现上——参数怎么出去、
// 结果怎么回来、失败怎么表现、actionId 怎么派生，两边必须一模一样。
//
// 真实现这一侧刻意摆出**两个角色**：hub 侧是 GRPCChannel（服务端流 + 读循环），
// agent 侧是 ServeActionChannel + 一个假的动作实现。它验证的是"流的两端合得上"，
// 而不是"某个函数自己成立"。

const testBatchID = "batch-20240506-0001"

// Received 是一次实际到达"节点侧"的请求：由服务端（或替身）记录，用来断言参数逐字段到达。
type Received struct {
	ActionID string
	Args     any
}

// fixture 把"怎么摆布被测实现"抽象出来，让用例本身与实现无关。
type fixture interface {
	Channel() NodeChannel
	// Expect 让该动作返回给定结果。
	Expect(a Action, result any)
	// ExpectErr 让该动作直接失败。
	ExpectErr(a Action, err error)
	// Received 返回该动作在节点侧收到过的请求。
	Received(a Action) []Received
}

// ---- 替身 ----

type fakeFixture struct{ ch *FakeChannel }

func (f *fakeFixture) Channel() NodeChannel          { return f.ch }
func (f *fakeFixture) Expect(a Action, res any)      { f.ch.SetResult(a, res) }
func (f *fakeFixture) ExpectErr(a Action, err error) { f.ch.SetError(a, err) }
func (f *fakeFixture) Received(a Action) []Received {
	var out []Received
	for _, c := range f.ch.CallsOf(a) {
		out = append(out, Received{ActionID: c.ActionID, Args: c.Args})
	}
	return out
}

// ---- 真实现（gRPC over bufconn）----

// agentLoop 是 agent 侧的玩法：正常玩法是 ServeActionChannel + 一个假动作实现；
// 破坏性玩法自己读写帧，用来构造"回执对不上号""一条回执都不发"这类用例。
type agentLoop func(ctx context.Context, stream wire.NodeAgent_ActionChannelClient) error

// hubStub 是 hub 侧的最小服务端：按生产路径把流交给 GRPCChannel 并跑它的读循环。
type hubStub struct {
	wire.UnimplementedNodeAgentServer
	batchID string
	ready   chan *GRPCChannel
}

func (s *hubStub) ActionChannel(stream wire.NodeAgent_ActionChannelServer) error {
	ch := NewGRPCChannel(stream, s.batchID)
	s.ready <- ch
	return ch.Run(stream.Context())
}

// recordingAgent 是 agent 侧的假动作实现：按配置返回结果，并记录收到的 actionId 与参数。
type recordingAgent struct {
	mu       sync.Mutex
	results  map[Action]any
	errs     map[Action]error
	received map[Action][]Received
}

func newRecordingAgent() *recordingAgent {
	return &recordingAgent{
		results:  make(map[Action]any),
		errs:     make(map[Action]error),
		received: make(map[Action][]Received),
	}
}

func (s *recordingAgent) RunAction(_ context.Context, req Envelope) ([]byte, error) {
	args, err := DecodeArgs(req.Action, req.Payload)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.received[req.Action] = append(s.received[req.Action], Received{ActionID: req.ActionID, Args: args})
	cfgErr := s.errs[req.Action]
	res, hasRes := s.results[req.Action]
	s.mu.Unlock()

	if cfgErr != nil {
		return nil, cfgErr
	}
	if !hasRes {
		res = ZeroResult(req.Action)
	}
	return EncodeResult(req.Action, res)
}

// newStreamFixture 把一条 bufconn 上的动作流两端都架起来。
//
// 返回 hub 侧句柄，以及"掐断 agent 侧"用的取消函数——断连语义（结果未知而不是失败）
// 只有真的把线掐了才算验过。
func newStreamFixture(t *testing.T, batchID string, loop agentLoop) (*GRPCChannel, context.CancelFunc) {
	t.Helper()

	stub := &hubStub{batchID: batchID, ready: make(chan *GRPCChannel, 1)}
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	wire.RegisterNodeAgentServer(srv, stub)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("failed to establish bufconn connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	agentCtx, cancelAgent := context.WithCancel(context.Background())
	t.Cleanup(cancelAgent)

	stream, err := wire.NewNodeAgentClient(conn).ActionChannel(agentCtx)
	if err != nil {
		t.Fatalf("failed to open ActionChannel: %v", err)
	}
	go func() { _ = loop(agentCtx, stream) }()

	select {
	case ch := <-stub.ready:
		return ch, cancelAgent
	case <-time.After(5 * time.Second):
		t.Fatal("no agent action stream within 5s")
		return nil, nil
	}
}

type grpcFixture struct {
	agent *recordingAgent
	ch    *GRPCChannel
}

func newGRPCFixture(t *testing.T, batchID string) *grpcFixture {
	t.Helper()
	agent := newRecordingAgent()
	ch, _ := newStreamFixture(t, batchID, func(ctx context.Context, stream wire.NodeAgent_ActionChannelClient) error {
		return ServeActionChannel(ctx, stream, agent)
	})
	return &grpcFixture{agent: agent, ch: ch}
}

func (f *grpcFixture) Channel() NodeChannel { return f.ch }

func (f *grpcFixture) Expect(a Action, res any) {
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.results[a] = res
}

func (f *grpcFixture) ExpectErr(a Action, err error) {
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	f.agent.errs[a] = err
}

func (f *grpcFixture) Received(a Action) []Received {
	f.agent.mu.Lock()
	defer f.agent.mu.Unlock()
	out := make([]Received, len(f.agent.received[a]))
	copy(out, f.agent.received[a])
	return out
}

// ---- 用例 ----

func TestChannelContract(t *testing.T) {
	factories := map[string]func(t *testing.T) fixture{
		"fake": func(t *testing.T) fixture { return &fakeFixture{ch: NewFakeChannel(testBatchID)} },
		"grpc": func(t *testing.T) fixture { return newGRPCFixture(t, testBatchID) },
	}
	for name, mk := range factories {
		t.Run(name, func(t *testing.T) { runChannelContract(t, mk) })
	}
}

func runChannelContract(t *testing.T, mk func(t *testing.T) fixture) {
	t.Helper()
	ctx := context.Background()
	node := sampleNode()

	t.Run("arguments reach the node side unchanged, results returned unchanged", func(t *testing.T) {
		for _, a := range AllActions {
			t.Run(string(a), func(t *testing.T) {
				f := mk(t)
				args, want := sampleArgs(a), sampleResult(a)
				f.Expect(a, want)

				got, err := callAction(ctx, f.Channel(), node, a, args)
				if err != nil {
					t.Fatalf("action %s call failed: %v", a, err)
				}
				assertSame(t, "result", want, got)

				rec := f.Received(a)
				if len(rec) != 1 {
					t.Fatalf("action %s should be received once on the node side, got %d", a, len(rec))
				}
				assertSame(t, "arguments received on the node side", args, rec[0].Args)

				if wantID := ActionID(testBatchID, node, a); rec[0].ActionID != wantID {
					t.Errorf("actionId is %q, want %q (both ends must derive it from the same source)", rec[0].ActionID, wantID)
				}
			})
		}
	})

	t.Run("when the node side has no configured result, return the action's zero value", func(t *testing.T) {
		for _, a := range AllActions {
			t.Run(string(a), func(t *testing.T) {
				f := mk(t)
				got, err := callAction(ctx, f.Channel(), node, a, sampleArgs(a))
				if err != nil {
					t.Fatalf("action %s call failed: %v", a, err)
				}
				assertSame(t, "zero-value result", ZeroResult(a), got)
			})
		}
	})

	t.Run("node-side failure becomes a call error, including the cause", func(t *testing.T) {
		f := mk(t)
		f.ExpectErr(ActionPrep, errors.New("boom: containerd failed to start"))
		if _, err := f.Channel().Prep(ctx, node, PrepArgs{}); err == nil {
			t.Fatal("should return an error when the node side fails")
		} else if !strings.Contains(err.Error(), "boom") {
			t.Errorf("the error should include the node-side cause so it can be copied directly: %v", err)
		}
	})

	t.Run("after context cancellation, no longer hand back success", func(t *testing.T) {
		f := mk(t)
		f.Expect(ActionJoin, sampleResult(ActionJoin))
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := f.Channel().Join(canceled, node, JoinArgs{}); err == nil {
			t.Error("should return an error when the context is cancelled, not a successful result")
		}
	})
}

// callAction 按动作调用对应的类型化方法。用例只提供"动作 + 参数"，由它负责落到具体签名上——
// 这样 NodeChannel 的六个签名是被真正调用过的，而不是靠编译期断言。
func callAction(ctx context.Context, ch NodeChannel, node Node, a Action, args any) (any, error) {
	switch a {
	case ActionFacts:
		return ch.Facts(ctx, node)
	case ActionPrep:
		return ch.Prep(ctx, node, args.(PrepArgs))
	case ActionCutover:
		return ch.Cutover(ctx, node, args.(CutoverArgs))
	case ActionJoin:
		return ch.Join(ctx, node, args.(JoinArgs))
	case ActionVerify:
		return ch.Verify(ctx, node, args.(VerifyArgs))
	case ActionReset:
		return ch.Reset(ctx, node, args.(ResetArgs))
	default:
		return nil, errors.New("unknown action: " + string(a))
	}
}

// TestGRPCChannelDropsUnmatchedEcho 断言"对不上号"的回执既不认领也不静默：
// 调用方等不到结果（等超时），但丢弃是有计数的。
//
// 这与"回执被改动作"不同：actionId 对不上时，hub 连它是哪个动作的回执都不知道，
// 唯一安全的动作是丢弃（契约：绝不按"这个节点刚回过一个结果"来认领）。
func TestGRPCChannelDropsUnmatchedEcho(t *testing.T) {
	cases := map[string]func(env *wire.Envelope) *wire.Envelope{
		"actionId modified": func(env *wire.Envelope) *wire.Envelope {
			return &wire.Envelope{ActionId: "batch-x/other-node/prep", Action: env.GetAction(), Payload: env.GetPayload()}
		},
		"empty envelope": func(*wire.Envelope) *wire.Envelope { return &wire.Envelope{} },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			ch, _ := newStreamFixture(t, testBatchID, replyingLoop(ActionPrep, mutate))

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := ch.Prep(ctx, sampleNode(), PrepArgs{}); err == nil {
				t.Fatal("when the receipt does not match, no result should arrive, and it must not be treated as one")
			} else if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("a mismatched receipt should be dropped and end with a caller timeout; actual error: %v", err)
			}

			if got := ch.Unmatched(); got != 1 {
				t.Errorf("%d mismatched receipts were dropped, want 1 (drops must be observable)", got)
			}
		})
	}
}

// TestGRPCChannelRejectsWrongAction 断言回执的动作名对不上时立刻报错。
func TestGRPCChannelRejectsWrongAction(t *testing.T) {
	ch, _ := newStreamFixture(t, testBatchID, replyingLoop(ActionPrep, func(env *wire.Envelope) *wire.Envelope {
		return &wire.Envelope{ActionId: env.GetActionId(), Action: wire.Action_RESET, Payload: env.GetPayload()}
	}))

	if _, err := ch.Prep(context.Background(), sampleNode(), PrepArgs{}); err == nil {
		t.Fatal("a receipt with a mismatched action should return an error, not be treated as a result")
	} else if !strings.Contains(err.Error(), "receipt action") {
		t.Errorf("the error should clearly state that the action does not match: %v", err)
	}
}

// TestGRPCChannelClosedMeansUnknown 断言断连时在途动作报"通道已关"，而不是"动作失败"。
//
// 这是整条链上最贵的一次区分（contract-identity-protocol.md §3.5）：前者说明结果未知、
// hub 只能记未知并对账；后者说明节点侧真的动过手。混为一谈会把"没跑"写成"搬坏一半"。
func TestGRPCChannelClosedMeansUnknown(t *testing.T) {
	delivered := make(chan struct{})
	ch, cancelAgent := newStreamFixture(t, testBatchID, func(ctx context.Context, stream wire.NodeAgent_ActionChannelClient) error {
		if _, err := stream.Recv(); err != nil {
			return nil
		}
		close(delivered)
		// 收到指令但不回执：模拟"下发之后断连"。
		<-ctx.Done()
		return nil
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := ch.Prep(context.Background(), sampleNode(), PrepArgs{})
		errCh <- err
	}()

	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("agent side did not receive the command within 5s")
	}
	cancelAgent()

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrChannelClosed) {
			t.Fatalf("in-flight actions on disconnect should report ErrChannelClosed (result unknown), got %v", err)
		}
		if _, isFail := err.(*ActionFailedError); isFail {
			t.Error("a disconnect must not be treated as an action failure: that would make the report write 'did not run' as 'half-moved'")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no failure from the disconnect within 5s")
	}
}

// replyingLoop 是一个只会回一帧的假 agent：收到指令就按 mutate 篡改后回一个 prep 结果。
func replyingLoop(a Action, mutate func(*wire.Envelope) *wire.Envelope) agentLoop {
	return func(_ context.Context, stream wire.NodeAgent_ActionChannelClient) error {
		env, err := stream.Recv()
		if err != nil {
			return nil
		}
		payload, err := EncodeResult(a, sampleResult(a))
		if err != nil {
			return err
		}
		frame := &wire.Envelope{ActionId: env.GetActionId(), Action: wire.Action_PREP, Payload: payload}
		if err := stream.Send(mutate(frame)); err != nil {
			return err
		}
		for {
			if _, err := stream.Recv(); err != nil {
				return nil
			}
		}
	}
}

// TestFakeChannelBehaviour 是替身自身的行为约定（真实现没有这些开关，所以不放进共享用例）。
func TestFakeChannelBehaviour(t *testing.T) {
	t.Run("SetFacts is sugar for SetResult", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		want := sampleFacts()
		ch.SetFacts(want)
		got, err := ch.Facts(context.Background(), sampleNode())
		if err != nil {
			t.Fatalf("facts failed: %v", err)
		}
		assertSame(t, "facts", want, got)
	})

	t.Run("calls are recorded faithfully", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		node := sampleNode()
		if _, err := ch.Prep(context.Background(), node, PrepArgs{}); err != nil {
			t.Fatalf("prep failed: %v", err)
		}
		if _, err := ch.Prep(context.Background(), node, PrepArgs{}); err != nil {
			t.Fatalf("prep failed: %v", err)
		}
		if got := ch.CountOf(ActionPrep); got != 2 {
			t.Errorf("prep was called %d times, want 2", got)
		}
		if got := ch.CountOf(ActionFacts); got != 0 {
			t.Errorf("facts should not be called, got %d times", got)
		}
	})

	t.Run("a wrongly typed configured result is exposed as a call failure", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		ch.SetResult(ActionPrep, ResetResult{})
		if _, err := ch.Prep(context.Background(), sampleNode(), PrepArgs{}); err == nil {
			t.Error("when the double is configured with a result of the wrong type, it should error rather than force it on the caller")
		}
	})

	t.Run("delays are interrupted by the context", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		ch.SetDelay(2 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := ch.Prep(ctx, sampleNode(), PrepArgs{}); err == nil {
			t.Error("should return an error after context timeout")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("still waited %v after timeout, meaning it did not follow the context", elapsed)
		}
	})
}

// scriptedStream 是 agent 侧的假动作流：按序交出预置帧，并记录所有回写的回执。
type scriptedStream struct {
	in   []*wire.Envelope
	sent []*wire.Envelope
}

func (s *scriptedStream) Recv() (*wire.Envelope, error) {
	if len(s.in) == 0 {
		return nil, io.EOF
	}
	f := s.in[0]
	s.in = s.in[1:]
	return f, nil
}

func (s *scriptedStream) Send(env *wire.Envelope) error {
	s.sent = append(s.sent, env)
	return nil
}

// handlerFunc 让一个函数直接充当 ActionHandler。
type handlerFunc func(ctx context.Context, req Envelope) ([]byte, error)

func (f handlerFunc) RunAction(ctx context.Context, req Envelope) ([]byte, error) {
	return f(ctx, req)
}

// TestGRPCChannelInterruptedActionIsUnknown 断言：动作因会话取消被中断时，agent 不回执，而是让流结束。
//
// 为什么不能回 error：回执里的 error 会被 hub 记成 failed（"动作真的执行并失败了"），而被中断的动作
// 可能已经动过手——契约 §3.5 要的是"未知"。断流才让 hub 走 ErrChannelClosed → unknown，再由重连对账收口。
// 对照用例（ctx 未取消的失败）见 TestServeActionChannelFailureReceiptUnchanged。
func TestGRPCChannelInterruptedActionIsUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	id := ActionID(testBatchID, sampleNode(), ActionPrep)
	stream := &scriptedStream{in: []*wire.Envelope{
		prepFrame(t, id),
		prepFrame(t, "second-action-must-not-run"),
	}}
	calls := 0
	h := handlerFunc(func(context.Context, Envelope) ([]byte, error) {
		calls++
		cancel() // 模拟会话收尾：动作执行途中 ctx 被取消。
		return nil, errors.New("interrupted by session shutdown")
	})

	err := ServeActionChannel(ctx, stream, h)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("an interrupted stream should end with the cancellation as its cause, got %v", err)
	}
	if len(stream.sent) != 0 {
		t.Errorf("an interrupted action must not send a receipt (hub would record failed), sent %d: %+v", len(stream.sent), stream.sent)
	}
	if calls != 1 {
		t.Errorf("the stream should end after the interrupted action, but the handler ran %d times", calls)
	}
}

// TestServeActionChannelFailureReceiptUnchanged 是 TestGRPCChannelInterruptedActionIsUnknown 的对照：
// ctx 未取消时，动作失败仍照旧回一条 error 回执（不带 payload），流继续。
func TestServeActionChannelFailureReceiptUnchanged(t *testing.T) {
	id := ActionID(testBatchID, sampleNode(), ActionPrep)
	stream := &scriptedStream{in: []*wire.Envelope{prepFrame(t, id)}}
	h := handlerFunc(func(context.Context, Envelope) ([]byte, error) {
		return nil, errors.New("boom: containerd failed to start")
	})

	if err := ServeActionChannel(context.Background(), stream, h); err != nil {
		t.Fatalf("stream end should return nil, got %v", err)
	}
	if len(stream.sent) != 1 {
		t.Fatalf("a failed action should send exactly one receipt, sent %d", len(stream.sent))
	}
	got := stream.sent[0]
	if got.GetActionId() != id || got.GetError() != "boom: containerd failed to start" || len(got.GetPayload()) != 0 {
		t.Errorf("failure receipt changed: actionId=%q error=%q payload=%d bytes", got.GetActionId(), got.GetError(), len(got.GetPayload()))
	}
}

// prepFrame 构造一帧合法的 prep 指令（参数按契约编码）。
func prepFrame(t *testing.T, id string) *wire.Envelope {
	t.Helper()
	payload, err := EncodeArgs(ActionPrep, PrepArgs{})
	if err != nil {
		t.Fatalf("encode prep args: %v", err)
	}
	return &wire.Envelope{ActionId: id, Action: wire.Action_PREP, Payload: payload}
}
