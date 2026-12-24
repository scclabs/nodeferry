package hub

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/contract"
)

// 本文件处理"集群侧的陈旧 Node 对象"。它是 hub 唯一一处主动删集群侧状态的地方。
//
// 真机来由（2026-11-14，见 docs/archive/records/0.6.1-live.md §9 与 §13）：
//
//   - 搬走之后，**源集群**里会留下一条同名对象：`cutover` 停掉 kubelet、抹掉本机身份，
//     从那一刻起再也没有心跳，node-lifecycle-controller 把它翻成 `Unknown` 并打上
//     `node.kubernetes.io/unreachable` taint——但**从不删它**。人手不删，它就一直是墓碑：
//     一条永远 `NotReady` 的节点、连同绑在它名下的 Pod（真机实测 2026-11-14：4 个 DaemonSet
//     Pod 停在那里不再起作用——DaemonSet 的 Pod 归 DaemonSet 所有，删 Node 对象**不会**删它们，
//     它们只是钉在一台死掉的机器上；owner 为 Node 的镜像 Pod 才会随对象一起消失）。
//   - **目标集群**里若还有同名对象，`kubeadm join` 会在 `kubelet-start` 相直接拒绝：
//     `a Node with name "…" and status "Ready" already exists`。
//
// 这两件事本来都要人跑 `kubectl delete node`——而那正是本设计要消灭的东西（hub 是唯一
// 决策者，一条命令搬完）。判据所需的两样证据都在 hub 手上，而且都是**读出来的**、不需要记账：
//
//	本机 machine-id              ← 在线会话（入网时的身份本身，见 contract-identity-protocol.md）
//	对象的 status.nodeInfo.machineID ← kubelet 自己上报的 /etc/machine-id（真机实测三方相等）
//
// 所以"这条对象是不是这台机器的旧登记"是可判定的，不该让人去猜。
//
// 三条判据（"能判就做，判不了就跳过并说清"，与决策拍同一个口径）：
//
//	自己的旧登记（machineID 相等）        → 删。它代表的那份身份已经被我们抹掉了。
//	别人的、还活着的（Ready + 不同 id）    → **拒绝**并说清：两台机器抢一个节点名，
//	                                        人只能改名或换机（kubeadm 那条检查保护的正是它）。
//	别人的、已经死了（非 Ready + 不同 id） → 不碰。它挡不住 kubeadm（kubeadm 只看 Ready），
//	                                        而删别人的登记是别人的事——只记一条日志。

