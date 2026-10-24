package move

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
)

// ResidueAction 是工具对"目标集群里已存在的同名对象"的处理决定。
type ResidueAction int

const (
	// ResidueNone：目标集群里没有同名对象，按全新节点加入。
	ResidueNone ResidueAction = iota
	// ResidueClean：确认是这台机器自己的死记录，自动清理。
	ResidueClean
	// ResidueRefuse：无法确认归属（活的成员 / 别人的记录 / 读不到事实），停下来交给人。
	ResidueRefuse
)

// residueDecision 是判定结果：动作 + 事实 + 理由。
type residueDecision struct {
	Action        ResidueAction
	HasNode       bool
	HasCiliumNode bool
	// Detail 是人类可读的事实（节点名/IP/Ready/IPAM），写进日志与门禁输出。
	Detail string
	// Reason 只在 Refuse 时有值，写给操作者：为什么不动它、接下来该做什么。
	Reason string
}

// classifyResidue 只根据集群当前事实决定怎么处理目标集群里的同名对象（纯函数，便于单测）。
//
// 为什么不是开关：授权式开关（`--clean-target`）忘掉时的行为是"继续执行"，属于**失败开放**——
// 续跑时漏传就会带着旧 podCIDR 加入目标集群，而且没有任何提示。改成按事实判定之后，
// 同一份集群状态无论判多少次结果都一样（幂等），既不需要记忆，也不存在
// "上次允许过、这次忘了"的窗口。
//
// 规则（每一条都能一句话讲清）：
//   - 同名节点是 Ready 的活成员 → 可能承载业务 Pod，绝不自动删；
//   - 是 NotReady 且 InternalIP 就是本机 → 这台机器的死记录，清理；
//   - 是 NotReady 但 IP 不是本机 → 别人的记录，不动；
//   - 读不到 InternalIP → 判定不了，不动（取不到值 = 失败）；
//   - 只剩 CiliumNode（没有对应 Node）→ 无主的 IPAM 记账，清理。
func classifyResidue(toCluster string, node *corev1.Node, cilium cluster.CiliumNodeInfo, selfIP string) residueDecision {
	d := residueDecision{HasNode: node != nil, HasCiliumNode: cilium.Exists}
	var facts []string
	if node != nil {
		facts = append(facts, fmt.Sprintf("Node(%s, InternalIP=%s, Ready=%t)",
			node.Name, dashIfEmpty(cluster.NodeInternalIP(*node)), isReady(node)))
	}
	if cilium.Exists {
		facts = append(facts, fmt.Sprintf("CiliumNode(IPAM=%s)", dashIfEmpty(strings.Join(cilium.IPAMPodCIDRs, ","))))
	}
	d.Detail = strings.Join(facts, " ")

	switch {
	case node == nil && !cilium.Exists:
		d.Action = ResidueNone
		return d

	case selfIP == "":
		// 连本机 IP 都不知道，就没有任何可以安全比较的基准。
		d.Action = ResidueRefuse
		d.Reason = fmt.Sprintf("无法确定本机 IP，不能判定目标集群 %s 里的同名对象 %s 是否属于这台机器；请先确认 --node 能解析到 IP", toCluster, d.Detail)
		return d

	case node != nil && isReady(node):
		d.Action = ResidueRefuse
		d.Reason = fmt.Sprintf("目标集群 %s 里的同名节点是 **Ready 的活成员**（%s）：它可能承载业务 Pod，工具不会自动删除。"+
			"请人工确认这个名字当前归谁（两个集群同时声称拥有它，就是节点双归属），处理后重跑", toCluster, d.Detail)
		return d

	case node != nil:
		ip := cluster.NodeInternalIP(*node)
		switch {
		case ip == "":
			d.Action = ResidueRefuse
			d.Reason = fmt.Sprintf("目标集群 %s 里的同名节点读不到 InternalIP（%s），无法确认它是不是这台机器的旧记录。"+
				"取不到值 = 失败，工具不会动它：请人工核对后重跑", toCluster, d.Detail)
		case ip != selfIP:
			d.Action = ResidueRefuse
			d.Reason = fmt.Sprintf("目标集群 %s 里的同名节点属于**另一台机器**（InternalIP=%s ≠ 本机 %s）。"+
				"工具不会删除别人的记录：请确认节点名/IP 是否用错，或人工处理后再重跑", toCluster, ip, selfIP)
		default:
			d.Action = ResidueClean
		}
		return d

	default:
		// 只有 CiliumNode：没有归属者的 IPAM 记账（Node 对象已被删过），清掉即可。
		d.Action = ResidueClean
		return d
	}
}

// assessResidue 读取目标集群的当前事实并给出判定。
func assessResidue(ctx context.Context, s *Session) (residueDecision, error) {
	node, err := s.toClient.Node(ctx, s.NodeName)
	if err != nil {
		return residueDecision{}, err
	}
	cn, err := s.toClient.CiliumNode(ctx, s.NodeName)
	if err != nil {
		return residueDecision{}, err
	}
	return classifyResidue(s.To.Name, node, cn, s.NodeIP), nil
}

// cleanTargetResidue 清理目标集群里"这台机器自己的死记录"。
//
// 每一次到达动作点都按当前集群事实重新判定（续跑时预检可能已被跳过，不能依赖预检的结论），
// 因此重复执行是安全的：清理干净后再判就是 ResidueNone。
func cleanTargetResidue(ctx context.Context, s *Session) error {
	d, err := assessResidue(ctx, s)
	if err != nil {
		return fmt.Errorf("检查目标集群残留对象失败: %w", err)
	}
	switch d.Action {
	case ResidueNone:
		return nil
	case ResidueClean:
		if d.HasNode {
			if err := s.toClient.DeleteNode(ctx, s.NodeName); err != nil {
				return fmt.Errorf("删除目标集群残留 Node 失败: %w", err)
			}
		}
		if d.HasCiliumNode {
			if err := s.toClient.DeleteCiliumNode(ctx, s.NodeName); err != nil {
				s.Log.Warn("删除目标集群 CiliumNode 失败（不阻塞）", "err", err)
			}
		}
		s.Log.Info("已自动清理目标集群里这台机器的旧记录，将按全新节点加入", "detail", d.Detail)
		return nil
	default:
		return errors.New(d.Reason)
	}
}

// dashIfEmpty 让"取不到值"在人类可读的事实里显式可见，而不是留下空白。
func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "?"
	}
	return s
}
