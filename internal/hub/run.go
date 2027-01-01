package hub

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// 本文件是"受理之后"的那一半：批次锁、批次驱动、以及 hub 进程的完整启动顺序。
//
// 它与 submit.go 的分工是刻意的：submit.go 只回答"这批能不能受理"，本文件只回答
// "受理了的怎么跑完"。两者的判据完全不同（前者看护栏，后者看结果），混在一起就会
// 出现"跑到一半又去判护栏"的二义状态。

// acquireBatch 抢占批次锁（契约 contract-submit.md §3.2 第 6 条）。
func (s *Server) acquireBatch() bool {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	if s.batchRunning {
		return false
	}
	s.batchRunning = true
	return true
}

// setRunningBatch 记下当前批次的 ID（只用于错误提示"是谁在跑"）。
func (s *Server) setRunningBatch(id string) {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	s.batchRunningID = id
}

func (s *Server) runningBatchID() string {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	return s.batchRunningID
}

func (s *Server) releaseBatch() {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	s.batchRunning = false
	s.batchRunningID = ""
}

// runBatch 把批次跑完。
//
// 并发模型（切片2）——**层级是"动作"而不是"节点"**：
//
//   - 每台机器一个 goroutine，节点内**严格按动作顺序**执行（窗口内只能向前，这条不因并发改变）；
//   - `prep` 进入前取"写入拍"许可（`limits.prepConcurrency`）：prep 会重启 containerd，
//     让十台同时重启是另一种事故；
//   - `cutover` 进入前取"窗口"许可（`limits.cutoverConcurrency`，被请求里的 `concurrency`
//     收窄），`join` 结束（成功或失败）即归还——**不可逆窗口同时开着的台数**就是它。
//     归还必须在 join 之后：切在 cutover 之后等于宽了一倍；永不归还则一台卡住就锁死整批。
//
// 失败处置：某台失败就停这台、继续下一台。批次的结论按台累计（报告要能回答"哪几台成了"），
// 而一台失败不是"整批中止"的理由——别的机器可能完全健康。停手是人看了报告之后的决定。
func (s *Server) runBatch(b *batch, actions []contract.Action) {
	s.setRunningBatch(b.spec.ID)
	defer s.releaseBatch()

	ctx := context.WithoutCancel(context.Background())
	var wg sync.WaitGroup
	var mu sync.Mutex
	outcomes := make([]nodeOutcome, len(b.spec.Nodes))
	for i, n := range b.spec.Nodes {
		wg.Add(1)
		go func(i int, n batchNode) {
			defer wg.Done()
			got := s.runNodePipeline(ctx, b, n, actions)
			mu.Lock()
			outcomes[i] = got
			mu.Unlock()
		}(i, n)
	}
	wg.Wait()

	// 批次结论：任一失败 → failed；全部没轮到（熔断拦下）→ skipped；
	// 否则 succeeded（跳过的机器在进度里逐台可见，见 contract-submit.md §4 的口径）。
	failed, done := 0, 0
	for _, o := range outcomes {
		switch o {
		case outcomeFailed:
			failed++
		case outcomeDone:
			done++
		}
	}
	state := "succeeded"
	switch {
	case failed > 0:
		state = "failed"
	case done == 0:
		state = "skipped"
	}
	// 窗口凭据**先回收、后落批次结论**：token 的用途就是这批机器在窗口内加入目标集群，
	// 批次一结束它就只剩"泄露面"。顺序反了的话，"批次已结束"这个可观察状态会出现在
	// 凭据被删之前——那一段时间里 token 仍然有效，而运维会以为窗口已经关了。
	// 回收失败只记 Warn（见 releaseJoinCred），因此这一步不会改变批次结论。
	if cred, ok := b.creds.release(); ok {
		s.releaseJoinCred(ctx, cred)
	}
	// 先落盘通知、后公布批次结束：看得到"已结束"时事件已经在盘上。
	// finishedAt 此刻还没写，事件时间由 queueNotification 取当前时刻。
	s.queueNotification(b)
	b.finish(s.batches, state)
	consecutive, tripped, _ := b.breaker.state()
	fields := []any{"batchId", b.spec.ID, "state", state, "nodes", len(b.spec.Nodes),
		"concurrency", b.spec.Concurrency, "prepConcurrency", s.cfg.Limits.PrepConcurrency}
	if tripped {
		fields = append(fields, "breakerConsecutiveFailures", consecutive)
	}
	s.log.Info("batch finished", fields...)
}

