package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/move"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
	"github.com/scclabs/nodeferry/internal/version"
)

// nodeInput 是"要处理哪几台"的两种输入：单台 --node，多台 --nodes 文件。
//
// 只有这两种，没有第三种；两者互斥且必须给一个——批量是不可逆作业，入口要窄。
type nodeInput struct {
	repeated []string // --node（只允许一次；给多次是笔误，直接拦）
	file     string   // --nodes <列表文件>
}

// resolve 把输入解析成节点列表。它在 Args 阶段执行，因此"没给节点""给了两种""文件读不了"
// 都是用法错误（退出码 2），发生在加载配置、连集群之前。
func (in nodeInput) resolve(cmd *cobra.Command) ([]string, error) {
	switch {
	case len(in.repeated) > 1:
		return nil, usagef("--node 只能给一次（单台）；多台请用 --nodes <列表文件>")
	case len(in.repeated) == 1 && in.file != "":
		return nil, usagef("--node 与 --nodes 只能二选一：单台用 --node，多台用 --nodes <列表文件>")
	case len(in.repeated) == 0 && in.file == "":
		return nil, usagef("%s 需要节点：单台用 --node <IP|名字>，多台用 --nodes <列表文件>", cmd.CommandPath())
	case len(in.repeated) == 1:
		n := strings.TrimSpace(in.repeated[0])
		if n == "" {
			return nil, usagef("--node 不能为空")
		}
		return []string{n}, nil
	}
	data, err := os.ReadFile(in.file)
	if err != nil {
		return nil, usagef("读取节点列表 %s: %v", in.file, err)
	}
	nodes, err := move.ParseNodeList(data)
	if err != nil {
		return nil, usagef("节点列表 %s: %v", in.file, err)
	}
	return nodes, nil
}

// reportStdout 是 `--report` 的特殊取值：报告写 stdout。
//
// 写 stdout 时**抑制人读输出**（结果表等），否则报告会与表格混在一起、连 jq 都读不了。
// 错误提示仍走 stderr：它是给人看的诊断，不属于报告的机器可读契约。
const reportStdout = "-"

