package contract

import (
	"context"
	"fmt"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// NodeChannel 是 hub 与节点之间的**唯一**抽象（方案 §3.3）：只暴露类型化动作，
// 参数与结果结构体以 docs/contracts/contract-actions.md 为准，线格式见 contract-identity-protocol.md §1。
//
// 为什么必须有这个接口而不是让 hub 直接调 gRPC：hub 的批次、并发、熔断、冷却、对账逻辑
// 必须在没有任何节点与集群的环境下定跑（计划 §7「单元/契约：用假实现，不依赖真机」）。
// 它同时也是一个**进程/角色边界**——不是为测试搭的脚手架（计划 §9 的例外条款就指这里）。
//
// 真实实现只有 GRPCChannel；FakeChannel 只用于测试。
type NodeChannel interface {
	Facts(ctx context.Context, node Node) (nodefacts.Facts, error)
	Prep(ctx context.Context, node Node, args PrepArgs) (PrepResult, error)
	Cutover(ctx context.Context, node Node, args CutoverArgs) (CutoverResult, error)
	Join(ctx context.Context, node Node, args JoinArgs) (JoinResult, error)
	Verify(ctx context.Context, node Node, args VerifyArgs) (VerifyResult, error)
	Reset(ctx context.Context, node Node, args ResetArgs) (ResetResult, error)
}

// FactsArgs 是 facts 的参数：无参数。
type FactsArgs struct{}

// ActionID 确定性派生幂等键：`批次ID / 节点 / 动作`（contract-identity-protocol.md §3.3）。
//
// 两个必须说清的边界：
//   - 它是**同一 hub 生命周期内**的去重键，不是台账；hub 重启后批次要重提交、批次 ID 变化，
//     actionId 随之变化（跨重启的幂等由 agent 的本地事实/方向性幂等承担）；
//   - 节点那一段取 machine-id 优先（Node.Key），因为它是唯一不随搬迁变化的标识。
func ActionID(batchID string, node Node, action Action) string {
	return fmt.Sprintf("%s/%s/%s", batchID, node.Key(), action)
}

// ValidateEnvelope 检查回执/请求外壳是否自洽。
//
// 两端的入口都调它：不合法一律拒绝，不做"猜一个"的容错（契约里 actionId 是幂等键，
// 猜错就等于把 A 节点的结果记到 B 节点名下）。
//
// 载荷允许为空：proto3 里 FactsArgs{}、PrepArgs{}、ResetResult{} 这类全默认值的 message
// 序列化出来就是 0 字节，把它们判成不合法等于拒绝合法请求。
func ValidateEnvelope(env *Envelope) error {
	if env == nil {
		return fmt.Errorf("envelope is empty")
	}
	if env.ActionID == "" {
		return fmt.Errorf("actionId is empty: the idempotency key must not be missing")
	}
	if !env.Action.Valid() {
		return fmt.Errorf("action %q is not in the allowlist (%s)", env.Action, actionList())
	}
	return nil
}
