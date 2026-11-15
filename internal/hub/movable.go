package hub

import (
	"context"
	"fmt"
	"time"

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

// movableOf 判一台机器现在能不能被搬动，返回三态值 + 最短原因。
//
// m 是已经算好的归属结论（调用方已经算过一次，不要再算一遍：两次算就会有两个答案）。
func (s *Server) movableOf(ctx context.Context, v NodeView, m contract.Membership) (string, string) {
	// 一、身份：只有"某套已登记集群的完整成员"才谈得上被搬。
	// 半途的（incomplete）、窗口内的（migrating）、认不出的（unconfirmed）都不该被搬：
	// 前者要补完 join，后两者要人工确认——把它们混进"可迁移清单"正是最贵的误导。
	if !m.Known() {
		// 归属未知要单独说：它不是"看清了它不齐"，而是**判据的输入没到**（老 agent 不上报身份
		// 摘要）。结论一样保守地给 no（不确定就不许搬，与"判据读不到不许当通过"同源），但原因
		// 必须说清缺什么、下一步做什么——否则升级完 hub 的运维只会看到一排"否"而不知道该去升 agent。
		if m.State == contract.MembershipUnknown {
			// 原因以"归属未知"开头：展示层在"可迁移"一列旁边**原样照抄**这句话，状态词不能省。
			return MovableNo, "归属未知：" + m.Reason + "；先升级这台节点的 agent"
		}
		return MovableNo, fmt.Sprintf("归属不是完整成员（%s）：%s", membershipWord(m), m.Reason)
	}
	// 二、环境：名单 / 在线 / 有动作流——与受理共用同一个判定函数。
	if reason := s.blockerReason(v); reason != "" {
		return MovableNo, reason
	}
	// 三、批次占用：正在跑的批次里已经有它，就不能再提交（批次锁是全局的，这里给出更具体的原因）。
	if s.batchOccupancy()[v.MachineID] {
		return MovableNo, "这台在本轮批次里（批次锁期间不能重复提交）"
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
	skip, note := s.checkCooling(coolCtx, entry, v, srcCli, srcErr, false)
	if skip == nil {
		// note 非空 = 冷却这条判据不适用（源集群里已经没有这台机器的登记，
		// 那正是上一次搬离成功的正常结果）。照抄 note，不要编一句"冷却通过"——
		// 两者的证据不同，事后的可核对性也不同。
		if note != "" {
			return MovableYes, fmt.Sprintf("%s 的完整成员；%s", m.Cluster, note)
		}
		return MovableYes, fmt.Sprintf("%s 的完整成员；冷却通过（源集群 Node 年龄 ≥ %s）",
			m.Cluster, roundDuration(s.cfg.Limits.Cooldown.Std()))
	}
	// 区分"冷却没过"与"判据读不到"：前者是明确的 no，后者只能是 unknown。
	if srcErr != nil || srcCli == nil {
		return MovableUnknown, fmt.Sprintf("冷却判据读不到（需要 %s 的集群 API）：%s", m.Cluster, skip.GetReason())
	}
	return MovableNo, skip.GetReason()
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
		return "完整成员"
	case contract.MembershipIncomplete:
		return "身份不齐"
	case contract.MembershipMigrating:
		return "搬家中"
	case contract.MembershipUnassigned:
		return "未接入"
	case contract.MembershipUnconfirmed:
		return "待人工确认"
	default:
		return "未知"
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
		return "不在预登记名单内（或已被拒绝名单拦下）"
	case blockerOffline:
		return fmt.Sprintf("agent 不在线（最后心跳 %s）", v.LastHeartbeat.UTC().Format(time.RFC3339))
	case blockerNoChannel:
		return "agent 在线但还没有动作流：现在发不下去"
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
