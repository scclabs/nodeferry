// Package move 实现"把一台计算节点从一套集群平移到另一套"的状态机。
//
// 设计基线（每一条都来自真机踩坑）：
//   - **顺序即安全**：非破坏性动作在前，破坏性动作在后；token 等"稍后必需的东西"必须在
//     破坏性动作之前就准备好，否则一旦失败节点会停在 limbo；
//   - **每步三段式**：Pre（前置门禁）→ Do（动作）→ Ver（验收）；任一环节失败即停止并落盘；
//   - **台账驱动**：每一步的结果/耗时写进 jobs/<id>/job.json，失败后 `resume` 从第一个
//     未成功的步骤继续，`rollback` 用快照回到原集群；
//   - **门禁宁可误报**：所有"取不到值"都当失败处理，绝不出现"空值比较通过"。
package move

import (
	"context"

	"errors"
	"fmt"
	corev1 "k8s.io/api/core/v1"
	"log/slog"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// Options 是一次作业（平移或接入）的全部输入。
type Options struct {
	Kind              string // KindMove（默认）或 KindJoin
	Node              string // IP 或 node 名
	From              string // 源集群名（接入模式不使用）
	To                string // 目标集群名
	Plan              bool   // 只做预检并打印计划，零副作用
	Resume            bool   // 续跑最近的作业
	JobID             string // 指定作业 ID
	Force             bool   // 放行"节点上有非 DaemonSet 负载"等风险
	AllowSkew         bool   // 放行 kubelet/运行时版本不一致
	AllowRuntimeDrift bool   // 放行 CNI/runc/containerd 配置差异
	CleanTarget       bool   // 删除目标集群里的同名残留对象
	Reset             bool   // 接入模式：先归档并清掉节点上的旧身份/运行时残留
	ReadyTimeout      time.Duration
	TokenTTL          time.Duration

	// CleanTargetSet / ForceSet / ResetSet 表示"命令行显式指定过"，由 cli 用
	// cmd.Flags().Changed 填充。续跑时未显式指定的项以台账为准（见 reconcileOptions）。
	CleanTargetSet bool
	ForceSet       bool
	ResetSet       bool
}

// JoinOnly 表示这是单集群接入（没有源集群）。
func (o Options) JoinOnly() bool { return o.Kind == KindJoin }

// Step 是一个步骤：三段式 + 是否破坏性（破坏性步骤失败后节点已"偏向目标侧"）。
type Step struct {
	ID          string
	Title       string
	Destructive bool
	Pre         func(context.Context, *Session) error
	Do          func(context.Context, *Session) error
	Ver         func(context.Context, *Session) error
}

// Session 承载一次作业的上下文与缓存。
type Session struct {
	Cfg  config.Config
	Reg  *registry.Registry
	SSH  *sshx.Client
	Log  *slog.Logger
	Opts Options

	From, To registry.Cluster
	NodeName string
	NodeIP   string

	Job *Job

	fromClient *cluster.Client
	toClient   *cluster.Client

	// joinEnvRemote 是 token 文件在目标控制面上的路径（明文只在控制面/节点短暂存在）。
	joinEnvRemote string
	// nodeCA 记录若干探测结果，避免重复 SSH。
	nodeCA     string
	nginxImage string

	// joinOnly 表示这是单集群接入（无源集群），resolve 只解析目标集群。
	joinOnly bool

	// resolved 保证会话初始化（注册表 + 两个 client-go 客户端 + 节点身份）只做一次，
	// 且与"preflight 步骤是否被跳过"解耦：续跑时 preflight 已 ok，但后续步骤仍需要这些字段。
	resolved bool
}

// DefaultSteps 返回固定顺序的步骤表。
func DefaultSteps() []Step {
	return []Step{
		{ID: "preflight", Title: "预检（只读）", Pre: nil, Do: stepPreflight, Ver: nil},
		{ID: "snapshot", Title: "身份快照（回滚锚点）", Do: stepSnapshot, Ver: verifySnapshot},
		{ID: "target-prep", Title: "目标集群准备（staging + token）", Do: stepTargetPrep, Ver: verifyTargetPrep},
		{ID: "source-cleanup", Title: "源集群摘除 Node/CiliumNode/CSR", Destructive: true, Do: stepSourceCleanup, Ver: verifySourceCleanup},
		{ID: "detach", Title: "节点脱离旧身份（停 kubelet + 归档身份 + 清运行时残留）", Destructive: true, Do: stepDetach, Ver: verifyDetach},
		{ID: "render-proxy", Title: "渲染 kube-proxy 上游指向目标控制面", Destructive: true, Do: stepRenderProxy, Ver: verifyRenderProxy},
		{ID: "join", Title: "kubeadm join 到目标集群", Destructive: true, Do: stepJoin, Ver: verifyJoin},
		{ID: "verify", Title: "验收（Ready + podCIDR/IPAM + 代理 + 证书）", Do: stepVerify, Ver: verifyFinal},
	}
}

// JoinSteps 返回"单集群接入"的步骤表：没有源集群，因此没有 snapshot / source-cleanup /
// detach 这三步；其余步骤与平移共用同一套实现（token、代理渲染、join、验收）。
//
// node-reset 只在节点上存在旧身份/运行时残留且显式 --reset 时才有意义，默认干净节点上
// 这一步是空操作（步骤自身会先探测再决定做什么）。
func JoinSteps() []Step {
	return []Step{
		{ID: "preflight", Title: "预检（只读）", Do: stepJoinPreflight},
		{ID: "target-prep", Title: "目标集群准备（staging + token）", Do: stepTargetPrep, Ver: verifyTargetPrep},
		{ID: "node-reset", Title: "清理节点旧身份与运行时残留（仅在 --reset 时动作）", Destructive: true, Do: stepNodeReset, Ver: verifyNodeReset},
		{ID: "render-proxy", Title: "渲染 kube-proxy 上游指向目标控制面", Destructive: true, Do: stepRenderProxy, Ver: verifyRenderProxy},
		{ID: "join", Title: "kubeadm join 到目标集群", Destructive: true, Do: stepJoin, Ver: verifyJoin},
		{ID: "verify", Title: "验收（Ready + 地址块 + 代理 + 证书）", Do: stepVerify, Ver: verifyFinal},
	}
}

// StepsFor 按作业类型返回步骤表。
func StepsFor(kind string) []Step {
	if kind == KindJoin {
		return JoinSteps()
	}
	return DefaultSteps()
}

// StepOrder 返回平移的步骤 ID 顺序（供 resume 计算）。
func StepOrder() []string {
	steps := DefaultSteps()
	ids := make([]string, 0, len(steps))
	for _, s := range steps {
		ids = append(ids, s.ID)
	}
	return ids
}

// StepOrderFor 返回指定作业类型的步骤 ID 顺序。
func StepOrderFor(kind string) []string {
	steps := StepsFor(kind)
	ids := make([]string, 0, len(steps))
	for _, s := range steps {
		ids = append(ids, s.ID)
	}
	return ids
}

// Result 汇总一次作业的执行情况。
type Result struct {
	Job      *Job
	FailedAt string
	Err      error
	Planned  bool
}

// Run 执行一次平移（或只预检）。
func Run(ctx context.Context, opts Options, cfg config.Config, reg *registry.Registry, ssh *sshx.Client, log *slog.Logger) (*Result, error) {
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = cfg.Move.ReadyTimeout.Std()
	}
	if opts.TokenTTL <= 0 {
		opts.TokenTTL = 24 * time.Hour
	}
	// 配置里默认放行版本差异时，命令行不写 --allow-skew 也生效（此前该配置项无人消费）。
	if cfg.Move.AllowSkew {
		opts.AllowSkew = true
	}
	if opts.Kind == "" {
		opts.Kind = KindMove
	}
	s := &Session{Cfg: cfg, Reg: reg, SSH: ssh, Log: log, Opts: opts, joinOnly: opts.JoinOnly()}
	steps := StepsFor(opts.Kind)

	if opts.Plan {
		if err := s.resolve(ctx); err != nil {
			return &Result{Planned: true, FailedAt: "preflight", Err: err}, err
		}
		if err := steps[0].Do(ctx, s); err != nil {
			return &Result{Planned: true, FailedAt: steps[0].ID, Err: err}, err
		}
		log.Info(fmt.Sprintf("计划：%d 步（⚠ 表示破坏性步骤，失败后节点已偏向目标侧）", len(steps)))
		for i, st := range steps {
			mark := "  "
			if st.Destructive {
				mark = "⚠ "
			}
			log.Info(fmt.Sprintf("  %d. %s%s  %s", i+1, mark, st.ID, st.Title))
		}
		log.Info("预检全部通过；未做任何改动（去掉 --plan 即真实执行）")
		return &Result{Planned: true}, nil
	}

	jobDir := cfg.Move.JobDir
	var err error
	if opts.Resume || opts.JobID != "" {
		if s.Job, err = OpenJob(jobDir, opts.JobID); err != nil {
			return nil, err
		}
	} else {
		if s.Job, err = NewJob(jobDir, opts.Kind, opts.From, opts.To, opts.Node); err != nil {
			return nil, fmt.Errorf("创建作业失败: %w", err)
		}
	}

	// 续跑时以台账里的作业类型为准：否则 join 作业会被当成 move（步骤表不同，会漏跑/多跑）。
	if (opts.Resume || opts.JobID != "") && s.Job.Kind != "" {
		s.Opts.Kind = s.Job.Kind
		s.joinOnly = s.Opts.JoinOnly()
		steps = StepsFor(s.Opts.Kind)
	}

	// 续跑时"危险选项"以台账为准，避免忘了重复指定而改变行为。
	s.reconcileOptions()

	// 关键：会话初始化不放在 preflight 步骤里。续跑时 preflight 已经 ok 会被跳过，
	// 若把初始化塞在步骤内，后续所有步骤都会拿着空的集群客户端跑（真实踩过）。
	if err := s.resolve(ctx); err != nil {
		return nil, err
	}

	// 锁必须在 resolve 之后按"解析出的节点名"加：否则 --node 192.168.3.54 与
	// --node cn-192-168-3-54 会拿到两把不同的锁，同一台机器就能被两个作业并发操作——
	// 正是这把锁要防的事。
	release, err := AcquireLock(jobDir, s.NodeName, s.Job.ID)
	if err != nil {
		return nil, err
	}
	defer release()

	from := s.From.Name
	if s.joinOnly {
		from = "-"
	}
	log.Info("作业开始", "job", s.Job.ID, "node", s.label(), "from", from, "to", s.To.Name,
		"kind", s.Job.Kind, "dir", s.Job.Dir(), "resume", opts.Resume)

	res := &Result{Job: s.Job}

	// 续跑起点只由 FirstUnfinished 决定：这是"从第一个未成功步骤继续"的唯一实现，
	// 且被单测锁定。不要在这里另写一套跳过规则，否则测试锁的不是真正跑的代码。
	order := make([]string, 0, len(steps))
	for _, st := range steps {
		order = append(order, st.ID)
	}
	resumeFrom, hasUnfinished := s.Job.FirstUnfinished(order)
	if !hasUnfinished {
		log.Info("台账显示所有步骤均已完成，无需执行", "job", s.Job.ID)
		return res, nil
	}
	startIdx := indexOf(order, resumeFrom)

	for i, st := range steps {
		if i < startIdx {
			log.Info("跳过（已完成）", "step", st.ID)
			continue
		}
		rec := StepRecord{ID: st.ID, Title: st.Title, Status: StatusRunning, StartedAt: time.Now()}
		_ = s.Job.Record(rec)
		start := time.Now()
		stepErr := s.runStepLimited(ctx, st)
		rec.ElapsedMS = time.Since(start).Milliseconds()
		if stepErr != nil {
			rec.Status, rec.Err = StatusFailed, stepErr.Error()
			_ = s.Job.Record(rec)
			res.FailedAt, res.Err = st.ID, stepErr
			log.Error("步骤失败", "step", st.ID, "err", stepErr, "elapsed", time.Since(start).Round(time.Millisecond))
			return res, fmt.Errorf("步骤 %s 失败: %w", st.ID, stepErr)
		}
		rec.Status = StatusOK
		_ = s.Job.Record(rec)
		log.Info("步骤完成", "step", st.ID, "elapsed", time.Since(start).Round(time.Millisecond))
	}
	log.Info(doneVerb(opts.Kind)+"完成", "job", s.Job.ID, "node", s.NodeName, "to", s.To.Name)
	return res, nil
}

