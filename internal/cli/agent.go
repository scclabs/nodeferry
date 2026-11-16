package cli

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/agent"
	"github.com/scclabs/nodeferry/internal/logfile"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// newAgentCmd 是节点侧的常驻进程入口。
//
// 为什么它的 PersistentPreRunE 是空的：根命令不再加载任何配置（v0.6.x 那份已删除），
// 而 agent 读的是**另一份**文件（rolecfg.AgentPath()）。让 agent 先过一遍
// 执行机那份配置，等于在「agent 能不能起来」这件事上加了一个与它无关的前置条件。
// 这与 version / status / ca 的处理一致（那些命令同样自己决定读什么）。
//
// 两条子命令：`run` 是常驻拨入（正常路径），`recover` 是带外收尾（hub 不可达时在节点本地
// 把半路状态推到稳定态）。两者读**同一份** agent.yaml、调**同一份**动作实现——带外那条路
// 不是第二套逻辑，只是换了个触发方式与参数来源。
func (a *App) newAgentCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "node-side agent (resident, dials out to the hub)",
		Long: `节点侧执行者：只出站拨号到 hub，不开任何入站监听。

身份与信任锚：未入网时读 token 文件（cloud-init / 平台 metadata 投放）里的 hub 地址与 CA，
凭一次性 token 换正式证书；入网后走 mTLS，信任锚取 agent.yaml 的 trustAnchor.caCert。
两者都没有时拒绝连接——没有“连上了就信”这条路径。

动作只经 ActionChannel 一条双向流下发，agent 串行执行，结果先落本地进度、后回执。`,
		// 与 version/status/ca 同理：agent 的配置读哪一份由 rolecfg 决定。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
	}
	cmd.AddCommand(a.newAgentRunCmd())
	cmd.AddCommand(a.newAgentInstallCmd())
	cmd.AddCommand(a.newAgentDoctorCmd())
	cmd.AddCommand(a.newAgentUpgradeCmd())
	cmd.AddCommand(a.newAgentUninstallCmd())
	cmd.AddCommand(a.newAgentServiceCmd())
	cmd.AddCommand(a.newAgentRecoverCmd())
	return cmd
}

func (a *App) newAgentRunCmd() *cobra.Command {
	var once bool
	cmd := &cobra.Command{
		Use:   "run",
		Short: "start the agent (resident, until interrupted)",
		Long: `加载 ~/.nodeferry/agent.yaml → 确认身份（入网或 mTLS）→ Hello → 心跳 + 动作流。

用 --once 做一次“能不能接入”的自检：建连、Hello、建立动作流后退出，
部署时用它确认 token / 证书 / hub 地址是否对得上。
中断（Ctrl-C / SIGTERM）会让它停止：正在执行的动作跑到收尾，但不再接新动作。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runAgent(cmd.Context(), once)
		},
	}
	cmd.Flags().BoolVar(&once, "once", false, "只做一次接入自检（Hello + 建立动作流）后退出")
	return cmd
}

// runAgent 加载配置并把控制权交给 agent。
//
// 这里只做三件事：注入日志、装配 Options、把 ctx 交给 Run——不替业务层做任何决定
// （配置的默认值与校验在 rolecfg，身份与协议在 agent）。
func (a *App) runAgent(ctx context.Context, once bool) error {
	loaded, err := rolecfg.LoadAgent(rolecfg.Options{})
	if err != nil {
		if !loaded.Exists {
			// 文件不存在时 LoadAgent 同样会校验失败（默认配置里 hub 本来就是空的）。
			// 这种错误的真实含义是「还没投放配置、也还没入网」，所以先把这两件事说清楚：
			// 否则运维看到的第一句话永远是「hub 不是 host:port 形态」，得自己去猜是缺配置。
			fmt.Fprintf(a.ErrOut, "提示：%s 还不存在（当前使用默认配置，因此 hub 为空）。"+
				"首次入网要先投放 token 文件 %s，或在 agent.yaml 里填好 hub（必要时含 trustAnchor.caCert）\n",
				loaded.Path, loaded.Config.TokenFile)
		}
		return err
	}
	cfg := loaded.Config
	if !loaded.Exists {
		// 走到这里说明"文件不存在但默认配置刚好可用"（例如 hub 由 token 文件提供）：
		// 仍旧要说清在读哪一份——「agent 连不上 hub」的第一个问题永远是「你读的是哪个配置」。
		fmt.Fprintf(a.ErrOut, "提示：%s 还不存在，当前使用默认配置；hub 地址必须能显式取到\n", loaded.Path)
	}

	// 六个动作全部接上：少接一个只会在 hub 下发的**那一刻**才暴露，
	// 而那时这条迁移多半已经走到不可逆窗口里了。RequireAllActions 让它在启动时失败。
	// toolsDir 从 agent.yaml 取：默认值与执行机那份配置同源，但**以节点上这份配置为准**——
	// hub 侧的 staging 与 agent 侧的动作必须落在同一个目录（契约 §3 的窗口内凭据也在那里）。
	actionDeps, err := agent.ActionDeps{
		ToolsDir: cfg.ToolsDir,
		// 动作层的慢步骤（kubeadm join）借这一格说一声"在做什么、为什么慢"；
		// 与 agent 自己的日志同走 stderr（stdout 留给机器可读输出）。
		Logf: func(format string, args ...any) { fmt.Fprintf(a.ErrOut, format+"\n", args...) },
	}.Resolve()
	if err != nil {
		return err
	}
	handlers := agent.NewActionHandlers(actionDeps)

	// 日志：stderr（journal 兜底）+ <logs>/agent-YYYY-MM-DD.log（日常主出口）。
	// stdout 留给机器可读输出；--once 自检也写文件，便于事后回看入网过程。
	log, rot, err := a.daemonLogger(cfg.Log, "agent")
	if err != nil {
		return err
	}
	defer func() { _ = rot.Close() }()
	// 升级迁移：旧版本把 join 日志写在 toolsDir/logs。整体移到 logs/archive（只移不删），
	// 失败只提示、不阻断 agent 启动（迁移是运维便利，不是运行前提）。
	if logsDir, lerr := rolecfg.LogsDir(); lerr == nil {
		if n, merr := logfile.MigrateJoinLogs(filepath.Join(actionDeps.ToolsDir, "logs"), logsDir); merr != nil {
			log.Warn("failed to archive old join logs (does not affect running)", "err", merr)
		} else if n > 0 {
			log.Info("archived old join logs to logs/archive", "count", n)
		}
	}

	opts := agent.Options{
		Config:            cfg,
		StateDir:          cfg.StateDir,
		Log:               agent.SlogLogger(log),
		Actions:           handlers,
		RequireAllActions: true,
		// 身份摘要（入网握手自报"这台算谁的"）要用同一个已展开的工作目录：
		// 它那一条判据就是"窗口凭据还在不在"，展错目录会把"搬家中"看成"未接入"。
		ToolsDir: actionDeps.ToolsDir,
	}
	var cancel context.CancelFunc
	if once {
		// --once 的语义是「自检完成即退出」：Run 建立会话后会一直等心跳，
		// 由 OnSessionReady 触发取消把它收回来（Run 全程尊重 ctx 取消）。
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		opts.OnSessionReady = cancel
	}

	ag, err := agent.New(opts)
	if err != nil {
		return err
	}
	if err := ag.Run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}
