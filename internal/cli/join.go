package cli

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/move"
)

// newJoinCmd 是"单集群接入"：把一台节点接进某套集群（没有源集群）。
//
// 与 move 的差别只在"少了源集群"：token 准备、代理渲染、kubeadm join、验收完全同一套实现，
// 因此两条命令的门禁与台账语义保持一致。
func (a *App) newJoinCmd() *cobra.Command {
	var (
		node              string
		to                string
		plan              bool
		reset             bool
		allowSkew         bool
		allowRuntimeDrift bool
		readyTimeout      time.Duration
		tokenTTL          time.Duration
		jobID             string
		jobDir            string
	)
	opts := func() move.Options {
		return move.Options{
			Kind: move.KindJoin, Node: node, To: to, Plan: plan, Reset: reset,
			AllowSkew: allowSkew, AllowRuntimeDrift: allowRuntimeDrift,
			JobID: jobID, ReadyTimeout: readyTimeout, TokenTTL: tokenTTL,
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
				fmt.Fprintf(a.ErrOut, "续跑: nodeferry join resume --job %s\n", res.Job.ID)
			}
			return err
		}
		if res.Job != nil {
			fmt.Fprintf(a.Out, "\n%s\n台账: %s\n", res.Job.Summary(), res.Job.Dir())
		}
		return nil
	}

	cmd := &cobra.Command{
		Use:   "join",
		Short: "把计算节点接入一套集群（单集群接入，无源集群）",
		Long: `把一台**已就绪**的计算节点接进一套集群（没有源集群）。

前提：节点上已经有 kubelet / containerd+runc / CNI 插件 / 本地 API 代理。
本命令只换“身份”再跑 kubeadm join，**不安装任何集群组件**（与 kubeadm 自己的定位一致：
它只管 bootstrap，不管 provision）。只有操作系统 + IP 的裸机请先按 docs/runbook.md
「新节点上线前的准备」铺好，或直接用 kubespray 部署。

步骤：preflight → target-prep → node-reset（仅 --reset）→ render-proxy → join → verify

节点上若已有别的集群身份，直接接入会串集群，因此默认拒绝；确认要复用这台机器时加 --reset，
工具会先把旧身份归档到节点的 backup 目录（可人工恢复）再清理运行时残留。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return run(cmd, opts()) },
	}
	pf := cmd.PersistentFlags()
	pf.StringVar(&node, "node", "", "节点 IP 或 node 名（执行时必填；续跑以台账为准）")
	pf.StringVar(&to, "to", "", "目标集群名（注册表里的 name；续跑以台账为准）")
	pf.StringVar(&jobID, "job", "", "指定作业 ID（配合 resume/status）")
	pf.StringVar(&jobDir, "job-dir", "", "台账目录（默认取配置 move.jobDir）")

	f := cmd.Flags()
	f.BoolVar(&plan, "plan", false, "只做预检并打印计划（零副作用）")
	// 风险确认开关挂在持久标志上：resume 子命令也要能用（例如节点上确实有旧身份，
	// 确认要归档清理后续跑时补上 --reset）。它们只在对应门禁真的要跑的那次生效。
	pf.BoolVar(&reset, "reset", false, "节点上有旧身份时，先归档并清理（默认拒绝带旧身份的节点）")
	pf.BoolVar(&allowSkew, "allow-skew", false, "放行 kubelet/运行时版本不一致")
	pf.BoolVar(&allowRuntimeDrift, "allow-runtime-drift", false, "放行 containerd/CNI 文件差异")
	f.DurationVar(&readyTimeout, "ready-timeout", 5*time.Minute, "等待节点在目标集群 Ready 的上限")
	f.DurationVar(&tokenTTL, "token-ttl", 24*time.Hour, "bootstrap token 有效期")

	a.addJobSubcommands(cmd, &jobDir, &jobID, func(c *cobra.Command) error {
		o := opts()
		o.Resume = true
		return run(c, o)
	}, nil)
	return cmd
}
