// Package move 实现"把一台计算节点从一套集群搬到另一套"的状态机。
//
// 设计基线（每一条都来自真机踩坑）：
//   - **顺序即安全**：非破坏性动作在前，破坏性动作在后；token 等"稍后必需的东西"必须在
//     破坏性动作之前就准备好，否则一旦失败节点会停在 limbo；
//   - **门禁在入口、验收在出口**：全部入口门禁集中在第 1 步 preflight；每步只有 Do（动作）→
//     Ver（出口验收），任一环节失败即停止。上一步的 Ver 恰好就是下一步的前置条件（例如
//     cutover 的 Ver 保证 kubelet 已停、旧身份已删、源集群记录已消失，这正是 join 的前提）；
//   - **无状态、幂等**：不落任何本地状态。节点的真实状态（CA 指纹 + 身份文件 + kubelet）
//     就是唯一状态，重跑同一条命令即可：按节点现状重新选路，已是目标成员就只做验收；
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
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// Options 是一次搬运的全部输入。
type Options struct {
	Node              string // IP 或 node 名
	From              string // 源集群名；可选，缺省时按节点当前身份自动判定；写了就强校验（防敲错）
	To                string // 目标集群名
	Plan              bool   // 只做预检并打印计划，零副作用
	Force             bool   // 放行"节点上有非 DaemonSet 负载"等风险
	AllowSkew         bool   // 放行 kubelet/运行时版本不一致
	AllowRuntimeDrift bool   // 放行 CNI/runc/containerd 配置差异
	Reset             bool   // 节点上有完整旧身份时：确认删除它们（不留副本）
	ReadyTimeout      time.Duration
	TokenTTL          time.Duration

	// StepTimeout 是单步超时上限。用指针是为了把"没指定"与"明确不限"分开：
	//   nil  = 没指定 → 取配置 move.stepTimeout（其默认 0 = 不限）
	//   &0   = 明确不限（可用来覆盖配置里的上限）
	//   &10m = 上限 10 分钟
	// 用 0 当"没指定"的哨兵是不行的——0 在这里本身就是一个有意义的值。
	StepTimeout *time.Duration

	// LockFile 是**批次锁**文件的路径；空表示不取批次锁（单台交互式搬运与 `--plan` 的默认行为）。
	//
	// 它挡的是"同一台执行机上两个批量作业对撞"，与节点锁（挡同一台机器被两次搬运）是
	// 两层粒度。取锁失败的节点/整批会以退出码 3（跳过）报出，详见 internal/move/lock.go。
	LockFile string

	// Concurrency 是**批量路径**同时处理的节点数；0 = 没指定 → 取配置 move.concurrency。
	// 单台路径（--node）忽略它。上限与校验见 EffectiveConcurrency。
	Concurrency int
}

// Path 是这次执行走哪条路。它由**节点现状**判定，不由用户选择的命令决定。
type Path string

const (
	// PathSource：节点持有某个注册集群的身份 → 摘除后接入（步骤见 DefaultSteps）。
	PathSource Path = "source"
	// PathNoSource：节点没有完整身份（新机 / 半途失败的 limbo / 只有引导残留）→ 直接接入（步骤见 NoSourceSteps）。
	PathNoSource Path = "no-source"
	// PathVerifyOnly：节点已经是目标集群的完整成员 → 只做验收（1 步，纯只读）。
	//
	// 这一条是幂等的关键：把"已经搬完了"从"错误"变成"验收"，于是重跑永远有意义。
	PathVerifyOnly Path = "verify-only"
)

// Step 是一个步骤：Do（动作）+ Ver（出口验收），以及是否破坏性（破坏性步骤失败后
// 节点已"偏向目标侧"）。
type Step struct {
	ID          string
	Title       string
	Destructive bool
	Do          func(context.Context, *Session) error
	Ver         func(context.Context, *Session) error
}