func (a *App) newMoveCmd() *cobra.Command {
	var (
		in                nodeInput
		nodes             []string // Args 里解析好，RunE 直接用
		from              string
		to                string
		plan              bool
		force             bool
		allowSkew         bool
		allowRuntimeDrift bool
		reset             bool
		readyTimeout      time.Duration
		tokenTTL          time.Duration
		stepTimeout       time.Duration
		concurrency       int // --concurrency：只在批量路径生效；0 = 没给 → 取配置
		lockFile          string
		reportFile        string
		fromList          bool // 节点是用 --nodes <列表文件> 给的（哪怕只有一台）
	)
	// opts 组装一次执行的选项。
	//
	// 超时类旗标采用"**显式写过才覆盖配置**"：它们的默认值只是给人看的提示，
	// 不写就以配置为准。此前无条件传旗标默认值，等于把配置里的 move.readyTimeout
	// 变成死配置（旗标默认 5m 永远 > 0，move.Run 的"<=0 才取配置"永远不触发）。
	opts := func(cmd *cobra.Command, node string) move.Options {
		o := move.Options{
			Node: node, From: from, To: to,
			Plan: plan, Force: force, Reset: reset,
			AllowSkew: allowSkew, AllowRuntimeDrift: allowRuntimeDrift,
			// 批次锁不在这里设：只有批量路径取它，由 runOne / runBatch 各自补上（见 batchLock）。
		}
		o.ReadyTimeout, o.TokenTTL, o.StepTimeout = resolveTimeouts(
			cmd.Flags().Changed, readyTimeout, tokenTTL, stepTimeout)
		// 并发度同理：0 = 没给 → 取配置 move.concurrency。只有批量路径用它，单台路径会明确提示不适用。
		o.Concurrency = concurrency
		return o
	}
	args := func(cmd *cobra.Command, args []string) error {
		if err := noArgs(cmd, args); err != nil {
			return err
		}
		list, err := in.resolve(cmd)
		if err != nil {
			return err
		}
		nodes = list
		fromList = in.file != ""
		// --concurrency 是**用法层面**的取值：趁早拒（退 2），不要等到连上集群才发现。
		// 上限的理由见 config.MaxConcurrency：这个数字就是"最坏情况下同时处于不可逆窗口的机器数"。
		if cmd.Flags().Changed("concurrency") && (concurrency < 1 || concurrency > config.MaxConcurrency) {
			return usagef("--concurrency %d 非法（合法区间 1-%d）：它等于最坏情况下同时处于不可逆窗口的节点数",
				concurrency, config.MaxConcurrency)
		}
		return nil
	}

	// runOne 是单台路径：与批量共用同一套实现，只是不打印汇总表。
	runOne := func(cmd *cobra.Command, node string) error {
		reg, err := a.Registry()
		if err != nil {
			return err
		}
		client, err := a.SSH()
		if err != nil {
			return err
		}
		started := time.Now()
		o := opts(cmd, node)
		// 批次锁只在批量路径里取：单台是交互式手动搬运。给了 --lock 就明说"本次没取"，
		// 不静默忽略——否则人会以为手动这一刻不会被定时作业插进来。
		lock, notice := batchLock(false, lockFile)
		if notice != "" {
			fmt.Fprintf(a.ErrOut, "提示：%s\n", notice)
		}
		o.LockFile = lock
		// 同一个道理：单台路径给了 --concurrency 也要说清本次没生效（不静默忽略）。
		if n := batchConcurrencyNotice(false, cmd.Flags().Changed("concurrency")); n != "" {
			fmt.Fprintf(a.ErrOut, "提示：%s\n", n)
		}
		res, err := move.Run(cmd.Context(), o, a.Cfg, reg, client, a.Log)
		// 与批量同源：报告是这一次运行的事实快照，失败也要留下（含 limbo 判据）。
		rep := move.NewReport(move.ReportKindApply, version.Version, to, plan, started)
		rep.AddItem(node, res, err, time.Since(started))
		// 不写 BatchLockFile：这条路径没取批次锁，写了就是谎报（契约里"空 = 没取锁"）。
		rep.SetExitCode(rep.EffectiveExitCode())
		a.writeReport(reportFile, rep)

		if err != nil {
			if res != nil {
				for _, h := range failureHints(res) {
					fmt.Fprintln(a.ErrOut, h)
				}
			}
			return err
		}
		if res.Path == move.PathVerifyOnly && !quietForReport(reportFile) {
			fmt.Fprintf(a.Out, "\n节点已经是 %s 的成员：本次只做验收（无任何改动）\n", res.To)
		}
		return nil
	}

	runBatch := func(cmd *cobra.Command) error {
		reg, err := a.Registry()
		if err != nil {
			return err
		}
		client, err := a.SSH()
		if err != nil {
			return err
		}
		what := "迁移"
		if plan {
			what = "预检"
		}
		bo := opts(cmd, "")
		// 并发度在这里算一次：既要打印出来（窗口宽度就是这个作业的风险面），也要在报告里留证。
		conc, err := move.EffectiveConcurrency(bo.Concurrency, a.Cfg.Move.Concurrency, len(nodes))
		if err != nil {
			return usagef("%v", err)
		}
		if !quietForReport(reportFile) {
			fmt.Fprintf(a.Out, "批量%s %d 台 → %s（并发 %d，最坏 %d 台同时处于不可逆窗口）\n",
				what, len(nodes), to, conc, conc)
		}
		started := time.Now()
		lock, _ := batchLock(true, lockFile)
		bo.LockFile = lock
		items, err := move.RunBatch(cmd.Context(), bo, nodes, a.Cfg, reg, client, a.Log)
		if !quietForReport(reportFile) {
			a.printBatchTable(items, to, conc, time.Since(started))
		}
		// 报告在**判定退出码之前**生成：报告是这一次运行的事实快照，
		// 无论成败都要留下（cron 场景下它就是唯一的结构化凭据）。
		rep := move.NewReport(move.ReportKindApply, version.Version, to, plan, started)
		rep.AddItems(items)
		rep.BatchLockFile = lock
		rep.Concurrency = conc
		rep.SetExitCode(rep.EffectiveExitCode())
		a.writeReport(reportFile, rep)

		if err != nil {
			// 中断：剩下的节点没有被动过（表里已标出），已做的部分重跑同一份列表即可接着走。
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				// 但**已经在跑的机器是被碰过的**（可能停在 limbo），它们算失败而不是"未执行"：
				// 用"整批已中断"把它们盖过去，既与报告里的 exitCode 打架，也会让看表的人
				// 以为这几台没动过。所以有失败时按失败退（1）——失败优先于跳过。
				if n := countFailed(items); n > 0 {
					return fmt.Errorf("%d 台未完成：原因见上表与日志，逐台重跑即可（幂等，只处理那一台）", n)
				}
				return skipf(errors.New("批量已中断：未执行的节点没有被动过；重跑同一份列表即可接着走（幂等）"))
			}
			return err
		}
		// 失败优先于跳过：一次批量里只要真失败过，就退 1——别让"跳过"把真问题盖住。
		// 两者都没有才是全成功（退 0）。全部跳过（如批次锁被占）由下面的分支退 3。
		if n := countFailed(items); n > 0 {
			return fmt.Errorf("%d 台未完成：原因见上表与日志，逐台重跑即可（幂等，只处理那一台）", n)
		}
		if n := countSkippedAll(items); n > 0 {
			return skipf(fmt.Errorf("%d 台未执行（本次没有改动它们）：%s", n, skipSummary(items)))
		}
		return nil
	}

	cmd := &cobra.Command{
		Use:   "move",
		Short: "把计算节点搬到指定集群（自动判定它当前在哪；可重复执行）",
		Long: `把节点搬到 --to 指定的集群。单台用 --node，多台用 --nodes <列表文件>。
节点当前是什么状态由工具自动判定（读节点上的 CA 指纹与 kubelet.conf），因此不需要先选命令、
也不需要先声明源集群：

  已是目标集群的成员  → 只做验收 1 步（纯只读：重跑一遍就是一次体检）
  属于集群 A          → 有源 5 步（第 3 步 cutover 一次性完成摘除与转向）：
                        preflight → target-prep → cutover → join → verify
  不属于任何集群      → 无源 5 步（新节点上线 / 孤儿节点 / 上一次 join 没做完）：
                        preflight → target-prep → node-prep（需要时才动作）→ join → verify

--from 是可选断言：写了就要求与判定结果一致，不一致直接拒绝（防敲错源集群）；不写则由工具判定。
节点已经是目标集群成员时，这条断言不再拦人：本次只做验收（纯只读），于是"重跑同一条命令"
对已完成的节点也成立——批量执行到一半失败、重跑整批是安全的。

批量（--nodes <列表文件>，每行一个 IP 或 node 名，# 注释）：
  · 并发执行：同时最多 --concurrency 台（默认 4，上限 ` + fmt.Sprint(config.MaxConcurrency) + `；1 = 一次一台），这个数字同时就是"最坏情况下同时处于不可逆窗口的机器数"；
  · 一台失败不中断其余（每台都有独立门禁与独立窗口），结尾汇总并以非 0 退出；
  · 先 --plan 预检整批，看一眼每台的判定与门禁结论，再真实执行。

无状态、幂等：工具不落任何本地状态。每一步都能安全重做，重跑命令就是续跑——
中断在任何一步，直接再执行一次同样的命令即可；已经做完的步骤不会被重复破坏（判定按
节点现状重新选路），需要清理的半成品残留会被自动清理。

顺序即安全：target-prep（token、按需推送配置）等非破坏性动作全部在破坏性动作之前完成，
因此中途失败不会把节点留在"既回不去也进不来"的状态。
想撤销一次搬迁就反向再搬一次（撤销就是一次普通的 move）。前提是**两个集群的控制面都健康**
（目标侧有问题就拒绝执行），因此节点上不留任何副本：cutover 直接删除旧身份文件。
A→B 与 B→A 走的是同一条命令。`,
		Args: args,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if shouldUseBatchPath(len(nodes), fromList) {
				return runBatch(cmd)
			}
			return runOne(cmd, nodes[0])
		},
	}
	f := cmd.Flags()
	pf := cmd.PersistentFlags()
	pf.StringArrayVar(&in.repeated, "node", nil, "节点 IP 或 node 名（单台；只给一次）")
	pf.StringVar(&in.file, "nodes", "", "节点列表文件：每行一个 IP 或 node 名（# 注释；多台用它）")
	pf.StringVar(&from, "from", "", "源集群名：move 用它做断言，status 用它定位同名节点；不写则按节点身份自动判定")
	// --to 是本命令的本地标志：status 不需要它，若挂成持久标志就只能"持久必填"，
	// 那会连 status 一起要求 --to。挂本地标志后 MarkFlagRequired 才真正生效。
	f.StringVar(&to, "to", "", "目标集群名（必填）")
	f.BoolVar(&plan, "plan", false, "只做预检并打印计划（零副作用）")
	// 风险确认开关是 move 的**本地**标志：它们只在对应门禁真的要跑的那次生效，不做任何记忆；
	// 忘掉其中任何一个的后果都是"拒绝执行并指名该加哪个"。
	// 曾经挂成持久标志，理由是"status 也用得到"——但 status 的健康清单只由"连不上控制面"
	// 与"落地验收不过"构成（internal/move/status.go），根本不含门禁结论；挂过去只会变成
	// "接受了却什么都不做"。定位到指定集群用的是 --from，那一个才需要 status 也能写。
	f.BoolVar(&force, "force", false, "放行源集群上的非 DaemonSet 负载（会让这些 Pod 中断）")
	f.BoolVar(&allowSkew, "allow-skew", false, "放行 kubelet/运行时版本不一致")
	f.BoolVar(&allowRuntimeDrift, "allow-runtime-drift", false, "放行 containerd/CNI 文件差异")
	f.BoolVar(&reset, "reset", false, "节点上有完整的旧身份时：删除后重做（不留副本；不清则拒绝执行）")
	f.DurationVar(&readyTimeout, "ready-timeout", 5*time.Minute, "等待节点在目标集群 Ready 的上限（不写则取配置 move.readyTimeout）")
	f.DurationVar(&tokenTTL, "token-ttl", 24*time.Hour, "bootstrap token 有效期（不写则 24h）")
	f.DurationVar(&stepTimeout, "step-timeout", 0, "单个搬运步骤的超时上限（0=不限；不写则取配置 move.stepTimeout，其默认也是 0=不限）")
	// 并发度是 move 的本地标志：它只在批量路径（--nodes）生效，而且直接等于"最坏情况下同时处于
	// 不可逆窗口的机器数"。不写就取配置（默认 4）；上限 config.MaxConcurrency 在 Args 里拦（用法错误退 2）。
	f.IntVar(&concurrency, "concurrency", 0, fmt.Sprintf("批量同时处理的节点数上限（1-%d；不写则取配置 move.concurrency，默认 4）", config.MaxConcurrency))
	// 批次锁是 move 的本地标志，但它跨**调用**生效：只有批量路径（`--nodes <文件>`，文件里
	// 只有一台也算批量）会取它；`--node` 是单台交互路径、不取锁，给了 `--lock` 会明确提示而不是
	// 静默忽略。它关的是"同一台执行机上两个搬迁作业对撞"。
	// status 不取它：只读查询没有不可逆窗口，不需要互斥；而搬迁进行中恰恰是最该能查现状的
	// 时候，让查询"跳过"反而是坏掉的能力。挂成持久标志只会变成"接受了却什么都不做"。
	// 不设默认值：不写就是不取锁——交互式手动搬运不该被一把自动作业的锁挡住。
	f.StringVar(&lockFile, "lock", "", "批次锁文件：取不到就跳过（退出码 3）；不写则不取锁")
	// 报告是**纯输出物**：写文件或 stdout，不落任何工具状态，也不改变退出码。
	// 挂持久标志，status（只读）也能用同一套 schema 输出。
	pf.StringVar(&reportFile, "report", "", "把机器可读结果写成 JSON 到该文件；给 - 则写 stdout（此时抑制表格）")

	// 目标集群必填交给 cobra 校验：这样漏写时的报错发生在加载配置/连集群之前，
	// 并且被 isUsageErr 认成用法错误（退出码 2），不会伪装成业务失败。
	// 节点输入（--node / --nodes）由上面的 Args 校验，同样发生在配置加载之前。
	if err := cmd.MarkFlagRequired("to"); err != nil {
		panic(err)
	}

	a.addStatusCmd(cmd, &in, &nodes, &from, &reportFile)
	return cmd
}

