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
	corev1 "k8s.io/api/core/v1"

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
	tm := serverTiming
	srv := grpc.NewServer(
		grpc.Creds(unixCreds{}),
		grpc.MaxConcurrentStreams(tm.MaxConcurrentStreams),
		grpc.ConnectionTimeout(tm.ConnectionTimeout),
	)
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
		return nil, fmt.Errorf("failed to create submit-surface directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to set submit-surface directory %s mode to 0700: %w (no one outside this uid should be able to replace the socket)", dir, err)
	}
	if _, err := os.Stat(path); err == nil {
		if live, why := socketIsLive(path); live {
			return nil, fmt.Errorf("submit socket %s already exists and **accepts connections**: a hub is already running on this machine (%s) — "+
				"two hubs competing for one submit surface would let move submit to one of them while believing there is only one. Stop that hub before starting this process", path, why)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("failed to clean up stale socket %s: %w", path, err)
		}
		s.log.Info("removed stale submit-surface socket", "path", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("failed to check %s: %w", path, err)
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on submit surface %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = lis.Close()
		return nil, fmt.Errorf("failed to set socket %s mode to 0600: %w (with broad permissions, other local users could submit tasks)", path, err)
	}
	s.log.Info("submit surface listening", "path", path)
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
	return true, "connection established"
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
			return fmt.Errorf("submit surface server exited: %w", err)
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

	// —— 源集群：写清楚就用写的，没写就按归属推断 ——
	//
	// `--from` 曾经是必填（理由：批次要记方向，冷却判据读的正是源集群里 Node 的年龄）。
	// 但那个答案 hub 本来就有：每台机器的归属由它上报的 kubelet CA 指纹命中注册表得出
	// （`nodes` 里"身份=<集群>"那一列，同一份判据在 `movableOf` 里也在用）。让操作者
	// 抄一遍不只是多余——冷却判据读的就是他抄的那个名字，抄成一个存在但不相干的集群时，
	// 判据会以"源集群里没有这台机器的登记"空读通过（见 checkCooling 的 errSourceNodeAbsent），
	// 护栏被静默旁路。改成推断后这个输入变成 hub 自己核对过的答案。
	fromCluster := strings.TrimSpace(req.GetFromCluster())
	fromInferred := false
	if fromCluster == "" {
		var inferSkips []*wire.NodeSkip
		fromCluster, inferSkips = s.inferFromCluster(ctx, req.GetNodes())
		if len(inferSkips) > 0 {
			resp.Skipped = inferSkips
			s.auditSubmit(req, uid, addr, fromCluster, false, 0, inferSkips, "source cluster cannot be inferred; whole batch rejected (no action taken)")
			return resp, nil
		}
		fromInferred = true
	}
	resp.FromCluster = fromCluster

	// —— 调度边界保护：整批拒绝（契约 §3.2 第 7 条）——
	//
	// 放在就绪核对之前：保护期是"这一批根本不该开"的整批级判据，先答它
	// 可以省掉保护窗口内每次重试的集群读取。scheduler 自己的提交不受此限
	// （boundaryProtect 内部判 isSchedulerCtx）。
	if reason := s.boundaryProtect(ctx); reason != "" {
		resp.Skipped = []*wire.NodeSkip{{Reason: reason}}
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, resp.Skipped, "schedule boundary protection; whole batch rejected (no action taken)")
		return resp, nil
	}

	// —— 就绪核对：任一节点不通过即整批拒绝（契约 §3.2）——
	//
	// 为什么是"整批拒绝"而不是"能跑的先跑"：一次提交的退出码必须能回答"这次动了几台"。
	// 部分执行会让 0 与 1 之间多出一种状态，而运维拿到的只有那个数字。
	ready := s.readiness(ctx, req.GetNodes(), fromCluster, fromInferred, actions, req.GetForceCooling())
	if len(ready.reject) > 0 {
		resp.Skipped = ready.reject
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, ready.reject, "readiness check failed; whole batch rejected (no action taken)")
		return resp, nil
	}
	nodes := ready.ready
	if len(nodes) == 0 {
		// 全被冷却拦下：与整批拒绝一样"什么都没做"，但原因逐条在 skipped 里。
		resp.Skipped = ready.skip
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, ready.skip, "all nodes blocked by cooldown (no action taken)")
		return resp, nil
	}
	if _, err := s.reg.Get(fromCluster); err != nil {
		resp.Skipped = []*wire.NodeSkip{{Reason: fmt.Sprintf("source cluster %q is not in the registry: %v", fromCluster, err)}}
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, resp.Skipped, "source cluster unknown; whole batch rejected")
		return resp, nil
	}
	if _, err := s.reg.Get(req.GetToCluster()); err != nil {
		resp.Skipped = []*wire.NodeSkip{{Reason: fmt.Sprintf("target cluster %q is not in the registry: %v", req.GetToCluster(), err)}}
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, resp.Skipped, "target cluster unknown; whole batch rejected")
		return resp, nil
	}

	if req.GetAllowWorkloads() && isSchedulerCtx(ctx) {
		resp.Skipped = []*wire.NodeSkip{{Reason: "the scheduler may not pass allow_workloads: a scheduled move skips nodes that still carry workloads"}}
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, resp.Skipped, "scheduler asked for allow_workloads; whole batch rejected (no action taken)")
		return resp, nil
	}
	batchID := strings.TrimSpace(req.GetBatchId())
	if batchID == "" {
		batchID = newBatchID(s.now())
	}
	spec := BatchSpec{
		ID:           batchID,
		FromCluster:  fromCluster,
		ToCluster:    req.GetToCluster(),
		Nodes:        nodes,
		Actions:      actions,
		Concurrency:  s.resolveConcurrency(req.GetConcurrency()),
		ForceCooling: req.GetForceCooling(),
		// 源集群旧登记默认清（见 nodeprune.go）：不清就只剩僵尸，还挂着该节点的 Pod。
		KeepSourceNode: req.GetKeepSourceNode(),
		AllowWorkloads: req.GetAllowWorkloads(),
	}
	b, err := s.batches.create(spec)
	if err != nil {
		resp.Skipped = []*wire.NodeSkip{{Reason: err.Error()}}
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, resp.Skipped, "batch registration failed; whole batch rejected")
		return resp, nil
	}
	if !s.acquireBatch() {
		// 批次锁：同一时刻只允许一个批次（契约 §3.2 第 6 条）。已经登记的批次要撤掉，
		// 否则它会永远挂在 Status 里显示 running 而从来没有被跑过。
		s.batches.discard(batchID)
		reason := fmt.Sprintf("another batch is running (%s): only one batch may run at a time; wait for it to finish or check `status` first", s.runningBatchID())
		resp.Skipped = []*wire.NodeSkip{{Reason: reason}}
		s.auditSubmit(req, uid, addr, fromCluster, fromInferred, 0, resp.Skipped, "batch lock contended; whole batch rejected")
		return resp, nil
	}

	resp.BatchId = batchID
	resp.Accepted = int32(len(nodes))
	resp.Skipped = ready.skip
	verdict := "accepted"
	if len(ready.skip) > 0 {
		verdict = fmt.Sprintf("accepted (%d node(s) skipped by cooldown, %d dispatched)", len(ready.skip), len(nodes))
	}
	if len(ready.notes) > 0 {
		verdict += "；" + strings.Join(ready.notes, "；")
	}
	s.auditSubmit(req, uid, addr, fromCluster, fromInferred, len(nodes), ready.skip, verdict)
	go s.runBatch(b, actions)
	return resp, nil
}

