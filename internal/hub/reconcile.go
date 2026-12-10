package hub

import (
	"context"
	"strings"

	"github.com/scclabs/nodeferry/internal/contract"
)

// 本文件是**断连对账**：agent 重连后补报本地进度（`ReportState`，契约 §3.5），
// hub 拿它对账批次进度。
//
// 为什么必须有这一步：动作流断了的时候，hub 记的是 `unknown`——"我派发了，但没拿到回执"。
// 节点侧其实知道结果（它把每次动作的状态落了盘），重连时补报上来。
// 不对账的话，"这台到底动没动手"会永久停在 unknown，而**运维下一步该做什么完全取决于它**：
// unknown 的机器既不能重发（可能已经在窗口里了）也不能当成功（可能根本没动）。
//
// 三条口径：
//
//  1. **节点是"它自己动没动手"的权威**：它报的状态覆盖 hub 的 `unknown`。这是补报的全部意义。
//  2. **不一致要留痕，不是静默改写**：hub 记 succeeded、节点报 failed（或反过来）说明有一次
//     重放或两侧对动作归属的理解不同。覆盖（以节点为准）之后必须 Warn，否则这类分歧永远不会被发现。
//  3. **对不上任何动作的补报不当错误**：hub 重启过、批次已经被清掉、动作属于更早的批次——
//     这些都会出现。它们进日志（孤儿），但不能让补报失败：补报失败会让 agent 每次都重报，
//     而节点视图里那份进度是对的。
func (bs *batches) reconcile(machineID string, states []contract.ActionState) (updated, mismatched, orphan int) {
	for _, st := range states {
		batchID, ok := batchIDOfActionID(st.ActionID)
		if !ok {
			orphan++
			continue
		}
		b, ok := bs.get(batchID)
		if !ok {
			orphan++
			continue
		}
		switch b.reconcileAction(machineID, st) {
		case reconcileUpdated:
			updated++
		case reconcileMismatch:
			mismatched++
		default:
			orphan++
		}
	}
	return updated, mismatched, orphan
}

type reconcileOutcome int

const (
	// reconcileUpdated：hub 记的是 unknown，按节点补报改了。
	reconcileUpdated reconcileOutcome = iota
	// reconcileMismatch：两侧都是终态但不一样，以节点为准并留痕。
	reconcileMismatch
	// reconcileNothing：没有这条动作记录（孤儿补报）。
	reconcileNothing
)

// reconcileAction 对账一台机器上的一个动作。
func (b *batch) reconcileAction(machineID string, st contract.ActionState) reconcileOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.progress {
		p := &b.progress[i]
		if p.node.MachineID != machineID {
			continue
		}
		for j := range p.actions {
			if p.actions[j].ActionID != st.ActionID {
				continue
			}
			before := p.actions[j].State
			if before == st.State {
				// 完全一致：什么也不用做（这类补报是常态，不必留痕）。
				return reconcileUpdated
			}
			p.actions[j] = st
			p.state = nodeStateForActionState(st.State)
			p.reason = st.FailureReason()
			if before == contract.StateUnknown || !isFinalState(before) {
				// hub 原来不知道结果，现在知道了：这正是补报要解决的问题。
				return reconcileUpdated
			}
			// 两侧都是终态但不同：以节点为准（它更接近现场），但这是一条要查的线索。
			return reconcileMismatch
		}
	}
	return reconcileNothing
}

// nodeStateForActionState 把动作状态翻成**节点**状态字（进度里两套取值域不是同一个，
// 见 run.go 的 nodeStateOf：动作成功叫 succeeded，节点走完叫 done）。
func nodeStateForActionState(s contract.State) string {
	switch s {
	case contract.StateSucceeded:
		return "done"
	case contract.StateFailed:
		return "failed"
	case contract.StateUnknown:
		return "unknown"
	default:
		// pending/running：节点还在做（补报也可能带上"进行中"的状态）。
		return string(s)
	}
}