// writeReport 输出机器可读报告。
//
// 两条硬约束：
//   - **不改变退出码**。写失败只提示、不把一次成功的搬运翻成失败（假红灯），
//     否则告警会引导操作者去撤销一次本来就成功的搬迁。
//   - **只写这一个出口**。`-` 走 stdout，其余当路径（目录不存在时按 0700 建好）。
//
// 其余情况（--report 没给、没有结果可写）都是静默 no-op。
func (a *App) writeReport(spec string, rep *move.Report) {
	if spec == "" || rep == nil {
		return
	}
	if spec == reportStdout {
		if err := rep.WriteJSONTo(a.Out); err != nil {
			fmt.Fprintf(a.ErrOut, "写报告到 stdout 失败: %v\n", err)
		}
		return
	}
	if dir := filepath.Dir(spec); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintf(a.ErrOut, "创建报告目录 %s 失败: %v\n", dir, err)
			return
		}
	}
	f, err := os.Create(spec)
	if err != nil {
		fmt.Fprintf(a.ErrOut, "写报告 %s 失败: %v\n", spec, err)
		return
	}
	defer f.Close()
	if err := rep.WriteJSONTo(f); err != nil {
		fmt.Fprintf(a.ErrOut, "写报告 %s 失败: %v\n", spec, err)
	}
}

