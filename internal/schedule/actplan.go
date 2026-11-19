package schedule

import "time"

// ActDecision 是"这一次评估要不要真正发起搬动"的结论（纯函数，不做任何 IO）。
type ActDecision struct {
	// Fire 为 true 表示应当向 hub 提交一批搬动。
	Fire bool
	// Target 是搬动方向（Fire 为 true 时有效）。
	Target Target
	// Nodes 是要搬动的节点名（只含 drift 且 assigned 的节点）。
	Nodes []string
	// Reason 说明为什么 fire 或不 fire，写入决策日志。
	Reason string
}

// ActWindowOpen 判断 now 是否处于某个边界的"可发起"窗口内：[boundary, boundary+wait)。
//
// 只在边界之后开放，不在边界之前提前搬（提前搬会让 07:00 之前的 maas 节点无人使用时就被拉走）。
// 超过 wait 即关闭：不补跑，留给人工。
func ActWindowOpen(now, boundary time.Time, wait time.Duration) bool {
	return !now.Before(boundary) && now.Before(Deadline(boundary, wait))
}

// DecideAct 给出本次评估是否发起搬动。
//
// 发起条件（全部满足）：
//   - 结论是 act（期望与现状不一致，且视图完整、非冻结、非禁用）；
//   - 当前处于本边界的可发起窗口内；
//   - 本边界尚未发起过（alreadyFired 为 false）；
//   - 期望方向与边界方向一致：07:00 边界只允许 work（mlops→maas），20:00 边界只允许 off（maas→mlops）。
//
// 其它情况一律不发起，并给出原因。
func DecideAct(r Result, now, boundary time.Time, wait time.Duration, boundaryTarget Target, alreadyFired bool) ActDecision {
	if r.Verdict != VerdictAct {
		return ActDecision{Reason: "verdict is " + string(r.Verdict) + ", not act"}
	}
	if !ActWindowOpen(now, boundary, wait) {
		return ActDecision{Reason: "outside the act window for this boundary; not fired"}
	}
	if alreadyFired {
		return ActDecision{Reason: "this boundary already fired once; not repeated"}
	}
	if r.Desired != boundaryTarget {
		return ActDecision{Reason: "desired direction " + string(r.Desired) + " does not match boundary direction " + string(boundaryTarget)}
	}
	var nodes []string
	for _, row := range r.Rows {
		if row.Verdict == "drift" {
			nodes = append(nodes, row.Node)
		}
	}
	if len(nodes) == 0 {
		return ActDecision{Reason: "no drifted node to move"}
	}
	return ActDecision{Fire: true, Target: r.Desired, Nodes: nodes, Reason: "boundary act: move drifted nodes"}
}
