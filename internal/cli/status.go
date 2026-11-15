package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// newStatusCmd 查看 hub 与批次状态。
//
// 它回答三件事，且刻意分成几栏：
//
//  1. **节点**：hub 内存里的连接与心跳，加上"这台现在算谁的"（归属由节点自报的身份摘要推出）；
//  2. **批次进度**：hub 内存里的批次运行态（受理了什么、每台到了哪个动作）；
//  3. **hub 本身**：提交面在哪、hub 版本与已运行多久（"批次没了"的第一解释）。
//
// 两者都不是"节点健康"：心跳只表达通道活着，节点健不健康由 `facts` 与集群 API 判定
// （contract-identity-protocol.md §3.2）。输出里必须让这句话字面成立——把"在线"
// 说成"正常"，会让运维在该去看节点的时候去看 hub。
//
// 退出码（CLI 契约 §1）：0 hub 在监听；4 连不上 hub（什么都没提交）；1 配置不可用。
func (a *App) newStatusCmd() *cobra.Command {
	var (
		batchID    string
		reportFile string
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "查看 hub 在线视图与批次进度",
		Long: `查看 hub 的在线视图（连接与心跳 + 每台现在属于哪套集群）与批次运行态。

“在线”不等于“健康”：心跳只证明通道活着；归属来自节点自报的身份摘要（连接时上报一次，身份被动作改写后会重新声明），
是一份快照，因此表里连着“归属采集”时刻一起显示。要可迁移清单（含逐台理由）用 nodeferry nodes：本命令不逐台判，免得某套集群的 API 半死不活时把这张表也拖住。
批次运行态不落盘：hub 重启后视图靠 agent 重连恢复，批次要重新提交。

退出码：0 正常；1 执行机配置不可用；2 用法错；4 连不上 hub（本命令不提交批次，不会退 3）`,
		Args: noArgs,
		// 与 version 同理：这条命令恰恰用在"环境可能有问题"的时候，不该先被配置拦住；
		// 它只要"往哪儿连"这一个值，由 runStatus 自己读（不要求 hub 那半份配置齐备）。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runStatus(cmd.Context(), batchID, reportFile)
		},
	}
	cmd.Flags().StringVar(&batchID, "batch", "", "只看某个批次（默认全部）")
	cmd.Flags().StringVar(&reportFile, "report", "", "机器可读快照写成 JSON 到该文件；给 - 则写 stdout（此时抑制人读表格）")
	return cmd
}

func (a *App) runStatus(ctx context.Context, batchID, reportFile string) error {
	loaded, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		return err
	}
	sock := loaded.Config.Socket
	conn, err := hub.DialSubmit(ctx, sock)
	if err != nil {
		// 与 move / hub dispatch 同一句话：连不上提交面是同一件事，四个命令不该各说各的。
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"%w\n本次没有提交任何任务。先确认 hub 在跑（`nodeferry hub serve`）；提交面 socket 只有一份"+
				"（hub 监听、本机连接，同一个值），本机读的是 %s", err, loaded.Path))
	}
	defer func() { _ = conn.Close() }()

	resp, err := wire.NewHubSubmitClient(conn).Status(ctx, &wire.StatusRequest{BatchId: batchID})
	if err != nil {
		return submitError(err)
	}
	// 报告先落盘、再打人读视图：`--report -` 时人读输出被抑制（JSON 与表格混在一起
	// 连 jq 都读不了），此时"先写报告"就是唯一的输出顺序。写报告失败**不改退出码**：
	// 一次成功的查询不该因为盘写不进去而被报成失败（假红灯会引导人去做错事）。
	a.emitReport(reportFile, newReport(ReportKindStatus, version.Version, resp))
	if quietForReport(reportFile) {
		return nil
	}
	fmt.Fprintf(a.Out, "hub 提交面可达：%s（hub %s%s）\n", sock, resp.GetHubVersion(), hubUptimeText(resp))
	a.printNodes(resp.GetNodes())
	a.printBatches(resp.GetBatches())
	return nil
}

// printNodes 打印在线视图。
//
// 列的取值与 `nodes` **同源**（nodeRows）：同一台机器在两个命令里必须逐字相同，
// 否则运维看到不一致的第一反应是"数据坏了"，接着就不信这张表了。这里只选更少的列，
// 细节（machine-id、地址、版本、依据）在 `nodeferry nodes --why`。
func (a *App) printNodes(nodes []*wire.NodeStatus) {
	rows := nodeRows(nodes)
	fmt.Fprintln(a.Out)
	if len(rows) == 0 {
		fmt.Fprintln(a.Out, "节点：（还没有任何 agent 连上来）")
		return
	}
	fmt.Fprintln(a.Out, nodeSummary(rows, false, "节点"))
	fmt.Fprintln(a.Out, "（在线 = 心跳新鲜，不代表节点健康；归属与候选清单见 `nodeferry nodes`）")
	table := make([][]string, 0, len(rows))
	for _, r := range rows {
		table = append(table, []string{r.Name, r.Cluster, r.IdentityAt, r.Online, r.Heartbeat})
	}
	writeTable(a.Out, []string{"名字", "集群", "归属采集", "在线", "最后心跳"}, table)
}

