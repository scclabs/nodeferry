package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/wire"
)

// ActionFunc 是一个动作在节点上的实现。
//
// 参数是**已经解码好的**领域结构（contract.DecodeArgs 的产物：*PrepArgs、JoinArgs…），
// 返回的是结果结构（contract.EncodeResult 的输入）。把编解码留在 Dispatcher 里，
// 是为了让每个动作实现只关心"节点上要做什么"，不必各自记得 payload 是 protobuf。
//
// 契约 §1 明确：Payload 是该动作 args message 的 protobuf 序列化体，不是 JSON。
type ActionFunc func(ctx context.Context, args any) (any, error)

// registry 是"白名单动作 → 实现"的表。
type registry map[contract.Action]ActionFunc

// Dispatcher 是 agent 侧的动作分发器：它是 contract.ActionHandler 的唯一实现。
//
// 它负责四件事，且只负责这四件事（动作怎么实现是上层注入的）：
//   - 白名单内的动作查注册表；没有实现就回一个**明确的错误**，绝不因此断流
//     （契约 §3.4/§3.5：一条流上还有后续动作，失败只能体现在回执的 error 字段里）；
//   - 幂等：同一个 actionId 重复到达只回上次结果，不重复执行（契约 §3.3）；
//   - 记账：动手前先记 pending、执行时记 running、结果记 succeeded/failed（先落盘、后回执）；
//   - 编解码：DecodeArgs / EncodeResult（用 contract 的现成 helper，不自己写 proto.Unmarshal）。
type Dispatcher struct {
	journal  Journal
	handlers registry
	// now 可注入，便于把"落盘时间"钉在测试里（P3 的文件版会按它排序）。
	now func() time.Time
	// onIdentityChange 在**会改写集群身份的动作**（contract.Action.IdentityChanging）执行完之后
	// 被调用一次，**成功与失败都调**。它是 agent 侧"改了就重新声明"的落点
	//（见 Agent.declareIdentity）；为空表示不做这件事（测试与只读用法）。
	onIdentityChange func(ctx context.Context)
	// inFlight 记录当前在途动作数：续期循环靠它判断当前是否有动作正在执行，
	// 避免动作跑在半路时主动 invalidate 掐断当前会话。
	inFlight atomic.Int32
	// mu 保护 actionBaseCtx（进程级上下文）。设置后已受理的动作在单次会话断连时不随
	// streamCtx 被取消，继续跑到收尾落盘并在重连后补报（契约 §3.5）；未设置时回退到 streamCtx。
	mu            sync.RWMutex
	actionBaseCtx context.Context
}

// InFlight 返回当前正在执行的动作数量。
func (d *Dispatcher) InFlight() int32 { return d.inFlight.Load() }

// Busy 报告当前是否有在途动作。
func (d *Dispatcher) Busy() bool { return d.inFlight.Load() > 0 }

// setActionBaseContext 设置动作执行的进程级上下文（由 Agent.Run 注入）。
// 传 nil 可清除，使 RunAction 回退到调用方传入的 streamCtx。
func (d *Dispatcher) setActionBaseContext(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.actionBaseCtx = ctx
}

// actionContext 返回本次动作执行与落盘使用的上下文：优先使用进程级 actionBaseCtx，
// 未设置时回退到 streamCtx（保持独立单测直接调用 RunAction 的既有行为）。
func (d *Dispatcher) actionContext(streamCtx context.Context) context.Context {
	d.mu.RLock()
	base := d.actionBaseCtx
	d.mu.RUnlock()
	if base != nil {
		return base
	}
	return streamCtx
}

// NewDispatcher 构造分发器。handlers 里出现白名单之外的动作会当场报错：
// 那是编程错误（写了也永远不会被下发），早报比留着一个死代码分支好。
func NewDispatcher(j Journal, handlers map[contract.Action]ActionFunc) (*Dispatcher, error) {
	if j == nil {
		return nil, errors.New("the action dispatcher needs the progress journal (Journal): without it, write-before-receipt cannot be guaranteed, nor idempotence")
	}
	reg := make(registry, len(handlers))
	for a, fn := range handlers {
		if !a.Valid() {
			return nil, fmt.Errorf("registered action %q is not in the allowlist: the hub will never dispatch it, so this is a programming error", a)
		}
		if fn == nil {
			return nil, fmt.Errorf("the implementation of action %s is nil: either provide an implementation or do not register it", a)
		}
		reg[a] = fn
	}
	return &Dispatcher{journal: j, handlers: reg, now: time.Now}, nil
}

