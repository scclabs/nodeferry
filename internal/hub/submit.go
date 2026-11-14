package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是本机提交面的服务端（契约 contract-submit.md）。
//
// 这是**第二处跨进程契约面**：第一处（hub ↔ agent）走 mTLS，这一处走 unix socket +
// 内核 uid 断言。两者刻意不共用一套鉴权：agent 可能来自任何机器，所以要证书；
// move 只能来自同一台机器上同一个 uid 的进程，内核已经把这件事断言了，
// 再加一层凭据只会多一份要轮换的东西。

// SubmitOptions 是提交面的输入。
type SubmitOptions struct {
	// SocketPath 是 socket 落点；空 = rolecfg.SocketPath()（与 move 侧同一份默认值）。
	SocketPath string
}

// SubmitSocketPath 解析提交面 socket 的落点。
func (s *Server) SubmitSocketPath() (string, error) {
	if strings.TrimSpace(s.submitPath) != "" {
		return s.submitPath, nil
	}
	return rolecfg.SocketPath()
}

// SubmitGRPCServer 构造提交面服务端：无 TLS，鉴权靠内核给的 uid（见 unixCreds）。
func (s *Server) SubmitGRPCServer() (*grpc.Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.submitSrv != nil {
		return s.submitSrv, nil
	}
	srv := grpc.NewServer(grpc.Creds(unixCreds{}))
	wire.RegisterHubSubmitServer(srv, s)
	s.submitSrv = srv
	return srv, nil
}

// ListenSubmit 建好提交面 socket。
//
// 三件事按顺序做，顺序有讲究（契约 §1"启动自检"）：
//
//  1. 目录按 0700 建：目录一宽，socket 的 0600 就形同虚设（别人能重命名/替换它）；
//  2. socket 已存在时**先试着连一下**：连得上说明有另一个 hub 在跑——拒绝启动，
//     不抢（两个 hub 都以为自己唯一，move 提交到哪个就全看运气）；
//     连不上说明是上次崩溃留下的残留文件——删掉重建；
//  3. 建好后 chmod 0600：`net.Listen("unix")` 受 umask 影响，权限位必须显式设，
//     因为"同 uid 才能连"这条正是整个提交面鉴权的另一半。
func (s *Server) ListenSubmit() (net.Listener, error) {
	path, err := s.SubmitSocketPath()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建提交面目录 %s 失败: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("把提交面目录 %s 权限设为 0700 失败: %w（同 uid 之外的人不该能替换 socket）", dir, err)
	}
	if _, err := os.Stat(path); err == nil {
		if live, why := socketIsLive(path); live {
			return nil, fmt.Errorf("提交面 socket %s 已存在且**能连上**：这台机器上已经有一个 hub 在跑（%s）——"+
				"两个 hub 抢同一个提交面会让 move 提交到其中一个却以为只有一个。先停掉那个 hub 再启动本进程", path, why)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("清理残留的 socket %s 失败: %w", path, err)
		}
		s.log.Info("清理了残留的提交面 socket", "path", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("检查 %s 失败: %w", path, err)
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("监听提交面 %s 失败: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = lis.Close()
		return nil, fmt.Errorf("把 socket %s 权限设为 0600 失败: %w（权限一宽，同机别的用户就能提交任务）", path, err)
	}
	s.log.Info("提交面已监听", "path", path)
	return lis, nil
}

// socketIsLive 试着连一下这个 socket：连得上 = 有人在那里服务。
func socketIsLive(path string) (bool, string) {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return false, err.Error()
	}
	// 连得上就够了：这条链路上只有本机同 uid 的进程能应答（内核断言）。
	// 不做额外握手——那会变成"为了判断有没有人而先实现半个协议"。
	_ = conn.Close()
	return true, "能建立连接"
}