// hubUptimeText 说清 hub 跑了多久（空 = 老 hub 没这一项）。
//
// 它是"为什么批次没了"的直接答案：批次运行态只活在内存里，hub 重启即丢。
func hubUptimeText(resp *wire.StatusResponse) string {
	if resp.GetHubStartedUnix() == 0 {
		return ""
	}
	return "，已运行 " + shortDuration(time.Since(time.Unix(resp.GetHubStartedUnix(), 0)))
}

// onlineText 把在线与否渲染成人读的字。
func onlineText(n *wire.NodeStatus) string {
	if n.GetOnline() {
		return "是"
	}
	return "否（判离线）"
}

func heartbeatText(n *wire.NodeStatus) string {
	if n.GetLastHeartbeatUnix() == 0 {
		return "—"
	}
	t := time.Unix(n.GetLastHeartbeatUnix(), 0).Local()
	return t.Format("15:04:05") + "（" + shortDuration(time.Since(t)) + " 前）"
}

// printBatches 打印批次进度。
func (a *App) printBatches(batches []*wire.BatchStatus) {
	fmt.Fprintln(a.Out)
	if len(batches) == 0 {
		fmt.Fprintln(a.Out, "批次：没有在跑的批次（hub 内存里没有；批次运行态不落盘，hub 重启即丢）")
		a.printStatusHints()
		return
	}
	for _, b := range batches {
		fmt.Fprintf(a.Out, "批次 %s  %s → %s  状态 %s  开始 %s\n",
			b.GetBatchId(), b.GetFromCluster(), b.GetToCluster(), batchStateText(b.GetState()),
			time.Unix(b.GetStartedUnix(), 0).Local().Format("15:04:05"))
		rows := make([][]string, 0, len(b.GetNodes()))
		for _, n := range b.GetNodes() {
			rows = append(rows, []string{
				dashIfEmpty(n.GetNode()),
				n.GetMachineId(),
				nodeStateText(n.GetState()),
				actionsText(n.GetActions()),
				dashIfEmpty(n.GetReason()),
			})
		}
		writeTable(a.Out, []string{"清单条目", "machine-id", "状态", "动作", "原因"}, rows)
		fmt.Fprintln(a.Out)
	}
}

// actionsText 把动作进度压成"facts=成功 prep=执行中"一行。
//
// 为什么用等号连成一行而不是一张表：一台机器的动作是**有序**的，顺序本身是信息
// （走到 prep → cutover → join → verify 的哪一步），一行读下来最快。
func actionsText(states []*wire.ActionState) string {
	if len(states) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(states))
	for _, s := range states {
		parts = append(parts, strings.ToLower(s.GetAction().String())+"="+stateText(s.GetState()))
	}
	return strings.Join(parts, " ")
}

// printStatusHints 给出可照抄的下一步。
//
// 只给命令、不给解释：`status` 是用来一眼看清现状的，把"下一步怎么做"写成两行可粘贴的命令，
// 比写一段说明有用。
func (a *App) printStatusHints() {
	fmt.Fprintln(a.Out, "      看某台细节：nodeferry nodes <名字> --why")
	fmt.Fprintln(a.Out, "      看候选清单：nodeferry nodes --in <集群> --movable --plain")
}

func stateText(s string) string {
	switch s {
	case "pending":
		return "待执行"
	case "running":
		return "执行中"
	case "succeeded":
		return "成功"
	case "failed":
		return "失败"
	case "unknown":
		return "未知"
	default:
		return s
	}
}

func nodeStateText(s string) string {
	switch s {
	case "pending":
		return "待执行"
	case "running":
		return "执行中"
	case "done":
		return "完成"
	case "skipped":
		return "跳过"
	default:
		return stateText(s)
	}
}

func batchStateText(s string) string {
	switch s {
	case "running":
		return "运行中"
	case "succeeded":
		return "全部成功"
	case "failed":
		return "有失败"
	case "skipped":
		return "已跳过"
	default:
		return s
	}
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// shortDuration 把"多久以前"压成量级（心跳窗口是秒级，毫秒没有意义）。
func shortDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}
