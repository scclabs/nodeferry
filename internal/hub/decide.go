package hub

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/gate"
	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// 本文件是**决策拍**：一台机器在进入不可逆窗口之前，hub 先看清它现在在哪、该往哪走。
//
// 为什么必须有这一拍（而不是照着提交时的清单闷头跑）：
//
//   - 清单是**提交那一刻**的看法，执行是几十秒到几分钟之后的事。中途有人手工修过机器、
//     上一次批次中断在窗口内、机器被另一套流程搬走过——这些都是纯事实的差异，
//     而"照清单跑"会把差异变成事故（对一台已经属于目标集群的机器重跑 cutover）。
//   - 判据只有一份（`contract.Locate`），hub 与 agent 调的是同一个纯函数；
//     hub 在这里问一次，是为了**在开窗口之前**就把"这台不该搬"的结论落成跳过，
//     而不是让它进到窗口里再发现。
//
// 三件事按顺序做，任何一件不过关都**不派发写入类动作**：
//
//	1. 采事实（`facts`，只读）：动作流上跑一次，结果既进批次进度也当判据；
//	2. 门禁（`gate.Fails`）：形态不合格的机器（例如 kubelet 活着但没有 kubelet.conf）
//	   在这一步判失败——它的身份状态是"半个人"，任何自动动作都只会让现场更难读；
//	3. 定位（`contract.Locate`）：得出这条路（源/无源/只验收/判不了）与下一步动作。
//
// 结论可能**裁剪动作序列**（见 decision.drop）：节点上已经有目标集群的 CA、代理也改指过了，
// 这一步就该直接 join，重跑 cutover 没有意义；反过来"已是目标集群完整成员"的机器
// 只该验收，绝不该再拆一遍。裁剪掉的动作不进进度——它压根没被派发，
// 与"被派发了但节点跳过"是两件事，报告里必须能分开。

// decision 是一台机器决策拍的结论。
type decision struct {
	// Node 是这一拍归属的那台机器。判据里凡是要"与集群侧对象对照身份"的（例如同名 Node
	// 对象是不是这台机器的旧登记），都要用到它的 MachineID——那是身份本身的键。
	Node   batchNode
	Facts  nodefacts.Facts
	Locate contract.LocateResult
	// GateProblems 是门禁给出的问题清单（空 = 通过）。
	GateProblems []string
	// RanFacts 报告这一拍是否已经派发过 facts（派发过的话，动作序列里的 facts 要跳过，
	// 否则同一个动作会被记录两次——节点侧会回放，进度里却多一条）。
	RanFacts bool
	// drop 是被裁掉的动作（值给原因，供审计）。
	drop map[contract.Action]string
	// Workloads 是源节点上仍有业务负载的 Pod（`ns/name`）：放行时供审计，跳过时也在日志里列出。
	Workloads []string
	// Warnings 是风险告知（GPU 等）：不阻断，但必须进报告。
	Warnings []string
	// NeedPostPrepGate 标记本次决策拍因节点将执行 prep 而放行了可由 prep 修复的门禁项：
	// prep 执行成功后、进入不可逆窗口之前，必须重新采集新鲜 facts 并过全量门禁复核。
	NeedPostPrepGate bool
	// SrcAPIHost / TargetVersion 是决策拍记录的门禁输入，供 prep 后全量门禁复核复用。
	SrcAPIHost    string
	TargetVersion string
}

// dropped 报告某个动作是否被决策裁掉，并给出原因。
func (d *decision) dropped(a contract.Action) (string, bool) {
	if d == nil || d.drop == nil {
		return "", false
	}
	reason, ok := d.drop[a]
	return reason, ok
}

// effectiveActions 是裁剪后的动作序列（供审计与日志）。
func (d *decision) effectiveActions(actions []contract.Action) []contract.Action {
	out := make([]contract.Action, 0, len(actions))
	for _, a := range actions {
		if _, ok := d.dropped(a); ok {
			continue
		}
		if d != nil && d.RanFacts && a == contract.ActionFacts {
			continue
		}
		out = append(out, a)
	}
	return out
}