// runNodePipeline 跑一台机器的动作序列，返回它是否失败。
//
// 参数装配不了就**不派发**（见 argsFor）：让节点收到一个类型不对的空参数，会把
// "hub 还不会装配这种参数"伪装成"节点拒绝了这次动作"，两边都查不出真相。
func (s *Server) runNodePipeline(ctx context.Context, b *batch, n batchNode, actions []contract.Action) nodeOutcome {
	b.setNodeState(s.batches, n, "running", "")

	// 决策拍：含窗口动作的批次，先采事实、过门禁、做定位（见 decide.go），
	// 再决定这台要不要往前走、哪些动作不派发。只读批次不做这一拍。
	var d *decision
	if needsDecision(actions) {
		got, stop := s.decideNode(ctx, b, n, actions)
		d = got
		if d != nil && len(d.Warnings) > 0 {
			b.setNodeWarnings(s.batches, n, d.Warnings)
		}
		if stop != nil {
			s.auditDecision(b, n, d, actions)
			switch {
			case stop.Recorded:
				// 这次不通过已经是一条动作记录（facts 自己失败/回执解不出），只补节点状态。
				b.setNodeState(s.batches, n, nodeStateWord(stop.Outcome), stop.Reason)
			case stop.Outcome == outcomeSkipped:
				s.recordSyntheticSkip(b, n, stop.Reason)
			default:
				s.recordSyntheticFailure(b, n, stop.Action, stop.Reason)
			}
			return stop.Outcome
		}
		s.auditDecision(b, n, d, actions)
	}

	// 窗口许可是**跨动作**持有的：从这台机器进入 B 段（cutover 或 join 的第一个）
	// 一直持有到它的 B 段结束（join 成功，或中途失败）。切在 cutover 之后就还回去，
	// 等于"不可逆窗口同时开着的台数"是并发数的两倍——而那正是这道护栏要限住的东西。
	windowHeld := false
	defer func() {
		if windowHeld {
			b.window.release()
		}
	}()
	enteredWindow := false
	windowFailed := false
	for _, a := range actions {
		// 决策拍的 facts 已经采过（同一个 actionId，节点侧会回放）：这里跳过它，
		// 免得进度里出现两条 facts。
		if d != nil && d.RanFacts && a == contract.ActionFacts {
			continue
		}
		if reason, dropped := d.dropped(a); dropped {
			// 裁掉的动作**不进进度**：它压根没被派发。留一条日志说明为什么没派发。
			s.log.Info("decision dropped action", "batchId", b.spec.ID, "machineId", n.MachineID,
				"action", a, "reason", reason)
			continue
		}
		// 窗口动作的顺序是**先抢许可、再判熔断、最后才装配参数**：
		//
		//   - 先抢许可：许可可能等很久（别的机器占着窗口），而"等到这一刻"正是判断
		//     "还要不要放它进去"的最佳时点——等在那里的节点会在熔断打开时立刻醒过来；
		//   - 熔断判在装配之前：装配 cutover 会**现场签发一张引导 token**（真凭据）。
		//     对一台马上要被拦下的机器签发凭据，等于在目标集群里留下一张只会被删掉的 token，
		//     更糟的是它有一瞬间是有效的。
		if isWindowAction(a) && !windowHeld {
			if !b.window.acquire(ctx) {
				s.recordSyntheticFailure(b, n, a, "batch cancelled: no window permit acquired")
				return outcomeFailed
			}
			windowHeld = true
			enteredWindow = true
			if ok, reason := b.breaker.allowWindow(); !ok {
				s.recordSyntheticSkip(b, n, reason)
				return outcomeSkipped
			}
		}
		args, err := s.argsFor(ctx, b, d, a)
		if err != nil {
			s.recordSyntheticFailure(b, n, a, err.Error())
			if isWindowAction(a) {
				b.breaker.recordB(n.Entry, false, s.now())
			}
			return outcomeFailed
		}
		// 许可的取与还是**成对写在一个动作块里**的：放到外面（例如循环开始/结束）
		// 会让"某台在中途失败"变成一次归还遗漏，而那正是最难查的一类卡死。
		release, ok := s.acquireActionSlot(ctx, b, a)
		if !ok {
			s.recordSyntheticFailure(b, n, a, "batch cancelled: no concurrency permit acquired")
			if isWindowAction(a) {
				b.breaker.recordB(n.Entry, false, s.now())
			}
			return outcomeFailed
		}
		b.startAction(s.batches, n, a, s.now())
		res := s.DispatchTask(ctx, Task{
			BatchID:   b.spec.ID,
			MachineID: n.MachineID,
			Name:      n.Name,
			Action:    a,
			Args:      args,
		})
		// verify 的节点侧检查通过之后，还要判目标集群侧的 Cilium IPAM 归属：
		// 节点本地八项只证明"它信的是目标集群"，不证明"它拿到的地址块属于目标池"。
		// 这一步在 hub 侧做，因为节点没有集群 API；失败即验收失败。
		if a == contract.ActionVerify && res.State == contract.StateSucceeded {
			if problems := s.ciliumCheck(ctx, b.spec.ToCluster, n.Name); len(problems) > 0 {
				res.State = contract.StateFailed
				res.Reason = "acceptance did not pass: " + strings.Join(problems, "; ")
				// 节点侧已 succeeded、由 hub 改判失败：原因只进批次报告不够，必须也进 hub 日志。
				s.log.Warn("acceptance failed on the target-cluster Cilium IPAM check", "batchId", b.spec.ID, "node", n.Name, "reason", res.Reason)
			}
		}
		release()
		// 决策拍因含 prep 放行了待修配置项：prep 成功后、进不可逆窗口前必须重采新鲜 facts
		// 并复核全量门禁。放在 release() 之后避免只读 facts 占用 prepSem，且在 b.recordAction
		// 之前把未收敛结果归因到 prep，避免既写 succeeded 又重复追加失败动作。
		if a == contract.ActionPrep && res.State == contract.StateSucceeded && d != nil && d.NeedPostPrepGate {
			if reason, ok := s.verifyPostPrepGate(ctx, b, n, d); !ok {
				res.State = contract.StateFailed
				res.Reason = reason
				s.log.Warn("post-prep gate verification failed", "batchId", b.spec.ID, "node", n.Name, "reason", reason)
			}
		}
		b.recordAction(s.batches, res)
		if res.State != contract.StateSucceeded {
			b.setNodeState(s.batches, n, nodeStateOf(res.State), res.Reason)
			if isWindowAction(a) {
				windowFailed = true
				b.breaker.recordB(n.Entry, false, s.now())
			}
			return outcomeFailed
		}
		// cutover 成功 → 立刻清掉**源集群**里这台机器的登记。
		//
		// 放在这里而不是放在 cutover 动作里：源集群的写操作属于 hub（节点侧没有集群凭据，
		// 也不该有）。顺序也不能反——cutover 之前它还是源集群的合法成员，先删登记再摘身份，
		// 中间失败会留下"集群里没有它、它还带着源集群身份"的错位状态。
		// 清理失败**不改变本台结论**（不可逆点已过，向前做完 join 优先），只留 hub 日志。
		if a == contract.ActionCutover {
			s.pruneSourceNodeAfterCutover(ctx, b, n)
		}
		// **窗口在 join 结束时关闭**：join 一成功，这台机器就已经是目标集群的成员，
		// 不可逆的事做完了。后面的动作（验收）是只读的，不该再占着窗口许可——
		// 否则"同时开着的窗口数"会被只读动作拖长，而那道护栏本来只该管不可逆的那一段
		// （这也是计划里"验收不阻塞窗口"的落点）。
		if a == contract.ActionJoin && windowHeld {
			b.window.release()
			windowHeld = false
		}
	}
	// 这台机器走完了整段：如果它进过窗口，就记一次 B 段成功（熔断计数清零）。
	// 没进过窗口的（纯 facts/verify 批次）不碰计数器——它不是 B 段的一部分。
	if enteredWindow && !windowFailed {
		b.breaker.recordB(n.Entry, true, s.now())
	}
	b.setNodeState(s.batches, n, "done", "")
	return outcomeDone
}