// ServeSubmit 在提交面上服务，直到 ctx 被取消。
func (s *Server) ServeSubmit(ctx context.Context) error {
	lis, err := s.ListenSubmit()
	if err != nil {
		return err
	}
	path, _ := s.SubmitSocketPath()
	defer func() {
		// 主动删掉 socket：下次启动的"自检"就少一次"这是残留还是活的"的判断，
		// 而且能让 `status` 立刻看到"提交面没人监听"（契约 §1 的启动自检正是靠它）。
		_ = os.Remove(path)
	}()
	srv, err := s.SubmitGRPCServer()
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("提交面服务退出: %w", err)
		}
		return nil
	case <-ctx.Done():
		stopped := make(chan struct{})
		go func() {
			srv.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(gracefulStopTimeout):
			srv.Stop()
			<-stopped
		}
		return nil
	}
}

// Submit 受理一批任务（契约 §3）。
//
// **校验失败不等于 RPC 失败**：就绪核对不通过时返回 `accepted = 0` + 逐条 `skipped`，
// 让调用方按"未执行"（退出码 3）收场。只有"这条链路本身不可用"（版本不等、鉴权被拒）
// 才用 gRPC 错误——那是"话没对上/没资格说"，与"这批不能跑"是两件事。
func (s *Server) Submit(ctx context.Context, req *wire.SubmitRequest) (*wire.SubmitResponse, error) {
	if err := checkSubmitVersion(req.GetClientVersion(), req.GetProtocolVersion()); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	actions, err := submitActions(req.GetActions())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	uid, addr := peerUnixInfo(ctx)
	resp := &wire.SubmitResponse{HubVersion: version.Version}

	// —— 就绪核对：任一节点不通过即整批拒绝（契约 §3.2）——
	//
	// 为什么是"整批拒绝"而不是"能跑的先跑"：一次提交的退出码必须能回答"这次动了几台"。
	// 部分执行会让 0 与 1 之间多出一种状态，而运维拿到的只有那个数字。
	skipped := s.readiness(req.GetNodes())
	if len(skipped) > 0 {
		resp.Skipped = skipped
		s.auditSubmit(req, uid, addr, 0, skipped, "就绪核对未通过，整批拒绝（未执行任何动作）")
		return resp, nil
	}
	nodes, err := s.resolveNodes(req.GetNodes())
	if err != nil {
		// 解析失败只在"清单写错"时发生（空清单、重复条目）——这是调用方的用法问题，
		// 按未执行返回（契约 §3.2 第 1 条），并给出可照做的原因。
		resp.Skipped = []*wire.NodeSkip{{Reason: err.Error()}}
		s.auditSubmit(req, uid, addr, 0, resp.Skipped, "清单不可用，整批拒绝")
		return resp, nil
	}
	if _, err := s.reg.Get(req.GetFromCluster()); err != nil {
		resp.Skipped = []*wire.NodeSkip{{Reason: fmt.Sprintf("源集群 %q 不在注册表里：%v", req.GetFromCluster(), err)}}
		s.auditSubmit(req, uid, addr, 0, resp.Skipped, "源集群未知，整批拒绝")
		return resp, nil
	}
	if _, err := s.reg.Get(req.GetToCluster()); err != nil {
		resp.Skipped = []*wire.NodeSkip{{Reason: fmt.Sprintf("目标集群 %q 不在注册表里：%v", req.GetToCluster(), err)}}
		s.auditSubmit(req, uid, addr, 0, resp.Skipped, "目标集群未知，整批拒绝")
		return resp, nil
	}

	batchID := strings.TrimSpace(req.GetBatchId())
	if batchID == "" {
		batchID = newBatchID(s.now())
	}
	spec := BatchSpec{
		ID:           batchID,
		FromCluster:  req.GetFromCluster(),
		ToCluster:    req.GetToCluster(),
		Nodes:        nodes,
		Actions:      actions,
		Concurrency:  int(req.GetConcurrency()),
		ForceCooling: req.GetForceCooling(),
	}
	b, err := s.batches.create(spec)
	if err != nil {
		resp.Skipped = []*wire.NodeSkip{{Reason: err.Error()}}
		s.auditSubmit(req, uid, addr, 0, resp.Skipped, "批次登记失败，整批拒绝")
		return resp, nil
	}
	if !s.acquireBatch() {
		// 批次锁：同一时刻只允许一个批次（契约 §3.2 第 6 条）。已经登记的批次要撤掉，
		// 否则它会永远挂在 Status 里显示 running 而从来没有被跑过。
		s.batches.discard(batchID)
		reason := fmt.Sprintf("已有批次在运行（%s）：一次迁移同一时刻只允许一个批次，请等它结束或先查 `status`", s.runningBatchID())
		resp.Skipped = []*wire.NodeSkip{{Reason: reason}}
		s.auditSubmit(req, uid, addr, 0, resp.Skipped, "批次锁争用，整批拒绝")
		return resp, nil
	}

	resp.BatchId = batchID
	resp.Accepted = int32(len(nodes))
	s.auditSubmit(req, uid, addr, len(nodes), nil, "已受理")
	if spec.Concurrency > 1 {
		// 切片1 串行执行：并发只在 B 段（cutover/join）有意义，而 B 段的信号量
		// 属于切片2（批次与护栏）。这里明说"没生效"，不让调用方以为它生效了。
		s.log.Warn("concurrency 在切片1 暂不生效（批次串行执行）", "batchId", batchID, "concurrency", spec.Concurrency)
	}
	go s.runBatch(b, actions)
	return resp, nil
}