// pruneTargetNodeBeforeJoin 在**目标集群**里清掉会挡住本次 join 的同名对象。
//
// 时机：`joinArgs` 里、派发 join 之前（那时 cutover 已经把本机身份抹掉了，节点确实要重新自举）。
// 为什么必须在这个时机：kubeadm 的 preflight/kubelet-start 只看"同名对象在不在且 Ready"，
// 到了节点上再补救已经晚了。
func (s *Server) pruneTargetNodeBeforeJoin(ctx context.Context, b *batch, d *decision) error {
	if d == nil {
		return nil
	}
	// 已经是目标集群的**完整成员**时一个对象都不许碰：这条路径下的 join 只做收尾
	//（改 server、重启 kubelet、删本地凭据），删掉自己的登记会把一台健康节点的 Pod 全部带走。
	if d.Locate.Path == contract.PathVerifyOnly {
		return nil
	}
	name := pruneNodeName(d)
	if name == "" {
		s.log.Warn("target cluster same-name object not verified: this machine has no usable node name", "batchId", b.spec.ID, "machineId", d.Node.MachineID)
		return nil
	}
	// 读不到判据时**不拦这台机器**（只 Warn）：这个动作在 cutover 之后跑，而 cutover 已经跨过
	// 不可逆点——为一个"顺带做的清理"去拦住一次必须做完的 join，代价比留一条旧对象大得多。
	// 真的被挡住的 join 会带着 kubeadm 的原话失败，那时这条 Warn 就是因果链的第一环。
	cli, err := s.nodePruner(b.spec.ToCluster)
	if err != nil {
		s.log.Warn("target cluster same-name object not verified: failed to get cluster client (machine not blocked; a join blocked by the check would fail with kubeadm's own message)",
			"batchId", b.spec.ID, "machineId", d.Node.MachineID, "cluster", b.spec.ToCluster, "node", name, "err", err)
		return nil
	}
	obj, err := cli.Node(ctx, name)
	if err != nil {
		s.log.Warn("target cluster same-name object not verified: failed to read object (same as above, machine not blocked)",
			"batchId", b.spec.ID, "machineId", d.Node.MachineID, "cluster", b.spec.ToCluster, "node", name, "err", err)
		return nil
	}
	if obj == nil {
		return nil
	}
	objID := nodeMachineID(obj)
	own := d.Node.MachineID
	switch {
	case objID != "" && objID == own:
		// 自己的旧登记：本机身份已经被 cutover 抹掉了，这条对象只代表过去的那份身份。
		if err := cli.DeleteNode(ctx, name); err != nil {
			if nodeReady(obj) {
				// 这条 Ready 的对象一定会挡住 kubeadm（`already exists`）。与其放它进去撞一次，
				// 不如在这里停下并说清：节点本地凭据还在，修好之后重跑这条命令就能接着走。
				return fmt.Errorf("this machine's own old registration %s in target cluster %s cannot be deleted (machineID %s, and it is still Ready): "+
					"kubeadm will reject this join with `a Node with name … already exists`; remove that object first and re-run: %w",
					b.spec.ToCluster, name, objID, err)
			}
			s.log.Warn("stale registration of this machine in target cluster not deleted (not Ready, will not block kubeadm)",
				"batchId", b.spec.ID, "machineId", own, "cluster", b.spec.ToCluster, "node", name, "err", err)
			return nil
		}
		s.log.Info("deleted stale same-name registration in target cluster (this machine's own, identity already wiped by cutover)",
			"batchId", b.spec.ID, "machineId", own, "cluster", b.spec.ToCluster, "node", name)
		return nil
	case nodeReady(obj):
		// 别人的、还活着的同名对象：这是真正的名字撞车，只能人来决定（改名或换机器）。
		return fmt.Errorf("target cluster %s already has a **running** Node named %s (its machineID=%s, this machine=%s): "+
			"two machines cannot share a node name; join will fail with `a Node with name … already exists`. "+
			"decide manually whether to rename or switch machines (this tool does not delete the registration of a live machine)",
			b.spec.ToCluster, name, pruneOrUnknown(objID), pruneOrUnknown(own))
	default:
		// 别人的、已经不在跑的：kubeadm 不拦它（它只拦 Ready），别人的登记也轮不到我们删。
		s.log.Info("target cluster has a same-name Node object that is not this machine and not running: left untouched (kubeadm only blocks Ready nodes)",
			"batchId", b.spec.ID, "machineId", own, "cluster", b.spec.ToCluster, "node", name, "objectMachineId", objID)
		return nil
	}
}