// verifyPostPrepGate 在 prep 完成后重采一份新鲜 facts 并执行全量门禁复核。
//
// 派发时使用独立的 BatchID（b.spec.ID + ":post-prep"），避免与决策拍首采 facts 撞 actionId
// 而触发 agent 本地 Journal 幂等回放旧脏事实；也不调用 b.recordAction，避免污染批次对外展示的动作列表。
func (s *Server) verifyPostPrepGate(ctx context.Context, b *batch, n batchNode, d *decision) (string, bool) {
	verifyRes := s.DispatchTask(ctx, Task{
		BatchID:   b.spec.ID + ":post-prep",
		MachineID: n.MachineID,
		Name:      n.Name,
		Action:    contract.ActionFacts,
		Args:      contract.FactsArgs{},
	})
	if verifyRes.State != contract.StateSucceeded {
		return "post-prep facts verification failed: " + verifyRes.Reason, false
	}
	freshFacts, ok := verifyRes.Value.(nodefacts.Facts)
	if !ok {
		return fmt.Sprintf("post-prep facts verification failed: facts receipt decoded as %T, not a node fact", verifyRes.Value), false
	}
	d.Facts = freshFacts
	if problems := s.fullGateFails(freshFacts, d.SrcAPIHost, d.TargetVersion); len(problems) > 0 {
		return "post-prep gate check still failed: " + joinProblems(problems), false
	}
	return "", true
}

