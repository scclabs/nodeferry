package contract

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/wire"
)

// GRPCChannel 是 NodeChannel 的真实实现：hub 侧**一条已建立的 agent 动作流**。
//
// 它不再"调远端"——写一帧指令、等一帧回执而已。之所以能这样，是因为 hub 是唯一监听方、
// agent 零入站（contract-identity-protocol.md §1/§4）：连接由 agent 拨入，ActionChannel 双向流
// 由 hub 提供服务，动作就从这条流上下去、结果从这条流上回来。
//
// 它只做三件事：编码、收发、解码——重试、并发、熔断、冷却、对账全在 hub 侧（U2），
// 这样"什么时候重发"是一处判断，而不是散在每个动作里。
type GRPCChannel struct {
	batchID string
	stream  Stream

	// writeMu 串行化写侧：两条指令帧交错会让对端读到半条。
	writeMu sync.Mutex

	mu        sync.Mutex
	waiters   map[string]chan *wire.Envelope
	closed    bool
	closedErr error
	unmatched int

	// done 在读循环结束时关闭，用来把"连接没了"这个事实瞬间广播给所有在途动作。
	done chan struct{}
}

// ErrChannelClosed 表示这条动作流已经不可用（对端断开或对端正常收流）。
//
// 在途动作遇到它时结果是**未知**，不是失败：hub 据此记"未知"并对账，绝不盲目重发
// （contract-identity-protocol.md §3.5）。
var ErrChannelClosed = errors.New("action stream is closed")

// ActionFailedError 表示**动作真的执行了，并且失败了**。
//
// 与 ErrChannelClosed 的区别是 hub 记不记账：前者说明节点侧已经动过手（可能已越过不可逆点），
// 后者只说明"没拿到结果"。两者混为一谈会让报告把"没跑"写成"搬坏一半"。
type ActionFailedError struct {
	Node   Node
	Action Action
	Reason string
}

func (e *ActionFailedError) Error() string {
	return fmt.Sprintf("node %s (%s) %s failed: %s", e.Node.Name, e.Node.Key(), e.Action, e.Reason)
}

// NewGRPCChannel 绑定一条动作流（hub 侧的服务端流）。
//
// batchID 是幂等键 actionId 的第一段（见 ActionID）：一个批次一个。hub 重启后批次由人重提交、
// 批次 ID 变化，actionId 随之变化——跨重启的幂等由 agent 的本地事实承担，不靠 hub 记忆。
func NewGRPCChannel(stream Stream, batchID string) *GRPCChannel {
	return &GRPCChannel{
		batchID: batchID,
		stream:  stream,
		waiters: make(map[string]chan *wire.Envelope),
		done:    make(chan struct{}),
	}
}

// SetBatchID 换绑当前批次。
//
// 为什么需要它：agent 是**常驻**的，它拨入并开出动作流时通常还没有任何批次（节点开机就
// 连上来了），而 actionId 的第一段是批次 ID。把批次 ID 钉死在流建立的那一刻，等于要求
// "先有批次、再有连接"——那与 agent 的常驻模型相反。因此批次 ID 必须在**派发的那一刻**取，
// 这里只提供换绑。
//
// 并发安全：与 run() 的读循环、以及可能同时进行的派发共用同一把锁。
func (c *GRPCChannel) SetBatchID(batchID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batchID = batchID
}

// currentBatchID 在锁内读批次 ID（run 派生 actionId 时用）。
func (c *GRPCChannel) currentBatchID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.batchID
}