// pruneSourceNodeAfterCutover 在**源集群**里删掉这台机器的登记（墓碑）。
//
// 时机：cutover 成功之后。为什么是"之后"：cutover 之前它还是源集群的合法成员，
// 先删登记再去摘身份，中间失败就会留下"集群里没有它、它还带着源集群身份"的错位状态。
// 为什么可以删：cutover 已经跨过不可逆点（身份抹掉、kubelet 停掉，设计明确不回退），
// 那条对象代表的那份成员资格永远不会再被使用。
//
// 判据只有一个：**machineID 相等才删**。同名但 machineID 不同 = 另一台机器（或者人手工
// 摆过的东西），不碰，只记一条 Warn。
//
// 失败处置：只记 Warn，**不改变本台结论**。不可逆的事已经做完了，这时把这一台判失败会
// 让 join 不再执行——那比留下一条墓碑糟得多（节点停在窗口里）。这条不清零的承诺写在
// contract-actions.md §2.3 的收尾里：清理是尽力而为，失败在 hub 日志里可见。
func (s *Server) pruneSourceNodeAfterCutover(ctx context.Context, b *batch, n batchNode) {
	if b.spec.KeepSourceNode {
		s.log.Info("keeping source cluster registration per --keep-source-node (must be deleted manually before moving this machine back, or join will collide)",
			"batchId", b.spec.ID, "machineId", n.MachineID, "cluster", b.spec.FromCluster, "node", n.Name)
		return
	}
	name := n.Name
	if name == "" {
		s.log.Warn("source cluster registration not cleaned: this machine has no usable node name", "batchId", b.spec.ID, "machineId", n.MachineID)
		return
	}
	cli, err := s.nodePruner(b.spec.FromCluster)
	if err != nil {
		s.log.Warn("source cluster registration not cleaned (if the check cannot read it, report not cleaned rather than pretend clean)",
			"batchId", b.spec.ID, "machineId", n.MachineID, "cluster", b.spec.FromCluster, "node", name, "err", err)
		return
	}
	obj, err := cli.Node(ctx, name)
	if err != nil {
		s.log.Warn("source cluster registration not cleaned: failed to read object",
			"batchId", b.spec.ID, "machineId", n.MachineID, "cluster", b.spec.FromCluster, "node", name, "err", err)
		return
	}
	if obj == nil {
		return
	}
	if objID := nodeMachineID(obj); objID == "" || objID != n.MachineID {
		s.log.Warn("same-name object in source cluster is NOT this machine: left untouched (only this machine's own stale registration is cleaned)",
			"batchId", b.spec.ID, "machineId", n.MachineID, "cluster", b.spec.FromCluster,
			"node", name, "objectMachineId", objID)
		return
	}
	if err := cli.DeleteNode(ctx, name); err != nil {
		s.log.Warn("failed to delete stale source cluster registration (tombstone remains, manual `kubectl delete node` needed)",
			"batchId", b.spec.ID, "machineId", n.MachineID, "cluster", b.spec.FromCluster, "node", name, "err", err)
		return
	}
	s.log.Info("deleted stale source cluster registration (this machine has crossed the irreversible point; the object is now only a tombstone)",
		"batchId", b.spec.ID, "machineId", n.MachineID, "cluster", b.spec.FromCluster, "node", name)
	// Node 对象删成功 = 这个**名字**在源集群里确实属于这台机器，下面两样才敢跟着清。
	// 反过来说：Node 对象读不到或不属于本机时，上面已经 return 了，这里不会去碰别人的东西。
	s.pruneSourceExtras(ctx, b, n, name, cli)
}

// pruneSourceExtras 清源集群里随这台机器留下的另两样集群侧记录：CiliumNode 与这台机器的 CSR。
//
// 为什么它们也要清（契约 §2.3 把三样一起点名了）：搬走之后它们都是孤儿——CSR 是当初入这个
// 集群时签下的请求（含 kubelet-serving），CiliumNode 是 cilium agent 留下的 IPAM 声明，
// 而 IPAM 声明不清会一直占着一个已经不在的机器的地址。cilium-operator 一般在 Node 对象被删后
// 自己会收掉 CiliumNode，但"一般"不等于"一定"（真机 2026-11-14 实测：对象还在）。
//
// CSR 的判据见 nodeCSRForName：真机上身份在**请求体的 CN** 里，不在 spec.username 里。
//
// 一样是尽力而为：单样失败只 Warn，不影响本台结论（不可逆点已过，向前做完 join 优先）。
func (s *Server) pruneSourceExtras(ctx context.Context, b *batch, n batchNode, name string, cli nodePruneClient) {
	if info, err := cli.CiliumNode(ctx, name); err != nil {
		s.log.Warn("CiliumNode not verified (read failed)", "batchId", b.spec.ID, "machineId", n.MachineID,
			"cluster", b.spec.FromCluster, "node", name, "err", err)
	} else if info.Exists {
		if err := cli.DeleteCiliumNode(ctx, name); err != nil {
			s.log.Warn("CiliumNode not deleted", "batchId", b.spec.ID, "machineId", n.MachineID,
				"cluster", b.spec.FromCluster, "node", name, "err", err)
		} else {
			s.log.Info("deleted CiliumNode in source cluster", "batchId", b.spec.ID, "machineId", n.MachineID,
				"cluster", b.spec.FromCluster, "node", name)
		}
	}

	csrs, err := cli.CSRs(ctx)
	if err != nil {
		s.log.Warn("CSR not verified (list failed)", "batchId", b.spec.ID, "machineId", n.MachineID,
			"cluster", b.spec.FromCluster, "node", name, "err", err)
		return
	}
	deleted := 0
	for _, csr := range csrs {
		if !nodeCSRForName(csr, name) {
			continue
		}
		if err := cli.DeleteCSR(ctx, csr.Name); err != nil {
			s.log.Warn("CSR not deleted", "batchId", b.spec.ID, "machineId", n.MachineID,
				"cluster", b.spec.FromCluster, "csr", csr.Name, "err", err)
			continue
		}
		deleted++
	}
	if deleted > 0 {
		s.log.Info("deleted this machine's CSR in source cluster", "batchId", b.spec.ID, "machineId", n.MachineID,
			"cluster", b.spec.FromCluster, "node", name, "count", deleted)
	}
}

