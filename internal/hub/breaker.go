package hub

import (
	"fmt"
	"sync"
	"time"
)

// 批次内的 B 段熔断器（方案 §3.4「熔断」）。
//
// 口径原文：**按"台"计连续失败，连续 2 台失败即暂停放行新的 B 段**（只计 B 段失败；
// A 段的 `facts` / 预渲染与 C 段是只读，`prep` 虽会失败但可重复重跑、不进入不可逆窗口，
// 都不计入），已在窗口内的节点正常收尾；跳过不加计数也不清零，成功清零。
//
// 为什么是"连续"而不是"累计"：累计计数会让一次集群侧的短暂抖动（比如 token 签发限流）
// 永久掐死整批；连续计数表达的是"现在正在出问题"——这正是暂停放行的理由。
//
// 为什么阈值是 2 而不是更多：B 段（cutover + join）是**不可逆**的那一段。
// 第一台失败可能是它自己的问题，第二台紧接着失败就更可能是共同前提出了问题
// （token、代理镜像、apiserver），此时继续放行只会把更多节点带进窗口。
//
// 注意熔断**不是第二把闸**：它只管"暂停放行新的 B 段"，不撤销任何已完成的动作
// （不可逆窗口里没有回退），也不改变已受理批次的结果口径。
const breakerThreshold = 2

// breaker 是批次内的连续失败计数器。
type breaker struct {
	mu          sync.Mutex
	consecutive int
	// runStart 是**当前这串连续失败的第一台**。
	//
	// 为什么记起点而不是"触发的那台"：事后定责看的是"从哪一台开始不对劲"——
	// 触发的那台（第二台）本身可能只是被共同前提拖下水的受害者。
	runStart  string
	trippedAt time.Time
	trippedBy string // the starting entry at the moment of tripping (named explicitly in reports)
}

func newBreaker() *breaker { return &breaker{} }

// recordB 记一次 B 段（cutover/join）的节点结果。
//
// 成功清零（含"已在窗口内的节点后来成功了"这种情形：那说明前提已经恢复，
// 继续暂停就没有理由了）。失败累加，达到阈值即打开。
func (b *breaker) recordB(entry string, ok bool, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		b.consecutive = 0
		b.runStart = ""
		b.trippedAt = time.Time{}
		b.trippedBy = ""
		return
	}
	if b.consecutive == 0 {
		b.runStart = entry
	}
	b.consecutive++
	if b.consecutive >= breakerThreshold && b.trippedAt.IsZero() {
		b.trippedAt = now
		b.trippedBy = b.runStart
	}
}

// allowWindow 回报"现在能不能放一台新的节点进 B 段"，不能时给出原因。
//
// 原因文本是**给运维照做的那句话**（方案 §3.4：不让人翻文档猜）：说清连续失败了几台、
// 从哪一台开始、以及怎么继续（确认问题后重新提交——批次可幂等续跑）。
func (b *breaker) allowWindow() (bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.consecutive < breakerThreshold {
		return true, ""
	}
	return false, fmt.Sprintf("circuit breaker tripped: %d consecutive nodes failed in phase B (cutover/join) (starting from %s, tripped at %s); "+
		"nodes already in the window will finish normally. No new nodes are admitted to the window from here on: first check the common preconditions (bootstrap token, proxy image, apiserver reachability), "+
		"once recovered, resubmit this batch to continue (actions are idempotent; re-running will not repeat changes)",
		b.consecutive, dashIfEmpty(b.trippedBy), b.trippedAt.UTC().Format(time.RFC3339))
}

// recordSyntheticSkip 记一次"hub 主动不放行"（熔断打开）。
//
// 两处刻意的差别（与 recordSyntheticFailure 相比）：
//
//   - 这台机器的结局是**未执行**（skipped），不是失败：它不进成功率的分子分母，
//     也**不进熔断计数**——否则熔断一旦触发就自我强化（每拦一台都记一次失败，计数再也清不了）；
//   - 因此这里**不造动作记录**：那个动作压根没有被派发。造一条 failed 的 ActionState
//     会让"节点拒绝了动作"这个错误结论成立，而真相是 hub 自己拦下的。
func (s *Server) recordSyntheticSkip(b *batch, n batchNode, reason string) {
	b.setNodeState(s.batches, n, "skipped", reason)
}

// state 返回供报告/日志使用的当前状态。
func (b *breaker) state() (consecutive int, tripped bool, by string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.consecutive, b.consecutive >= breakerThreshold, b.trippedBy
}

// dashIfEmpty 让空字符串在文本里显形（报告里 "从  开始" 会让人以为漏了数据）。
func dashIfEmpty(s string) string {
	if s == "" {
		return "(unknown entry)"
	}
	return s
}