// quietForReport 报告写 stdout 时抑制人读输出（表格、汇总、提示）。
func quietForReport(spec string) bool { return spec == reportStdout }

// addStatusCmd 挂上唯一的作业侧子命令：只读的现状剖面。
//
// 不提供列表类命令：工具不存状态，现状用 status 现算现报。
func (a *App) addStatusCmd(cmd *cobra.Command, in *nodeInput, nodes *[]string, from *string, reportFile *string) {
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "只读报告节点现状（属于谁 / 落脚是否完好）",
		Long: `现算现报：读节点的 CA 指纹、身份文件、代理 upstream 与运行状态，
与集群注册表比对后回答两个问题——这台机器现在属于谁、它落脚是否完好。

单台（--node）打印完整剖面；多台（--nodes <列表文件>）打印一张汇总表——只读，可以放心先跑一遍。

退出码：0 = 未发现问题；1 = 有异常（便于放进脚本/告警）。

--report <文件> 用与 move 相同的 schema 输出结构化结果（给 "-" 则写 stdout，此时抑制表格）。`,
		Args: func(c *cobra.Command, args []string) error {
			if err := noArgs(c, args); err != nil {
				return err
			}
			list, err := in.resolve(c)
			if err != nil {
				return err
			}
			*nodes = list
			return nil
		},
		RunE: func(c *cobra.Command, _ []string) error {
			reg, err := a.Registry()
			if err != nil {
				return err
			}
			client, err := a.SSH()
			if err != nil {
				return err
			}
			if len(*nodes) == 1 {
				started := time.Now()
				st, err := move.RunStatus(c.Context(), move.StatusOptions{Node: (*nodes)[0], From: *from},
					a.Cfg, reg, client, a.Log)
				// 只读路径也用同一份报告 schema：status 报告用 nodes，不带执行语义字段。
				rep := move.NewReport(move.ReportKindStatus, version.Version, "", false, started)
				if err != nil {
					rep.AddNodeError((*nodes)[0], err)
				} else {
					rep.AddNodes([]move.NodeStatus{*st})
				}
				if err == nil && !st.OK() {
					rep.SetExitCode(1)
				}
				a.writeReport(*reportFile, rep)
				if err != nil {
					return err
				}
				if !quietForReport(*reportFile) {
					a.printNodeStatus(st)
				}
				if !st.OK() {
					return fmt.Errorf("节点 %s 有 %d 项异常", st.NodeName, len(st.Health))
				}
				return nil
			}
			rows, err := a.collectStatus(c, *nodes, *from, reg, client)
			if !quietForReport(*reportFile) {
				a.printStatusTable(rows)
			}
			rep := move.NewReport(move.ReportKindStatus, version.Version, "", false, time.Now())
			for _, r := range rows {
				if r.err != nil || r.st == nil {
					rep.AddNodeError(r.node, r.err)
					continue
				}
				rep.AddNodes([]move.NodeStatus{*r.st})
			}
			if bad := countBadStatus(rows); bad > 0 {
				rep.SetExitCode(1)
			}
			a.writeReport(*reportFile, rep)
			if err != nil {
				return err
			}
			if bad := countBadStatus(rows); bad > 0 {
				return fmt.Errorf("%d 台有异常（明细见上表；单台完整剖面用 nodeferry move status --node <IP>）", bad)
			}
			return nil
		},
	})
}