// readiness 做受理前的逐台核对，返回没通过的节点（空 = 全部通过）。
//
// 切片1 的判据（契约 §3.2 的 1/2/4/6）：
//
//	1 清单条目可解析且唯一 → 见 resolveNodes（这里只判"解析得出且在线"）
//	2 agent 在线（心跳新鲜）
//	4 machine-id 在预登记名单内、不在拒绝名单内
//	+ 有动作流（在线但没流 = 发不了动作，必须在这里拦住而不是派发时才失败）
//
// **不在切片1 的两条**：第 3 条"版本达标"由 Hello 协商在连接时就拦住了（视图里的会话
// 都已经过协商），第 5 条"冷却"要读源集群 Node 年龄（切片2，需要集群 API 与并发护栏）。
// 这两条不是忘了——它们各自有明确归属，写在计划 §4 的 U2 切片表里。
func (s *Server) readiness(entries []string) []*wire.NodeSkip {
	var out []*wire.NodeSkip
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		key := strings.TrimSpace(entry)
		if key == "" {
			out = append(out, &wire.NodeSkip{Node: entry, Reason: "清单里有空行：地址或 node 名不能为空"})
			continue
		}
		if seen[key] {
			out = append(out, &wire.NodeSkip{Node: entry, Reason: "清单里重复出现：同一条目出现两次说明清单写错了（去重是调用方的责任，hub 不替它猜该跑一次还是两次）"})
			continue
		}
		seen[key] = true

		machineID, view, ok := s.lookupNode(key)
		if !ok {
			out = append(out, &wire.NodeSkip{Node: entry, Reason: lookupFailReason(key)})
			continue
		}
		if _, ok := s.cfg.Identity.CanAccept(machineID); !ok {
			out = append(out, &wire.NodeSkip{Node: entry, MachineId: machineID,
				Reason: "machine-id 未通过准入（不在 identity.enrolled 内或已被 identity.revoked 拦下）"})
			continue
		}
		if !view.Online {
			out = append(out, &wire.NodeSkip{Node: entry, MachineId: machineID,
				Reason: fmt.Sprintf("agent 不在线（最后心跳 %s，超过判定窗口 %s）：离线节点的动作不会排队等待——窗口内只能向前，排队等于让迁移在没人看着的时候继续",
					view.LastHeartbeat.UTC().Format(time.RFC3339), s.opts.OfflineAfter)})
			continue
		}
		if !view.HasChannel {
			out = append(out, &wire.NodeSkip{Node: entry, MachineId: machineID,
				Reason: "agent 在线但还没建立动作流：动作发不下去（连接刚建立时会出现这种瞬间状态，稍等再提交）"})
			continue
		}
	}
	return out
}

// lookupNode 把清单条目解析到在线视图里的会话。
//
// 切片1 支持两种写法：**machine-id**（权威键）与**预登记名单里的名字**。
// 为什么先做这两种：它们不需要集群 API——而"清单里写 IP 或 node 名，由 hub 从源集群
// Node 对象解析"要读集群（切片2）。契约 §2.1 的"唯一解析点"在就绪核对里，
// 切片2 会把 IP/Node 名解析接到同一个函数上，届时这里多一个分支，判据不变。
func (s *Server) lookupNode(key string) (string, NodeView, bool) {
	for _, v := range s.sessions.views() {
		if v.MachineID == key || (v.Name != "" && v.Name == key) {
			return v.MachineID, v, true
		}
	}
	return "", NodeView{}, false
}

