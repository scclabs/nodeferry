package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/agent"
	"github.com/scclabs/nodeferry/internal/agent/recover"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// newAgentRecoverCmd 是**带外收尾**入口：hub 不可达时，运维经带外通道（BMC/SOL、平台控制台）
// 在节点本地把"半路状态"推到稳定态。
//
// 为什么它是 agent 的子命令而不是独立命令：它复用 agent 的配置（StateDir / ToolsDir）与
// **同一份**动作实现——"带外那条路"与"常驻那条路"在动作语义上必须是同一个东西，否则
// 现场会出现两套互相不认的判断。放在 agent 下面，读的就是同一份 agent.yaml。
func (a *App) newAgentRecoverCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "recover",
		Short: "out-of-band cleanup (runs locally on the node when the hub is unreachable)",
		Long: `把节点从“半路状态”推到稳定态，不联网、不碰 hub。

只做一件会改节点的事：本地有窗口内的 join 凭据时，把 join 做完（判断与幂等调与常驻 agent
同一个动作实现）。改代理指向、清身份这类动作需要 hub 给出的目标与来源，带外通道拿不到，
因此只报告不执行——凭空决定方向是不可逆的，等于替 hub 做一个它还没做的决定。

先跑一次 --dry-run（只读打开进度账、只打印打算做什么）。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runAgentRecover(cmd.Context(), dryRun)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "只打印当前进度与打算做什么，不执行动作、不写进度账")
	return cmd
}

// runAgentRecover 组装依赖并打印报告。
//
// 配置加载与错误提示与 `agent run` 一致：现场第一句要能回答"你读的是哪份配置、是不是还没入网"。
func (a *App) runAgentRecover(ctx context.Context, dryRun bool) error {
	loaded, err := rolecfg.LoadAgent(rolecfg.Options{})
	if err != nil {
		if !loaded.Exists {
			fmt.Fprintf(a.ErrOut, "提示：%s 还不存在（当前使用默认配置）。\n带外收尾要读它的 stateDir，"+
				"默认落在 ~/.nodeferry/state；如果这台节点从没入过网，本来就没有可收尾的东西\n", loaded.Path)
		}
		return err
	}
	cfg := loaded.Config

	deps, err := agent.ActionDeps{
		ToolsDir: cfg.ToolsDir,
		// 带外通道上这是唯一的进度来源：慢步骤（kubeadm join）必须自己说一声，
		// 否则运维会把"在重试"读成"挂死了"（2026-11-14 真机误判）。
		Logf: func(format string, args ...any) { fmt.Fprintf(a.ErrOut, format+"\n", args...) },
	}.Resolve()
	if err != nil {
		return err
	}
	report, err := recover.Run(ctx, recover.Options{
		StateDir: cfg.StateDir,
		Deps:     deps,
		DryRun:   dryRun,
	})
	if err != nil {
		// 报告里已经有的信息仍然打出来：失败现场最需要的恰恰是"走到哪了"。
		a.printRecoverReport(report, dryRun)
		fmt.Fprintf(a.ErrOut, "带外收尾失败：%v\n", err)
		return exitcode.Wrap(exitcode.Failure, err)
	}
	a.printRecoverReport(report, dryRun)
	return nil
}

// printRecoverReport 把结论按"运维读得下去"的顺序打出来：先结论，再待办，再细节。
//
// 输出走 stdout（这是这条命令的**结果**，不是日志）；诊断与失败说明走 stderr。
func (a *App) printRecoverReport(r recover.Report, dryRun bool) {
	switch {
	case r.Noop:
		fmt.Fprintf(a.Out, "没有可收尾的东西：%s\n", r.NoopReason)
	default:
		fmt.Fprintln(a.Out, "带外收尾完成。")
	}

	fmt.Fprintf(a.Out, "进度账：%s\n", r.JournalPath)
	fmt.Fprintf(a.Out, "剩余未完成动作：%d\n", len(r.Pending))

	if len(r.Plan) > 0 {
		fmt.Fprintln(a.Out, "打算做：")
		for _, p := range r.Plan {
			fmt.Fprintf(a.Out, "  - %s\n", p)
		}
	}
	if len(r.Steps) > 0 {
		fmt.Fprintln(a.Out, "已执行：")
		for _, s := range r.Steps {
			mark := "失败"
			if s.OK {
				mark = "成功"
			}
			fmt.Fprintf(a.Out, "  - [%s] %s（%s）%s\n", mark, s.Action, s.ActionID, s.Detail)
		}
	}
	if len(r.NeedsHub) > 0 {
		// 这一段是命令存在的另一半价值：说清"哪些事我故意没做、为什么"，
		// 免得运维以为收尾跑完就等于全好了。
		fmt.Fprintln(a.Out, "需要 hub 才能做（本命令不执行）：")
		for _, n := range r.NeedsHub {
			fmt.Fprintf(a.Out, "  - %s\n", n)
		}
	}
	if dryRun {
		fmt.Fprintln(a.Out, "（--dry-run：以上计划尚未执行，进度账未被写入）")
	}
}