// nodeOutcome 是一台机器的结局。
//
// 为什么需要第三个取值（skipped）：被熔断拦下的那些机器**没有失败**，只是没轮到。
// 把它们并进 failed 会污染成功率，也违反契约的口径（"未执行"与"失败"必须分开，
// 见 contract-cli-errors.md §2）。
type nodeOutcome int

const (
	outcomeDone nodeOutcome = iota
	outcomeFailed
	outcomeSkipped
)

// isWindowAction 判这个动作是否属于 B 段（不可逆窗口）。
//
// 全仓只有这一份判据：冷却的适用面（submit.go 的 needsCooling）与窗口许可、
// 熔断计数都必须落在同一组动作上，否则会出现"冷却按 cutover 判、熔断按 join 判"
// 这种没人能推理的一致性。
func isWindowAction(a contract.Action) bool {
	return a == contract.ActionCutover || a == contract.ActionJoin
}

// acquireActionSlot 按动作取**单动作**的并发许可，返回归还函数。
//
// 只有 prep 需要：它是"写入拍"（会重启 containerd），与窗口宽度是两件事。
// 窗口许可（cutover 进、join 出）不在这里取——它必须跨动作持有，见 runNodePipeline。
// 其余动作（facts/verify/reset）不取许可：它们不改变窗口宽度，也不重启节点组件。
func (s *Server) acquireActionSlot(ctx context.Context, b *batch, a contract.Action) (func(), bool) {
	switch a {
	case contract.ActionPrep:
		if !s.prepSem.acquire(ctx) {
			return nil, false
		}
		return s.prepSem.release, true
	default:
		return func() {}, true
	}
}

// recordSyntheticFailure 记一次"hub 自己就没能下发"的失败。
//
// 它必须**进批次进度**（而不是只写日志）：move 与 runbook 读的是批次结果，
// 只在日志里出现等于"这台消失了"。
func (s *Server) recordSyntheticFailure(b *batch, n batchNode, a contract.Action, reason string) {
	now := s.now()
	b.recordAction(s.batches, TaskResult{
		BatchID: b.spec.ID, MachineID: n.MachineID, Name: n.Name, Action: a,
		State: contract.StateFailed, Reason: reason, Started: now, Finished: now,
	})
	b.setNodeState(s.batches, n, "failed", reason)
}

// argsFor 装配某个动作的参数。
//
// 六个动作各自怎么装：
//
//	facts    无参数（它本来就是"读现状"）
//	prep     现取目标集群控制面的运行时配置（runtimeconfig.go）
//	cutover  注册表里的目标集群引用 + 源集群 API 主机 + 现场签发的窗口凭据（args_cluster.go）
//	join     同批次有 cutover 时不带凭据（节点本地那份 0600 的 join-spec.json 就是凭据）
//	verify   只带期望值（CA 指纹 + 节点本地 API 入口）
//	reset    按节点本地事实全清（不在默认流水线内，显式点名才会走到）
//
// **装配不出来就返回错误**，绝不回退成"发一个空参数让节点去报参数错"：
// 那会把 hub 的能力缺口伪装成"节点拒绝了这次动作"，两边都查不出真相。
func (s *Server) argsFor(ctx context.Context, b *batch, d *decision, a contract.Action) (any, error) {
	switch a {
	case contract.ActionFacts:
		return contract.FactsArgs{}, nil
	case contract.ActionPrep:
		// prep 的运行时配置是**现取**的（从目标集群控制面读一次，随本动作下发，不落盘）：
		// 取值失败就让这一台失败停手，绝不拿半份配置去改节点的 containerd（见 prepArgs）。
		return s.prepArgs(ctx, b)
	case contract.ActionCutover:
		return s.cutoverArgs(ctx, b)
	case contract.ActionJoin:
		return s.joinArgs(ctx, b, d)
	case contract.ActionVerify:
		return s.verifyArgs(b)
	case contract.ActionReset:
		// reset 不在默认流水线内：能走到这里说明调用方在动作序列里显式点名要它。
		return s.resetArgs(b), nil
	default:
		return nil, fmt.Errorf("argument assembly for %s belongs to slice 2 (fetch runtime config / target cluster reference / bootstrap token now): "+
			"the batch loop currently auto-assembles only facts. To verify on its own whether it can be dispatched, use `nodeferry hub dispatch --node <id|name> --action %s`: "+
			"it uses the same dispatch path (same Submit, same scheduler), not a second route", a, a)
	}
}