// nodeCSRForName 判这条 CSR 是不是"这台机器当初入这个集群时的请求"。
//
// 判据是 CSR **请求体里的 Subject CN**（`system:node:<名字>`），不是 `spec.username`。
// 真机 2026-11-14 实测（kubeadm/kubespray 1.36）：kubelet 自举拿到的几条 CSR 的 username 是
// `system:bootstrap:<tokenID>`，按 username 过滤等于**一条都不删**——一个静默的 no-op 比不做更糟
// （它让"清三样"这句话只兑现了两样）。同一批实测还给出两个细节，都写在这里免得下次再踩：
//   - 请求体是 **PEM**，不是 DER（Go 的 x509.ParseCertificateRequest 只吃 DER）；
//   - 名字在 CN 里，组织是 `system:nodes`（两个都对上才动手更稳，这里只认 CN）。
//
// 解析失败一律"不是这台机器的"：判据读不出来时不动手，与别处的口径一致。
func nodeCSRForName(csr certv1.CertificateSigningRequest, name string) bool {
	want := "system:node:" + name
	if csr.Spec.Username == want {
		return true // some issuance paths write the identity directly into username
	}
	req, err := parseCertRequest(csr.Spec.Request)
	if err != nil {
		return false
	}
	return req.Subject.CommonName == want && slices.Contains(req.Subject.Organization, "system:nodes")
}

// parseCertRequest 解一份证书请求，PEM 与 DER 都收（真机上两种都出现过）。
func parseCertRequest(raw []byte) (*x509.CertificateRequest, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty certificate request")
	}
	if block, _ := pem.Decode(raw); block != nil {
		return x509.ParseCertificateRequest(block.Bytes)
	}
	return x509.ParseCertificateRequest(raw)
}

// pruneNodeName 取"集群侧那条对象的名字"。
//
// 用节点自己上报的名字（在线视图里的 name = 节点的 hostname），而不是清单原文：清单里可以写
// machine-id、可以写 IP、也可以写 node 名，而集群侧那条对象的键只有一个——kubelet 注册时用的
// 名字（kubespray 用 `--hostname-override` 钉死，见 kubelet.env）。
func pruneNodeName(d *decision) string {
	if d.Node.Name != "" {
		return d.Node.Name
	}
	return ""
}

// nodeMachineID 取 kubelet 上报的 /etc/machine-id（`status.nodeInfo.machineID`）。
//
// 它和 hub 用来当身份键的 machine-id 是同一个值：真机实测（2026-11-14）节点本机
// `/etc/machine-id`、源集群墓碑上的该字段、目标集群活对象上的该字段三方逐字相同。
func nodeMachineID(n *corev1.Node) string {
	if n == nil {
		return ""
	}
	return n.Status.NodeInfo.MachineID
}

// nodeReady 只判 Ready condition：kubeadm 那条 `already exists` 检查也只看它。
//
// 不看心跳新鲜度：`Ready=true` 而心跳过期在真机上不是稳定状态（node-lifecycle-controller
// 会把它翻成 Unknown），按心跳判反而会在这段灰度里把"活的别的机器"看成死的。
func nodeReady(n *corev1.Node) bool {
	if n == nil {
		return false
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func pruneOrUnknown(s string) string {
	if s == "" {
		return "(unknown)"
	}
	return s
}