// needsDecision 判这个批次要不要决策拍：只有"要开窗口"的批次才需要。
//
// 只读批次（`facts`/`verify`）**不做**决策：它们不改任何东西，多跑一次 facts 白费一趟；
// 而且 `verify` 自己就会验"我到底是不是目标集群成员"——那才是它的职责。
func needsDecision(actions []contract.Action) bool {
	for _, a := range actions {
		if isWindowAction(a) {
			return true
		}
	}
	return false
}

// gateFails 是"门禁判据"的接缝（生产路径 = internal/gate.Fails）。
//
// 抽成函数值是为了能测**这一层**的判断："有问题就别往前"与"没问题就继续"是两件事，
// 而门禁本身那 20 多条判据有自己的测试（internal/gate）。
type gateFailsFunc func(nodefacts.Facts, string, string) []string

// fullGateFails 运行全量门禁（生产路径 = gate.Fails；测试可覆盖 s.gateFails）。
func (s *Server) fullGateFails(f nodefacts.Facts, srcAPIHost, targetVersion string) []string {
	if s.gateFails != nil {
		return s.gateFails(f, srcAPIHost, targetVersion)
	}
	return gate.Fails(f, srcAPIHost, targetVersion)
}

// prePrepFails 运行含 prep 批次的决策拍硬前提门禁（生产路径 = gate.PrePrepFails）。
// 若测试只替换了 s.gateFails（如 stubGatePasses），沿用它以保持既有测试兼容。
func (s *Server) prePrepFails(f nodefacts.Facts, srcAPIHost, targetVersion string) []string {
	if s.prePrepGateFails != nil {
		return s.prePrepGateFails(f, srcAPIHost, targetVersion)
	}
	if s.gateFails != nil {
		return s.gateFails(f, srcAPIHost, targetVersion)
	}
	return gate.PrePrepFails(f, srcAPIHost, targetVersion)
}

// targetVersionFunc 是"读目标集群 apiserver 版本"的接缝（生产路径 = cluster.Client.ServerVersion）。
// 抽成函数值是为了在单测里不依赖真集群 API；版本判据本身在 internal/gate 里有测试。
type targetVersionFunc func(cluster string) (string, error)

// ciliumCheckFunc 是"判目标集群侧 Cilium IPAM 归属"的接缝（生产路径 = 缓存里的 cluster.Client）。
// 它返回问题清单；空 = 通过。抽成函数值是为了在单测里不依赖真集群 API。
type ciliumCheckFunc func(ctx context.Context, cluster, nodeName string) []string

// gpuWarningsFunc 是"判 GPU 风险告知"的接缝（生产路径 = 缓存里的 cluster.Client）。
// 返回警告清单；空 = 没有需要告知的风险。GPU 是风险告知，不阻断。
type gpuWarningsFunc func(ctx context.Context, cluster string, facts nodefacts.Facts) []string

// nodeStop 是"这台不往前走了"的结论：失败或跳过，以及**归因到哪个动作**。
//
// Recorded 表示这次不通过已经作为一条动作记录进了进度（例如 facts 自己失败了），
// 调用方就只补节点状态、不再造第二条记录——否则报告里会出现"facts 失败 + cutover 失败"
// 这种凭空多出来的失败。
type nodeStop struct {
	Outcome  nodeOutcome
	Action   contract.Action
	Reason   string
	Recorded bool
}