// statusRow 是批量 status 的一行。
type statusRow struct {
	node string
	st   *move.NodeStatus
	err  error
}

// collectStatus 逐台只读收集现状。
//
// 一台查不动（SSH 不通）不影响其余：批量看现状本来就是为了先发现"哪几台有问题"。
// 收集与呈现分开：报告（机器可读）与表格（人读）都从这一份 rows 派生，口径不会分叉。
func (a *App) collectStatus(cmd *cobra.Command, nodes []string, from string,
	reg *registry.Registry, client *sshx.Client) ([]statusRow, error) {

	rows := make([]statusRow, 0, len(nodes))
	for _, n := range nodes {
		if err := cmd.Context().Err(); err != nil {
			return nil, err
		}
		st, err := move.RunStatus(cmd.Context(), move.StatusOptions{Node: n, From: from}, a.Cfg, reg, client, a.Log)
		rows = append(rows, statusRow{node: n, st: st, err: err})
	}
	return rows, nil
}

// badStatus 判定一行是否属于"有异常"：采集失败与落地健康问题都算。
func badStatus(r statusRow) bool {
	if r.err != nil || r.st == nil {
		return true
	}
	return !r.st.OK()
}

// countBadStatus 统计有异常的台数（供退出码与汇总共用同一个口径）。
func countBadStatus(rows []statusRow) int {
	bad := 0
	for _, r := range rows {
		if badStatus(r) {
			bad++
		}
	}
	return bad
}