// Session 承载一次执行的上文与缓存。
type Session struct {
	Cfg  config.Config
	Reg  *registry.Registry
	SSH  *sshx.Client
	Log  *slog.Logger
	Opts Options

	From, To registry.Cluster
	NodeName string
	NodeIP   string

	fromClient *cluster.Client
	toClient   *cluster.Client

	// joinEnvRemote 是 token 文件在目标控制面上的路径（明文只在控制面/节点短暂存在）。
	joinEnvRemote string
	// joinTokenSecret 是本次 join 用的 bootstrap token 对应的 kube-system Secret 名（可能为空）。
	// join 成功后立刻删掉它：token 在 TTL（默认 24h）内都是有效的集群准入凭据，而它已经
	// 在工具日志里出现过（见 join_cmd_display / redactJoinToken），没有理由再留着。
	joinTokenSecret string
	// nodeCA 记录若干探测结果，避免重复 SSH。
	nodeCA     string
	nginxImage string

	// toolsDirByHost 缓存每台主机上已展开的远端工作目录（配置默认 `~/.nodeferry/tools`，
	// `~` 只能由远端展开，见 toolsdir.go）。按主机缓存是因为节点与目标控制面是两个 $HOME。
	toolsDirByHost map[string]string

	// path 是本次走哪条路，由 resolve 阶段的归属判定得出（见 locate.go）。
	path Path

	// facts 缓存节点事实：归属判定、preflight、幂等判断共用同一批，不多跑 SSH 往返。
	facts *nodefacts.Facts

	// resolved 保证会话初始化（注册表 + 两个 client-go 客户端 + 节点身份）只做一次。
	resolved bool
}

// DefaultSteps 返回固定顺序的步骤表（有源：摘除 + 接入）。
//
// **破坏性动作只有两步，而且相邻**：cutover 打开不可逆窗口，join 关上它。窗口打开之前
// 需要的东西（token）必须在 target-prep 就位——这就是"顺序即安全"的全部内容。
func DefaultSteps() []Step {
	return []Step{
		{ID: "preflight", Title: "预检（只读）", Do: stepPreflight},
		{ID: "target-prep", Title: "目标集群准备（staging + token）", Do: stepTargetPrep, Ver: verifyTargetPrep},
		{ID: "cutover", Title: "切换（停 kubelet → 删源集群记录 → 销毁旧身份 → 代理指向目标）", Destructive: true, Do: stepCutover, Ver: verifyCutover},
		{ID: "join", Title: "kubeadm join 到目标集群", Destructive: true, Do: stepJoin, Ver: verifyJoin},
		{ID: "verify", Title: "验收（Ready + podCIDR/IPAM + 代理 + 证书）", Do: stepVerify, Ver: verifyFinal},
	}
}

// NoSourceSteps 返回"无源接入"的步骤表：节点不属于任何已注册集群，没有源集群可摘除，
// 切换那一步退化成"节点准备"（清残留 + 指向目标）；其余步骤与平移共用同一套实现。
//
// node-prep 在干净节点上是空操作（步骤自身先探测再决定做什么），在半途失败的节点上
// 负责清理引导残留——所以它不需要"续跑"这类记忆，看节点现状就够了。
func NoSourceSteps() []Step {
	return []Step{
		{ID: "preflight", Title: "预检（只读）", Do: stepPreflight},
		{ID: "target-prep", Title: "目标集群准备（staging + token）", Do: stepTargetPrep, Ver: verifyTargetPrep},
		{ID: "node-prep", Title: "节点准备（停 kubelet → 清残留与旧身份 → 代理指向目标）", Destructive: true, Do: stepNodePrep, Ver: verifyNodePrep},
		{ID: "join", Title: "kubeadm join 到目标集群", Destructive: true, Do: stepJoin, Ver: verifyJoin},
		{ID: "verify", Title: "验收（Ready + 地址块 + 代理 + 证书）", Do: stepVerify, Ver: verifyFinal},
	}
}

// VerifyOnlySteps 返回"只做验收"的步骤表：节点已经是目标集群的成员。
//
// 一个步骤，且纯只读。它的存在让"重跑"在**任何**中间状态都有意义：
// 已经搬完（或搬完一半但 kubelet 已起来）的节点，重跑就是对它做一次完整体检。
func VerifyOnlySteps() []Step {
	return []Step{
		{ID: "verify", Title: "验收（Ready + 地址块 + 代理 + 证书）", Do: stepVerify, Ver: verifyFinal},
	}
}

// stepsFor 按路径返回步骤表。
func stepsFor(p Path) []Step {
	switch p {
	case PathNoSource:
		return NoSourceSteps()
	case PathVerifyOnly:
		return VerifyOnlySteps()
	}
	return DefaultSteps()
}

// StepOrderFor 返回指定路径的步骤 ID 顺序。
func StepOrderFor(p Path) []string { return stepOrder(stepsFor(p)) }

func stepOrder(steps []Step) []string {
	ids := make([]string, 0, len(steps))
	for _, s := range steps {
		ids = append(ids, s.ID)
	}
	return ids
}

// Result 汇总一次执行的情况。无状态：它只描述这一次运行，不被写入任何地方。
type Result struct {
	Path     Path
	NodeName string
	NodeIP   string
	From     string // 空 = 无源
	To       string
	FailedAt string
	Err      error
	Planned  bool
}