// resolveConcurrency 定下这个批次的**不可逆窗口宽度**（许可数）。
//
// 规则（契约 contract-submit.md §3.1）：
//
//	0（或没写）→ 取 hub 配置的 limits.cutoverConcurrency
//	写了       → 取较小者：**调用方只能收窄，不能放宽**
//
// 为什么只许收窄：配置里那个数是运维按节点规模与网络算出来的上限（也是启动时校验过的），
// 让一次请求把它顶掉，等于让"最多同时开多少台窗口"这件事由最后一刻的命令行决定。
// 第一次上真机想保守一点（例如只放 5 台），收窄就够了。
func (s *Server) resolveConcurrency(requested int32) int {
	limit := s.cfg.Limits.CutoverConcurrency
	if limit < 1 {
		limit = 1
	}
	want := int(requested)
	if want <= 0 {
		return limit
	}
	if want > limit {
		s.log.Warn("requested concurrency exceeds configured limit, capped to the limit (callers may only narrow, not widen)",
			"requested", want, "limit", limit)
		return limit
	}
	return want
}

// readinessResult 是就绪核对的结果。
//
// 为什么分成三份而不是一个列表：契约把"整批拒绝"与"按台跳过"分得很清楚
// （contract-submit.md §3.2 的表尾）——整批拒绝的全部价值在于"这次什么都没做"，
// 而冷却是一台一台的事（一台被拦不代表别的台也拦）。把两者混在一个返回值里，
// 迟早有人写出"有一台冷却就把整批拒了"。
type readinessResult struct {
	// ready 是通过全部判据、可以下发的节点（machine-id 已钉死）。
	ready []batchNode
	// reject 非空 = 整批拒绝（accepted=0，什么都别跑）。
	reject []*wire.NodeSkip
	// skip 是按台跳过（冷却）：其余照跑。
	skip []*wire.NodeSkip
	// notes 是"放行时也值得留痕"的实测值（目前只有 force_cooling 放行的冷却年龄）。
	notes []string
}