// nodeStateWord 把节点结局翻成进度里的状态字（skipped 是一个**独立**结局，
// 见 contract-submit.md §3.4：它既不是失败也不是成功）。
func nodeStateWord(o nodeOutcome) string {
	switch o {
	case outcomeFailed:
		return "failed"
	case outcomeSkipped:
		return "skipped"
	default:
		return "done"
	}
}

// nodeStateOf 把动作状态翻成节点状态字（proto 的 NodeProgress.state 取值域不同：
// 节点成功叫 done，动作成功叫 succeeded——两套取值域不一致是有意的，
// "这台完成了"与"这个动作成功了"不是同一件事）。
func nodeStateOf(st contract.State) string {
	switch st {
	case contract.StateSucceeded:
		return "done"
	case contract.StateUnknown:
		return "unknown"
	default:
		return "failed"
	}
}

// discard 撤掉一个已登记但没被受理的批次。
//
// 为什么需要它：批次锁争用时我们已经把批次登记进注册表了（登记在前、抢锁在后，
// 否则"受理"这件事会被拆成两步而不是一次判断）。此刻撤掉它，否则
// `status` 会永远显示一个从没跑过、也永远不会跑的 running 批次。
func (bs *batches) discard(id string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if _, ok := bs.byID[id]; !ok {
		return
	}
	delete(bs.byID, id)
	for i, got := range bs.order {
		if got == id {
			bs.order = append(bs.order[:i], bs.order[i+1:]...)
			break
		}
	}
}

// isRunning 报告批次是否还在跑。
func (b *batch) isRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == "running"
}

// Run 是 hub 进程的完整启动顺序：节点面（mTLS）+ 提交面（unix socket）并行服务，
// 任一退出即整体收摊。
//
// 顺序上有两处刻意：
//
//   - **先建提交面，再建节点面**：提交面是本地运维要用的入口，它建不起来（端口/权限/
//     已有 hub 在跑）时应该立刻失败，而不是"节点面已经对外监听、但本地还没法提交"；
//   - **任一服务返回错误就取消另一个**：半个 hub 比没有 hub 更糟——节点连得上却提交不了，
//     或反过来，都会让人以为系统在工作。
func (s *Server) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// 提交面先做一次"能不能建起来"的探测：socket 的启动自检（残留 / 已有 hub）在
	// 真正监听前就能判出来，把失败留给启动阶段而不是第一条连接。
	submitLis, err := s.ListenSubmit()
	if err != nil {
		return err
	}
	nodeLis, err := s.listenNode()
	if err != nil {
		_ = submitLis.Close()
		return err
	}

	srv, err := s.GRPCServer()
	if err != nil {
		_ = submitLis.Close()
		_ = nodeLis.Close()
		return err
	}
	submitSrv, err := s.SubmitGRPCServer()
	if err != nil {
		_ = submitLis.Close()
		_ = nodeLis.Close()
		return err
	}

	errs := make(chan error, 2)
	go func() { errs <- wrapServe("node plane", srv.Serve(nodeLis)) }()
	go func() { errs <- wrapServe("submit plane", submitSrv.Serve(submitLis)) }()
	s.log.Info("hub ready", "listen", s.cfg.Listen.Addr(), "socket", mustPath(s))

	// 调度循环与两个服务同生命周期（生产入口是这里，不是 ServeListener）。
	// 启动失败直接收掉两个监听并返回：半个 hub 比没有 hub 更糟（见上面的注释）。
	schedDone, err := s.startSchedule(ctx)
	if err != nil {
		cancel()
		s.shutdown(srv, submitSrv)
		return fmt.Errorf("schedule: %w", err)
	}
	// 收尾顺序：服务先停（shutdown），再取消并等待调度循环退出；defer 保证任一返回路径都执行。
	defer s.stopSchedule(cancel, schedDone)
	defer s.startNotify(ctx)()
	// 只读 Prometheus /metrics 端点（可选，默认关闭）。
	stopMetrics, err := s.startMetrics(ctx)
	if err != nil {
		cancel()
		s.shutdown(srv, submitSrv)
		return err
	}
	defer stopMetrics()
	// 证书有效期：启动查一次，之后每日重查；Run 返回前等它退出。
	expiryCtx, cancelExpiry := context.WithCancel(ctx)
	defer s.stopExpiryWatch(cancelExpiry, s.startExpiryWatch(expiryCtx))

	select {
	case <-ctx.Done():
		// 与 ServeListener 同样的两步收尾：先温和、超时再强停。
		s.shutdown(srv, submitSrv)
		if path, err := s.SubmitSocketPath(); err == nil {
			_ = removeSocket(path)
		}
		return nil
	case err := <-errs:
		cancel()
		s.shutdown(srv, submitSrv)
		return err
	}
}