// RunAction 是 contract.ActionHandler 的实现。
//
// 顺序严格照契约 §3.3："结果先落盘、后回执"。回执由 contract.ServeActionChannel 在
// RunAction 返回之后发出，因此这里的"落盘"必须发生在返回之前——这正是把 Journal 抽出来的原因：
// 想知道有没有写反，只需要看 RunAction 里 Write 与 return 的先后。
func (d *Dispatcher) RunAction(streamCtx context.Context, req contract.Envelope) ([]byte, error) {
	d.inFlight.Add(1)
	defer d.inFlight.Add(-1)

	fn, ok := d.handlers[req.Action]
	if !ok {
		// 没有实现的动作：回明确的错误，**不断流**。
		// 为什么不是"跳过"：hub 在等这个 actionId 的回执，静默跳过会让它一直等到超时，
		// 最后记一个"结果未知"——而我们明明知道原因（这台 agent 还没实现这个动作）。
		return nil, fmt.Errorf("this machine does not implement action %s: refusing to run it (registered actions: %s). "+
			"this is not a failure flow; later actions still run normally", req.Action, d.registered())
	}

	execCtx := d.actionContext(streamCtx)

	// 身份可能刚被改写：交给会话外的那一层重新声明一次（见 Agent.declareIdentity）。
	//
	// 为什么用 defer 放在这一个位置：RunAction 的返回路径有很多条（幂等回放、参数解不开、
	// 落盘失败、成功、失败、unknown），而"会改身份的动作"每一条都值得重新声明一次——它们的共同点是
	// "这次下发可能已经动过手"。defer 在返回**之前**执行，因此动作结果先落盘（先落盘、后回执不变），
	// 声明也随它一起落在回执之前：人看到批次报成功时，视图里的归属已经是对的。
	// 若当前会话流已断开（streamCtx.Err() != nil），跳过旧会话上的声明——重连后的 Hello 会立即上报最新身份。
	// 判据只此一处（contract.IdentityChanging）：漏一个动作的后果正是"搬完的机器还属于旧集群"。
	defer func() {
		if req.Action.IdentityChanging() && d.onIdentityChange != nil && streamCtx.Err() == nil {
			d.onIdentityChange(execCtx)
		}
	}()

	// 幂等：重复下发的 actionId 只回上次结果（契约 §3.3 Z7x 行）。
	if stated, found, err := d.journal.Lookup(execCtx, req.ActionID); err != nil {
		return nil, fmt.Errorf("look up local progress failed (actionId %s): %w", req.ActionID, err)
	} else if found && stated.State.Terminal() {
		switch stated.State {
		case contract.StateSucceeded:
			return stated.Result, nil
		case contract.StateFailed:
			// 上次失败过就按失败回：绝不能因为"这次重试了"就把一个失败的动作报成成功。
			return nil, errors.New(stated.FailureReason())
		default:
			// unknown：结果未知且不重做（契约 §3.5）。回一个明确的错误文本，
			// 让 hub 记"未知"而不是"又跑了一遍"。
			return nil, fmt.Errorf("the last result of action %s (actionId %s) is unknown: %s. "+
				"per the contract, do not redo it and do not treat it as a failure; let the hub reconcile and close it", req.Action, req.ActionID, stated.FailureReason())
		}
	}

	args, err := contract.DecodeArgs(req.Action, req.Payload)
	if err != nil {
		// 解不开参数说明 hub 与 agent 对不上（版本/动作错配），是**外壳层**的问题。
		// 仍然回错误而不是断流：这个动作做不了，但流上别的动作可能没问题。
		return nil, err
	}

	// 动手之前先把"已受理"落盘：哪怕执行到一半进程被杀，重启后也知道这件事发生过。
	if err := d.record(execCtx, contract.NewActionState(req.ActionID, req.Action, d.now())); err != nil {
		return nil, err
	}
	if err := d.record(execCtx, contract.NewActionState(req.ActionID, req.Action, d.now()).Running(d.now())); err != nil {
		return nil, err
	}

	result, runErr := fn(execCtx, args)
	if runErr != nil {
		// 失败也要落盘：hub 需要的是"这台机器的真实记录"，而不是一句"我不知道"。
		state := contract.NewActionState(req.ActionID, req.Action, d.now())
		if ctxErr := execCtx.Err(); errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) || ctxErr != nil {
			// 上下文被取消（进程要停）：动作可能已经动过手，
			// 结果既不能算成功也不能算失败——按契约 §3.5 记 unknown，由 hub 对账。
			if err := d.record(execCtx, state.Unknown(runErr.Error(), d.now())); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("action %s was interrupted, result unknown (recorded as unknown): %w", req.Action, runErr)
		}
		if err := d.record(execCtx, state.Failed(runErr.Error(), d.now())); err != nil {
			return nil, err
		}
		return nil, runErr
	}

	payload, err := contract.EncodeResult(req.Action, result)
	if err != nil {
		// 结果编不出来 = 动作其实成功了，但我们没法把它讲给 hub 听。
		// 记 failed 而不是假装成功：hub 拿到 failed 会去对账，拿到"成功但没有 payload"只会更乱。
		if rerr := d.record(execCtx, contract.NewActionState(req.ActionID, req.Action, d.now()).Failed(err.Error(), d.now())); rerr != nil {
			return nil, rerr
		}
		return nil, err
	}
	if payload == nil {
		// 结果为空的动作（如 FactsArgs{} 那类全默认值）在 proto 里序列化出来是 0 字节，
		// 但 nil 与"空字节切片"在服务端看起来一样；这里统一成非 nil，避免下游把它当成"没结果"。
		payload = []byte{}
	}
	if err := d.record(execCtx, contract.NewActionState(req.ActionID, req.Action, d.now()).Succeeded(payload, d.now())); err != nil {
		// 结果没能落盘就**不能**回成功（契约 §3.3 UEn 行"落盘失败不能回执成功"）。
		return nil, err
	}
	return payload, nil
}