// decideNode 采事实、过门禁、做定位，返回结论。
//
// 第二个返回值非空表示"这台不往前走了"：失败（留失败原因）或跳过（留跳过原因）。
// 两种都要能直接从批次进度里读到——否则"这台怎么了"只能靠翻日志。
func (s *Server) decideNode(ctx context.Context, b *batch, n batchNode, actions []contract.Action) (*decision, *nodeStop) {
	blame := firstWindowAction(actions)
	to, err := s.clusterOf(b.spec.ToCluster, "target")
	if err != nil {
		return nil, &nodeStop{Outcome: outcomeFailed, Action: blame, Reason: err.Error()}
	}
	// 目标集群版本是版本门禁的输入：读不到就失败关闭（不猜）。
	targetVersion, err := s.targetVersion(b.spec.ToCluster)
	if err != nil {
		return nil, &nodeStop{Outcome: outcomeFailed, Action: blame,
			Reason: "cannot read target cluster apiserver version (fail closed): " + err.Error()}
	}

	// 一、采事实。即使动作序列里已经有 facts，也用这一拍的结果——同一个动作 ID，
	// 节点侧会回放上一次的结果，因此"重复派发"在节点上不产生第二次采集。
	res := s.dispatchRecorded(ctx, b, n, contract.ActionFacts, contract.FactsArgs{})
	if res.State != contract.StateSucceeded {
		return nil, &nodeStop{Outcome: outcomeFailed, Action: contract.ActionFacts, Reason: res.Reason, Recorded: true}
	}
	facts, ok := res.Value.(nodefacts.Facts)
	if !ok {
		return nil, &nodeStop{Outcome: outcomeFailed, Action: contract.ActionFacts,
			Reason: fmt.Sprintf("facts receipt decoded as %T, not a node fact", res.Value), Recorded: true}
	}

	// 二、先定位与预判本节点是否实际执行 prep，再按结果分流门禁：
	//   - 本节点实际会跑 prep：决策拍只跑硬前提门禁（PrePrepFails），放行 prep 可自动收敛的
	//     配置项，并在存在待修项时标记 NeedPostPrepGate，由 prep 完成后复核全量门禁；
	//   - 本节点不跑 prep（动作序列不含 prep、verify-only 裁掉 prep、或 PathAmbiguous）：
	//     仍走全量门禁（gate.Fails），与既有判据完全一致。
	loc := contract.Locate(facts, s.reg, to)
	drop := dropForDecision(loc, actions)
	willRunPrep := loc.Path != contract.PathAmbiguous &&
		slices.Contains(actions, contract.ActionPrep) &&
		drop[contract.ActionPrep] == ""

	// 源集群可能不在注册表里（见 cutoverArgs），那时门禁少一条判据而不是判失败。
	from, fromOK := s.registryGet(b.spec.FromCluster)
	srcAPIHost := ""
	if fromOK {
		srcAPIHost = gate.HostOf(from.APIServer)
	}
	var gateProblems []string
	needPostPrepGate := false
	if willRunPrep {
		if problems := s.prePrepFails(facts, srcAPIHost, targetVersion); len(problems) > 0 {
			return nil, &nodeStop{Outcome: outcomeFailed, Action: blame,
				Reason: "gate failed (shape drift; resolve manually and re-run): " + joinProblems(problems)}
		}
		gateProblems = s.fullGateFails(facts, srcAPIHost, targetVersion)
		needPostPrepGate = len(gateProblems) > 0
	} else {
		problems := s.fullGateFails(facts, srcAPIHost, targetVersion)
		if len(problems) > 0 {
			return nil, &nodeStop{Outcome: outcomeFailed, Action: blame,
				Reason: "gate failed (shape drift; resolve manually and re-run): " + joinProblems(problems)}
		}
	}

	// 三、GPU 风险告知（不阻断，但必须进报告）。
	warnings := s.gpuWarnings(ctx, b.spec.ToCluster, facts)

	// 四、定位结论落地。
	d := &decision{
		Node:             n,
		Facts:            facts,
		Locate:           loc,
		GateProblems:     gateProblems,
		RanFacts:         true,
		Warnings:         warnings,
		NeedPostPrepGate: needPostPrepGate,
		SrcAPIHost:       srcAPIHost,
		TargetVersion:    targetVersion,
	}
	if loc.Path == contract.PathAmbiguous {
		// 判不了就不猜：跳过并留痕（契约 §5 的 PathAmbiguous 就是为这一条存在的）。
		return d, &nodeStop{Outcome: outcomeSkipped, Action: blame, Reason: loc.Reason}
	}
	d.drop = drop
	// 四、业务负载。只有这一拍会把节点从源集群拿走（cutover 未被裁掉）时才判：
	// 删除源 Node 对象后，节点上的 Pod 会随之失去节点，而工具不做 drain。
	if loc.Path == contract.PathSource && slices.Contains(actions, contract.ActionCutover) {
		if _, cut := d.dropped(contract.ActionCutover); !cut {
			stop, busy := s.workloadStop(ctx, b, n, contract.ActionCutover)
			d.Workloads = busy
			if stop != nil {
				return d, stop
			}
		}
	}
	return d, nil
}

