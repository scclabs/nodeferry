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
		Short: "show the hub online view and batch progress",
		Long: `查看 hub 的在线视图（每个集群的节点摘要，离线的才列名字）与批次运行态。

“在线”不等于“健康”：心跳只证明通道活着；归属来自节点自报的身份摘要（连接时上报一次，身份被动作改写后会重新声明），
归属是一份快照：默认不展示采集时刻（归属可以合法地陈旧很久），需要核对时用 nodeferry nodes --why。要逐台清单与可迁移判定用 nodeferry nodes：本命令不逐台判，免得某套集群的 API 半死不活时把这张表也拖住。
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
	cmd.Flags().StringVar(&batchID, "batch", "", "show only this batch (default all)")
	cmd.Flags().StringVar(&reportFile, "report", "", "write the machine-readable snapshot as JSON to this file; - writes to stdout (suppressing the human table)")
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
			"%w\nno task was submitted. First confirm the hub is running (`nodeferry hub serve`); there is only one submit-surface socket "+
				"(the hub listens and the local side connects; same value), the local one read is %s", err, loaded.Path))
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
	fmt.Fprintf(a.Out, "hub reachable (%s%s)\n", resp.GetHubVersion(), hubUptimeText(resp))
	names, known := clusterNames()
	a.printNodes(resp.GetNodes(), names, known)
	a.printBatches(resp.GetBatches())
	return nil
}

// printNodes 打印在线视图：每个已登记集群一行摘要（0 台也保留），没有归属的合成一行"其它"。
//
// 设计取舍（与 nodeferry nodes 分工）：这里只列**离线**的节点名——全部在线时不逐台列；
// 逐台清单与可迁移判定在 `nodeferry nodes`。计数与 nodes 同源（nodeRows 的 ClusterKey），
// 因此两个命令的数字不会打架。
//
// clusters 是本机注册表里的集群名；known = false 表示注册表读不出来，此时无法补出 0 台的集群，
// 必须明说，而不是静默漏掉它。
func (a *App) printNodes(nodes []*wire.NodeStatus, clusters []string, known bool) {
	rows := nodeRows(nodes)
	fmt.Fprintln(a.Out)
	if len(rows) == 0 && !known {
		fmt.Fprintln(a.Out, "nodes: (no agent has connected yet)")
		return
	}
	byMachine := make(map[string]*wire.NodeStatus, len(nodes))
	for _, n := range nodes {
		byMachine[n.GetMachineId()] = n
	}
	registered := make(map[string]bool, len(clusters))
	for _, c := range clusters {
		registered[c] = true
	}
	grouped := make(map[string][]nodeRow)
	var rest []nodeRow
	for _, r := range rows {
		if r.ClusterKey != "" && registered[r.ClusterKey] {
			grouped[r.ClusterKey] = append(grouped[r.ClusterKey], r)
		} else {
			rest = append(rest, r)
		}
	}
	if known {
		for _, c := range clusters {
			fmt.Fprintln(a.Out, clusterLine(c, grouped[c], byMachine))
		}
	}
	if len(rest) > 0 {
		fmt.Fprintln(a.Out, nodeSummary(rest, false, "other"))
	}
	if !known {
		fmt.Fprintln(a.Out, "(cluster registry unreadable; clusters with 0 nodes not listed)")
	}
}

// clusterLine 渲染一个集群的摘要行。全部在线时只写一句；有离线时列出离线节点名与离线多久。
func clusterLine(name string, rows []nodeRow, byMachine map[string]*wire.NodeStatus) string {
	if len(rows) == 0 {
		return fmt.Sprintf("nodes %s 0", name)
	}
	var offline []string
	for _, r := range rows {
		if n := byMachine[r.MachineID]; n != nil && !n.GetOnline() {
			offline = append(offline, r.Name+" ("+lastSeenText(n)+")")
		}
	}
	if len(offline) == 0 {
		return fmt.Sprintf("nodes %s %d, all online", name, len(rows))
	}
	return fmt.Sprintf("nodes %s %d, %d online, %d offline: %s",
		name, len(rows), len(rows)-len(offline), len(offline), strings.Join(offline, ", "))
}

// lastSeenText 说清"上次心跳是多久以前"；从没心跳过就直说，不写成"心跳 — 前"。
func lastSeenText(n *wire.NodeStatus) string {
	if n.GetLastHeartbeatUnix() == 0 {
		return "never heartbeat"
	}
	return "heartbeat " + shortDuration(time.Since(time.Unix(n.GetLastHeartbeatUnix(), 0))) + " ago"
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
		return "yes"
	}
	return "no (judged offline)"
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
		fmt.Fprintln(a.Out, "batches: no batch running (none in hub memory; batch runtime state is not persisted and is lost on hub restart)")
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
	fmt.Fprintln(a.Out, "      details for one node: nodeferry nodes <name> --why")
	fmt.Fprintln(a.Out, "      candidate list: nodeferry nodes --in <cluster> --movable --plain")
}

func stateText(s string) string {
	switch s {
	case "pending":
		return "pending"
	case "running":
		return "running"
	case "succeeded":
		return "succeeded"
	case "failed":
		return "failed"
	case "unknown":
		return "unknown"
	default:
		return s
	}
}

func nodeStateText(s string) string {
	switch s {
	case "pending":
		return "pending"
	case "running":
		return "running"
	case "done":
		return "done"
	case "skipped":
		return "skipped"
	default:
		return stateText(s)
	}
}

func batchStateText(s string) string {
	switch s {
	case "running":
		return "running"
	case "succeeded":
		return "all succeeded"
	case "failed":
		return "some failed"
	case "skipped":
		return "skipped"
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
