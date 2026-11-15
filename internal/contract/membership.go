package contract

import (
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 本文件回答一个**与目标集群无关**的问题：这台机器**现在**算谁的。
//
// 它与 locate.go 的关系：Locate 回答"为了搬到 to，下一步该做什么"（吃 facts + 注册表 + 目标），
// DeriveMembership 回答"不用搬，它此刻在哪"（吃 facts + 注册表，没有目标）。两者的判据必须
// 落在同一组量上，否则会出现"status 说它在 A、move 却按无源机器处理"这种自相矛盾的现场：
//   - 完整身份（kubelet.conf 在、且有客户端证书或 kubelet 在跑）↔ Locate 的 completeIdentity
//   - 认不出的 CA + 有 kubelet.conf = 位置不明 ↔ Locate 的 PathAmbiguous
//   - 代理 upstream 与注册表**集合完全一致**才算"指向" ↔ Locate 的 proxyPointsTo
//
// 这里**不猜**：判不出来就给 unknown / unconfirmed 并说明原因，与 Locate 的 PathAmbiguous
// 同一纪律（猜错的两种代价都比停下来贵）。

// MembershipState 是"这台现在算谁的"的词表。
//
// 词表只有这一份：CLI 的展示词、wire 字段值、日志都从这里取，展示层不许另造词
// （contract-identity-protocol.md §3.2）。
type MembershipState string

const (
	// MembershipAssigned：是某套已登记集群的完整成员。
	MembershipAssigned MembershipState = "assigned"
	// MembershipIncomplete：CA 属于某套已登记集群，但身份不齐（join 半途）。
	MembershipIncomplete MembershipState = "incomplete"
	// MembershipUnassigned：没有集群身份（全新机器，或上一次搬离已把身份清掉）。
	MembershipUnassigned MembershipState = "unassigned"
	// MembershipUnconfirmed：带着完整身份，但 CA 不在注册表里——位置不明，需人工确认。
	MembershipUnconfirmed MembershipState = "unconfirmed"
	// MembershipMigrating：在不可逆窗口内，或身份与流量指向不一致（搬了一半）。
	MembershipMigrating MembershipState = "migrating"
	// MembershipUnknown：节点没有上报身份摘要（老 agent，或本次连接还没上报）。
	MembershipUnknown MembershipState = "unknown"
)

// Membership 是归属结论。
type Membership struct {
	State MembershipState
	// Cluster 是身份归属的集群名（State 为 assigned / incomplete / migrating 时可能有值）。
	Cluster string
	// PointsTo 是代理（nginx-proxy）上游指向的集群名；空 = 没读到，或不对齐任何已登记集群。
	PointsTo string
	// MigratingFrom / MigratingTo 是搬家的两头，不知道的那一头为空。
	MigratingFrom string
	MigratingTo   string
	// Reason 是给操作者看的一句话（判不出来时说明为什么）。
	Reason string
}

// Known 表示"这台有一个明确的归属"（是某套集群的完整成员）。
//
// 它刻意不等于"State == assigned"以外的任何东西：可迁移、能下发动作，前提都是"它是某套集群的
// 完整成员"。半途的（incomplete）、窗口内的（migrating）、认不出的（unconfirmed）都不该被搬。
func (m Membership) Known() bool { return m.State == MembershipAssigned }

// DeriveMembership 由节点自报的身份摘要 + 执行机上的注册表推出归属。
//
// id 为空值（CollectedAt 为零）表示"这台没上报过"——老 agent 连上来就是这个样子，
// 此时返回 unknown 而不是猜一个"未接入"：没上报与真的是新机器，下一步动作不同
// （前者要升 agent，后者可以直接接入）。
func DeriveMembership(id nodefacts.Identity, reg *registry.Registry) Membership {
	if id.CollectedAt.IsZero() {
		return Membership{
			State: MembershipUnknown,
			// 原因不重复写"归属未知"：状态本身就是它，展示层会按词表显示"未知"。
			Reason: "这台没有上报身份摘要（agent 版本过老，或本次连接尚未上报）",
		}
	}

	var owner registry.Cluster
	hasOwner := false
	if reg != nil && id.CAFingerprint != "" {
		owner, hasOwner = reg.ClusterByFingerprint(id.CAFingerprint)
	}

	m := Membership{}
	// "指向"只在能唯一对齐某套集群时才有值：判据与 Locate 的 proxyPointsTo 同源
	// （集合完全一致，不是"包含"）。
	if reg != nil {
		if c, ok := pointsTo(id.ProxyUpstreams, reg); ok {
			m.PointsTo = c.Name
		}
	}

	// 完整身份：kubelet.conf 是指针，客户端证书才是身份本身。留一个"kubelet 在跑"的出口，
	// 与 Locate 的 completeIdentity 完全一致（证书文件读不到的健康机器不该被判成身份不齐）。
	complete := id.KubeletConf && (id.ClientCertCN != "" || id.KubeletActive)

	switch {
	case hasOwner && complete:
		m.Cluster = owner.Name
		// 窗口内（本地还留着窗口凭据）或"身份在这边、流量已经去了别处"都算搬家中。
		switch {
		case id.JoinSpecPresent:
			m.State = MembershipMigrating
			m.MigratingFrom = owner.Name
			m.MigratingTo = m.PointsTo
			m.Reason = fmt.Sprintf("本地还留着窗口凭据：上一次 %s 没走到收尾，窗口仍然开着", "join")
		case m.PointsTo != "" && m.PointsTo != owner.Name:
			m.State = MembershipMigrating
			m.MigratingFrom = owner.Name
			m.MigratingTo = m.PointsTo
			m.Reason = fmt.Sprintf("身份还属于 %s，代理已经指向 %s：搬了一半（或有人手工改了指向）", owner.Name, m.PointsTo)
		default:
			m.State = MembershipAssigned
			m.Reason = fmt.Sprintf("%s 的完整成员", owner.Name)
		}
	case hasOwner:
		// 有 CA、身份不齐：kubeadm join 半途（先落 PKI，再写 kubelet.conf，最后才有客户端证书）。
		m.Cluster = owner.Name
		m.State = MembershipIncomplete
		m.Reason = fmt.Sprintf("CA 属于 %s，但身份不齐（%s）：join 半途", owner.Name, incompleteWhat(id))
	case id.KubeletConf:
		// 完整身份 + 认不出的 CA：这台正活在别处，但注册表不知道是谁。停，问人。
		m.State = MembershipUnconfirmed
		m.Reason = fmt.Sprintf("带着集群身份（CA %s），但该 CA 不在注册表里：无法判定它属于谁，需人工确认",
			shortHash(id.CAFingerprint))
	case id.JoinSpecPresent:
		// 没有身份、但本地有窗口凭据：窗口内（cutover 已清身份、join 还没装上新身份）。
		m.State = MembershipMigrating
		m.MigratingTo = m.PointsTo
		m.Reason = "没有集群身份，但本地留着窗口凭据：窗口内的机器，只能向前走完"
	default:
		m.State = MembershipUnassigned
		switch {
		case m.PointsTo != "":
			// 这里刻意不判成"搬家中"：新机器按部署基线也会把代理指向某套集群，
			// 与"搬了一半"在节点上看不出区别。两种可能都写出来，让人去核实。
			m.Reason = fmt.Sprintf("没有集群身份；代理指向 %s（可能是新机器的部署基线，也可能是搬运在窗口内中断）：需人工确认", m.PointsTo)
		default:
			m.Reason = "没有集群身份（全新机器，或上一次搬离已经把它清掉）"
		}
	}
	return m
}

// incompleteWhat 说清"身份不齐"缺的是哪一样（与 Locate 的话术一致，便于互相对照）。
func incompleteWhat(id nodefacts.Identity) string {
	switch {
	case !id.KubeletConf:
		return "没有 kubelet.conf"
	case id.ClientCertCN == "" && !id.KubeletActive:
		return "有 kubelet.conf 但既没有客户端证书、kubelet 也不在跑"
	default:
		return "身份不完整"
	}
}

// pointsTo 判"代理 upstream 指向哪套集群"，判据是**集合完全一致**。
//
// 它必须与 Locate 用的 proxyPointsTo 是同一个判据：只要求"包含目标"会把"还指着一个别的
// 集群"当成已完成，那正是不可逆窗口里最贵的错。upstream 为空时返回 false。
func pointsTo(upstreams []string, reg *registry.Registry) (registry.Cluster, bool) {
	if len(upstreams) == 0 {
		return registry.Cluster{}, false
	}
	for _, c := range reg.All() {
		if ProxyPointsTo(upstreams, c) {
			return c, true
		}
	}
	return registry.Cluster{}, false
}

// PointsToText 把 upstream 列表说成人能核对的样子（找不到归属时用）。
//
// 用逗号连接而不是空格：这串东西经常被粘进工单，"a,b" 不会被误读成一个地址。
func PointsToText(upstreams []string) string {
	return strings.Join(upstreams, ",")
}