// printStatusTable 打印人读汇总表。
func (a *App) printStatusTable(rows []statusRow) {
	table := make([][]string, 0, len(rows))
	for _, r := range rows {
		switch {
		case r.err != nil:
			table = append(table, []string{r.node, "-", "查询失败", truncate(r.err.Error(), 90)})
		case r.st == nil:
			table = append(table, []string{r.node, "-", "查询失败", "-"})
		default:
			table = append(table, []string{r.node, ownership(r.st), statusWord(r.st), firstProblem(r.st)})
		}
	}
	bad := countBadStatus(rows)
	fmt.Fprintln(a.Out)
	writeTable(a.Out, []string{"节点", "归属", "状态", "说明"}, table)
	fmt.Fprintf(a.Out, "\n共 %d 台：正常 %d，异常 %d\n", len(rows), len(rows)-bad, bad)
}

// ownership 把"属于谁 + 身份完不完整"合成一列。
func ownership(st *move.NodeStatus) string {
	owner := st.Cluster
	if owner == "" {
		owner = "-"
	}
	if st.ClusterKind != "" && st.ClusterKind != "member" {
		return owner + "/" + st.ClusterKind
	}
	return owner
}

func statusWord(st *move.NodeStatus) string {
	if !st.OK() {
		return fmt.Sprintf("异常(%d)", len(st.Health))
	}
	return "正常"
}

func firstProblem(st *move.NodeStatus) string {
	if len(st.Health) == 0 {
		return ""
	}
	return truncate(st.Health[0], 90)
}

