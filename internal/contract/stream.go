package contract

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是「动作流」两端的搬运：hub 在流上写指令帧、agent 在流上写回执帧。
//
// 为什么是流而不是 hub 调 agent 的 unary：hub 是唯一监听方、agent 零入站
// （contract-identity-protocol.md §1/§4），agent 证书也只签 ClientAuth，当不了 TLS 服务端。
// 因此 NodeAgent 服务由 **hub** 提供，六个动作经 ActionChannel 双向流下发，
// 「hub 推动作、agent 回结果」的语义不变：下行帧是参数，上行帧是结果，靠 action_id 一一对应。

// EnvelopeSender 是动作流的写端（真实实现是 gRPC 生成流，测试里是内存管道）。
type EnvelopeSender interface {
	Send(*wire.Envelope) error
}

// EnvelopeReceiver 是动作流的读端。
type EnvelopeReceiver interface {
	Recv() (*wire.Envelope, error)
}

// Stream 是一条完整的动作流：既能收也能发。
//
// wire 生成的两端都满足它：hub 侧是 grpc.BidiStreamingServer[wire.Envelope, wire.Envelope]，
// agent 侧是 BidiStreamingClient[wire.Envelope, wire.Envelope]。
//
// 这里出现接口，是因为它落在**进程/角色边界**上（与 NodeChannel 同理，见 dev-plan §9），
// 不是因为测试不方便：真实现是 gRPC 流，测试替身是内存管道。
type Stream interface {
	EnvelopeSender
	EnvelopeReceiver
}

// ActionHandler 是节点侧的动作实现面：hub 推来一个动作，它执行完把结果 payload 交回来。
//
// 传整个 req（而不是拆成三个参数）是因为节点侧同样需要 actionId：它就是幂等键，
// 本地进度文件按它记账（contract-identity-protocol.md §3.3）。
//
// 它是 agent 侧唯一的动作入口——只读动作、破坏性动作、本地门禁都藏在实现里，
// 传输层不关心动作是什么，也不替它做任何判断。
type ActionHandler interface {
	RunAction(ctx context.Context, req Envelope) ([]byte, error)
}

// ServeActionChannel 在 agent 侧消费动作流，直到流关闭或出错。
//
// 三条纪律：
//   - 一帧一个动作，串行执行——单个动作内部才是并发的舞台，跨动作不并行
//     （contract-identity-protocol.md §3.4）；
//   - 动作失败**只体现在回执的 error 字段**里，不能表现为断流：这条流上还有后续动作；
//   - 外壳本身不可用（没有 action_id、动作不在白名单）时不回执而是终止：给不出能对上的回执，
//     继续留在流上只会让 hub 拿到一串对不上号的帧；
//   - 会话 ctx 被取消导致动作中断时不回执、流直接结束：hub 据流关闭把该动作记为 unknown。
func ServeActionChannel(ctx context.Context, stream Stream, h ActionHandler) error {
	for {
		frame, err := stream.Recv()
		if err != nil {
			// 对端正常收流：不是错误。
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("failed to read action stream: %w", err)
		}

		req, err := envelopeFromWire(frame)
		if err != nil {
			return fmt.Errorf("frame on action stream is unusable: %w", err)
		}
		if err := ValidateEnvelope(&req); err != nil {
			return fmt.Errorf("frame on action stream is invalid: %w", err)
		}

		payload, runErr := h.RunAction(ctx, req)
		if runErr != nil && ctx.Err() != nil {
			// 会话被取消时中断的动作：可能已经动过手，回执会被记成 failed。不回执、让流结束，
			// hub 侧据流关闭记为 unknown，重连后由补报对账收口（契约 §3.5）。
			return fmt.Errorf("action %s/%s was interrupted before its receipt, result left unknown: %w", req.ActionID, req.Action, ctx.Err())
		}

		reply := &wire.Envelope{ActionId: req.ActionID, Action: frame.GetAction()}
		if runErr != nil {
			// 失败时不带 payload：回执里"有结果"和"有错误"只能有一个成立。
			reply.Error = runErr.Error()
		} else {
			reply.Payload = payload
		}
		if err := stream.Send(reply); err != nil {
			return fmt.Errorf("receipt %s/%s could not be written back to the hub: %w", req.ActionID, req.Action, err)
		}
	}
}
