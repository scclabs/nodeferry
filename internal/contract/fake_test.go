package contract

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// FakeChannel 是 NodeChannel 的进程内替身（计划 §4 U1「真 / 假两个实现」的假那一个）。
//
// 它的用途不是"让测试能过"，而是让 hub 的那些真正难测的东西——批次推进、并发窗口、
// 熔断与冷却、断连对账——能在**没有任何节点、没有任何集群**的环境里跑起来（计划 §7）。
// 因此它是可编程的：要什么结果给什么结果、要什么错误给什么错误、要多久给多久。
//
// 与 GRPCChannel 的相同点由 channel_contract_test.go 用同一套用例保证：同一个动作、
// 同一份参数，两边给 hub 看到的东西必须逐字段一致（包括 actionId 的派生）。
type FakeChannel struct {
	mu      sync.Mutex
	batchID string

	results map[Action]any
	errs    map[Action]error
	delay   time.Duration
	calls   []Call
}

// Call 是一次动作下发的记录（含派生出的 actionId，便于断言幂等键）。
type Call struct {
	Action   Action
	Node     Node
	ActionID string
	Args     any
}

// NewFakeChannel 构造替身。batchID 与真实现语义相同：幂等键的第一段。
func NewFakeChannel(batchID string) *FakeChannel {
	return &FakeChannel{
		batchID: batchID,
		results: make(map[Action]any),
		errs:    make(map[Action]error),
	}
}

// SetResult 为该动作配置一个固定结果。结果类型必须与契约一致，否则调用时返回错误
// （而不是 panic：替身配置错了，也应当以"这个动作失败"的形式出现在测试里）。
func (f *FakeChannel) SetResult(a Action, result any) *FakeChannel {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[a] = result
	return f
}

// SetFacts 是 SetResult(ActionFacts, v) 的糖：facts 是最常被配置的那个。
func (f *FakeChannel) SetFacts(v nodefacts.Facts) *FakeChannel {
	return f.SetResult(ActionFacts, v)
}

// SetError 让该动作直接失败。用于熔断、跳过、失败计数的用例。
func (f *FakeChannel) SetError(a Action, err error) *FakeChannel {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[a] = err
	return f
}

// SetDelay 让每次调用先等一会（或在 ctx 取消时立刻返回）。用于并发窗口宽度的用例。
func (f *FakeChannel) SetDelay(d time.Duration) *FakeChannel {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = d
	return f
}

// Calls 返回全部调用记录的快照（副本）。
func (f *FakeChannel) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Call, len(f.calls))
	copy(out, f.calls)
	return out
}

// CallsOf 返回某个动作的全部调用记录。
func (f *FakeChannel) CallsOf(a Action) []Call {
	var out []Call
	for _, c := range f.Calls() {
		if c.Action == a {
			out = append(out, c)
		}
	}
	return out
}

// CountOf 返回某个动作被调用了几次。
func (f *FakeChannel) CountOf(a Action) int { return len(f.CallsOf(a)) }

// Facts 采集节点事实（替身返回配置值，未配置则为零值）。
func (f *FakeChannel) Facts(ctx context.Context, node Node) (nodefacts.Facts, error) {
	res, err := f.dispatch(ctx, node, ActionFacts, FactsArgs{})
	if err != nil {
		return nodefacts.Facts{}, err
	}
	v, ok := res.(nodefacts.Facts)
	if !ok {
		return nodefacts.Facts{}, f.typeErr(ActionFacts, res)
	}
	return v, nil
}

// Prep 模拟节点侧准备。
func (f *FakeChannel) Prep(ctx context.Context, node Node, args PrepArgs) (PrepResult, error) {
	res, err := f.dispatch(ctx, node, ActionPrep, args)
	if err != nil {
		return PrepResult{}, err
	}
	v, ok := res.(PrepResult)
	if !ok {
		return PrepResult{}, f.typeErr(ActionPrep, res)
	}
	return v, nil
}

// Cutover 模拟打开不可逆窗口。
func (f *FakeChannel) Cutover(ctx context.Context, node Node, args CutoverArgs) (CutoverResult, error) {
	res, err := f.dispatch(ctx, node, ActionCutover, args)
	if err != nil {
		return CutoverResult{}, err
	}
	v, ok := res.(CutoverResult)
	if !ok {
		return CutoverResult{}, f.typeErr(ActionCutover, res)
	}
	return v, nil
}

// Join 模拟加入目标集群。
func (f *FakeChannel) Join(ctx context.Context, node Node, args JoinArgs) (JoinResult, error) {
	res, err := f.dispatch(ctx, node, ActionJoin, args)
	if err != nil {
		return JoinResult{}, err
	}
	v, ok := res.(JoinResult)
	if !ok {
		return JoinResult{}, f.typeErr(ActionJoin, res)
	}
	return v, nil
}

// Verify 模拟验收。
func (f *FakeChannel) Verify(ctx context.Context, node Node, args VerifyArgs) (VerifyResult, error) {
	res, err := f.dispatch(ctx, node, ActionVerify, args)
	if err != nil {
		return VerifyResult{}, err
	}
	v, ok := res.(VerifyResult)
	if !ok {
		return VerifyResult{}, f.typeErr(ActionVerify, res)
	}
	return v, nil
}

// Reset 模拟清理节点身份。
func (f *FakeChannel) Reset(ctx context.Context, node Node, args ResetArgs) (ResetResult, error) {
	res, err := f.dispatch(ctx, node, ActionReset, args)
	if err != nil {
		return ResetResult{}, err
	}
	v, ok := res.(ResetResult)
	if !ok {
		return ResetResult{}, f.typeErr(ActionReset, res)
	}
	return v, nil
}

// dispatch 记录调用并按配置返回结果/错误/延迟。
func (f *FakeChannel) dispatch(ctx context.Context, node Node, a Action, args any) (any, error) {
	f.mu.Lock()
	f.calls = append(f.calls, Call{
		Action:   a,
		Node:     node,
		ActionID: ActionID(f.batchID, node, a),
		Args:     args,
	})
	err := f.errs[a]
	res, hasRes := f.results[a]
	delay := f.delay
	f.mu.Unlock()
	// 先看上下文、再看配置：真实现里请求可能根本发不出去，替身不能比它宽容
	// （U2 的批次被取消时，替身若还交回一个成功结果，就是在掩盖真机上会发生的失败）。
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	if err != nil {
		return nil, err
	}
	if hasRes {
		return res, nil
	}
	return ZeroResult(a), nil
}

// typeErr 报告替身配置错误：结果类型与契约不符。
func (f *FakeChannel) typeErr(a Action, got any) error {
	return fmt.Errorf("the fake for %s was configured with result type %T, which does not match the contract (%T)", a, got, ZeroResult(a))
}

// 编译期断言：替身与真实现都满足同一个接口。
var (
	_ NodeChannel = (*GRPCChannel)(nil)
	_ NodeChannel = (*FakeChannel)(nil)
)
