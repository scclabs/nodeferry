package cli

// `nodes --discover`：从**集群 API 的 Node 列表**取候选（设计稿 §5.2）。
//
// 为什么不能只问 hub：没装 agent 的机器在 hub 的在线视图里根本不存在，而"哪些机器还没装"正是
// 装机前唯一要知道的事。所以这里的候选来自归属集群的 apiserver，再与在线视图按 IP / node 名对齐：
// **对齐不上的就是候选**。
//
// 它只读：不改名单、不装东西、不碰节点。候选进不进预登记名单由 `agent install` 决定——
// 这条命令只负责"把清单列出来"，把两件事分开，才不会出现"跑了一次查询就改了准入名单"。
//
// 为什么 `--plain` 只打**还没接入**的那些：它的用途就是直接喂
// `agent install --from-file`（见契约 §2 那一行）；把已经接入的机器也打进去，会让每次装机都得
// 先人工从清单里挑一遍——而这份清单的全部价值就是"不用挑"。

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 一台候选机器在 `--discover` 里的四种结局。
//
// 这些是**内部状态值**：判断只比较它们，与显示无关。人读的词由 discoverStateText 给出，
// 所以改显示文字不会让"要不要进清单"的判断静默失效。
const (
	discoverEnrolled     = "enrolled"
	discoverCandidate    = "candidate"
	discoverConflict     = "conflict"
	discoverControlPlane = "control-plane"
)

// discoverStateText 把内部状态渲染成人读的词（只用于表格与汇总，不参与任何判断）。
func discoverStateText(s string) string {
	switch s {
	case discoverEnrolled:
		return "enrolled"
	case discoverCandidate:
		return "candidate"
	case discoverConflict:
		return "conflict"
	case discoverControlPlane:
		return "control-plane"
	default:
		return s
	}
}

type discoverRow struct {
	// Name 是集群 API 里的 node 名（就是 `kubectl get node` 那一列）。
	Name string
	// Address 是 InternalIP（SSH 目标）；API 里没有 InternalIP 时为空。
	Address string
	State   string
	Note    string
	// Match 是命中的在线节点（未接入时为零值）。
	Match nodeRow
}

// runNodesDiscover 执行 `nodes --discover`。
func (a *App) runNodesDiscover(ctx context.Context, args []string, inCluster string, movable, why, plain bool) error {
	if inCluster == "" {
		return usagef("--discover requires --in <cluster>: candidates come from that cluster's API Node list; without a cluster there is nothing to discover")
	}
	if movable || why {
		return usagef("--discover is asset discovery (lists the machines in this cluster and which are not yet joined), " +
			"do not combine with --movable / --why: those ask about the hub online view")
	}
	if len(args) > 0 {
		return usagef("--discover takes no positional arguments: it lists every Node in the cluster (to inspect one machine, use nodes <name> without --discover)")
	}
	loaded, err := rolecfg.LoadHub(rolecfg.Options{})
	if err != nil {
		return err
	}
	// 集群名的合法性在**本机配置**上校验（一次读配置、零网络）：打错名字却"发现 0 台"是最难查的错。
	names, ok := clusterNames()
	if ok {
		if _, known := namesMap(names)[inCluster]; !known {
			return exitcode.Wrap(exitcode.Usage, fmt.Errorf("unknown cluster %q (available: %s)", inCluster, strings.Join(names, ", ")))
		}
	}
	cli, err := hub.ClusterClient(loaded.Config, inCluster)
	if err != nil {
		return err
	}
	nodes, err := cli.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("failed to list nodes of cluster %s (--discover only reads the cluster API, no SSH): %w", inCluster, err)
	}
	online, err := a.onlineRows(ctx)
	if err != nil {
		return err
	}
	rows := discoverRows(nodes, online, inCluster)
	if plain {
		return printDiscoverPlain(a.ErrOut, a.Out, rows, inCluster)
	}
	a.printDiscover(a.Out, rows, inCluster)
	return nil
}

// onlineRows 取 hub 的在线视图（`--discover` 需要它来判定"接没接入"）。
func (a *App) onlineRows(ctx context.Context) ([]nodeRow, error) {
	loaded, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		return nil, err
	}
	conn, err := hub.DialSubmit(ctx, loaded.Config.Socket)
	if err != nil {
		return nil, exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"%w\nno candidates were found. --discover candidates come from the cluster API, but only the hub knows which are already joined "+
				"(an unmatched machine is a candidate; a wrong guess would make someone reinstall a machine that is already running); there is only one submit-surface socket, and this host reads %s",
			err, loaded.Path))
	}
	defer func() { _ = conn.Close() }()
	resp, err := wire.NewHubSubmitClient(conn).Status(ctx, &wire.StatusRequest{})
	if err != nil {
		return nil, submitError(err)
	}
	return nodeRows(resp.GetNodes()), nil
}