// MigrationDone 报告“这次失败发生在所有破坏性步骤之后”——也就是搬迁动作其实已经走完，
// 剩下的只是验收。失败提示靠它换主语：验收没通过 ≠ 搬迁失败。
//
// 判据取自步骤表本身（哪些步骤标了 Destructive），不硬编码 "verify" 这个名字：
// 步骤顺序一变这里跟着变；verify-only 路径没有任何破坏性步骤，因此恒为 false。
func (r *Result) MigrationDone() bool {
	if r == nil || r.FailedAt == "" {
		return false
	}
	steps := stepsFor(r.Path)
	total := 0
	for _, st := range steps {
		if st.Destructive {
			total++
		}
	}
	if total == 0 {
		return false
	}
	before := 0
	for _, st := range steps {
		if st.ID == r.FailedAt {
			return before == total
		}
		if st.Destructive {
			before++
		}
	}
	return false
}

// Run 执行一次搬运（或只预检）。
func Run(ctx context.Context, opts Options, cfg config.Config, reg *registry.Registry, ssh *sshx.Client, log *slog.Logger) (*Result, error) {
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = cfg.Move.ReadyTimeout.Std()
	}
	if opts.TokenTTL <= 0 {
		opts.TokenTTL = 24 * time.Hour
	}
	// 配置里默认放行版本差异时，命令行不写 --allow-skew 也生效。
	if cfg.Move.AllowSkew {
		opts.AllowSkew = true
	}
	// 日志按节点归因：并发批量下几台的输出会交错，而不少日志（如"步骤完成"）本来不带节点，
	// 串行时靠上下文能读懂，并发时读者无法判断是哪一台。logging 的 textHandler 在 WithAttrs
	// 派生出的副本之间**共用同一把锁**，因此加属性不会破坏"一条记录一次 Write"的行级原子。
	s := &Session{Cfg: cfg, Reg: reg, SSH: ssh, Log: log.With("node", strings.TrimSpace(opts.Node)), Opts: opts}

	// 先解析节点身份与两侧集群：步骤表要等路径判定出来才能确定（见 locate.go）。
	if err := s.resolve(ctx); err != nil {
		return nil, err
	}
	// resolve 之后节点名与 IP 才是权威值（输入可以是 IP 也可以是名字，还能靠 SSH 反查主机名），
	// 补上这两个属性，后面每一行日志都能直接对应到一台机器，不必回读上下文。
	s.Log = s.Log.With("nodeName", s.NodeName, "nodeIP", s.NodeIP)
	steps := stepsFor(s.path)
	res := &Result{
		Path: s.path, NodeName: s.NodeName, NodeIP: s.NodeIP,
		To: s.To.Name, Planned: opts.Plan,
	}
	if s.path != PathNoSource {
		res.From = s.From.Name
	}

	if opts.Plan {
		// 预检是真的跑一遍（只读），不是把步骤名念一遍：--plan 的价值就在这里。
		if err := s.runStep(ctx, steps[0]); err != nil {
			res.FailedAt, res.Err = steps[0].ID, err
			return res, err
		}
		s.Log.Info(fmt.Sprintf("计划：%d 步（⚠ 表示破坏性步骤，失败后节点已偏向目标侧）", len(steps)))
		for i, st := range steps {
			mark := "  "
			if st.Destructive {
				mark = "⚠ "
			}
			s.Log.Info(fmt.Sprintf("  %d. %s%s  %s", i+1, mark, st.ID, st.Title))
		}
		s.Log.Info("预检全部通过；未做任何改动（去掉 --plan 即真实执行）")
		return res, nil
	}

	// 锁必须在 resolve 之后按"解析出的节点名"加：否则 --node 192.0.2.54 与
	// --node cn-192-0-2-54 会拿到两把不同的锁，同一台机器就能被两次搬运并发操作——
	// 正是这把锁要防的事。
	release, err := AcquireLock(lockDir(), s.NodeName)
	if err != nil {
		// 带上节点名：批量里每条错误的 node 字段都指向"列表里写的那一项"，
		// 而这条错误来自锁，调用方只能从包装里看出是哪一台。
		return nil, fmt.Errorf("%s：%w", s.NodeName, err)
	}
	defer release()

	from := res.From
	if from == "" {
		from = "-"
	}
	s.Log.Info("开始搬运", "from", from, "to", s.To.Name,
		"path", string(s.path), "steps", len(steps))
	if s.path == PathVerifyOnly {
		s.Log.Info("节点已是目标集群的成员：本次只做验收（纯只读），不执行任何动作")
	}

	for _, st := range steps {
		start := time.Now()
		stepErr := s.runStepLimited(ctx, st)
		if stepErr != nil {
			res.FailedAt, res.Err = st.ID, stepErr
			// 失败也要收尾**凭据**：target-prep 一签发，token 就能在目标集群里换到 kubelet 身份；
			// 而这次搬运没走完（重跑会重新签发，不需要复用）。不放在 target-prep 里面是因为
			// 切换/join 失败同样会把它留在集群里直到 TTL。
			if s.joinTokenSecret != "" {
				s.Log.Warn("步骤失败，先删掉已签发的 bootstrap token（不让它活到 TTL）", "step", st.ID)
				s.dropBootstrapToken(context.WithoutCancel(ctx))
			}
			s.Log.Error("步骤失败", "step", st.ID, "err", stepErr, "elapsed", time.Since(start).Round(time.Millisecond))
			return res, fmt.Errorf("步骤 %s 失败: %w", st.ID, stepErr)
		}
		s.Log.Info("步骤完成", "step", st.ID, "elapsed", time.Since(start).Round(time.Millisecond))
	}
	s.Log.Info(doneVerb(s.path)+"完成", "to", s.To.Name)
	return res, nil
}

