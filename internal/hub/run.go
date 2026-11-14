package hub

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"google.golang.org/grpc"

	"github.com/scclabs/nodeferry/internal/contract"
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

// runBatch 按顺序把批次跑完。
//
// 顺序与失败处置（切片1）：
//
//   - **按节点串行、节点内按动作顺序**：单个节点内部一定是顺序的（窗口内只能向前），
//     跨节点的并发是 B 段的优化（切片2 的信号量）；
//   - **某台失败就停这台、继续下一台**：批次的结论按台累计（报告要能回答"哪几台成了"），
//     而一台失败不是"整批中止"的理由——别的机器可能完全健康。停手是人看了报告之后的决定。
func (s *Server) runBatch(b *batch, actions []contract.Action) {
	s.setRunningBatch(b.spec.ID)
	defer s.releaseBatch()

	state := "succeeded"
	for _, n := range b.spec.Nodes {
		b.setNodeState(s.batches, n, "running", "")
		nodeFailed := false
		for _, a := range actions {
			args, err := b.argsFor(a)
			if err != nil {
				// 参数装配不了就**不派发**：让节点收到一个类型不对的空参数，会把
				// "hub 还不会装配这种参数"伪装成"节点拒绝了这次动作"，两边都查不出真相。
				res := TaskResult{
					BatchID: b.spec.ID, MachineID: n.MachineID, Name: n.Name,
					Action: a, State: contract.StateFailed, Reason: err.Error(),
					Started: s.now(), Finished: s.now(),
				}
				b.recordAction(s.batches, res)
				b.setNodeState(s.batches, n, nodeStateOf(res.State), res.Reason)
				nodeFailed = true
				break
			}
			res := s.DispatchTask(context.WithoutCancel(context.Background()), Task{
				BatchID:   b.spec.ID,
				MachineID: n.MachineID,
				Name:      n.Name,
				Action:    a,
				Args:      args,
			})
			b.recordAction(s.batches, res)
			if res.State != contract.StateSucceeded {
				b.setNodeState(s.batches, n, nodeStateOf(res.State), res.Reason)
				nodeFailed = true
				break
			}
		}
		if !nodeFailed {
			b.setNodeState(s.batches, n, "done", "")
		}
		if nodeFailed {
			state = "failed"
		}
	}
	b.finish(s.batches, state)
	s.log.Info("批次结束", "batchId", b.spec.ID, "state", state, "nodes", len(b.spec.Nodes))
}

// argsFor 装配某个动作的参数。
//
// 切片1 只有 `facts` 能自动装配——它本来就不带参数。其余动作的参数（现取运行时配置、
// 目标集群引用与 CA 指纹、bootstrap token、verify 的期望）要读源/目标集群的控制面配置，
// 属于切片2；**返回错误而不是 nil**：nil 会让节点回一句"参数类型不对"，
// 把 hub 的能力缺口伪装成"节点拒绝了这次动作"。要手工跑单个动作做排障，
// 用 `nodeferry hub dispatch --action X --args-file f.json`（它走同一条下发链路）。
func (b *batch) argsFor(a contract.Action) (any, error) {
	switch a {
	case contract.ActionFacts:
		return contract.FactsArgs{}, nil
	default:
		return nil, fmt.Errorf("%s 的参数装配属于切片2（现取运行时配置 / 目标集群引用 / bootstrap token）："+
			"切片1 的批次循环只自动装配 facts。要单独跑这个动作，用 `nodeferry hub dispatch --action %s --args-file <参数 JSON>`——"+
			"它走的是同一条下发链路，不是第二条通路", a, a)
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
	go func() { errs <- wrapServe("节点面", srv.Serve(nodeLis)) }()
	go func() { errs <- wrapServe("提交面", submitSrv.Serve(submitLis)) }()
	s.log.Info("hub 已就绪", "listen", s.cfg.Listen.Addr(), "socket", mustPath(s))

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
		s.log.Warn("入网网段门禁未开启（identity.allowedCIDRs 为空）：任何网段的对端只要持有正确凭据就能入网；" +
			"若节点网段固定，建议配上它——身份仍由 machine-id 承担，这道门禁只防串台")
	} else {
		s.log.Info("入网网段门禁已开启", "allowedCIDRs", s.allowedText)
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%w\n排查：%s", err, listenHint(err, s.cfg.Listen))
	}
	return lis, nil
}

func wrapServe(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s退出: %w", what, err)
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