// readiness 做受理前的逐台核对（契约 §3.2 的 1–5 条）。
//
// 逐条落在哪：
//
//	1 清单条目可解析且唯一 → resolveEntries（语法与重复）+ lookupEntry（解析到会话）
//	2 agent 在线（心跳新鲜）
//	3 agent 版本达标 → 已由 Hello 协商在连接时拦住（视图里的会话都过了协商）
//	4 machine-id 在预登记名单内、不在拒绝名单内
//	5 冷却：该台在源集群的 Node 年龄 ≥ limits.cooldown，或调用方带 force_cooling
//	+ 有动作流（在线但没流 = 发不了动作，必须在这里拦，而不是派发时才失败）
//
// 第 5 条是唯一的"按台跳过"。它的判据读**源集群**的 Node：那台机器是什么时候成为
// 源集群成员的——刚搬来的节点不该马上再被搬走（运行示例场景 3）。
// 读不到（源集群里没有这个 Node / kubeconfig 不可用）同样按台跳过：**判据读不到时
// 不能当通过**，但也不该因此把别的台一起拦下。
func (s *Server) readiness(ctx context.Context, entries []string, fromCluster string, fromInferred bool,
	actions []contract.Action, forceCooling bool) readinessResult {
	var res readinessResult
	if err := resolveEntries(entries); err != nil {
		res.reject = append(res.reject, &wire.NodeSkip{Reason: err.Error()})
		return res
	}

	// 源集群客户端按需构造：只有清单里出现"node 名"或需要读冷却判据时才用到它。
	// 取不到客户端时**不整批拒绝**：machine-id 写法的清单完全不需要集群 API，
	// 把"没有 kubeconfig"变成"连 facts 都跑不了"是没道理的（那一台会被按台跳过）。
	//
	// 构造本身失败**不当成"这台没问题"**：sourceNode 在 srcCli 为 nil 时给出
	// "the registered kubeconfig for the source cluster is unavailable"，冷却判据照旧按"读不到 ≠ 通过"跳过这一台。
	srcCli, _ := s.sourceClient(fromCluster)

	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		key := strings.TrimSpace(entry)
		if seen[key] {
			continue // duplicate already rejected as a whole batch by resolveEntries
		}
		seen[key] = true

		machineID, view, ok := s.lookupEntry(ctx, key, srcCli)
		if !ok {
			res.reject = append(res.reject, &wire.NodeSkip{Node: entry, Reason: lookupFailReason(key, srcCli != nil)})
			continue
		}
		// “下发得出去吗”的三条判据由 nodeBlocker 一处判定（资产视图 `nodes` 用的是同一份）：
		// 这里只负责把结论翻译成受理场景的拒绝理由。两处各写一遍判据，就会出现
		// “清单说能搬、提交却被拒”。
		switch b := s.nodeBlocker(view); b {
		case blockerNotEnrolled:
			res.reject = append(res.reject, &wire.NodeSkip{Node: entry, MachineId: machineID,
				Reason: "machine-id did not pass admission (not in identity.enrolled, or blocked by identity.revoked)"})
			continue
		case blockerOffline:
			res.reject = append(res.reject, &wire.NodeSkip{Node: entry, MachineId: machineID,
				Reason: fmt.Sprintf("agent offline (last heartbeat %s, beyond the judgement window %s): actions for offline nodes are not queued — inside the window the only direction is forward; queuing would let the migration continue unattended",
					view.LastHeartbeat.UTC().Format(time.RFC3339), s.opts.OfflineAfter)})
			continue
		case blockerNoChannel:
			res.reject = append(res.reject, &wire.NodeSkip{Node: entry, MachineId: machineID,
				Reason: "agent is online but has no action stream yet: actions cannot be delivered (this transient state occurs right after connecting; wait a moment and submit again)"})
			continue
		}
		if !needsCooling(actions) {
			// 只读批次不判冷却：冷却的含义是"刚搬来的节点不马上再搬走"，而
			// `facts`/`verify` 什么也没搬。把只读批次也拦下，只会让人为了看一眼
			// 现场去写 force_cooling——那道护栏就变成"随手就绕"的东西了。
			res.ready = append(res.ready, batchNode{Entry: key, MachineID: machineID, Name: view.Name})
			continue
		}
		// 源集群的 Node 只读一次：下面两件事（"推断出来的源集群里有这台机器的登记吗"与冷却判据）
		// 读的是同一个对象——读两遍不只浪费一次集群 API，还会让两件事看到不同的时刻。
		srcNode, srcNodeErr := s.sourceNode(ctx, key, view, srcCli)
		if fromInferred && errors.Is(srcNodeErr, errSourceNodeAbsent) {
			// **推断值专属的一道核对**（2026-11-15 真机）：身份摘要是节点在**连接/重连时**上报的
			// 快照，因此一台刚搬完的机器在 agent 重连之前，hub 手里的归属仍然是**旧**集群
			// （`nodes` 那列也会这么显示）。这时冷却判据读的是旧集群，而旧集群那条登记早在
			// 上一次搬离时就被清掉了 → 判据没有输入，`errSourceNodeAbsent` 那条"冷却不适用"
			// 本是为"窗口内中断后重跑同一条命令"设计的，于是变成"刚搬来的机器可以马上再搬走"。
			//
			// 显式 `--from` 不走这条判据：那是人写下的方向，而"源集群里没有登记"在那种情况下
			// 正是重跑的正常现场（cutover 之后登记就被清掉，而那台机器此时也已没有集群身份，
			// 推断根本不会走到这里）。拒的是"拿一个可能过期的归属去空读冷却判据"。
			res.reject = append(res.reject, &wire.NodeSkip{Node: entry, MachineId: machineID,
				Reason: fmt.Sprintf("the inferred source cluster %s has no Node record for this machine: the identity summary the hub holds was collected at %s (agents report only on connect/reconnect), "+
					"it is very likely an old snapshot left by a just-completed move — first check which cluster it really belongs to with `nodeferry nodes --why %s`, "+
					"then explicitly pass --from <real source cluster>; do not read the cooldown check from a possibly stale membership"+
					"(that would silently remove the guard that a just-moved node is not moved again immediately)",
					fromCluster, identityAgeText(view, s.now()), key)})
			continue
		}
		if skip, note := s.checkCoolingNode(key, view, srcNode, srcNodeErr, forceCooling); skip != nil {
			res.skip = append(res.skip, skip)
			continue
		} else if note != "" {
			res.notes = append(res.notes, note)
		}
		res.ready = append(res.ready, batchNode{Entry: key, MachineID: machineID, Name: view.Name})
	}
	return res
}