// resolveNodes 把清单解析成"钉死"的批次节点（契约 §3.3）。
func (s *Server) resolveNodes(entries []string) ([]batchNode, error) {
	if len(entries) == 0 {
		return nil, errors.New("节点清单为空：没有要迁移的机器（清单文件写空了，或格式不对）")
	}
	out := make([]batchNode, 0, len(entries))
	for _, entry := range entries {
		key := strings.TrimSpace(entry)
		if key == "" {
			return nil, errors.New("清单里有空行")
		}
		machineID, view, ok := s.lookupNode(key)
		if !ok {
			return nil, fmt.Errorf("清单条目 %q 解析不出对应的 agent：%s", key, lookupFailReason(key))
		}
		out = append(out, batchNode{Entry: key, MachineID: machineID, Name: view.Name})
	}
	return out, nil
}

// lookupFailReason 解释"为什么这台解析不出来"。
//
// 单独写一句是因为这是运维最常撞到的失败：清单写的是 node 名，而 hub 只认
// 已入网机器的 machine-id 与预登记名字。提示里必须说清"该去哪里核对"。
func lookupFailReason(key string) string {
	if id, err := identity.CanonicalMachineID(key); err == nil {
		return fmt.Sprintf("machine-id %s 没有连着：这台 agent 还没拨入，或 machine-id 写错了（节点上 `cat /etc/machine-id` 核对）", id)
	}
	return fmt.Sprintf("清单条目 %q 既不是 machine-id、也不匹配任何在线 agent 的预登记名字：切片1 的清单只支持这两种写法"+
		"（IP / node 名解析要读源集群，属切片2）。先用 `nodeferry status` 看清哪些机器在线、它们的 machine-id 与名字是什么", key)
}

// Status 返回在线视图与批次进度（契约 §4）。
func (s *Server) Status(ctx context.Context, req *wire.StatusRequest) (*wire.StatusResponse, error) {
	if err := checkSubmitVersion("", ""); err != nil {
		// Status 不带版本字段（proto 里没有），因此只做"服务端能不能应答"这一件事。
		// 这里刻意不报错：查状态是排障时的第一个动作，不该被版本协商挡住。
		_ = err
	}
	resp := &wire.StatusResponse{HubVersion: version.Version}
	for _, v := range s.sessions.views() {
		resp.Nodes = append(resp.Nodes, nodeStatusOf(v))
	}
	want := strings.TrimSpace(req.GetBatchId())
	for _, b := range s.batches.list() {
		if want != "" && b.spec.ID != want {
			continue
		}
		resp.Batches = append(resp.Batches, b.snapshot())
	}
	if want != "" && len(resp.Batches) == 0 {
		return nil, status.Errorf(codes.NotFound, "hub 内存里没有批次 %s：批次运行态不落盘（节点是唯一事实源），hub 重启后就没"+
			"有了——这不是错误，是设计；要还原节点侧的事实请问节点自己（agent 的本地进度）", want)
	}
	return resp, nil
}

// Watch 订阅进度事件（契约 §5）。
func (s *Server) Watch(req *wire.StatusRequest, stream wire.HubSubmit_WatchServer) error {
	batchID := strings.TrimSpace(req.GetBatchId())
	events, cancel := s.batches.subscribe(batchID)
	defer cancel()
	for {
		select {
		case <-stream.Context().Done():
			// 观察者走了不影响调度：批次照跑（"节点是唯一事实源"的直接推论）。
			return nil
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
			// 终态即收流：批次结束后没有更多事件了，让调用方自然结束而不是等超时。
			if batchID != "" {
				if b, ok := s.batches.get(batchID); ok && !b.isRunning() {
					return nil
				}
			} else if !s.batches.running() {
				return nil
			}
		}
	}
}