func indexOf(list []string, v string) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return 0
}

// reconcileOptions 让"危险选项"在续跑时以台账为准。
//
// 场景：原作业带了 --clean-target，失败在 source-cleanup；续跑时操作者忘了再加，
// 旧实现就会在"不清目标侧残留"的前提下继续，节点会带着旧 podCIDR 加入目标集群。
// 显式重新指定则覆盖台账（*Set 标志由 cli 用 cmd.Flags().Changed 填充）。
func (s *Session) reconcileOptions() {
	if s.Job == nil {
		return
	}
	resuming := s.Opts.Resume || s.Opts.JobID != ""
	if resuming {
		if !s.Opts.CleanTargetSet {
			s.Opts.CleanTarget = s.Job.CleanTarget
		}
		if !s.Opts.ForceSet {
			s.Opts.Force = s.Job.Force
		}
		if !s.Opts.ResetSet {
			s.Opts.Reset = s.Job.Reset
		}
	}
	s.Job.CleanTarget = s.Opts.CleanTarget
	s.Job.Force = s.Opts.Force
	s.Job.Reset = s.Opts.Reset
	if err := s.Job.Save(); err != nil {
		s.Log.Warn("把危险选项写回台账失败（续跑将以命令行为准）", "err", err)
	}
}

// runStepLimited 按配置的单步超时执行。stepTimeout <= 0 表示不限制。
//
// 注意：verify 步要等节点 Ready + cilium-agent 收敛，天然可能超过 readyTimeout；
// 因此默认值是不限制，只有显式配置了才施加超时。
func (s *Session) runStepLimited(ctx context.Context, st Step) error {
	limit := s.Cfg.Move.StepTimeout.Std()
	if limit <= 0 {
		return s.runStep(ctx, st)
	}
	stepCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := s.runStep(stepCtx, st)
	if err != nil && errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("步骤 %s 超过 stepTimeout(%s): %w", st.ID, limit, err)
	}
	return err
}

