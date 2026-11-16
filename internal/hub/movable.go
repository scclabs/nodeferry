package hub

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件回答一个只读问题：**这台机器现在能不能被搬动**。
//
// 它只服务资产视图（`nodes`），不参与受理：受理时的唯一判定仍然是 readiness
// （contract/submit §3.2）。这里的每一条判据都必须与 readiness 落在同一个量上，
// 否则会出现"清单说能搬、提交却被拒"这种没法照做的现场：
//
//	在线 / 有动作流 / 名单       → nodeBlockers（与 readiness 共用同一个函数）
//	冷却（源集群 Node 年龄）      → checkCooling（与 readiness 共用同一个函数）
//	身份（是源集群的完整成员）    → contract.DeriveMembership（与决策拍同源）
//	批次占用                    → 批次锁 + 本批次的机器集合
//
// 三态而不是布尔：`unknown` 是"判据读不到"（例如归属集群的 API 连不上），
// 与"不能搬"（no）的下一步动作完全不同——前者去修 API 连通性，后者在节点或集群上。
// 与 checkCooling 的既有纪律一致：**判据读不到时不能当通过**。

const (
	// MovableYes / MovableNo / MovableUnknown 是 `movable` 字段的三个取值。
	MovableYes     = "yes"
	MovableNo      = "no"
	MovableUnknown = "unknown"
)

// movableOf 判一台机器现在能不能被搬动，返回三态值 + 最短原因 +（冷却拦下时）冷却剩余秒数。
//
// 剩余秒数只在冷却这一支产生，且与 movable 来自同一次源集群 Node 读取；其余情形一律 nil。
//
// m 是已经算好的归属结论（调用方已经算过一次，不要再算一遍：两次算就会有两个答案）。
func (s *Server) movableOf(ctx context.Context, v NodeView, m contract.Membership) (string, string, *int64) {
	// 一、身份：只有"某套已登记集群的完整成员"才谈得上被搬。
	// 半途的（incomplete）、窗口内的（migrating）、认不出的（unconfirmed）都不该被搬：
	// 前者要补完 join，后两者要人工确认——把它们混进"可迁移清单"正是最贵的误导。
	if !m.Known() {
		// 归属未知要单独说：它不是"看清了它不齐"，而是**判据的输入没到**（老 agent 不上报身份
		// 摘要）。结论一样保守地给 no（不确定就不许搬，与"判据读不到不许当通过"同源），但原因
		// 必须说清缺什么、下一步做什么——否则升级完 hub 的运维只会看到一排"否"而不知道该去升 agent。
		if m.State == contract.MembershipUnknown {
			// 原因以"归属未知"开头：展示层在"可迁移"一列旁边**原样照抄**这句话，状态词不能省。
			return MovableNo, "membership unknown: " + m.Reason + "; upgrade this node's agent first", nil
		}
		return MovableNo, fmt.Sprintf("membership is not a complete member (%s): %s", membershipWord(m), m.Reason), nil
	}
	// 二、环境：名单 / 在线 / 有动作流——与受理共用同一个判定函数。
	if reason := s.blockerReason(v); reason != "" {
		return MovableNo, reason, nil
	}
	// 三、批次占用：正在跑的批次里已经有它，就不能再提交（批次锁是全局的，这里给出更具体的原因）。
	if s.batchOccupancy()[v.MachineID] {
		return MovableNo, "this machine is in the current batch (cannot resubmit while the batch lock is held)", nil
	}
	// 四、冷却：判据读的是**它当前所属集群**里 Node 对象的年龄——"刚搬来的节点不马上再搬走"。
	srcCli, srcErr := s.sourceClient(m.Cluster)
	entry := v.Name
	if entry == "" {
		entry = hostOnly(v.Addr)
	}
	// 冷却是逐台的事，一台读不到不该拖累别的台；给判据本身一个上界，资产视图不能被
	// 一套慢 API 拖到超时（readiness 那边由提交方自己控制 ctx）。
	coolCtx, cancel := context.WithTimeout(ctx, movableCoolingTimeout)
	defer cancel()
	// 源集群的 Node 只读一次：下面两件事（"归属与集群侧对不对得上"与冷却判据）读的是同一个对象。
	// 分工与 readiness 完全对齐（那边也是先 sourceNode 再 checkCoolingNode）——两处各读一遍，
	// 不只浪费一次集群 API，还会让两件事看到不同的时刻。
	srcNode, srcNodeErr := s.sourceNode(coolCtx, entry, v, srcCli)
	if errors.Is(srcNodeErr, errSourceNodeAbsent) {
		// **资产视图与提交面必须同判**（就绪核对里那道"推断值专属核对"，见 submit.go）：归属说它是
		// X 的完整成员，而 X 里没有这台机器的 Node 登记——一个完整成员在自己的集群里一定有 Node
		// 对象，所以这个矛盾说明**这份归属快照已经过期**（真机 2026-11-15：刚被搬走，cutover 之后
		// 源集群那条登记就被 hub 自己删了，而 agent 还没重新声明）。
		//
		// 判据读不到时不能当通过，这里连"能搬"都不许说：否则资产视图会推荐一台刚落地的机器，
		// 而提交面要么拒绝它（清单说能搬、提交却被拒），要么在显式 --from 下放行一次没有冷却护栏的搬运。
		return MovableUnknown, fmt.Sprintf("membership uncertain (%s has no Node record for this machine): the identity summary the hub holds was collected at %s; "+
			"this snapshot is probably stale — just moved, and the agent has not re-declared yet. first verify which cluster it belongs to now "+
			"(`nodeferry nodes %s --why`); the node brings the latest identity back itself, no manual table edit needed",
			m.Cluster, identityAgeText(v, s.now()), entry), nil
	}
	skip, note := s.checkCoolingNode(entry, v, srcNode, srcNodeErr, false)
	if note != "" {
		// 今天到不了这里：唯一会产生 note 的情形（源集群里没有登记）已经在上面拦下。留着它是因为
		// note 的语义属于 checkCoolingNode；将来它再添一种"判据不适用"时，这里宁可说"未知"，
		// 也不再回到"能搬"——资产视图说错"能搬"的代价不对称。
		return MovableUnknown, fmt.Sprintf("%s is a complete member; but %s", m.Cluster, note), nil
	}
	if skip == nil {
		return MovableYes, fmt.Sprintf("%s is a complete member; cooldown passed (source cluster Node age ≥ %s)",
			m.Cluster, roundDuration(s.cfg.Limits.Cooldown.Std())), nil
	}
	// 区分"冷却没过"与"判据读不到"：前者是明确的 no，后者只能是 unknown。
	//
	// "读不到"有两种：源集群的**登记凭据拿不到**（srcErr / srcCli），以及**这一台读不出来**
	// （srcNodeErr：API 连不上，或读的过程中出过错）。两者都不能当通过——`nodes` 对外的承诺是
	// "冷却读不到时可迁移未知"，那就得对每一种读不到都成立，而不是只在拿不到凭据时成立。
	if srcErr != nil || srcCli == nil || srcNodeErr != nil {
		return MovableUnknown, fmt.Sprintf("cooldown check unreadable (needs the cluster API of %s): %s", m.Cluster, skip.GetReason()), nil
	}
	return MovableNo, skip.GetReason(), cooldownRemainingOf(srcNode, s.cfg.Limits.Cooldown.Std(), s.now())
}

