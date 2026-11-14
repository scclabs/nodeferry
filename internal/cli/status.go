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
// 它回答两件事，且刻意分成两栏：
//
//  1. **在线视图**：hub 内存里的连接与心跳（哪些机器连着、多久没心跳）；
//  2. **批次进度**：hub 内存里的批次运行态（受理了什么、每台到了哪个动作）。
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
		Long: `查看 hub 的在线视图（连接与心跳）与批次运行态（受理与每台的动作进度）。

退出码：
  0  hub 在监听，视图与进度如上
  4  连不上 hub（hub 没启动或没监听）——什么都**没有**提交，重跑即可
  1  move 配置本身不可用（socket 路径非法等）

"在线"不等于"健康"：心跳只证明通道活着，节点健不健康要看 facts 与集群 API 的结论。
批次运行态**不落盘**（节点是唯一事实源）：hub 重启后视图靠 agent 重连与补报恢复，
批次则要重新提交。`,
		Args: noArgs,
		// 与 version 同理：这条命令恰恰用在"环境可能有问题"的时候，不该先被配置拦住。
		// 它只要"往哪儿连"这一个值，由 runStatus 自己读（只读 socket，不要求 hub 那半份配置齐备）。
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runStatus(cmd.Context(), batchID, reportFile)
		},
	}
	cmd.Flags().StringVar(&batchID, "batch", "", "只看某个批次（默认全部）")
	cmd.Flags().StringVar(&reportFile, "report", "", "把机器可读快照写成 JSON 到该文件；给 - 则写 stdout（此时抑制人读表格）")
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
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"连不上 hub 的提交面 %s: %w\n"+
				"hub 没在跑（或没监听这个 socket）——本次没有提交任何任务。\n"+
				"排查顺序：hub 进程是否在跑（`nodeferry hub serve`）；提交面路径写在本机执行机配置里（来自 %s）",
			sock, err, loaded.Path))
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
	fmt.Fprintf(a.Out, "hub 提交面可达: %s（hub 版本 %s）\n", sock, resp.GetHubVersion())
	a.printNodes(resp.GetNodes())
	a.printBatches(resp.GetBatches())
	return nil
}

// printNodes 打印在线视图。
func (a *App) printNodes(nodes []*wire.NodeStatus) {
	fmt.Fprintln(a.Out)
	if len(nodes) == 0 {
		fmt.Fprintln(a.Out, "在线视图：（还没有任何 agent 连上来）")
		return
	}
	fmt.Fprintf(a.Out, "在线视图（%d 台；在线 = 心跳新鲜，不代表节点健康）:\n", len(nodes))
	rows := make([][]string, 0, len(nodes))
	for _, n := range nodes {
		rows = append(rows, []string{
			dashIfEmpty(n.GetName()),
			n.GetMachineId(),
			dashIfEmpty(n.GetAddress()),
			dashIfEmpty(n.GetAgentVersion()),
			onlineText(n),
			heartbeatText(n),
		})
	}
	writeTable(a.Out, []string{"名字", "machine-id", "地址", "agent 版本", "在线", "最后心跳"}, rows)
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
		fmt.Fprintln(a.Out, "批次：内存里没有批次（hub 重启后批次运行态不保留；节点侧的事实要问节点）")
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