// workloadStop 判源节点上有没有会被搬走的业务负载。
//
// 判据：源集群里调度到该节点上的 Pod，排除 DaemonSet 管理的与已结束的（runbook §3 的口径）。
// 有则默认跳过并列出前若干个 Pod；`allow_workloads` 放行时返回这些 Pod 供审计，但不拦截。
// 读不到（取不到客户端、列 Pod 报错、节点名为空）一律失败关闭：不能因为"没查到"就当没有负载。
func (s *Server) workloadStop(ctx context.Context, b *batch, n batchNode, blame contract.Action) (*nodeStop, []string) {
	if n.Name == "" {
		return &nodeStop{Outcome: outcomeFailed, Action: blame,
			Reason: "cannot tell this machine's node name in the source cluster: workload check refused (fail closed)"}, nil
	}
	cli, err := s.sourcePods(b.spec.FromCluster)
	if err != nil {
		return &nodeStop{Outcome: outcomeFailed, Action: blame,
			Reason: "cannot read workloads on the source node (fail closed): " + err.Error()}, nil
	}
	pods, err := cli.PodsOnNode(ctx, n.Name)
	if err != nil {
		return &nodeStop{Outcome: outcomeFailed, Action: blame,
			Reason: "cannot read workloads on the source node (fail closed): " + err.Error()}, nil
	}
	busy := workloadPods(pods)
	if len(busy) == 0 {
		return nil, nil
	}
	if b.spec.AllowWorkloads {
		return nil, busy
	}
	const show = 10
	listed := busy
	more := ""
	if len(listed) > show {
		listed = listed[:show]
		more = fmt.Sprintf(" and %d more", len(busy)-show)
	}
	return &nodeStop{Outcome: outcomeSkipped, Action: blame,
		Reason: fmt.Sprintf("node still runs %d workload pod(s) on the source cluster (not DaemonSet): %s%s; "+
			"drain or move them first, or pass --allow-workloads to move the node anyway",
			len(busy), strings.Join(listed, ", "), more)}, busy
}

// workloadPods 返回需要判为业务负载的 Pod（`ns/name`）：排除 DaemonSet 管理的与已结束的。
func workloadPods(pods []corev1.Pod) []string {
	var out []string
	for _, p := range pods {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if ownedByDaemonSet(p) || isStaticPod(p) {
			continue
		}
		out = append(out, p.Namespace+"/"+p.Name)
	}
	return out
}

// isStaticPod 报告 Pod 是否是节点上的静态 Pod（kubelet 从本地清单启动，镜像 Pod 的 owner 是 Node）。
// 它们随节点的 kubelet 配置存在、搬走后由新集群的 kubelet 重建，不是业务负载（真机上的 nginx-proxy-<节点> 即如此）。
func isStaticPod(p corev1.Pod) bool {
	if _, ok := p.Annotations["kubernetes.io/config.mirror"]; ok {
		return true
	}
	for _, ref := range p.OwnerReferences {
		if ref.Kind == "Node" {
			return true
		}
	}
	return false
}