// cooldownRemainingOf 算"还要多少秒才过冷却期"（向上取整到秒）。
//
// 只读 checkCoolingNode 用的那同一个 Node 对象、同一个时刻（s.now()），因此它与 movable 的结论
// 永远一致，不另读一次集群。冷却已过 / 读不到 Node / 冷却不适用 → nil（不是 0：0 会被读成"已过"）。
func cooldownRemainingOf(node *corev1.Node, cooldown time.Duration, now time.Time) *int64 {
	if node == nil || cooldown <= 0 {
		return nil
	}
	left := cooldown - now.Sub(node.CreationTimestamp.Time)
	if left <= 0 {
		return nil
	}
	secs := int64((left + time.Second - 1) / time.Second) // round up
	return &secs
}

// movableCoolingTimeout 是单台冷却判据的时间上界。
//
// 资产视图会逐台查集群 API，没有上界时"某套集群半死不活"会让整张表卡住——
// 而这张表的用途恰恰是"在故障现场看一眼现状"。
const movableCoolingTimeout = 5 * time.Second

// membershipWord 把归属状态说成人话（只用于拼"为什么不能搬"的原因）。
func membershipWord(m contract.Membership) string {
	switch m.State {
	case contract.MembershipAssigned:
		return "complete member"
	case contract.MembershipIncomplete:
		return "identity incomplete"
	case contract.MembershipMigrating:
		return "migrating"
	case contract.MembershipUnassigned:
		return "unassigned"
	case contract.MembershipUnconfirmed:
		return "pending confirmation"
	default:
		return "unknown"
	}
}

// blocker 是“这台现在下发得出去吗”的判定结果。
//
// 它是 readiness（受理）与资产视图（`nodes`）**共用**的判据：两处各写一遍，就会出现
// “清单说能搬、提交却被拒”。判据只有一份，话术各自负责（提交被拒要说清为什么不能排队，
// 表格里只要一行短原因）。
type blocker int

const (
	blockerNone blocker = iota
	// blockerNotEnrolled：不在预登记名单内，或已被拒绝名单拦下。
	blockerNotEnrolled
	// blockerOffline：心跳不新鲜。
	blockerOffline
	// blockerNoChannel：在线但还没建立动作流（连接刚建立时的瞬间状态）。
	blockerNoChannel
)

func (s *Server) nodeBlocker(v NodeView) blocker {
	if _, ok := s.cfg.Identity.CanAccept(v.MachineID); !ok {
		return blockerNotEnrolled
	}
	if !v.Online {
		return blockerOffline
	}
	if !v.HasChannel {
		return blockerNoChannel
	}
	return blockerNone
}

// blockerReason 把判定结果写成资产视图要的那一行短原因（空串 = 没有阻塞）。
func (s *Server) blockerReason(v NodeView) string {
	switch s.nodeBlocker(v) {
	case blockerNotEnrolled:
		return "not in the pre-enrollment list (or blocked by the deny list)"
	case blockerOffline:
		return fmt.Sprintf("agent offline (last heartbeat %s)", v.LastHeartbeat.UTC().Format(time.RFC3339))
	case blockerNoChannel:
		return "agent online but no action stream yet: cannot deliver actions now"
	default:
		return ""
	}
}

// batchOccupancy 返回正在跑的批次里已经占用的 machine-id 集合。
//
// 为什么需要它：批次锁是全局的，而运维真正想知道的是"这台现在能不能提交"。
// 一台机器在跑的批次里，对它再提交只会被锁挡回来。
func (s *Server) batchOccupancy() map[string]bool {
	out := make(map[string]bool)
	for _, b := range s.batches.list() {
		if !b.isRunning() {
			continue
		}
		for _, n := range b.snapshot().GetNodes() {
			if id := n.GetMachineId(); id != "" {
				out[id] = true
			}
		}
	}
	return out
}

// nodeSkipOf 是给测试与日志用的小工具：把 wire.NodeSkip 的原因摘出来。
func nodeSkipReason(skip *wire.NodeSkip) string {
	if skip == nil {
		return ""
	}
	return skip.GetReason()
}
