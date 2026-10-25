package cli

import (
	"fmt"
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
		reset             bool
		readyTimeout      time.Duration
		tokenTTL          time.Duration
	)
	opts := func() move.Options {
		return move.Options{
			Node: node, From: from, To: to,
			Plan: plan, Force: force, Reset: reset,
			AllowSkew: allowSkew, AllowRuntimeDrift: allowRuntimeDrift,
			ReadyTimeout: readyTimeout, TokenTTL: tokenTTL,
		}
	}
	run := func(cmd *cobra.Command, o move.Options) error {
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
			if res != nil {
				for _, h := range failureHints(res) {
					fmt.Fprintln(a.ErrOut, h)
				}
			}
			return err
		}
		if res.Path == move.PathVerifyOnly {
			fmt.Fprintf(a.Out, "\n节点已经是 %s 的成员：本次只做验收（无任何改动）\n", res.To)
		}
		return nil
	}

	cmd := &cobra.Command{
		Use:   "move",
		Short: "把计算节点搬到指定集群（自动判定它当前在哪；可重复执行）",
		Long: `把一台节点搬到 --to 指定的集群。节点当前是什么状态由工具自动判定（读节点上的 CA
指纹与 kubelet.conf），因此不需要先选命令、也不需要先声明源集群：

  已是目标集群的成员  → 只做验收 1 步（纯只读：重跑一遍就是一次体检）
  属于集群 A          → 有源 7 步（含源集群摘除与旧身份销毁）：
                        preflight → target-prep → source-cleanup → detach → render-proxy → join → verify
  不属于任何集群      → 无源 6 步（新节点上线 / 孤儿节点 / 上一次 join 没做完）：
                        preflight → target-prep → node-reset（需要时才动作）→ render-proxy → join → verify

--from 是可选断言：写了就要求与判定结果一致，不一致直接拒绝（防敲错源集群）；不写则由工具判定。

无状态、幂等：工具不落任何本地状态。每一步都能安全重做，重跑命令就是续跑——
中断在任何一步，直接再执行一次同样的命令即可；已经做完的步骤不会被重复破坏（判定按
节点现状重新选路），需要清理的半成品残留会被自动清理。

顺序即安全：target-prep（token、按需推送配置）等非破坏性动作全部在破坏性动作之前完成，
因此中途失败不会把节点留在"既回不去也进不来"的状态。
想撤销一次搬迁就反向再搬一次（撤销就是一次普通的 move）。前提是**两个集群的控制面都健康**
（目标侧有问题就拒绝执行），因此节点上不留任何副本：detach 直接删除旧身份文件。
A→B 与 B→A 走的是同一条命令。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return run(cmd, opts()) },
	}
	f := cmd.Flags()
	pf := cmd.PersistentFlags()
	pf.StringVar(&node, "node", "", "节点 IP 或 node 名（必填）")
	pf.StringVar(&from, "from", "", "源集群名（可选断言：不写则按节点身份自动判定）")
	// --to 是本命令的本地标志：status 不需要它，若挂成持久标志就只能"持久必填"，
	// 那会连 status 一起要求 --to。挂本地标志后 MarkFlagRequired 才真正生效。
	f.StringVar(&to, "to", "", "目标集群名（必填）")
	f.BoolVar(&plan, "plan", false, "只做预检并打印计划（零副作用）")
	// 风险确认开关挂在持久标志上：status 也用得到（例如按名字定位时限定集群）。
	// 它们只在对应门禁真的要跑的那次生效，不做任何记忆；忘掉其中任何一个的后果都是
	// "拒绝执行并指名该加哪个"。
	pf.BoolVar(&force, "force", false, "放行源集群上的非 DaemonSet 负载（会让这些 Pod 中断）")
	pf.BoolVar(&allowSkew, "allow-skew", false, "放行 kubelet/运行时版本不一致")
	pf.BoolVar(&allowRuntimeDrift, "allow-runtime-drift", false, "放行 containerd/CNI 文件差异")
	f.BoolVar(&reset, "reset", false, "节点上有完整的旧身份时：删除后重做（不留副本；不清则拒绝执行）")
	f.DurationVar(&readyTimeout, "ready-timeout", 5*time.Minute, "等待节点在目标集群 Ready 的上限")
	f.DurationVar(&tokenTTL, "token-ttl", 24*time.Hour, "bootstrap token 有效期")

	// 必填标志交给 cobra 校验：这样漏写时的报错发生在加载配置/连集群之前，
	// 并且被 isUsageErr 认成用法错误（退出码 2），不会伪装成业务失败。
	if err := cmd.MarkPersistentFlagRequired("node"); err != nil {
		panic(err) // 标志注册错名字属于编码错误，构建命令时就该炸
	}
	if err := cmd.MarkFlagRequired("to"); err != nil {
		panic(err)
	}

	a.addStatusCmd(cmd, &node, &from)
	return cmd
}

// addStatusCmd 挂上唯一的作业侧子命令：只读的现状剖面。
//
// 不提供列表类命令：工具不存状态，现状用 status 现算现报。
func (a *App) addStatusCmd(cmd *cobra.Command, node, from *string) {
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "只读报告一台节点的现状（属于谁 / 落脚是否完好）",
		Long: `现算现报：读节点的 CA 指纹、身份文件、代理 upstream 与运行状态，
与集群注册表比对后回答两个问题——这台机器现在属于谁、它落脚是否完好。

退出码：0 = 未发现问题；1 = 有异常（便于放进脚本/告警）。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reg, err := a.Registry()
			if err != nil {
				return err
			}
			client, err := a.SSH()
			if err != nil {
				return err
			}
			st, err := move.RunStatus(cmd.Context(), move.StatusOptions{Node: *node, From: *from},
				a.Cfg, reg, client, a.Log)
			if err != nil {
				return err
			}
			a.printNodeStatus(st)
			if !st.OK() {
				return fmt.Errorf("节点 %s 有 %d 项异常", st.NodeName, len(st.Health))
			}
			return nil
		},
	})
}

// printNodeStatus 打印节点现状剖面。
func (a *App) printNodeStatus(st *move.NodeStatus) {
	fmt.Fprintf(a.Out, "节点 %s(%s)  采集于 %s\n",
		st.NodeName, st.NodeIP, st.CollectedAt.Format("2006-01-02 15:04:05"))
	for _, n := range st.Notes {
		fmt.Fprintf(a.Out, "  · %s\n", n)
	}
	if len(st.Health) > 0 {
		fmt.Fprintf(a.Out, "\n异常（%d）:\n", len(st.Health))
		for _, h := range st.Health {
			fmt.Fprintf(a.Out, "  ✗ %s\n", h)
		}
		return
	}
	fmt.Fprintf(a.Out, "\n未发现问题。\n")
}

// failureHints 给出失败后可以照抄的下一步命令。
//
// 恢复的入口只有两个动作：把同一条命令再跑一次（幂等，
// 工具会按节点现状接着走），或者反向再搬一次（撤销）。两个都直接用 IP——
// 节点处于 limbo 时按名字可能根本解析不了。
func failureHints(res *move.Result) []string {
	node := res.NodeIP
	if node == "" {
		node = res.NodeName
	}
	hints := []string{fmt.Sprintf("重跑: nodeferry move --node %s --to %s    # 幂等：按节点现状接着走", node, res.To)}
	if res.From != "" {
		hints = append(hints, fmt.Sprintf("掉头: nodeferry move --node %s --to %s    # 撤销 = 反向再搬一次", node, res.From))
	}
	return append(hints, fmt.Sprintf("现状: nodeferry move status --node %s", node))
}