// discoverRows 把集群 Node 与在线视图对齐。
//
// 先按 IP、再按名字：IP 更可靠（重命名机器不该被当成新机器），而名字是 API 侧的稳定标识——
// 两个都试一遍，才能做到"匹配不上 = 真的没装"这唯一一种解释。
func discoverRows(nodes []corev1.Node, online []nodeRow, inCluster string) []discoverRow {
	byIP := map[string]nodeRow{}
	byName := map[string]nodeRow{}
	for _, r := range online {
		// 在线视图的 Address 是 hub 看到的**对端地址**，带着 agent 拨号时的临时端口
		// （192.168.3.50:57300），而 API 侧给的是裸 InternalIP——不取主机部分就永远对不上 IP，
		// 于是"已接入"只能靠名字兜底（真机 2026-11-15 踩过：5 台已装好的机器被当成候选，
		// 汇总还写着"已接入的不打进 stdout"）。名字会变（重装可能改登记名），IP 不会。
		if host := hostOnlyAddr(r.Address); host != "" {
			byIP[host] = r
		}
		if r.Name != "" {
			byName[r.Name] = r
		}
	}
	rows := make([]discoverRow, 0, len(nodes))
	for _, n := range nodes {
		ip := cluster.NodeInternalIP(n)
		if cluster.IsControlPlaneNode(n) {
			rows = append(rows, discoverRow{
				Name:    n.Name,
				Address: ip,
				State:   discoverControlPlane,
				Note:    "control-plane node: excluded from install and migration candidates",
			})
			continue
		}
		row := discoverRow{Name: n.Name, Address: ip, State: discoverCandidate}
		m, hit := byIP[ip]
		if ip == "" {
			hit = false
		}
		if !hit {
			m, hit = byName[n.Name]
		}
		switch {
		case !hit:
			row.Note = "not in the online view: a candidate to install"
		default:
			row.Match = m
			if m.ClusterKey != "" && m.ClusterKey != inCluster {
				row.State = discoverConflict
				row.Note = fmt.Sprintf("agent online, but it reports cluster %s", m.Cluster)
				break
			}
			row.State = discoverEnrolled
			if m.MachineID != "" {
				row.Note = "machine-id " + shortID(m.MachineID)
			} else {
				row.Note = "online but no identity reported: the agent may need an upgrade"
			}
		}
		rows = append(rows, row)
	}
	// 排序用自然序（cn-2 在 cn-10 前面）：这是给人看的清单，顺序错了会被当成数据错了。
	sort.SliceStable(rows, func(i, j int) bool { return naturalLess(rows[i].Name, rows[j].Name) < 0 })
	return rows
}

// printDiscoverPlain 只打候选（每行一台），注释与汇总走 stderr——
// 与 `nodes --plain` 同一条纪律：stdout 是可以直接重定向的清单文件。
func printDiscoverPlain(errOut, out io.Writer, rows []discoverRow, inCluster string) error {
	printed := 0
	controlPlane := 0
	for _, r := range rows {
		if r.State == discoverControlPlane {
			controlPlane++
			continue
		}
		if r.State != discoverCandidate {
			continue
		}
		target := r.Address
		if target == "" {
			target = r.Name
		}
		fmt.Fprintln(out, target)
		printed++
	}
	if controlPlane > 0 {
		fmt.Fprintf(errOut, "cluster %s: %d in API, %d candidate(s), %d control-plane excluded; enrolled and control-plane nodes are not printed to stdout "+
			"(this list feeds straight into agent install --from-file)\n", inCluster, len(rows), printed, controlPlane)
	} else {
		fmt.Fprintf(errOut, "cluster %s: %d in API, %d candidate(s); enrolled ones are not printed to stdout "+
			"(this list feeds straight into agent install --from-file)\n", inCluster, len(rows), printed)
	}
	return nil
}

// printDiscover 打印人读表。
func (a *App) printDiscover(out io.Writer, rows []discoverRow, inCluster string) {
	enrolled, candidates, conflicts, controlPlane := 0, 0, 0, 0
	for _, r := range rows {
		switch r.State {
		case discoverEnrolled:
			enrolled++
		case discoverConflict:
			conflicts++
		case discoverControlPlane:
			controlPlane++
		default:
			candidates++
		}
	}
	fmt.Fprintf(out, "Nodes of cluster %s (from the cluster API)\n", inCluster)
	fmt.Fprintf(out, "%-32s %-16s %-14s %s\n", "node", "address", "state", "reason")
	for _, r := range rows {
		addr := r.Address
		if addr == "" {
			addr = "—"
		}
		fmt.Fprintf(out, "%-32s %-16s %-14s %s\n", r.Name, addr, discoverStateText(r.State), r.Note)
	}
	fmt.Fprintf(out, "summary: enrolled %d, candidate %d, conflict %d, control-plane %d (total %d)\n",
		enrolled, candidates, conflicts, controlPlane, len(rows))
	if candidates > 0 {
		fmt.Fprintf(out, "candidate list: nodeferry nodes --discover --in %s --plain > nodes.txt\n"+
			"            nodeferry agent install --from-file nodes.txt\n", inCluster)
	}
	if conflicts > 0 {
		fmt.Fprintln(out, "note: do NOT install machines that belong to another cluster — first find out why they appear in this cluster's API "+
			"(usually an unfinished migration or a former member)")
	}
}