func (s *Session) runStep(ctx context.Context, st Step) error {
	if st.Pre != nil {
		if err := st.Pre(ctx, s); err != nil {
			return fmt.Errorf("前置门禁未通过: %w", err)
		}
	}
	if st.Do != nil {
		if err := st.Do(ctx, s); err != nil {
			return err
		}
	}
	if st.Ver != nil {
		if err := st.Ver(ctx, s); err != nil {
			return fmt.Errorf("验收未通过: %w", err)
		}
	}
	return nil
}

// resolve 解析节点身份与两侧集群，并构造 client-go 客户端。
func (s *Session) resolve(ctx context.Context) error {
	if s.resolved {
		return nil
	}
	// 续跑/回滚时，节点与两侧集群都以台账为准：不需要（也不应该）让操作者再敲一遍，
	// 否则"续跑时敲错集群"会变成新的故障源。
	if s.Job != nil {
		if s.Opts.From == "" {
			s.Opts.From = s.Job.From
		}
		if s.Opts.To == "" {
			s.Opts.To = s.Job.To
		}
		if s.Opts.Node == "" {
			s.Opts.Node = s.Job.Node
		}
	}
	if s.joinOnly {
		// 接入模式：只有目标集群。
		if s.Opts.To == "" {
			return errors.New("必须指定 --to")
		}
	} else {
		if s.Opts.From == "" || s.Opts.To == "" {
			return errors.New("必须指定 --from 与 --to")
		}
		if s.Opts.From == s.Opts.To {
			return errors.New("--from 与 --to 不能相同")
		}
	}
	var err error
	if s.To, err = s.Reg.Get(s.Opts.To); err != nil {
		return err
	}
	if !s.joinOnly {
		if s.From, err = s.Reg.Get(s.Opts.From); err != nil {
			return err
		}
		if s.fromClient, err = cluster.FromControlPlane(ctx, s.SSH, s.From.Name, s.From.APIServer, s.Cfg.SSH.CommandTimeout.Std()); err != nil {
			return err
		}
	}
	if s.toClient, err = cluster.FromControlPlane(ctx, s.SSH, s.To.Name, s.To.APIServer, s.Cfg.SSH.CommandTimeout.Std()); err != nil {
		return err
	}
	if s.Job != nil && s.Job.NodeName != "" && s.Job.NodeIP != "" {
		s.NodeName, s.NodeIP = s.Job.NodeName, s.Job.NodeIP
		s.resolved = true
		return nil
	}
	if err := s.resolveNode(ctx); err != nil {
		return err
	}
	s.resolved = true
	return nil
}