// needsCooling 判这个批次的动作序列**会不会真正搬动什么**。
//
// 判据只看两个动作：`cutover`（打开不可逆窗口）与 `join`（关窗、真正加入新集群）。
// `prep` 会重启 containerd 但不改集群归属，`facts`/`verify` 是只读，`reset` 不与目标
// 集群绑定——它们都不构成"又搬了一次"，因此不受冷却约束。
func needsCooling(actions []contract.Action) bool {
	for _, a := range actions {
		if a == contract.ActionCutover || a == contract.ActionJoin {
			return true
		}
	}
	return false
}

// identityAgeText 把"这份身份摘要是多久以前采的"写成一句人话。
//
// 拒绝/提示里要带它：归属判据读的是一个**快照**，而"快照有多旧"正是运维判断
// "是不是刚搬完、agent 还没重连"的唯一线索（也是这套判据唯一会失准的地方）。
func identityAgeText(view NodeView, now time.Time) string {
	at := view.Identity.CollectedAt
	if at.IsZero() {
		return "unknown time (this machine has never reported an identity summary)"
	}
	return fmt.Sprintf("%s (%s ago)", at.UTC().Format(time.RFC3339), roundDuration(now.Sub(at)))
}

// inferFromCluster 由每台机器的**当前归属**推断源集群（`--from` 缺省时）。
//
// 判据与 `nodes` 的"身份=<集群>"、`movableOf` 的归属完全同源：
// `contract.DeriveMembership` 用节点上报的 kubelet CA 指纹命中注册表。
//
// 刻意**不要源集群客户端**：要推断的正是源集群，而按 node 名解析要读源集群的 Node 对象——
// 那就是先有鸡还是先有蛋。machine-id / 已登记名字 / IP 三种写法在在线视图里就能定下来；
// 只有"在线视图不认识的 node 名"推不出来，那时让人显式写 `--from` 才是诚实的。
//
// 推不出来整批拒绝（与"源集群不在注册表里"同一处置）：一次提交只记一个方向，
// 而猜错方向的代价是把批次记到别的集群上——日志与冷却判据都会跟着错。
func (s *Server) inferFromCluster(ctx context.Context, entries []string) (string, []*wire.NodeSkip) {
	if err := resolveEntries(entries); err != nil {
		return "", []*wire.NodeSkip{{Reason: err.Error()}}
	}
	cluster := ""
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		key := strings.TrimSpace(entry)
		if seen[key] {
			continue // duplicate already rejected as a whole batch by resolveEntries
		}
		seen[key] = true

		machineID, view, ok := s.lookupEntry(ctx, key, nil)
		if !ok {
			return "", []*wire.NodeSkip{{Node: entry, Reason: fmt.Sprintf(
				"cannot infer source cluster: %q is not in the online view (resolving by node name reads the source cluster's Node object, and the source cluster is what is being inferred) — "+
					"explicitly pass --from <the cluster these machines belong to now>", key)}}
		}
		m := contract.DeriveMembership(view.Identity, s.reg)
		if !m.Known() {
			return "", []*wire.NodeSkip{{Node: entry, MachineId: machineID, Reason: fmt.Sprintf(
				"cannot infer source cluster: this machine's membership is \"%s\" (%s) — explicitly pass --from <the cluster these machines belong to now>; "+
					"check the current state with `nodeferry nodes --why`", membershipWord(m), m.Reason)}}
		}
		if cluster == "" {
			cluster = m.Cluster
			continue
		}
		if cluster != m.Cluster {
			return "", []*wire.NodeSkip{{Node: entry, MachineId: machineID, Reason: fmt.Sprintf(
				"cannot infer a single direction: this batch spans %s and %s — one submission records only one direction; split the batch by cluster, or pass --from explicitly", cluster, m.Cluster)}}
		}
	}
	if cluster == "" {
		// 清单全空/重复的场景已在 resolveEntries 挡下；这里只是兜底。
		return "", []*wire.NodeSkip{{Reason: "cannot infer source cluster: the list has no usable machines"}}
	}
	return cluster, nil
}