// Run 是这条流唯一的读者：把回执按 actionId 交给等待者，流一结束就唤醒所有在途动作。
//
// hub 的 ActionChannel 处理体直接返回它的结果——Run 返回即代表这条 agent 连接的动作面关闭。
// 必须恰好有一个 goroutine 调用它：两个读者会互相抢帧。
func (c *GRPCChannel) Run(ctx context.Context) error {
	for {
		frame, err := c.stream.Recv()
		if err != nil {
			c.shutdown(err)
			if errors.Is(err, io.EOF) {
				// 对端正常收流：不是错误。
				return nil
			}
			return fmt.Errorf("failed to read action stream: %w", err)
		}

		id := frame.GetActionId()
		c.mu.Lock()
		wait, ok := c.waiters[id]
		if ok {
			delete(c.waiters, id)
		} else {
			// 对不上就丢弃：绝不按"这个节点刚回过一个结果"来认领（回执必须自报家门）。
			c.unmatched++
		}
		c.mu.Unlock()
		if !ok {
			continue
		}
		// 带缓冲的通道：读者永不阻塞在投递上。
		wait <- frame
	}
}

// Unmatched 返回被丢弃的回执条数（对不上 actionId 的帧）。
//
// 丢弃是契约要求的，但不能无声：hub 侧据此落一条 warn。
func (c *GRPCChannel) Unmatched() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.unmatched
}

// shutdown 关闭这条流并唤醒所有等待者，只生效一次。
func (c *GRPCChannel) shutdown(cause error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if cause == nil || errors.Is(cause, io.EOF) {
		c.closedErr = ErrChannelClosed
	} else {
		c.closedErr = fmt.Errorf("%w: %w", ErrChannelClosed, cause)
	}
	c.mu.Unlock()
	close(c.done)
}

// Facts 采集节点事实（只读）。
func (c *GRPCChannel) Facts(ctx context.Context, node Node) (nodefacts.Facts, error) {
	res, err := c.run(ctx, node, ActionFacts, FactsArgs{})
	if err != nil {
		return nodefacts.Facts{}, err
	}
	f, ok := res.(nodefacts.Facts)
	if !ok {
		return nodefacts.Facts{}, fmt.Errorf("node %s facts result type is %T, which does not match the contract", node.Name, res)
	}
	return f, nil
}

// Prep 让节点做接入前准备（幂等，可重复）。
func (c *GRPCChannel) Prep(ctx context.Context, node Node, args PrepArgs) (PrepResult, error) {
	res, err := c.run(ctx, node, ActionPrep, args)
	if err != nil {
		return PrepResult{}, err
	}
	r, ok := res.(PrepResult)
	if !ok {
		return PrepResult{}, fmt.Errorf("node %s prep result type is %T, which does not match the contract", node.Name, res)
	}
	return r, nil
}

// Cutover 打开不可逆窗口（破坏性）。
func (c *GRPCChannel) Cutover(ctx context.Context, node Node, args CutoverArgs) (CutoverResult, error) {
	res, err := c.run(ctx, node, ActionCutover, args)
	if err != nil {
		return CutoverResult{}, err
	}
	r, ok := res.(CutoverResult)
	if !ok {
		return CutoverResult{}, fmt.Errorf("node %s cutover result type is %T, which does not match the contract", node.Name, res)
	}
	return r, nil
}

// Join 加入目标集群（破坏性）。
func (c *GRPCChannel) Join(ctx context.Context, node Node, args JoinArgs) (JoinResult, error) {
	res, err := c.run(ctx, node, ActionJoin, args)
	if err != nil {
		return JoinResult{}, err
	}
	r, ok := res.(JoinResult)
	if !ok {
		return JoinResult{}, fmt.Errorf("node %s join result type is %T, which does not match the contract", node.Name, res)
	}
	return r, nil
}

// Verify 验收（只读）。
func (c *GRPCChannel) Verify(ctx context.Context, node Node, args VerifyArgs) (VerifyResult, error) {
	res, err := c.run(ctx, node, ActionVerify, args)
	if err != nil {
		return VerifyResult{}, err
	}
	r, ok := res.(VerifyResult)
	if !ok {
		return VerifyResult{}, fmt.Errorf("node %s verify result type is %T, which does not match the contract", node.Name, res)
	}
	return r, nil
}