// resolveNode 支持 IP 或 node 名两种输入。
//
// 接入模式（joinOnly）下没有源集群，`fromClient` 为 nil：此时只能靠"IP + 节点主机名"定位，
// 目标集群里也可能还没有该节点对象。**绝不能无条件调用 fromClient**——曾经这样写，
// 导致 `join` 一执行就 nil panic（move 不受影响，因为它的 fromClient 一定存在）。
func (s *Session) resolveNode(ctx context.Context) error {
	arg := strings.TrimSpace(s.Opts.Node)
	if arg == "" {
		return errors.New("必须指定 --node <ip|name>")
	}

	// 能列节点就列：平移用源集群（权威），接入用目标集群（可能为空，属正常）。
	var nodes []corev1.Node
	switch {
	case s.fromClient != nil:
		list, err := s.fromClient.Nodes(ctx)
		if err != nil {
			return fmt.Errorf("无法列取 %s 的节点: %w", s.From.Name, err)
		}
		nodes = list
	case s.toClient != nil:
		if list, err := s.toClient.Nodes(ctx); err == nil {
			nodes = list
		}
	}

	if isIP(arg) {
		s.NodeIP = arg
		for _, n := range nodes {
			if cluster.NodeInternalIP(n) == arg {
				s.NodeName = n.Name
				break
			}
		}
		// 接入时目标集群里还没有这个节点，只能问机器自己
		if s.NodeName == "" {
			host, err := s.SSH.Run(ctx, arg, "hostname")
			if err != nil {
				return fmt.Errorf("已给出 IP %s，但目标集群里没有该节点且无法通过 SSH 取到主机名: %w", arg, err)
			}
			s.NodeName = strings.TrimSpace(host.Stdout)
		}
	} else {
		s.NodeName = arg
		for _, n := range nodes {
			if n.Name == arg {
				s.NodeIP = cluster.NodeInternalIP(n)
				break
			}
		}
		if s.NodeIP == "" {
			if s.joinOnly {
				return fmt.Errorf("接入模式按名字 %q 无法定位节点（目标集群里还没有它）：请改用 IP", arg)
			}
			return fmt.Errorf("源集群 %s 里找不到节点 %s（resume 场景请直接用 IP）", s.From.Name, arg)
		}
	}
	// 取不到值 = 失败：不允许用空值继续（曾经的空值比较假通过就是这类问题）。
	if s.NodeName == "" || s.NodeIP == "" {
		return fmt.Errorf("无法解析节点 %q 的名字与 IP", arg)
	}
	if s.Job != nil {
		s.Job.NodeName, s.Job.NodeIP = s.NodeName, s.NodeIP
		_ = s.Job.Save()
	}
	return nil
}