// printBatchTable 打印批量迁移的结果表。
//
// 表要回答的问题只有一个：**哪几台没成、为什么**。因此失败行的说明必须自带原因，
// 末尾再给出可以直接照抄的重跑命令——查日志是下一步，不该是理解结果的前提。
func (a *App) printBatchTable(items []move.BatchItem, to string, conc int, elapsed time.Duration) {
	rows := make([][]string, 0, len(items))
	ok, failed, skipped := 0, 0, 0
	for _, it := range items {
		path, result, note := "-", "", ""
		switch {
		case it.Skipped:
			skipped++
			result, note = "未执行", skipNote(it)
		case it.Err != nil:
			failed++
			result = "失败"
			if it.Result != nil && it.Result.Planned {
				result = "预检失败"
			}
			note = failureReason(it)
		case it.Result != nil && it.Result.Planned:
			ok++
			result = "预检通过"
			if it.Result.Path == move.PathVerifyOnly {
				note = "已是目标集群成员，只做验收（只读）"
			}
		default:
			ok++
			result = "成功"
			if it.Result != nil && it.Result.Path == move.PathVerifyOnly {
				note = "已是目标集群成员，只做了验收"
			}
		}
		if it.Result != nil {
			path = string(it.Result.Path)
		}
		elapsed := "-"
		if !it.Skipped {
			elapsed = it.Elapsed.Round(100 * time.Millisecond).String()
		}
		rows = append(rows, []string{it.Node, path, result, elapsed, truncate(skipPrefix(it)+note, 90)})
	}
	fmt.Fprintln(a.Out)
	writeTable(a.Out, []string{"节点", "路径", "结果", "耗时", "说明"}, rows)
	fmt.Fprintf(a.Out, "\n共 %d 台：成功 %d，失败 %d", len(items), ok, failed)
	if skipped > 0 {
		fmt.Fprintf(a.Out, "，未执行 %d", skipped)
		for _, r := range []struct {
			reason move.SkipReason
			label  string
		}{
			{move.SkipBatchLocked, "批次锁被占"},
			{move.SkipBusy, "节点被占"},
			{move.SkipInterrupted, "已中断"},
		} {
			if n := countSkipped(items, r.reason); n > 0 {
				fmt.Fprintf(a.Out, "（%s %d）", r.label, n)
			}
		}
	}
	fmt.Fprintln(a.Out)
	fmt.Fprintf(a.Out, "并发 %d，实际总耗时 %s\n", conc, elapsed.Round(time.Second))
	fmt.Fprintln(a.Out)
	// 重跑命令按台给出：批量失败后最需要的是"只处理没成的那几台"，而不是重跑整批。
	for _, it := range items {
		if it.Failed() {
			fmt.Fprintf(a.Out, "重跑 %s：nodeferry move --node %s --to %s\n", it.Node, it.Node, to)
		}
	}
}

// failureReason 把一次失败压缩成表里的一行：优先"哪一步 + 为什么"。
func failureReason(it move.BatchItem) string {
	if it.Result != nil && it.Result.FailedAt != "" {
		return it.Result.FailedAt + ": " + it.Err.Error()
	}
	return it.Err.Error()
}

// skipNote 说明一台为什么没执行；区分原因，不合并成一句"已中断"。
func skipNote(it move.BatchItem) string {
	switch it.SkipReason {
	case move.SkipBatchLocked:
		return "批次锁被占：另有批量作业在跑，本次一台都没执行"
	case move.SkipBusy:
		return "节点锁被占：这台已有另一次搬运在跑，本次没碰它"
	case move.SkipInterrupted:
		return "整批已中断，这台没有被动过"
	}
	return "没有被动过"
}

// skipPrefix 在表格的说明列前加一个短标记，让"没执行"一眼可辨。
func skipPrefix(it move.BatchItem) string {
	if !it.Skipped {
		return ""
	}
	return "[" + string(it.SkipReason) + "] "
}

// countSkippedAll 统计本次一共多少台没被执行（三种原因合计）。
func countSkippedAll(items []move.BatchItem) int {
	n := 0
	for _, it := range items {
		if it.Skipped {
			n++
		}
	}
	return n
}

// skipSummary 把跳过原因压成一行，供退出码 3 的提示使用。
func skipSummary(items []move.BatchItem) string {
	parts := make([]string, 0, 3)
	for _, r := range []struct {
		reason move.SkipReason
		label  string
	}{
		{move.SkipBatchLocked, "批次锁被占"},
		{move.SkipBusy, "节点被占"},
		{move.SkipInterrupted, "被中断"},
	} {
		if n := countSkipped(items, r.reason); n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d 台", r.label, n))
		}
	}
	return strings.Join(parts, "，")
}

// countSkipped 统计因指定原因被跳过的台数。
func countSkipped(items []move.BatchItem, reason move.SkipReason) int {
	n := 0
	for _, it := range items {
		if it.Skipped && it.SkipReason == reason {
			n++
		}
	}
	return n
}