// resolveEntries 做清单的语法核对：非空、无空行、无重复。
//
// 去重不替调用方做：同一条目出现两次，要么是清单写错了，要么是"想跑两次"（连发两次
// prep 验幂等是 runbook 的用例，但那要写成两批，而不是一条清单里的两行）——hub 不猜。
func resolveEntries(entries []string) error {
	if len(entries) == 0 {
		return errors.New("node list is empty: no machines to migrate (the list file is empty or malformed)")
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		key := strings.TrimSpace(entry)
		if key == "" {
			return errors.New("the list contains an empty line: address or node name must not be empty")
		}
		if seen[key] {
			return fmt.Errorf("list entry %q appears more than once: each machine may appear once per list (deduplicate; to repeat an action on the same name, submit two batches)", key)
		}
		seen[key] = true
	}
	return nil
}

// checkCooling 判第 5 条（冷却）。返回非 nil 表示这台被拦下（按台跳过）。
//
// 判据的读法：源集群里这个 Node 对象**存在了多久**。刚搬来的节点在那个集群里是新的，
// 因此"年龄 < 冷却期"正好等于"刚搬来，别马上再搬走"。
// 不需要任何记账：年龄由集群自己维护（计划 §4 的"护栏先找无状态解"）。
//
// 判据的入口是 checkCoolingNode（Node 已经取好了）：两个调用方（就绪核对与资产视图 `nodes`）
// 都要**先**拿同一个 Node 对象去核对"推断出来的源集群里有没有这台机器的登记"，再判年龄——
// 所以取 Node 这一步留在调用方，这里只判定，免得同一件事读两遍、看到两个时刻。
func (s *Server) checkCoolingNode(entry string, view NodeView, node *corev1.Node, err error, force bool) (*wire.NodeSkip, string) {
	cooldown := s.cfg.Limits.Cooldown.Std()
	if cooldown <= 0 {
		return nil, ""
	}
	if errors.Is(err, errSourceNodeAbsent) {
		// 源集群里**没有这台机器的登记** → 冷却这条判据没有输入，也就无从"适用"：
		// 一个在源集群里没有登记的节点不可能是"刚搬来源集群的"。
		//
		// 这不是异常，而是**上一次 move 成功走完 cutover 的正常结果**：收尾清理会把源集群那条
		// 登记删掉（nodeprune.go）。若这里仍按"判据读不到 ≠ 通过"跳过，那么窗口内中断的机器
		// 就再也重跑不了了（源登记已被删 → 每次都被整批拒绝），而"重跑同一条命令是安全的"
		// 正是本工具的核心承诺。真正的守门人是决策拍：完整成员只做验收、半途的向前做完 join。
		return nil, fmt.Sprintf("%s has no Node record in the source cluster (the previous move already removed it): cooldown does not apply, continuing from the node's current state", entry)
	}
	if err != nil {
		// 判据读不到 ≠ 通过：不知道它什么时候来到源集群，就不能说"够久了"。
		// 但这是**这一台**的事，别的台照跑（契约 §3.2 表尾的口径）。
		return &wire.NodeSkip{Node: entry, MachineId: view.MachineID,
			Reason: fmt.Sprintf("cooling check unreadable (needs the Node age in the source cluster): %v. This node is skipped — an unreadable check cannot count as a pass; "+
				"once it is confirmed stable in the source cluster, force_cooling can let it through once", err)}, ""
	}
	age := s.now().Sub(node.CreationTimestamp.Time)
	if age >= cooldown {
		return nil, ""
	}
	measured := fmt.Sprintf("%s Node age in source cluster %s < cooldown %s", entry, roundDuration(age), roundDuration(cooldown))
	if force {
		// force_cooling 只放宽冷却，且**实测值必须留痕**（契约 §3.3）：
		// 否则事后没人说得清"当时到底有多新"。
		return nil, "force_cooling let through: " + measured
	}
	return &wire.NodeSkip{Node: entry, MachineId: view.MachineID,
		Reason: fmt.Sprintf("%s: a freshly moved node is not moved again straight away (force_cooling can let it through once, but first confirm it is really stable)", measured)}, ""
}

