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
		Long: `Push a node from a "halfway state" to a stable state, without networking or touching the hub.

It does only one thing that changes the node: if join credentials are present locally within the window, it finishes the join (the decision and idempotency are shared with the resident agent
action implementation). Actions such as changing the proxy target or clearing identity need the target and source supplied by the hub, which the out-of-band channel cannot obtain,
so they are only reported, not executed — choosing a direction out of thin air is irreversible and would amount to making a decision on the hub's behalf.

First run --dry-run (opens the progress journal read-only and only prints what it intends to do).`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runAgentRecover(cmd.Context(), dryRun)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print current progress and what would be done; do not execute actions or write the progress journal")
	return cmd
}

// runAgentRecover 组装依赖并打印报告。
//
// 配置加载与错误提示与 `agent run` 一致：现场第一句要能回答"你读的是哪份配置、是不是还没入网"。
func (a *App) runAgentRecover(ctx context.Context, dryRun bool) error {
	loaded, err := rolecfg.LoadAgent(rolecfg.Options{})
	if err != nil {
		if !loaded.Exists {
			fmt.Fprintf(a.ErrOut, "hint: %s does not exist (using the default config).\nOut-of-band cleanup reads its stateDir, "+
				"which defaults to ~/.nodeferry/state; if this node was never enrolled, there is nothing to clean up\n", loaded.Path)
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
		fmt.Fprintf(a.ErrOut, "out-of-band cleanup failed: %v\n", err)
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
		fmt.Fprintf(a.Out, "nothing to clean up: %s\n", r.NoopReason)
	default:
		fmt.Fprintln(a.Out, "out-of-band cleanup complete.")
	}

	fmt.Fprintf(a.Out, "progress journal: %s\n", r.JournalPath)
	fmt.Fprintf(a.Out, "remaining incomplete actions: %d\n", len(r.Pending))

	if len(r.Plan) > 0 {
		fmt.Fprintln(a.Out, "planned:")
		for _, p := range r.Plan {
			fmt.Fprintf(a.Out, "  - %s\n", p)
		}
	}
	if len(r.Steps) > 0 {
		fmt.Fprintln(a.Out, "executed:")
		for _, s := range r.Steps {
			mark := "failed"
			if s.OK {
				mark = "succeeded"
			}
			fmt.Fprintf(a.Out, "  - [%s] %s（%s）%s\n", mark, s.Action, s.ActionID, s.Detail)
		}
	}
	if len(r.NeedsHub) > 0 {
		// 这一段是命令存在的另一半价值：说清"哪些事我故意没做、为什么"，
		// 免得运维以为收尾跑完就等于全好了。
		fmt.Fprintln(a.Out, "requires the hub (this command does not execute it):")
		for _, n := range r.NeedsHub {
			fmt.Fprintf(a.Out, "  - %s\n", n)
		}
	}
	if dryRun {
		fmt.Fprintln(a.Out, "(--dry-run: the plan above has not been executed; the progress journal was not written)")
	}
}