func countFailed(items []move.BatchItem) int {
	n := 0
	for _, it := range items {
		if it.Failed() {
			n++
		}
	}
	return n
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
	done := res.MigrationDone()
	var hints []string
	if done {
		// 破坏性步骤都走完了，失败的只是验收（验收纯只读）。这时“搬迁失败”这个主语是错的，
		// 更不能把“掉头”当成等价选项摆出来：那会为一次本来正确的搬迁再开一次不可逆窗口。
		hints = append(hints, "搬迁动作已执行完毕（cutover + join 均完成），失败的只是验收；验收只读，没有改动节点。")
	}
	hints = append(hints, fmt.Sprintf("重跑: nodeferry move --node %s --to %s    # 幂等：按节点现状接着走", node, res.To))
	if res.From != "" {
		hint := fmt.Sprintf("掉头: nodeferry move --node %s --to %s    # 撤销 = 反向再搬一次", node, res.From)
		if done {
			hint += "（仅在确认这次搬迁本身有问题时才需要）"
		}
		hints = append(hints, hint)
	}
	return append(hints, fmt.Sprintf("现状: nodeferry move status --node %s", node))
}

// batchLock 决定这条路径实际取不取批次锁，以及要不要给人一句提示。
//
// 批次锁只在**批量路径**（`--nodes <文件>`，文件里只有一台也算批量）里取：单台 `--node` 是交互式
// 手动搬运，不该被一把自动作业的锁挡住。这里把"给了 `--lock` 却不取"显式转成一句提示——旗标被
// 静默忽略、报告里又写着取了一把没取的锁，比拒绝更糟：人会以为手动这一刻不会被定时作业插进来。
func batchLock(batch bool, lockFile string) (lock, notice string) {
	if batch {
		return lockFile, ""
	}
	if lockFile == "" {
		return "", ""
	}
	return "", "本路径不取批次锁：--lock 只在 --nodes 批量路径生效（单台 --node 是交互式搬运），本次未取锁"
}

// batchConcurrencyNotice 决定单台路径要不要为 --concurrency 提示一句。
//
// 与 batchLock 同款：并发度只在**批量路径**生效，单台 --node 是交互式搬运、本来就只有一台。
// 给了却不说，人会以为那一台是按并发搬的（“我设了 4，怎么还是串行”）；但也确实不该让一个
// 对本次无意义的旗标把命令拒掉。
func batchConcurrencyNotice(batch, changed bool) string {
	if batch || !changed {
		return ""
	}
	return "本路径不用并发度：--concurrency 只在 --nodes 批量路径生效（单台 --node 就是 1 台），本次按 1 台执行"
}

// resolveTimeouts 决定三个超时的最终取值：**只有命令行显式给过才覆盖配置**。
//
// changed 通常就是 cmd.Flags().Changed。没给过的项返回零值（StepTimeout 返回 nil），
// 由 move.Run / runStepLimited 回落到配置。判据必须是"有没有给过"而不是"值是不是零"：
//   - --ready-timeout 的旗标默认值是 5m，非零；拿"值非零"当判据就等于永远覆盖配置，
//     配置里的 move.readyTimeout 会变成死配置。
//   - --step-timeout 的 0 本身就有意义（不限），拿 0 当"没给"就没法表达"明确不限"。
func resolveTimeouts(changed func(string) bool, readyTimeout, tokenTTL, stepTimeout time.Duration) (time.Duration, time.Duration, *time.Duration) {
	var ready, ttl time.Duration
	if changed("ready-timeout") {
		ready = readyTimeout
	}
	if changed("token-ttl") {
		ttl = tokenTTL
	}
	var step *time.Duration
	if changed("step-timeout") {
		v := stepTimeout // 取地址前先落变量，避免把循环/共享变量交出去
		step = &v
	}
	return ready, ttl, step
}

// shouldUseBatchPath 决定走批量路径还是单台路径。
//
// 判据是**输入形式**（`--nodes` 还是 `--node`），不是节点个数。原先按 len(nodes)==1 判断，
// 于是 `--nodes one.txt`（列表里恰好一台）被派到单台路径，而**批次锁只在批量路径里取**——
// `--lock` 就被静默忽略了：两个并发的定时作业用单台列表时会同时开跑，与该旗标
// "取不到就跳过"的承诺不符。列表里只有一台也是批量作业。
//
// 单台路径的语义（交互式、不取批次锁）留给 `--node`，那才是它的本意。
func shouldUseBatchPath(nodeCount int, fromList bool) bool {
	if fromList {
		return true
	}
	return nodeCount > 1
}