// errSourceNodeAbsent 表示"源集群里确实没有这台机器的登记"——一次成功的读，结论是没有。
//
// 它必须与"读失败"分开：前者是正常状态（上一次搬离已经清掉那条登记），冷却因此不适用；
// 后者是判据读不到（集群不可达），必须按跳过处理。2026-11-14 把两者混成一个 error 的后果
// 是：窗口内中断的机器重跑 `move` 会被整批拒绝，而它恰恰是最需要重跑的那一类。
var errSourceNodeAbsent = errors.New("the source cluster has no Node record for this machine")

// sourceNode 取该台在源集群里的 Node 对象（按 node 名，或按它的地址反查）。
func (s *Server) sourceNode(ctx context.Context, entry string, view NodeView, srcCli nodeReader) (*corev1.Node, error) {
	if srcCli == nil {
		return nil, fmt.Errorf("the registered kubeconfig for the source cluster is unavailable")
	}
	// 下面每个出口都必须满足"err == nil ⇒ node != nil"：nodeReader 用 (nil, nil) 表示
	// "集群里没有这个节点"，调用方（冷却判据）只会看 err——2026-11-14 真机就是这么把 hub
	// 打崩的：搬已经离开源集群的节点时 Node/NodeByIP 双双 (nil, nil)，checkCooling 读年龄
	// 直接 SIGSEGV（panic: invalid memory address，submit.go:418），整个 hub 连同在跑的批次
	// 一起没了。这道不变式只在这里建立一次，别处就不用各自猜。
	// readErr 记下"读的时候出过错"：出过错就不能把随后的"没读到"当成"确实没有"。
	var readErr error
	if !isIPLiteral(entry) {
		node, err := srcCli.Node(ctx, entry)
		if err == nil && node != nil {
			return node, nil
		}
		readErr = err
	}
	// 地址反查：视图里的对端地址就是清单里写的那个 IP（或 node 名解析出的 IP）。
	ip := hostOnly(view.Addr)
	if ip == "" {
		return nil, fmt.Errorf("this session has no usable peer address (%q)", view.Addr)
	}
	node, err := srcCli.NodeByIP(ctx, ip)
	if err != nil {
		return nil, err
	}
	if node == nil {
		if readErr != nil {
			return nil, readErr
		}
		return nil, fmt.Errorf("%w: neither a node named %s nor a node with InternalIP %s exists (was it already cleaned up by a previous move?)",
			errSourceNodeAbsent, entry, ip)
	}
	return node, nil
}