// ownedByDaemonSet 报告 Pod 是否由 DaemonSet 管理（DaemonSet 的 Pod 会随节点一起消失，不算负载）。
func ownedByDaemonSet(p corev1.Pod) bool {
	for _, ref := range p.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// firstWindowAction 是这批动作里第一个 B 段动作（决策拍要开窗口的那个）。
//
// 门禁/定位不通过时**归因到它**：失败记录必须挂在某个动作上（进度是按动作列的），
// 而挂在"这台本来要开的那个窗口"上，读起来正是"它没进窗口就被拦下了"。
func firstWindowAction(actions []contract.Action) contract.Action {
	for _, a := range actions {
		if isWindowAction(a) {
			return a
		}
	}
	return contract.ActionCutover
}

// dropForDecision 把定位结论翻成"哪些动作不派发"。
//
// 判据只有定位结论与动作序列，不看任何别的状态——同一个结论在任何机器上都裁出同一套动作。
func dropForDecision(loc contract.LocateResult, actions []contract.Action) map[contract.Action]string {
	drop := map[contract.Action]string{}
	has := func(a contract.Action) bool {
		for _, x := range actions {
			if x == a {
				return true
			}
		}
		return false
	}
	switch {
	case loc.Path == contract.PathVerifyOnly:
		// 已是目标集群的完整成员：窗口动作一概不做（重开窗口等于把一台健康的机器拆了重建）。
		if has(contract.ActionCutover) {
			drop[contract.ActionCutover] = "node is already a full member of the target cluster; no window needed (" + loc.Reason + "）"
		}
		// 例外：本地还留着窗口凭据时保留 join。这时的 join 不碰集群身份，只跑收尾
		// （改 server、重启 kubelet、**删本地凭据**）——裁掉它就等于把明文 token 永远留在节点上。
		// 判据来自事实（facts.JoinSpecPresent），不是拿“再跑一遍也没坏处”当借口。
		if has(contract.ActionJoin) && loc.NextAction != contract.ActionJoin {
			drop[contract.ActionJoin] = "node is already a full member of the target cluster; no need to join (" + loc.Reason + "）"
		}
		if has(contract.ActionPrep) {
			// prep 会重启 containerd：对一台好机器做这件事没有任何收益。
			drop[contract.ActionPrep] = "node is already a full member of the target cluster; no runtime config change needed (" + loc.Reason + "）"
		}
	case loc.NextAction == contract.ActionJoin:
		// 上一次中断在窗口内（代理已改指、只差 join）：向前走完，不要重跑 cutover。
		if has(contract.ActionCutover) {
			drop[contract.ActionCutover] = "proxy already points to the target control plane and the window is open: just finish the join (" + loc.Reason + "）"
		}
	}
	return drop
}

// dispatchRecorded 派发一个动作并把结果记进批次进度，同时把回执解成领域值。
//
// 与 runNodePipeline 里的派发**必须是同一条路径**（同一个 DispatchTask、同一条 actionId）：
// 决策拍采的 facts 与流水线跑的 facts 是同一个动作，节点侧按 actionId 幂等，
// 因此"决策拍先采一次"不会让节点上多跑一次采集。
func (s *Server) dispatchRecorded(ctx context.Context, b *batch, n batchNode, a contract.Action, args any) TaskResult {
	release, ok := s.acquireActionSlot(ctx, b, a)
	if !ok {
		res := TaskResult{State: contract.StateFailed, Reason: "batch cancelled: no concurrency permit acquired"}
		b.recordAction(s.batches, res)
		return res
	}
	res := s.DispatchTask(ctx, Task{
		BatchID:   b.spec.ID,
		MachineID: n.MachineID,
		Name:      n.Name,
		Action:    a,
		Args:      args,
	})
	release()
	b.recordAction(s.batches, res)
	return res
}

// auditDecision 把决策写进日志：**"为什么开了窗口"必须在事后能回答**。
//
// 这一条是计划里的"决策类审计"：批次进度记的是"发生了什么"（哪台在哪个动作上失败/跳过），
// 而"为什么"（采到的事实是什么、定位到哪条路、裁掉了哪些动作）只在日志里。
func (s *Server) auditDecision(b *batch, n batchNode, d *decision, actions []contract.Action) {
	if d == nil {
		return
	}
	_, dropped := d.dropped(contract.ActionCutover)
	_, droppedJoin := d.dropped(contract.ActionJoin)
	s.log.Info("decision",
		"batchId", b.spec.ID,
		"machineId", n.MachineID,
		"name", n.Name,
		"path", string(d.Locate.Path),
		"nextAction", string(d.Locate.NextAction),
		"effectiveActions", formatActions(d.effectiveActions(actions)),
		"droppedCutover", dropped,
		"droppedJoin", droppedJoin,
		"needPostPrepGate", d.NeedPostPrepGate,
		"workloads", strings.Join(d.Workloads, ","),
		"allowWorkloads", b.spec.AllowWorkloads,
		"reason", d.Locate.Reason,
	)
}

// formatActions 把动作序列拼成人读的一串（日志与拒绝原因里都用它）。
//
// 为什么不用逗号连接各动作的裸名字：报文里 `prep,cutover,join,verify` 是**顺序**，
// 而顺序在这条链路上是信息（窗口内只能向前），所以它必须看起来像一条链。
func formatActions(actions []contract.Action) string {
	out := ""
	for i, a := range actions {
		if i > 0 {
			out += " → "
		}
		out += string(a)
	}
	if out == "" {
		return "(empty)"
	}
	return out
}

// joinProblems 把问题清单拼成一句（报告里读的是这一句）。
func joinProblems(problems []string) string {
	out := ""
	for i, p := range problems {
		if i > 0 {
			out += "；"
		}
		out += p
	}
	return out
}
