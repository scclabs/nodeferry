package move

import (
	"fmt"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// nodeStateGate 是"节点现状是否允许这次搬运"的全部判据：纯函数，只吃节点事实与期望身份。
//
// 抽成纯函数有两个原因：
//   - 这是最容易出错、后果最严重的一段逻辑（串集群、把半成品当完成、把干净节点判成脏节点），
//     必须能被穷举单测；
//   - 门禁的松紧只能依赖**事实**（CA 指纹、kubelet.conf 是否存在、kubelet 是否在跑），
//     不能依赖"上次跑到哪一步"的记忆——那正是被删掉的台账曾经扮演的角色，也是漏判的来源。
type gateResult struct {
	Problems []string // 硬失败：任何一条都停下
	Warnings []string // 需要人知道，但可以继续
	Notes    []string // 预检通过的事实（让人看见"检查了什么"）
}

// needsExplicitReset 判断"清理节点上这些残留"是否需要操作者显式确认。
//
// 只有一种情况需要：节点带着**完整**的、不属于目标集群的身份（有 CA 且有 kubelet.conf）。
// 那意味着"这台机器正活在另一套集群里"，误清会串集群。其余残留——只有 CA、只有
// bootstrap-kubelet.conf、kubelet 空转——都是同一次搬运没做完的痕迹，清理是恢复而不是破坏，
// 因此必须自动完成：否则"上一次 join 半途失败"就需要人来判断该加什么参数，那正是心智负担。
func needsExplicitReset(f nodefacts.Facts, to registry.Cluster, reset bool) bool {
	if reset || f.CAFingerprint == "" || f.CAFingerprint == to.CAFingerprint {
		return false
	}
	return f.KubeletConf
}

// hasResidue 表示节点上还留着与身份/引导有关的痕迹（node-reset 需要动作）。
func hasResidue(f nodefacts.Facts) bool {
	return f.CAFingerprint != "" || f.KubeletConf || f.BootstrapKubeletConf || f.KubeletState == "active"
}

// nodeStateGate 按路径判定节点现状。
//
// 有源路径：节点应当还是源集群的活成员。**半摘除状态（kubelet 已停、身份文件已被移走）
// 不算失败**——那说明上一次 detach 中断过，本次从现状继续即可，否则一次中断就会让重跑
// 永远被自己的门禁挡住。
//
// 无源路径：节点上不该有"活着的完整身份"；完整的外来身份要 --reset，半成品残留自动清理，
// 干净节点直接放行。**kubelet 未运行在这里是正常状态**，不是失败。
func nodeStateGate(f nodefacts.Facts, p Path, from, to registry.Cluster, reset bool) gateResult {
	var g gateResult
	note := func(format string, args ...any) { g.Notes = append(g.Notes, fmt.Sprintf(format, args...)) }
	warn := func(format string, args ...any) { g.Warnings = append(g.Warnings, fmt.Sprintf(format, args...)) }
	bad := func(format string, args ...any) { g.Problems = append(g.Problems, fmt.Sprintf(format, args...)) }

	if p == PathSource {
		switch {
		case f.CAFingerprint == "":
			bad("节点读不到 /etc/kubernetes/ssl/ca.crt，无法确认它还在 %s 里", from.Name)
		case f.CAFingerprint == from.CAFingerprint:
			note("节点 %s 当前属于源集群 %s", f.Hostname, from.Name)
		default:
			bad("节点 %s 的 CA 指纹（%s）不属于 %s（判定结果）：位置不明", f.Hostname, short(f.CAFingerprint), from.Name)
		}
		switch {
		case f.KubeletState == "active" && f.KubeletConf:
			note("节点是 %s 的活成员（kubelet 运行中、身份文件完整）", from.Name)
		case f.KubeletState != "active" && !f.KubeletConf:
			warn("节点已处于半摘除状态（kubelet 未运行、没有 kubelet.conf）：上一次搬运在 detach 中途中断过，本次从现状继续")
		case !f.KubeletConf:
			bad("节点 kubelet 在运行却没有 /etc/kubernetes/kubelet.conf：状态自相矛盾，请先人工确认")
		default:
			bad("节点 kubelet 状态为 %s（源集群里应为 active）", f.KubeletState)
		}
		return g
	}

	// 无源路径（也覆盖"已是目标成员、只做验收"）。
	switch {
	case f.KubeletConf && f.CAFingerprint == to.CAFingerprint:
		note("节点 %s 已经是目标集群 %s 的完整成员", f.Hostname, to.Name)
	case f.CAFingerprint == "" && !f.KubeletConf && !f.BootstrapKubeletConf:
		note("节点 %s 上没有集群身份（干净节点）", f.Hostname)
	case f.KubeletConf && f.CAFingerprint != "" && f.CAFingerprint != to.CAFingerprint:
		// 完整的、不属于目标集群的身份：这台机器正活在另一套集群里。
		// 确认（--reset）之后就把旧身份移出并销毁——节点上不留副本，撤销靠反向 move。
		if reset {
			warn("节点 %s 上已有其它集群的完整身份（CA %s）：--reset 已确认，node-reset 会把它移出并销毁（节点上不留副本）",
				f.Hostname, short(f.CAFingerprint))
		} else {
			bad("节点 %s 上已有其它集群的完整身份（CA %s）：直接接入会串集群，确认后加 --reset（工具会把旧身份移出并销毁、清运行时残留）",
				f.Hostname, short(f.CAFingerprint))
		}
	default:
		// 半成品：有目标集群的 CA 但没有 kubelet.conf（join 半途而废）、只剩
		// bootstrap-kubelet.conf、或 kubelet 空转。都不是"另一套集群的身份"，清理即恢复。
		warn("节点 %s 上有上一次尝试的残留（CA %s，kubelet %s）：node-reset 会清理后重做",
			f.Hostname, dashIfEmpty(short(f.CAFingerprint)), f.KubeletState)
	}
	if p == PathNoSource && f.KubeletState == "active" && !needsExplicitReset(f, to, reset) {
		warn("kubelet 正在运行，node-reset 会先停掉它")
	}
	return g
}