// Rollback 用最近作业的快照把节点还原回源集群。
func Rollback(ctx context.Context, jobID string, cfg config.Config, reg *registry.Registry, ssh *sshx.Client, log *slog.Logger) (*Job, error) {
	job, err := OpenJob(cfg.Move.JobDir, jobID)
	if err != nil {
		return nil, err
	}
	if job.Kind == KindJoin {
		return nil, fmt.Errorf("作业 %s 是单集群接入（join），没有可回滚的源集群；如需让节点离开 %s，请用 nodeferry move 平移到别的集群，或在节点上执行 kubeadm reset", job.ID, job.To)
	}
	if job.Snapshot == "" {
		return nil, fmt.Errorf("作业 %s 没有快照，无法回滚（快照步骤未成功）", job.ID)
	}
	s := &Session{Cfg: cfg, Reg: reg, SSH: ssh, Log: log, Job: job, NodeName: job.NodeName, NodeIP: job.NodeIP}
	// 与 Run 用同一把锁（按解析出的节点名）：否则同一台机器用 IP / 用名字会拿到两把锁。
	lockKey := job.NodeName
	if lockKey == "" {
		lockKey = job.Node
	}
	release, err := AcquireLock(cfg.Move.JobDir, lockKey, job.ID)
	if err != nil {
		return nil, err
	}
	defer release()

	from, err := reg.Get(job.From)
	if err != nil {
		return nil, err
	}
	s.From = from
	script, err := EnsureNodeScript(ctx, ssh, job.NodeIP, cfg.ToolsDir)
	if err != nil {
		return nil, err
	}
	log.Warn("执行回滚（把节点恢复到快照身份）", "job", job.ID, "snapshot", job.Snapshot)
	cmd := fmt.Sprintf("MASTER=%s ASSUME_YES=1%s %s rollback %s",
		sshx.ShellQuote(from.APIServer), s.backupRootEnv(), sshx.ShellQuote(script), sshx.ShellQuote(job.Snapshot))
	res, err := ssh.RunScript(ctx, job.NodeIP, cmd)
	if res.Stdout != "" {
		log.Info("回滚输出", "stdout", res.Stdout)
	}
	if err != nil {
		return job, fmt.Errorf("回滚失败: %w", err)
	}

	// 作业可能停在 join 之前：目标控制面上的 join-env（含明文 bootstrap token）也要一并清掉。
	if to, err := reg.Get(job.To); err == nil {
		envPath := fmt.Sprintf("%s/join-env-%s.sh", strings.TrimRight(cfg.ToolsDir, "/"), job.ID)
		if _, err := ssh.Run(ctx, to.APIServer, "rm", "-f", envPath); err != nil {
			log.Warn("清理目标控制面的 join-env 失败，请手工删除（含明文 bootstrap token）", "path", envPath)
		}
	}

	return job, nil
}

// Status 返回最近（或指定）作业的台账。
func Status(jobDir, jobID string) (*Job, error) { return OpenJob(jobDir, jobID) }

// label 是日志里对节点的一致称呼。
func (s *Session) label() string { return fmt.Sprintf("%s(%s)", s.NodeName, s.NodeIP) }

// doneVerb 让日志用词与实际动作一致（接入 vs 平移）。
func doneVerb(kind string) string {
	if kind == KindJoin {
		return "接入"
	}
	return "平移"
}