// nodeStatusOf 把在线视图快照搬上线格式。
func nodeStatusOf(v NodeView) *wire.NodeStatus {
	out := &wire.NodeStatus{
		MachineId:         v.MachineID,
		Name:              v.Name,
		Address:           v.Addr,
		AgentVersion:      v.AgentVersion,
		Online:            v.Online,
		LastHeartbeatUnix: v.LastHeartbeat.Unix(),
	}
	if ws, err := contract.EncodeStates(v.States); err == nil {
		out.Actions = ws
	}
	return out
}

// auditSubmit 留痕每次提交（契约 §3.3）。
//
// 为什么审计只记决策、不记全量动作：动作的事实源在节点；hub 这边"谁在什么时候提交了
// 什么、受理了几台、为什么拒绝"才是它独有的信息。把它全记下来是排障与复盘的最小必要集。
func (s *Server) auditSubmit(req *wire.SubmitRequest, uid, addr string, accepted int, skipped []*wire.NodeSkip, verdict string) {
	reasons := make([]string, 0, len(skipped))
	for _, sk := range skipped {
		reasons = append(reasons, fmt.Sprintf("%s(%s): %s", sk.GetNode(), sk.GetMachineId(), sk.GetReason()))
	}
	s.log.Info("提交受理", "verdict", verdict, "callerUid", uid, "callerAddr", addr,
		"from", req.GetFromCluster(), "to", req.GetToCluster(), "nodes", len(req.GetNodes()),
		"accepted", accepted, "forceCooling", req.GetForceCooling(),
		"clientVersion", req.GetClientVersion(), "protocol", req.GetProtocolVersion(),
		"skipped", strings.Join(reasons, "; "))
}

// checkSubmitVersion 是提交面的版本协商（契约 §2）。
//
// 与 agent 那条线刻意不同：这里要求二进制版本**相等**。move 与 hub 是同一个二进制、
// 在同一台机器上——不等只可能是有人把旧二进制拷来用了，宽松只会把这件事藏起来。
// 空字符串表示"这个 RPC 没带版本字段"（Status），此时不做判断。
func checkSubmitVersion(clientVersion, protocolVersion string) error {
	clientVersion = strings.TrimSpace(clientVersion)
	if clientVersion == "" && strings.TrimSpace(protocolVersion) == "" {
		return nil
	}
	hubVersion := version.Version
	if clientVersion != hubVersion {
		return fmt.Errorf("调用方版本 %q 与 hub 版本 %q 不等：move 与 hub 是同一个二进制、在同一台机器上，"+
			"版本不等说明其中一个是旧的（`nodeferry version` 各自核一遍，然后换成同一个二进制）", clientVersion, hubVersion)
	}
	peerProto, err := version.ParseProtocol(protocolVersion)
	if err != nil {
		return fmt.Errorf("调用方协议版本 %q 无法解析: %w", protocolVersion, err)
	}
	if hubProto := version.CurrentProtocol(); !peerProto.Compatible(hubProto) {
		return fmt.Errorf("协议 major 不一致（调用方=%s，hub=%s）：major 变了意味着请求语义变了，双方都不该猜着往下走",
			peerProto, hubProto)
	}
	return nil
}

// submitActions 解析动作子序列：空 = 流水线默认（契约 §3.1）。
func submitActions(ws []wire.Action) ([]contract.Action, error) {
	if len(ws) == 0 {
		return []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}, nil
	}
	out := make([]contract.Action, 0, len(ws))
	for _, wa := range ws {
		a, err := contract.ActionFromWire(wa)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// newBatchID 生成批次 ID。
//
// 形状定成"时间戳 + 序号"是为了**人**：排障时一眼能看出这批是什么时候提的，且能排序。
// 契约明确调用方不得解析它的结构（§7 第 4 条），所以这里改形状不算破坏兼容。
func newBatchID(now time.Time) string {
	return fmt.Sprintf("b-%s-%04d", now.UTC().Format("20060102T150405"), batchSeq())
}

// batchSeq 是同一秒内的序号（本地计数器，够用且不引入随机源）。
var (
	batchSeqMu sync.Mutex
	batchSeqN  int
)

func batchSeq() int {
	batchSeqMu.Lock()
	defer batchSeqMu.Unlock()
	batchSeqN++
	return batchSeqN % 10000
}