// lookupEntry 把清单条目解析到在线视图里的会话（契约 §2.1 的"唯一解析点"）。
//
// 四种写法，判据按**可靠程度**从高到低：
//
//	machine-id  身份本身的键，直接命中
//	预登记名字   名单里的名字（名字→machine-id 由名单给出）
//	IP          与某个在线会话的对端地址相同
//	node 名     先读源集群的 Node 拿地址，再按地址命中（需要集群 API）
//
// 解析出来的 machine-id 一律再与预登记名单核对（下一步就做），因此"IP 撞车"不会
// 变成"搬错机器"——IP 只是入口，身份还是 machine-id（契约 §2.1）。
func (s *Server) lookupEntry(ctx context.Context, key string, srcCli nodeReader) (string, NodeView, bool) {
	views := s.sessions.views()
	for _, v := range views {
		if v.MachineID == key || (v.Name != "" && v.Name == key) {
			return v.MachineID, v, true
		}
	}
	if isIPLiteral(key) {
		for _, v := range views {
			if hostOnly(v.Addr) == key {
				return v.MachineID, v, true
			}
		}
		return "", NodeView{}, false
	}
	// 走到这里：既不是 machine-id、也不是已知名字、也不是 IP——按 node 名去源集群查地址。
	if srcCli == nil {
		return "", NodeView{}, false
	}
	node, err := srcCli.Node(ctx, key)
	if err != nil || node == nil { // (nil, nil) = no node with this name in the source cluster
		return "", NodeView{}, false
	}
	for _, ip := range nodeInternalIPs(node) {
		for _, v := range views {
			if hostOnly(v.Addr) == ip {
				return v.MachineID, v, true
			}
		}
	}
	return "", NodeView{}, false
}

// isIPLiteral 判"这条清单条目本身就是 IP"。
//
// 只认字面量、不做 DNS：清单里写主机名是运维常见写法，但那要按"node 名"解析
// （走源集群的 Node 对象），不能靠执行机上的解析器——执行机的 DNS 与集群的看法
// 未必一致，而这里要的是"集群认为这台机器是哪个 IP"。
func isIPLiteral(s string) bool { return net.ParseIP(strings.TrimSpace(s)) != nil }

// hostOnly 去掉 host:port 里的端口（视图里的对端地址是 1.2.3.4:56789 形态）。
func hostOnly(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.TrimSpace(addr)
	}
	return host
}

// nodeInternalIPs 取 Node 对象的地址列表（InternalIP 优先，其余按原顺序）。
//
// InternalIP 优先：集群内通信用的是它；清单里写的通常也是它。
func nodeInternalIPs(node *corev1.Node) []string {
	var internal, others []string
	for _, a := range node.Status.Addresses {
		if a.Address == "" {
			continue
		}
		if a.Type == corev1.NodeInternalIP {
			internal = append(internal, a.Address)
			continue
		}
		others = append(others, a.Address)
	}
	return append(internal, others...)
}

// roundDuration 把时长抹到秒：冷却判据的实测值进审计日志，毫秒只是噪声。
func roundDuration(d time.Duration) time.Duration { return d.Round(time.Second) }

// lookupFailReason 解释"为什么这台解析不出来"。
//
// 单独写一句是因为这是运维最常撞到的失败：清单写的是 node 名/IP，而解析最终要落在
// 某个**已经拨入**的 agent 上。提示必须说清"该去哪里核对"，而不是只报"没找到"。
func lookupFailReason(key string, hasCluster bool) string {
	if id, err := identity.CanonicalMachineID(key); err == nil {
		return fmt.Sprintf("machine-id %s is not connected: this agent has not dialed in, or the machine-id is wrong (verify on the node with `cat /etc/machine-id`)", id)
	}
	if isIPLiteral(key) {
		return fmt.Sprintf("no online agent at IP %s: the IP in the list must be the address this machine **uses when dialing out**"+
			"(the hub sees the peer address). First use `nodeferry status` to see the addresses and machine-ids in the online view", key)
	}
	if hasCluster {
		return fmt.Sprintf("list entry %q is not a machine-id / pre-enrolled name / IP, and no address can be read from a same-named Node in the source cluster: "+
			"first confirm the node exists in the source cluster (`kubectl get node %s`), then verify its machine-id with `nodeferry status`", key, key)
	}
	return fmt.Sprintf("list entry %q is not a machine-id, not a pre-enrolled name of an online agent, and not an IP; resolving by node name needs the registered kubeconfig of the source cluster (currently unavailable). "+
		"first compare against the online view with `nodeferry status` (it lists machine-ids, names and addresses)", key)
}