// Reset 清理节点身份（破坏性）。
func (c *GRPCChannel) Reset(ctx context.Context, node Node, args ResetArgs) (ResetResult, error) {
	res, err := c.run(ctx, node, ActionReset, args)
	if err != nil {
		return ResetResult{}, err
	}
	r, ok := res.(ResetResult)
	if !ok {
		return ResetResult{}, fmt.Errorf("node %s reset result type is %T, which does not match the contract", node.Name, res)
	}
	return r, nil
}

// Dispatch 是"按动作名派发"的通用入口：参数已按该动作解码，结果原样返回。
//
// 为什么上面已有六个 typed 方法还需要它：hub 侧还有一类调用方并不预先知道是哪个动作——
// 本机提交面的单动作派发、排障入口，以及"按 actions 子序列执行"的批次循环，拿到的都是
// 动作名 + payload。把"动作名 → typed 方法"的映射写在调度器里，等于给同一件事两个实现
// （第二个实现迟早漏掉新增动作），所以这里把六个方法共用的那个出口开出来。
//
// 参数与结果的类型校验仍由 EncodeArgs/DecodeResult 负责（codec.go），本函数不做第二遍。
func (c *GRPCChannel) Dispatch(ctx context.Context, node Node, a Action, args any) (any, error) {
	return c.run(ctx, node, a, args)
}

// run 是六个动作共用的唯一出口。
func (c *GRPCChannel) run(ctx context.Context, node Node, a Action, args any) (any, error) {
	id := ActionID(c.currentBatchID(), node, a)

	payload, err := EncodeArgs(a, args)
	if err != nil {
		return nil, err
	}
	wa, err := a.wireAction()
	if err != nil {
		return nil, err
	}

	wait, err := c.register(id)
	if err != nil {
		return nil, err
	}
	defer c.unregister(id)

	c.writeMu.Lock()
	err = c.stream.Send(&wire.Envelope{ActionId: id, Action: wa, Payload: payload})
	c.writeMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("failed to dispatch %s to node %s (%s): %w", a, node.Name, node.Key(), err)
	}

	var frame *wire.Envelope
	select {
	case frame = <-wait:
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for %s receipt from node %s (%s): %w", a, node.Name, node.Key(), ctx.Err())
	case <-c.done:
		return nil, fmt.Errorf("node %s (%s) %s: %w", node.Name, node.Key(), a, c.closedError())
	}

	env, err := envelopeFromWire(frame)
	if err != nil {
		return nil, fmt.Errorf("the %s receipt from node %s is unusable: %w", a, node.Name, err)
	}
	// 回执必须自报家门：对不上就丢弃，绝不按"这个节点刚回过一个结果"来认领。
	if env.ActionID != id {
		return nil, fmt.Errorf("node %s %s receipt actionId is %q, expected %q: dropped so the result is not recorded under another action",
			node.Name, a, env.ActionID, id)
	}
	if env.Action != a {
		return nil, fmt.Errorf("node %s receipt action is %s, expected %s: dropped", node.Name, env.Action, a)
	}
	if env.Error != "" {
		return nil, &ActionFailedError{Node: node, Action: a, Reason: env.Error}
	}

	return DecodeResult(a, env.Payload)
}

// register 登记一个在途动作，并拦下重复的 actionId。
func (c *GRPCChannel) register(id string) (chan *wire.Envelope, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, c.closedErr
	}
	if _, dup := c.waiters[id]; dup {
		// 同一批次/节点/动作只能有一个在飞：并发同发两个由编程错误造成，不是网络问题。
		return nil, fmt.Errorf("actionId %q already has an action in flight, not dispatching again", id)
	}
	wait := make(chan *wire.Envelope, 1)
	c.waiters[id] = wait
	return wait, nil
}

func (c *GRPCChannel) unregister(id string) {
	c.mu.Lock()
	delete(c.waiters, id)
	c.mu.Unlock()
}

func (c *GRPCChannel) closedError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closedErr
}