// record 写一条进度；失败时包一句能照抄的话。
func (d *Dispatcher) record(ctx context.Context, st contract.ActionState) error {
	if err := d.journal.Record(ctx, st); err != nil {
		return fmt.Errorf("writing action progress to disk failed (actionId %s, state %s): per the contract, no success receipt is sent, and this action is treated as incomplete: %w",
			st.ActionID, st.State, err)
	}
	return nil
}

// registered 返回已注册动作的清单，供错误信息使用（"我到底会做什么"要能直接照抄）。
func (d *Dispatcher) registered() string {
	if len(d.handlers) == 0 {
		return "no action implementation has been registered yet"
	}
	out := ""
	for _, a := range contract.AllActions {
		if _, ok := d.handlers[a]; !ok {
			continue
		}
		if out != "" {
			out += " / "
		}
		out += string(a)
	}
	return out
}

// ServeChannel 在一条动作流上跑分发器（契约 §3.4：串行，一帧一个动作）。
//
// 流结束（hub 关流、连接断）时返回 nil 或错误，由调用方决定重连——本函数不重试：
// 重连要重新 Hello + ReportState，那属于 agent.go 的会话循环，不在这里。
func (d *Dispatcher) ServeChannel(ctx context.Context, stream contract.Stream) error {
	return contract.ServeActionChannel(ctx, stream, d)
}

// streamAdapter 把 wire 生成的双向流适配成 contract.Stream。
//
// 为什么需要它：contract.ServeActionChannel 要的是 Stream（它自己的接口，落在进程边界上），
// 而 gRPC 生成的 BidiStreamingClient[wire.Envelope, wire.Envelope] 方法名是 Send/Recv，
// 签名与 Stream 完全一致，但 Go 不会自动认账（接口是结构性的，方法名对得上就该能赋值——
// 这里确实可以直接赋值，之所以仍显式适配，是为了在 wire 换版本、方法签名变化时
// 编译期就在这一处报错，而不是在 ServeActionChannel 的调用点上出现一句难懂的推断失败）。
type streamAdapter struct {
	wire.NodeAgent_ActionChannelClient
}

func (s streamAdapter) Send(env *wire.Envelope) error {
	return s.NodeAgent_ActionChannelClient.Send(env)
}
func (s streamAdapter) Recv() (*wire.Envelope, error) { return s.NodeAgent_ActionChannelClient.Recv() }
