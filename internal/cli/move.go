package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/move"
)

func (a *App) newMoveCmd() *cobra.Command {
	var (
		node              string
		from              string
		to                string
		plan              bool
		force             bool
		allowSkew         bool
		allowRuntimeDrift bool
		readyTimeout      time.Duration
		tokenTTL          time.Duration
		jobID             string
		jobDir            string
	)
	opts := func() move.Options {
		return move.Options{
			Node: node, From: from, To: to,
			JobID: jobID, Plan: plan, Force: force,
			AllowSkew: allowSkew, AllowRuntimeDrift: allowRuntimeDrift,
			ReadyTimeout: readyTimeout, TokenTTL: tokenTTL,
		}
	}
	run := func(cmd *cobra.Command, o move.Options) error {
		a.applyJobDir(jobDir)
		// 风险类开关不做任何记忆：只在对应门禁真的要跑的那次生效。
		reg, err := a.Registry()
		if err != nil {
			return err
		}
		client, err := a.SSH()
		if err != nil {
			return err
		}
		res, err := move.Run(cmd.Context(), o, a.Cfg, reg, client, a.Log)
		if err != nil {
			if res != nil && res.Job != nil {
				fmt.Fprintf(a.ErrOut, "\n作业台账: %s\n", res.Job.Dir())
				fmt.Fprintf(a.ErrOut, "续跑: nodeferry move resume --job %s   回滚: nodeferry move rollback --job %s\n",
					res.Job.ID, res.Job.ID)
			}
			return err
		}
		if res.Job != nil {
			fmt.Fprintf(a.Out, "\n%s\n台账: %s\n", res.Job.Summary(), res.Job.Dir())
		}
		return nil
	}

	cmd := &cobra.Command{
		Use:   "move",
		Short: "把计算节点搬到指定集群（自动判定它当前在哪；可续跑、可回滚）",
		Long: `把一台节点搬到 --to 指定的集群。节点当前属于哪套集群由工具自动判定（读节点上的
CA 指纹与注册表比对），因此不需要先选命令、也不需要先声明源集群：

  节点属于集群 A      → 走完整 8 步（含身份快照与源集群摘除），可 rollback 回 A：
                        preflight → snapshot → target-prep → source-cleanup → detach → render-proxy → join → verify
  节点不属于任何集群  → 走无源 6 步（新节点上线 / 孤儿节点），没有快照也没有 rollback：
                        preflight → target-prep → node-reset（仅 --reset）→ render-proxy → join → verify

--from 是可选断言：写了就要求与判定结果一致，不一致直接拒绝（防敲错源集群）；
不写则由工具判定（台账 from 字段记录结果）。

顺序即安全：非破坏性动作（快照、token、按需推送配置）全部在破坏性动作之前完成，
因此中途失败不会把节点留在"既回不去也进不来"的状态；失败后可用 resume 续跑、
有源作业还能用快照 rollback 回原集群。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return run(cmd, opts()) },
	}
	f := cmd.Flags()
	// 节点与集群对 move 及其子命令（resume/rollback/status）都适用：挂持久标志。
	// resume/rollback 会以台账里的值为准，这里只是允许显式覆盖。
	pf := cmd.PersistentFlags()
	pf.StringVar(&node, "node", "", "节点 IP 或 node 名（执行时必填；续跑以台账为准）")
	pf.StringVar(&from, "from", "", "源集群名（可选断言：不写则按节点身份自动判定；续跑以台账为准）")
	pf.StringVar(&to, "to", "", "目标集群名（续跑以台账为准）")
	f.BoolVar(&plan, "plan", false, "只做预检并打印计划（零副作用）")
	// 风险确认开关挂在持久标志上：resume 子命令也要能用（例如预检因版本不一致失败，
	// 确认可互换后续跑时补上 --allow-skew）。它们只在对应门禁真的要跑的那次生效，
	// 不做任何记忆；忘掉其中任何一个的后果都是"拒绝执行并指名该加哪个"。
	pf.BoolVar(&force, "force", false, "放行源集群上的非 DaemonSet 负载（会让这些 Pod 中断）")
	pf.BoolVar(&allowSkew, "allow-skew", false, "放行 kubelet/运行时版本不一致")
	pf.BoolVar(&allowRuntimeDrift, "allow-runtime-drift", false, "放行 containerd/CNI 文件差异")
	f.DurationVar(&readyTimeout, "ready-timeout", 5*time.Minute, "等待节点在目标集群 Ready 的上限")
	f.DurationVar(&tokenTTL, "token-ttl", 24*time.Hour, "bootstrap token 有效期")
	f.StringVar(&jobID, "job", "", "指定作业 ID（配合 resume/rollback/status）")

	// 台账目录对 move 及其所有子命令生效（持久标志）
	cmd.PersistentFlags().StringVar(&jobDir, "job-dir", "", "台账目录（默认取配置 move.jobDir；本机试跑可用 ./.jobs）")

	a.addJobSubcommands(cmd, &jobDir, &jobID, func(c *cobra.Command) error {
		o := opts()
		o.Resume = true
		return run(c, o)
	}, func(c *cobra.Command) (*move.Job, error) {
		a.applyJobDir(jobDir)
		reg, err := a.Registry()
		if err != nil {
			return nil, err
		}
		client, err := a.SSH()
		if err != nil {
			return nil, err
		}
		return move.Rollback(c.Context(), jobID, a.Cfg, reg, client, a.Log)
	})
	return cmd
}

// addJobSubcommands 给 move / join 挂上同一套作业子命令。
//
// resume 不区分命令：作业类型（move/join）从台账里读，因此 `join resume` 也能续跑接入作业，
// 反之亦然；rollback 只在 move 上可用（接入作业没有源集群可回退，由 rollbackFn 决定）。
func (a *App) addJobSubcommands(cmd *cobra.Command, jobDir, jobID *string,
	resumeFn func(*cobra.Command) error, rollbackFn func(*cobra.Command) (*move.Job, error)) {

	cmd.AddCommand(&cobra.Command{
		Use:   "resume",
		Short: "从第一个未成功的步骤继续（不重新做已完成步骤）",
		Args:  noArgs,
		RunE:  func(c *cobra.Command, _ []string) error { return resumeFn(c) },
	})
	if rollbackFn != nil {
		cmd.AddCommand(&cobra.Command{
			Use:   "rollback",
			Short: "用快照把节点恢复回源集群",
			Args:  noArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				job, err := rollbackFn(c)
				if err != nil {
					return err
				}
				fmt.Fprintf(a.Out, "已按快照回滚作业 %s（快照 %s）\n", job.ID, job.Snapshot)
				return nil
			},
		})
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "查看最近（或指定）作业的台账",
		Args:  noArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			a.applyJobDir(*jobDir)
			job, err := move.Status(a.Cfg.Move.JobDir, *jobID)
			if err != nil {
				return err
			}
			a.printJob(job)
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "列出全部作业",
		Args:  noArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			a.applyJobDir(*jobDir)
			ids, err := move.List(a.Cfg.Move.JobDir)
			if err != nil {
				return err
			}
			for _, id := range ids {
				job, err := move.Status(a.Cfg.Move.JobDir, id)
				if err != nil {
					fmt.Fprintf(a.Out, "%s (台账读取失败)\n", id)
					continue
				}
				fmt.Fprintf(a.Out, "%s\n", job.Summary())
			}
			return nil
		},
	})
}

// printJob 打印一份作业台账（move 与 join 共用）。
func (a *App) printJob(job *move.Job) {
	arrow := fmt.Sprintf("%s → %s", job.From, job.To)
	if job.From == "" {
		arrow = fmt.Sprintf("接入 %s", job.To)
	}
	fmt.Fprintf(a.Out, "作业 %s（%s）  %s  节点 %s(%s)\n", job.ID, job.Kind, arrow, job.NodeName, job.NodeIP)
	fmt.Fprintf(a.Out, "创建 %s   更新 %s\n",
		job.CreatedAt.Format("2006-01-02 15:04:05"), job.UpdatedAt.Format("2006-01-02 15:04:05"))
	if job.Snapshot != "" {
		fmt.Fprintf(a.Out, "快照 %s\n", job.Snapshot)
	}
	fmt.Fprintf(a.Out, "\n%-14s %-8s %-10s %s\n", "STEP", "STATUS", "ELAPSED", "备注")
	for _, s := range job.Steps {
		note := s.Note
		if s.Err != "" {
			note = "ERROR: " + s.Err
		}
		fmt.Fprintf(a.Out, "%-14s %-8s %-10s %s\n", s.ID, s.Status,
			fmt.Sprintf("%dms", s.ElapsedMS), truncate(note, 160))
	}
}

// applyJobDir 用 --job-dir 覆盖配置里的台账目录（本机试跑或共享卷场景）。
func (a *App) applyJobDir(dir string) {
	if strings.TrimSpace(dir) != "" {
		a.Cfg.Move.JobDir = dir
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