// runStepLimited 按单步超时执行。limit <= 0 表示不限制。
//
// 取值优先级：命令行 --step-timeout（写了才生效）> 配置 move.stepTimeout（默认 0 = 不限）。
//
// 注意：verify 步要等节点 Ready + cilium-agent 收敛，天然可能超过 readyTimeout；
// 因此默认值是不限制，只有显式指定了才施加超时。
func (s *Session) runStepLimited(ctx context.Context, st Step) error {
	// 在这里解析而不是在 Run 里归一化：这是 StepTimeout 唯一的消费点，
	// 就地解析保证"直接构造 Session"的调用方拿到的行为与走 Run 的一致。
	limit := s.Cfg.Move.StepTimeout.Std()
	if s.Opts.StepTimeout != nil {
		limit = *s.Opts.StepTimeout // 显式给了就用它（含显式 0 = 不限）
	}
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
	if s.Opts.To == "" {
		return errors.New("必须指定 --to")
	}
	if s.Opts.Node == "" {
		return errors.New("必须指定 --node <ip|name>")
	}
	if s.Opts.From != "" && s.Opts.From == s.Opts.To {
		return errors.New("--from 与 --to 不能相同")
	}
	var err error
	if s.To, err = s.Reg.Get(s.Opts.To); err != nil {
		return err
	}
	// 声明了源集群就先解析出来：按名字定位节点时需要源集群的节点列表；也便于提前报错。
	if s.Opts.From != "" {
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
	if err := s.resolveNode(ctx); err != nil {
		return err
	}

	// 判定节点当前归属：这是"用户不需要选命令"的关键——走哪条路，由事实决定。
	if err := s.detectLocation(ctx); err != nil {
		return err
	}

	s.resolved = true
	return nil
}

// resolveNode 支持 IP 或 node 名两种输入。
//
// 还没判定出源集群时 `fromClient` 可能为 nil：此时只能靠"IP + 节点主机名"定位，
// 目标集群里也可能还没有该节点对象。**调用 fromClient 前必须先判空**：接入路径没有源
// 集群（fromClient 为 nil），无条件调用会直接 panic。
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
			if s.Opts.From == "" {
				return fmt.Errorf("按名字 %q 无法定位节点（目标集群里还没有它，而源集群未知）：请改用 IP，或加 --from <源集群> 以便在源集群里按名字查", arg)
			}
			return fmt.Errorf("源集群 %s 里找不到节点 %s（它可能已经被摘除：改用 IP 更可靠）", s.From.Name, arg)
		}
	}
	// 取不到值 = 失败：不允许用空值继续。
	if s.NodeName == "" || s.NodeIP == "" {
		return fmt.Errorf("无法解析节点 %q 的名字与 IP", arg)
	}
	return nil
}

// label 是日志里对节点的一致称呼。
func (s *Session) label() string { return fmt.Sprintf("%s(%s)", s.NodeName, s.NodeIP) }

// doneVerb 让日志用词与实际动作一致（接入 vs 平移 vs 验收）。
func doneVerb(p Path) string {
	switch p {
	case PathNoSource:
		return "接入"
	case PathVerifyOnly:
		return "验收"
	}
	return "平移"
}
