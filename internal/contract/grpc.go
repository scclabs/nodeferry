package contract

import (
	"context"
	"fmt"

	"google.golang.org/grpc"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/wire"
)

// GRPCChannel 是 NodeChannel 的真实实现：把类型化动作包成 Envelope，走 mTLS 上的
// NodeAgent.RunAction，再把回执解回类型化结果。
//
// 它只做三件事：编码、调用、解码——重试、并发、熔断、冷却、对账全在 hub 侧（U2），
// 这样"什么时候重发"是一处判断，而不是散在每个动作里。
type GRPCChannel struct {
	client  wire.NodeAgentClient
	batchID string
}

// NewGRPCChannel 构造真实现。
//
// batchID 是幂等键 actionId 的第一段（见 ActionID）：一个批次一个。hub 重启后批次由人重提交、
// 批次 ID 变化，actionId 随之变化——跨重启的幂等由 agent 的本地事实承担，不靠 hub 记忆。
func NewGRPCChannel(cc grpc.ClientConnInterface, batchID string) *GRPCChannel {
	return &GRPCChannel{client: wire.NewNodeAgentClient(cc), batchID: batchID}
}

// Facts 采集节点事实（只读）。
func (c *GRPCChannel) Facts(ctx context.Context, node Node) (nodefacts.Facts, error) {
	res, err := c.run(ctx, node, ActionFacts, FactsArgs{})
	if err != nil {
		return nodefacts.Facts{}, err
	}
	f, ok := res.(nodefacts.Facts)
	if !ok {
		return nodefacts.Facts{}, fmt.Errorf("节点 %s 的 facts 结果类型是 %T，与契约不符", node.Name, res)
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
		return PrepResult{}, fmt.Errorf("节点 %s 的 prep 结果类型是 %T，与契约不符", node.Name, res)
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
		return CutoverResult{}, fmt.Errorf("节点 %s 的 cutover 结果类型是 %T，与契约不符", node.Name, res)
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
		return JoinResult{}, fmt.Errorf("节点 %s 的 join 结果类型是 %T，与契约不符", node.Name, res)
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
		return VerifyResult{}, fmt.Errorf("节点 %s 的 verify 结果类型是 %T，与契约不符", node.Name, res)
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
		return ResetResult{}, fmt.Errorf("节点 %s 的 reset 结果类型是 %T，与契约不符", node.Name, res)
	}
	return r, nil
}

// run 是六个动作共用的唯一出口。
func (c *GRPCChannel) run(ctx context.Context, node Node, a Action, args any) (any, error) {
	id := ActionID(c.batchID, node, a)

	payload, err := EncodeArgs(a, args)
	if err != nil {
		return nil, err
	}
	wa, err := a.wireAction()
	if err != nil {
		return nil, err
	}

	resp, err := c.client.RunAction(ctx, &wire.RunActionRequest{
		Envelope: &wire.Envelope{ActionId: id, Action: wa, Payload: payload},
	})
	if err != nil {
		return nil, fmt.Errorf("向节点 %s（%s）下发 %s 失败: %w", node.Name, node.Key(), a, err)
	}
	env, err := envelopeFromWire(resp.GetEnvelope())
	if err != nil {
		return nil, fmt.Errorf("节点 %s 的 %s 回执不可用: %w", node.Name, a, err)
	}
	// 回执必须自报家门：对不上就丢弃，绝不按"这个节点刚回过一个结果"来认领。
	if env.ActionID != id {
		return nil, fmt.Errorf("节点 %s 的 %s 回执 actionId 是 %q，期望 %q：丢弃以免把结果记到别的动作名下",
			node.Name, a, env.ActionID, id)
	}
	if env.Action != a {
		return nil, fmt.Errorf("节点 %s 的回执动作是 %s，期望 %s：丢弃", node.Name, env.Action, a)
	}

	return DecodeResult(a, env.Payload)
}