// listenNode 建节点面的监听（与 Serve 同一套提示）。
func (s *Server) listenNode() (net.Listener, error) {
	addr := s.cfg.Listen.Addr()
	if len(s.allowed) == 0 {
		s.log.Warn("enrollment CIDR gate is disabled (identity.allowedCIDRs is empty): any peer holding valid credentials can enroll from any network; " +
			"if the node subnet is fixed, consider setting it: identity is still carried by machine-id; this gate only guards against cross-talk")
	} else {
		s.log.Info("enrollment CIDR gate enabled", "allowedCIDRs", s.allowedText)
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%w\nhint: %s", err, listenHint(err, s.cfg.Listen))
	}
	return lis, nil
}

func wrapServe(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s exited: %w", what, err)
}

func (s *Server) shutdown(servers ...*grpc.Server) {
	done := make(chan struct{})
	go func() {
		for _, srv := range servers {
			srv.GracefulStop()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(gracefulStopTimeout):
		for _, srv := range servers {
			srv.Stop()
		}
		<-done
	}
}

// expiryCheckInterval 是证书重查间隔；生产 24 小时，包内变量只为让测试缩短它，不是配置项。
var expiryCheckInterval = 24 * time.Hour

// checkCertExpiry 写出 CA（New 时已解析）与服务端证书的到期预警。服务端证书每次重读文件（只读证书，不碰私钥）；
// 读不到要单独报，否则"没有预警"会被误读成"证书没问题"。
func (s *Server) checkCertExpiry(now time.Time) {
	certs := []identity.NamedCert{{Role: "ca", Path: s.cfg.PKI.CACert, Cert: s.ca.Cert}}
	raw, err := os.ReadFile(s.cfg.PKI.ServerCert)
	var leaf *x509.Certificate
	if err == nil {
		leaf, err = identity.ParseCertPEM(raw)
	}
	if err != nil {
		s.log.Warn("cannot check the server certificate expiry", "path", s.cfg.PKI.ServerCert, "err", err)
	} else {
		certs = append(certs, identity.NamedCert{Role: "server", Path: s.cfg.PKI.ServerCert, Cert: leaf})
	}
	for _, w := range identity.ExpiryWarnings(now, certs) {
		kv := []any{"certificate", w.Role, "path", w.Path, "notAfter", w.NotAfter.UTC().Format(time.RFC3339),
			"remainingDays", int(w.Remaining / (24 * time.Hour))}
		if w.Expired {
			s.log.Error("certificate has expired", kv...)
		} else {
			s.log.Warn("certificate expires soon", kv...)
		}
	}
}

// startExpiryWatch 启动时查一次，之后每 expiryCheckInterval 重查，直到 ctx 取消；
// 返回的 done 在循环退出后关闭。
func (s *Server) startExpiryWatch(ctx context.Context) <-chan struct{} {
	s.checkCertExpiry(time.Now())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(expiryCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.checkCertExpiry(time.Now())
			}
		}
	}()
	return done
}

// stopExpiryWatch 取消并有界等待重查循环退出（同 stopSchedule）。
func (s *Server) stopExpiryWatch(cancel context.CancelFunc, done <-chan struct{}) {
	cancel()
	select {
	case <-done:
	case <-time.After(gracefulStopTimeout):
		s.log.Warn("certificate expiry watch did not exit within the shutdown timeout; returning anyway")
	}
}

func mustPath(s *Server) string {
	path, err := s.SubmitSocketPath()
	if err != nil {
		return ""
	}
	return path
}

func removeSocket(path string) error {
	return os.Remove(path)
}
