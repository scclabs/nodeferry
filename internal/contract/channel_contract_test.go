package contract

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是 U1 「真 / 假两个实现」的同一套契约用例。
//
// 为什么同一套要跑两遍：hub（U2）的批次、并发、熔断、断连对账全部跑在替身上，
// 如果替身比真实现"宽容"或"严格"一点点，那么 U2 的绿是在替身上绿，真机上一个都不会成立。
// 所以这里只做一件事：把六个动作的完整往返用例同时钉在两个实现上——参数怎么出去、
// 结果怎么回来、失败怎么表现、actionId 怎么派生，两边必须一模一样。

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

// recordingAgent 是一个只做"记录 + 回放"的 agent 侧替身：它按配置返回结果，
// 并把收到的 actionId 与解出来的参数记下来，供用例核对。
type recordingAgent struct {
	wire.UnimplementedNodeAgentServer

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

func (s *recordingAgent) RunAction(_ context.Context, req *wire.RunActionRequest) (*wire.RunActionResponse, error) {
	env := req.GetEnvelope()
	if env == nil {
		return nil, status.Error(codes.InvalidArgument, "缺少外壳")
	}
	a, err := actionFromWire(env.GetAction())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	args, err := DecodeArgs(a, env.GetPayload())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	s.mu.Lock()
	s.received[a] = append(s.received[a], Received{ActionID: env.GetActionId(), Args: args})
	cfgErr := s.errs[a]
	res, hasRes := s.results[a]
	s.mu.Unlock()

	if cfgErr != nil {
		return nil, status.Error(codes.Internal, "节点侧失败: "+cfgErr.Error())
	}
	if !hasRes {
		res = ZeroResult(a)
	}
	payload, err := EncodeResult(a, res)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &wire.RunActionResponse{Envelope: &wire.Envelope{
		ActionId: env.GetActionId(),
		Action:   env.GetAction(),
		Payload:  payload,
	}}, nil
}

type grpcFixture struct {
	agent *recordingAgent
	ch    *GRPCChannel
}

func newGRPCFixture(t *testing.T, batchID string) *grpcFixture {
	t.Helper()
	agent := newRecordingAgent()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	wire.RegisterNodeAgentServer(srv, agent)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("建立 bufconn 连接失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return &grpcFixture{agent: agent, ch: NewGRPCChannel(conn, batchID)}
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

	t.Run("参数原样到达节点侧、结果原样返回", func(t *testing.T) {
		for _, a := range AllActions {
			t.Run(string(a), func(t *testing.T) {
				f := mk(t)
				args, want := sampleArgs(a), sampleResult(a)
				f.Expect(a, want)

				got, err := callAction(ctx, f.Channel(), node, a, args)
				if err != nil {
					t.Fatalf("动作 %s 调用失败: %v", a, err)
				}
				assertSame(t, "结果", want, got)

				rec := f.Received(a)
				if len(rec) != 1 {
					t.Fatalf("动作 %s 应当在节点侧被收到 1 次，实际 %d 次", a, len(rec))
				}
				assertSame(t, "到达节点侧的参数", args, rec[0].Args)

				if wantID := ActionID(testBatchID, node, a); rec[0].ActionID != wantID {
					t.Errorf("actionId 是 %q，期望 %q（两端必须同源派生）", rec[0].ActionID, wantID)
				}
			})
		}
	})

	t.Run("节点侧没配置结果时返回该动作的零值", func(t *testing.T) {
		for _, a := range AllActions {
			t.Run(string(a), func(t *testing.T) {
				f := mk(t)
				got, err := callAction(ctx, f.Channel(), node, a, sampleArgs(a))
				if err != nil {
					t.Fatalf("动作 %s 调用失败: %v", a, err)
				}
				assertSame(t, "零值结果", ZeroResult(a), got)
			})
		}
	})

	t.Run("节点侧失败会变成调用错误、并且带上原因", func(t *testing.T) {
		f := mk(t)
		f.ExpectErr(ActionPrep, errors.New("boom: containerd 起不来"))
		if _, err := f.Channel().Prep(ctx, node, PrepArgs{}); err == nil {
			t.Fatal("节点侧失败时应当返回错误")
		} else if !strings.Contains(err.Error(), "boom") {
			t.Errorf("错误信息里应当带上节点侧原因，便于直接照抄：%v", err)
		}
	})

	t.Run("上下文取消后不再把成功交回去", func(t *testing.T) {
		f := mk(t)
		f.Expect(ActionJoin, sampleResult(ActionJoin))
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := f.Channel().Join(canceled, node, JoinArgs{}); err == nil {
			t.Error("上下文已取消时应当返回错误，而不是一个成功的结果")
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
		return nil, errors.New("未知动作: " + string(a))
	}
}

// TestGRPCChannelRejectsMismatchedEcho 断言回执必须自报家门：actionId 对不上就丢弃。
// 这是"把 A 节点的结果记到 B 节点名下"的唯一一道闸门，不能靠"刚发过一个请求"来认领。
func TestGRPCChannelRejectsMismatchedEcho(t *testing.T) {
	cases := map[string]func(env *wire.Envelope) *wire.Envelope{
		"actionId 被改": func(env *wire.Envelope) *wire.Envelope {
			return &wire.Envelope{ActionId: "batch-x/other-node/prep", Action: env.GetAction(), Payload: env.GetPayload()}
		},
		"动作被改": func(env *wire.Envelope) *wire.Envelope {
			return &wire.Envelope{ActionId: env.GetActionId(), Action: wire.Action_RESET, Payload: env.GetPayload()}
		},
		"没有外壳": func(*wire.Envelope) *wire.Envelope { return nil },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			lis := bufconn.Listen(1 << 20)
			srv := grpc.NewServer()
			wire.RegisterNodeAgentServer(srv, &echoMutatingAgent{mutate: mutate})
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)

			conn, err := grpc.NewClient("passthrough:///bufconn",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
					return lis.DialContext(ctx)
				}),
				grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatalf("建立 bufconn 连接失败: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			ch := NewGRPCChannel(conn, testBatchID)
			if _, err := ch.Prep(context.Background(), sampleNode(), PrepArgs{}); err == nil {
				t.Fatal("回执自报家门对不上时应当报错，而不是把它当成结果")
			}
		})
	}
}

// echoMutatingAgent 按用例指定的方式篡改回执。
type echoMutatingAgent struct {
	wire.UnimplementedNodeAgentServer
	mutate func(env *wire.Envelope) *wire.Envelope
}

func (s *echoMutatingAgent) RunAction(_ context.Context, req *wire.RunActionRequest) (*wire.RunActionResponse, error) {
	payload, err := EncodeResult(ActionPrep, sampleResult(ActionPrep))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	fake := &wire.Envelope{ActionId: req.GetEnvelope().GetActionId(), Action: wire.Action_PREP, Payload: payload}
	return &wire.RunActionResponse{Envelope: s.mutate(fake)}, nil
}

// TestFakeChannelBehaviour 是替身自身的行为约定（真实现没有这些开关，所以不放进共享用例）。
func TestFakeChannelBehaviour(t *testing.T) {
	t.Run("SetFacts 是 SetResult 的糖", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		want := sampleFacts()
		ch.SetFacts(want)
		got, err := ch.Facts(context.Background(), sampleNode())
		if err != nil {
			t.Fatalf("facts 失败: %v", err)
		}
		assertSame(t, "facts", want, got)
	})

	t.Run("调用被如实记录", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		node := sampleNode()
		if _, err := ch.Prep(context.Background(), node, PrepArgs{}); err != nil {
			t.Fatalf("prep 失败: %v", err)
		}
		if _, err := ch.Prep(context.Background(), node, PrepArgs{}); err != nil {
			t.Fatalf("prep 失败: %v", err)
		}
		if got := ch.CountOf(ActionPrep); got != 2 {
			t.Errorf("prep 被调用 %d 次，期望 2 次", got)
		}
		if got := ch.CountOf(ActionFacts); got != 0 {
			t.Errorf("facts 不该被调用，实际 %d 次", got)
		}
	})

	t.Run("配置错类型时以调用失败的形式暴露", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		ch.SetResult(ActionPrep, ResetResult{})
		if _, err := ch.Prep(context.Background(), sampleNode(), PrepArgs{}); err == nil {
			t.Error("替身配置了错类型的结果时应当报错，而不是硬塞给调用方")
		}
	})

	t.Run("延迟会被上下文打断", func(t *testing.T) {
		ch := NewFakeChannel(testBatchID)
		ch.SetDelay(2 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := ch.Prep(ctx, sampleNode(), PrepArgs{}); err == nil {
			t.Error("上下文超时后应当返回错误")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("超时后仍等了 %v，说明没有跟随上下文", elapsed)
		}
	})
}