// isFinalState 判这个状态字是不是"已经定了"。
func isFinalState(s contract.State) bool {
	switch s {
	case contract.StateSucceeded, contract.StateFailed, contract.StateUnknown:
		return true
	default:
		return false
	}
}

// batchIDOfActionID 从 actionId 里取批次 ID。
//
// actionId 的形态是 `<batchId>/<machineId>/<action>`（契约 §3.4），批次 ID 里没有斜杠
// （生成的形态是 b-<时间>-<序号>，人手写的也被受理时校验过）。
func batchIDOfActionID(actionID string) (string, bool) {
	parts := strings.Split(actionID, "/")
	if len(parts) < 3 || parts[0] == "" {
		return "", false
	}
	return parts[0], true
}

// pruneOrphansAfterReconcile 在 agent 补报之后补删源集群里这台机器的旧登记。
//
// 为什么需要它（F-4）：正常路径 hub 在 cutover 成功后立刻删源集群 Node；但如果 hub
// 在那一刻断连/崩溃，删除没发生，源集群留下孤儿。agent 重连补报"cutover 其实成功了"
// 时，hub 必须把这条补删补上——否则搬回时 kubeadm join 会撞同名对象。
//
// 判据只认 cutover 成功：cutover 一旦成功，节点已经越过不可逆点，源集群登记只剩墓碑。
// 重复补报是幂等的（Node 已不存在时 prune 直接返回）。
//
// 护栏：补报的是**历史**上的 cutover，机器可能已经搬回过源集群。补删前先核对它**现在**的归属
// （见 orphanPruneAllowed），避免误删搬回源集群的现役 Node；拿不准就不删。正常路径（run.go cutover 成功后立即补删）不经过这里。
func (s *Server) pruneOrphansAfterReconcile(ctx context.Context, machineID string, states []contract.ActionState) {
	for _, st := range states {
		if st.Action != contract.ActionCutover || st.State != contract.StateSucceeded {
			continue
		}
		batchID, ok := batchIDOfActionID(st.ActionID)
		if !ok {
			continue
		}
		b, ok := s.batches.get(batchID)
		if !ok {
			continue
		}
		n, ok := b.nodeByMachineID(machineID)
		if !ok {
			continue
		}
		if m, ok := s.orphanPruneAllowed(machineID, b.spec.FromCluster); !ok {
			s.log.Warn("stale source registration kept after late cutover report: machine's current membership does not show it has left the source cluster (fail-closed)",
				"batchId", b.spec.ID, "machineId", machineID, "cluster", b.spec.FromCluster, "node", n.Name,
				"membership", string(m.State), "currentCluster", m.Cluster)
			continue
		}
		s.pruneSourceNodeAfterCutover(ctx, b, n)
	}
}

// orphanPruneAllowed 判断补报后能否补删源集群的旧登记，返回当前归属（供日志）与是否放行。
//
// 放行只在机器**明确不在源集群**时：unassigned，或 assigned / incomplete / migrating 且归属
// 不是源集群。拒绝：无在线会话、unknown（没有身份摘要）、unconfirmed（CA 不在注册表）——
// 这两种状态的 Cluster 为空，因此不能靠"Cluster≠源"放行，必须显式排除；归属就是源集群的一律拒绝。
func (s *Server) orphanPruneAllowed(machineID, fromCluster string) (contract.Membership, bool) {
	id, online := s.sessions.onlineIdentity(machineID)
	if !online {
		return contract.Membership{State: contract.MembershipUnknown, Reason: "no online session"}, false
	}
	m := contract.DeriveMembership(id, s.reg)
	switch m.State {
	case contract.MembershipUnassigned:
		return m, true
	case contract.MembershipAssigned, contract.MembershipIncomplete:
		return m, m.Cluster != "" && m.Cluster != fromCluster
	case contract.MembershipMigrating:
		return m, m.Cluster != fromCluster
	default: // unknown、unconfirmed：拿不准，不删
		return m, false
	}
}