// Status 返回在线视图与批次进度（契约 §4）。
func (s *Server) Status(ctx context.Context, req *wire.StatusRequest) (*wire.StatusResponse, error) {
	if err := checkSubmitVersion("", ""); err != nil {
		// Status 不带版本字段（proto 里没有），因此只做"服务端能不能应答"这一件事。
		// 这里刻意不报错：查状态是排障时的第一个动作，不该被版本协商挡住。
		_ = err
	}
	resp := &wire.StatusResponse{HubVersion: version.Version, HubStartedUnix: s.startedAt.Unix()}
	// 逐台判定要不要算"可迁移"：只有 `nodes` 这种资产视图会要求（它要读集群 API 拿冷却
	// 判据），`status` 不要求——查询 hub 现状不该被某套集群的 API 拖住。
	withMovable := req.GetWithMovable()
	for _, v := range s.sessions.views() {
		resp.Nodes = append(resp.Nodes, s.nodeStatusOf(ctx, v, withMovable))
	}
	want := strings.TrimSpace(req.GetBatchId())
	for _, b := range s.batches.list() {
		if want != "" && b.spec.ID != want {
			continue
		}
		resp.Batches = append(resp.Batches, b.snapshot())
	}
	if want != "" && len(resp.Batches) == 0 {
		return nil, status.Errorf(codes.NotFound, "no batch %s in hub memory: batch runtime state is not persisted (nodes are the single source of truth), so it is gone after a hub restart — this is by design, not an error; ask the nodes themselves for node-side facts (the agent's local progress)"+
			"ask the nodes themselves for node-side facts (the agent's local progress)", want)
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

// nodeStatusOf 把在线视图快照搬上线格式，并附上"这台现在算谁的"。
//
// 归属（cluster/membership/points_to）与在线视图同源而出：它们都来自这份 NodeView，
// 因此 `status` 与 `nodes` 不可能对同一台机器给出两种说法（两个命令拿到的是同一个字段）。
// withMovable 为真时才逐台判"能不能搬"——那条判据要读集群 API（冷却）。
func (s *Server) nodeStatusOf(ctx context.Context, v NodeView, withMovable bool) *wire.NodeStatus {
	m := contract.DeriveMembership(v.Identity, s.reg)
	out := &wire.NodeStatus{
		MachineId:         v.MachineID,
		Name:              v.Name,
		Address:           v.Addr,
		AgentVersion:      v.AgentVersion,
		Online:            v.Online,
		LastHeartbeatUnix: v.LastHeartbeat.Unix(),
		Cluster:           m.Cluster,
		Membership:        string(m.State),
		MigratingFrom:     m.MigratingFrom,
		MigratingTo:       m.MigratingTo,
		PointsTo:          m.PointsTo,
		HasChannel:        v.HasChannel,
	}
	if !v.Identity.CollectedAt.IsZero() {
		out.IdentityAtUnix = v.Identity.CollectedAt.Unix()
	}
	if withMovable {
		out.Movable, out.MovableReason, out.CooldownRemainingSeconds = s.movableOf(ctx, v, m)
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
func (s *Server) auditSubmit(req *wire.SubmitRequest, uid, addr, fromCluster string, fromInferred bool,
	accepted int, skipped []*wire.NodeSkip, verdict string) {
	reasons := make([]string, 0, len(skipped))
	for _, sk := range skipped {
		reasons = append(reasons, fmt.Sprintf("%s(%s): %s", sk.GetNode(), sk.GetMachineId(), sk.GetReason()))
	}
	s.log.Info("submission accepted", "verdict", verdict, "callerUid", uid, "callerAddr", addr,
		"from", fromCluster, "fromInferred", fromInferred, "to", req.GetToCluster(), "nodes", len(req.GetNodes()),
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
		return fmt.Errorf("caller version %q differs from hub version %q: move and the hub are the same binary on the same machine, "+
			"a version mismatch means one of them is old (check each with `nodeferry version`, then switch to the same binary)", clientVersion, hubVersion)
	}
	peerProto, err := version.ParseProtocol(protocolVersion)
	if err != nil {
		return fmt.Errorf("caller protocol version %q cannot be parsed: %w", protocolVersion, err)
	}
	if hubProto := version.CurrentProtocol(); !peerProto.Compatible(hubProto) {
		return fmt.Errorf("protocol major mismatch (caller=%s, hub=%s): a major change means request semantics changed; neither side should guess and proceed",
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
