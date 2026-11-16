package cli

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是**节点取值层的唯一实现**：`status` 与 `nodes` 都从这里取值。
//
// 为什么必须只有一份：两个命令回答的是同一张表的两种问法（"cn01 现在在哪"与"mlops 有哪些
// 能迁"）。各写一份渲染，"同一台机器在两个命令里说法不同"就只是时间问题——而运维看到
// 不一致时的第一反应是"数据坏了"，接着就不信这张表了。
//
// 分工：
//   - hub 负责**判定**（归属、能不能搬），并把结论按 wire 字段给出来；
//   - 这里只负责**取值与渲染**：同一份字段 → 同一个词、同一句话。
// 展示层不许另造词（词表见 internal/contract/membership.go）。

// nodeRow 是一台机器在终端上的全部可显示取值。
//
// 它刻意是"已经渲染好的词"而不是 wire 结构：两个命令选不同的列，但**同一列的值必须逐字相同**，
// 所以取值只在这里做一次。
type nodeRow struct {
	Name string
	// Membership 是归属的结构化状态（判断用；显示只看 Cluster）。
	Membership contract.MembershipState
	// Cluster 是归属的展示词：集群名 / 搬家中 A→B / 未接入 / 待人工确认 / 未知。
	Cluster string
	// ClusterKey 是归属的集群名（可比较的键；空 = 没有归属）。给 --in 过滤用。
	ClusterKey string
	// Movable 是 hub 的英文结论：yes / no / unknown；空 = 本次查询没有要求判定。
	// 判断只比较它（见 hub.MovableYes 等）；显示词由 movableText 在渲染时给出。
	Movable string
	// Reason 是可迁移与否的一行短原因（Movable 为 是 时是"为什么能"）。
	Reason string
	// Cooldown 是说明列里的冷却文字（"冷却中，还剩 12m"）；不在冷却时为空。
	// 它与 Movable 同源（hub 同一次 Node 读取），这里只渲染，不另算。
	Cooldown string
	Online   string
	// Heartbeat 是"15:04:05（12s 前）"；从没心跳过为 —。
	Heartbeat string
	// IdentityAt 是"这份归属是什么时候采集的"：15:04:05（12s 前）；没上报过为 —。
	//
	// 它必须在默认表格里，而不是只藏在 --why 里：归属是一份**快照**，采集只发生在
	// "节点主动报"的时刻。快照旧了不代表表错了，但人得能一眼看出"这个结论有多旧"——
	// 真机 2026-11-15 的坑正是归属停在搬之前，而表上连一句提示都没有。
	IdentityAt string
	MachineID  string
	Address    string
	AgentVer   string
	// Why 是 --why 用的依据行（nil = 这台没有依据可展开，例如老 agent 没上报）。
	Why []string
}

// nodeRows 把 hub 的在线视图渲染成取值行——`status` 与 `nodes` 共用的唯一入口。
//
// 排序按**名字的自然序**（数字按数值），machine-id 兜底：hub 那边按 machine-id 排（那是它
// 内部视图的稳定序），但人读的是名字，"cn-2 排在 cn-10 后面"这种顺序会让人以为数据错了。
func nodeRows(nodes []*wire.NodeStatus) []nodeRow {
	rows := make([]nodeRow, 0, len(nodes))
	for _, n := range nodes {
		rows = append(rows, nodeRowOf(n))
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if c := naturalLess(rows[i].Name, rows[j].Name); c != 0 {
			return c < 0
		}
		return rows[i].MachineID < rows[j].MachineID
	})
	return rows
}

// nodeRowOf 渲染一台机器。
func nodeRowOf(n *wire.NodeStatus) nodeRow {
	m := contract.MembershipState(n.GetMembership())
	row := nodeRow{
		Name:       dashIfEmpty(n.GetName()),
		Cluster:    clusterText(n),
		ClusterKey: n.GetCluster(),
		Movable:    n.GetMovable(),
		Reason:     n.GetMovableReason(),
		Online:     onlineText(n),
		Heartbeat:  heartbeatText(n),
		IdentityAt: identityAtText(n),
		MachineID:  n.GetMachineId(),
		Address:    dashIfEmpty(n.GetAddress()),
		AgentVer:   dashIfEmpty(n.GetAgentVersion()),
	}
	row.Why = whyLines(n, m)
	row.Reason, row.Cooldown = reasonText(n, row.Movable)
	row.Membership = m
	return row
}

// reasonText 渲染"说明"列：可搬 / 冷却中还剩 Xm / 其余保持 hub 给的原因。
//
// 只做两件事，不做任何判断：
//   - movable = 是 → "可搬"（不写"冷却已过"之类的长句，多出来的字只增加阅读负担）；
//   - movable = 否 且 hub 给了剩余秒数 → 冷却中。hub 不给（nil）= 不在冷却，或旧 hub 不提供该字段：
//     此时只回退到 hub 的原文，绝不把"没有这个字段"读成"冷却已过"。
//
// 第二个返回值是冷却那一段文字（只给 nodeRow.Cooldown，给 --why 之类的地方用），非冷却时为空。
func reasonText(n *wire.NodeStatus, movable string) (string, string) {
	if movable == hub.MovableYes {
		return "movable", ""
	}
	if n.CooldownRemainingSeconds != nil {
		c := cooldownLeftText(n.GetCooldownRemainingSeconds())
		return "cooling down, " + c + " left (--force-cooling lets it through)", c
	}
	return n.GetMovableReason(), ""
}

// cooldownLeftText 把剩余秒数渲染成"12m / 1h05m"。
//
// 向上取整到分钟，且至少 1m：hub 给的是正数（> 0 才会填），若渲染成 0m 就与"冷却中"自相矛盾。
func cooldownLeftText(secs int64) string {
	mins := (secs + 59) / 60
	if mins < 1 {
		mins = 1
	}
	if mins < 60 {
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%dh%02dm", mins/60, mins%60)
}

// clusterText 把归属渲染成**一个词**。
//
// 这是那五个词的唯一渲染处：`status` 的表格、`nodes` 的表格、`--plain` 的注释都走它。
func clusterText(n *wire.NodeStatus) string {
	switch contract.MembershipState(n.GetMembership()) {
	case contract.MembershipAssigned:
		return clusterOrUnknown(n.GetCluster())
	case contract.MembershipIncomplete:
		return clusterOrUnknown(n.GetCluster()) + " (incomplete identity)"
	case contract.MembershipMigrating:
		return "migrating " + clusterOrUnknown(n.GetMigratingFrom()) + "→" + clusterOrUnknown(n.GetMigratingTo())
	case contract.MembershipUnassigned:
		return "unassigned"
	case contract.MembershipUnconfirmed:
		return "pending confirmation"
	default:
		// 空 membership = 这台没上报身份摘要（agent 太老，或连接刚建立还没上报）。
		return "unknown"
	}
}

// clusterOrUnknown 把"不知道的那一头"渲染成 ?。
//
// 为什么不用 —：`搬家中 ?→maas` 里那一头是**真的不知道**（旧身份已被 cutover 清掉），
// 而不是"没有值"；问号比破折号更接近事实。
// clusterMigratingKey 是 `nodes`/`status` 汇总里"搬家中"这一类的分组键（与 Membership 同源）。
const clusterMigratingKey = "migrating"

func clusterOrUnknown(name string) string {
	if strings.TrimSpace(name) == "" {
		return "?"
	}
	return name
}

// movableText 把三态值渲染成人读的字；空 = 本次查询没有要求判定。
func movableText(v string) string {
	switch v {
	case hub.MovableYes:
		return "yes"
	case hub.MovableNo:
		return "no"
	case hub.MovableUnknown:
		return "unknown"
	default:
		return "—"
	}
}

// identityAtText 渲染"这份归属是什么时候采的"，与 heartbeatText 同一形态（时刻 + 多久以前）。
//
// 没上报过身份摘要（老 agent、或本次连接还没上报）时为 —：那是"不知道"，不是"零时刻"。
func identityAtText(n *wire.NodeStatus) string {
	if n.GetIdentityAtUnix() == 0 {
		return "—"
	}
	at := time.Unix(n.GetIdentityAtUnix(), 0).Local()
	return at.Format("15:04:05") + " (" + shortDuration(time.Since(at)) + " ago)"
}

// movableRank 给可迁移排序用：是 < 未知 < 否 < 未判定（把"能搬的"顶到最前面）。
func movableRank(v string) int {
	switch v {
	case hub.MovableYes:
		return 0
	case hub.MovableUnknown:
		return 1
	case hub.MovableNo:
		return 2
	default:
		return 3
	}
}

// whyLines 组装 --why 的依据行：一段"身份/指向/动作流"，一段"可迁移的判据"。
//
// 它把"机制层"（CA 指纹、代理 upstream）留在展开项里：默认视图只给结论，
// 需要核对时才有这一层。这两层用的是同一份字段，所以展开项不会和结论打架。
func whyLines(n *wire.NodeStatus, m contract.MembershipState) []string {
	if n.GetIdentityAtUnix() == 0 {
		return []string{"identity: this machine reported no identity summary (agent version too old, or not reported on this connection yet)"}
	}
	at := time.Unix(n.GetIdentityAtUnix(), 0).Local()
	stream := "online, action stream=established"
	if !n.GetOnline() {
		stream = "offline"
	} else if !n.GetHasChannel() {
		stream = "online, but no action stream yet (actions cannot be delivered now)"
	}
	lines := []string{
		fmt.Sprintf("identity=%s｜points-to=%s｜%s｜summary collected at %s",
			identityText(n, m), pointsToText(n), stream, at.Format("15:04:05")),
	}
	switch {
	case n.GetMovable() == "":
		// 本次没要求判定（`status` 就不要求：它不该被某套集群的 API 拖住）。
		lines = append(lines, "movable: not judged this time (for the candidate list use `nodeferry nodes --movable`)")
	case n.GetMovableReason() != "":
		lines = append(lines, "movable="+movableText(n.GetMovable())+": "+n.GetMovableReason())
	}
	lines = append(lines, "not checked: workload on the node (nodeferry does not judge workloads; confirm manually)")
	return lines
}

// identityText 说清"身份"这一栏的来路（结论 + 判据名，方便与 hub 日志对照）。
func identityText(n *wire.NodeStatus, m contract.MembershipState) string {
	switch m {
	case contract.MembershipAssigned:
		return n.GetCluster() + " (CA fingerprint matches registry)"
	case contract.MembershipIncomplete:
		return n.GetCluster() + " (CA matches registry, but identity incomplete)"
	case contract.MembershipMigrating:
		return "migrating (" + clusterOrUnknown(n.GetMigratingFrom()) + "→" + clusterOrUnknown(n.GetMigratingTo()) + ")"
	case contract.MembershipUnconfirmed:
		return "not in registry (carries a full cluster identity, but this CA is not recognised)"
	case contract.MembershipUnassigned:
		return "none (no cluster identity)"
	default:
		return "unknown"
	}
}

func pointsToText(n *wire.NodeStatus) string {
	if strings.TrimSpace(n.GetPointsTo()) == "" {
		return "points at no registered cluster (or the proxy upstream was not read)"
	}
	return n.GetPointsTo()
}

// nodeSummary 是一行汇总（`status` 与 `nodes` 共用）。
//
// 数字必须与表格同源：它按 row.ClusterKey 归类，因此不会出现"汇总说 2 台、表里只有 1 台"。
// 没有归属的那几类按词归类（未接入 / 待人工确认 / 搬家中 / 未知），因为它们才是运维要找的。
//
// label 是这一行开头的词（节点 / 筛出 / 全体）：带筛选时表里只有筛中的那几台，
// 说成"节点 N 台"会让人以为全体就这么多。
func nodeSummary(rows []nodeRow, movableKnown bool, label string) string {
	counts := make(map[string]int)
	var order []string
	add := func(key string) {
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
	}
	movable := 0
	for _, r := range rows {
		switch {
		case r.ClusterKey != "":
			add(r.ClusterKey)
		case r.Membership == contract.MembershipMigrating:
			add(clusterMigratingKey)
		default:
			add(r.Cluster)
		}
		if r.Movable == hub.MovableYes {
			movable++
		}
	}
	if len(order) == 0 {
		return fmt.Sprintf("%s 0", label)
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, fmt.Sprintf("%s %d", k, counts[k]))
	}
	out := fmt.Sprintf("%s %d (%s)", label, len(rows), strings.Join(parts, " / "))
	if movableKnown {
		out += fmt.Sprintf("; movable %d", movable)
	}
	return out
}

// naturalLess 比较两个名字的"自然序"（cn-2 < cn-10），返回 -1/0/1。
//
// 为什么需要它：机器名几乎都是"前缀 + 数字"，字典序会把 cn-10 排在 cn-2 前面——
// 那不是错误，但会让人怀疑这张表没排过序，进而怀疑里面的数据。
func naturalLess(a, b string) int {
	if a == b {
		return 0
	}
	// 分段比较：连续数字按数值比，其余按字节比。
	for i, j := 0, 0; ; {
		if i >= len(a) || j >= len(b) {
			switch {
			case i >= len(a) && j >= len(b):
				return 0
			case i >= len(a):
				return -1
			default:
				return 1
			}
		}
		da, db := isDigit(a[i]), isDigit(b[j])
		if da && db {
			si, sj := i, j
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			na, nb := strings.TrimLeft(a[si:i], "0"), strings.TrimLeft(b[sj:j], "0")
			if len(na) != len(nb) {
				if len(na) < len(nb) {
					return -1
				}
				return 1
			}
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			continue
		}
		if a[i] != b[j] {
			if a[i] < b[j] {
				return -1
			}
			return 1
		}
		i++
		j++
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// newNodesCmd 资产视图：我持有谁、各在哪、哪些能搬。
func (a *App) newNodesCmd() *cobra.Command {
	var (
		inCluster string
		movable   bool
		why       bool
		plain     bool
		discover  bool
	)
	cmd := &cobra.Command{
		Use:   "nodes [<name|IP|machine-id> ...]",
		Short: "list which cluster each node belongs to and which can be moved",
		Long: `List which cluster each node currently belongs to, and mark which ones can be moved.

Look up one node: nodeferry nodes cn01
Filter candidates:  nodeferry nodes --in mlops --movable --plain    # one machine per line, can be fed straight to move --nodes

The "cluster" column has only a few values: cluster name / migrating A→B / unassigned / pending confirmation / unknown.
Movable is decided by static conditions only (online with an action stream, not in cooldown, in the pre-registered list, and a complete member of its current cluster);
whether a node is running work is not part of the criteria, so check it manually.
When a criterion cannot be read, it is never treated as "movable": if membership cannot be read (an old agent did not report its identity summary), the "cluster" column shows "unknown" and movable shows "no", with the missing item explained;
if cooldown cannot be read (the cluster API is unreachable), movable shows "unknown".
If the filter returns nothing, the candidates that failed the criteria are listed with their reasons (otherwise "0 nodes" looks like a broken tool).

Install candidates (--discover): this reads the **API Node list of the owning cluster** instead, because a machine without an agent does not exist in the hub's view, yet "which are not installed yet" is exactly what you need before installing. Each entry is matched against the online view by IP / node name, and **an entry that does not match is a candidate**:
  nodeferry nodes --discover --in maas
  nodeferry nodes --discover --in maas --plain > nodes.txt   # prints only unassigned machines, ready to feed the line below
  nodeferry agent install --from-file nodes.txt
It is read-only: it does not change the roster, install anything, or touch nodes (whether a candidate is admitted to the pre-registered list is decided by agent install).

Exit codes: 0 query succeeded (an empty filter result also counts as success); 1 failure (the named node does not exist, the config is unusable, or the cluster API cannot be read);
2 usage error; 4 cannot reach the hub (--discover needs the online view to tell "installed" from "not installed")
(this command does not touch nodes or submit tasks, so it never returns 3)`,
		Args: cobra.ArbitraryArgs,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			return a.prepare()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if discover {
				return a.runNodesDiscover(cmd.Context(), args, inCluster, movable, why, plain)
			}
			return a.runNodes(cmd.Context(), args, inCluster, movable, why, plain)
		},
	}
	cmd.Flags().StringVar(&inCluster, "in", "", "only nodes belonging to this cluster (cluster names: see clusters in the exec-host config)")
	cmd.Flags().BoolVar(&movable, "movable", false, "only movable nodes")
	cmd.Flags().BoolVar(&why, "why", false, "add one line of evidence to each conclusion (identity / points-to / action stream / source and time of the check)")
	cmd.Flags().BoolVar(&plain, "plain", false, "print names only, one per line (for redirecting into a move list file)")
	cmd.Flags().BoolVar(&discover, "discover", false,
		"take candidates from the owning cluster's API Node list (includes machines without an agent yet): requires --in <cluster>")
	return cmd
}

func (a *App) runNodes(ctx context.Context, args []string, inCluster string, movable, why, plain bool) error {
	loaded, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		return err
	}
	// --in 的合法性在本机注册表上校验（一次读配置，零网络）：打错集群名却"筛出空"是最难
	// 发现的错误。注册表读不出来时**不拦**——查询本身不依赖它，别把排障工具变成依赖项。
	if inCluster != "" {
		if names, ok := clusterNames(); ok {
			if _, known := namesMap(names)[inCluster]; !known {
				return exitcode.Wrap(exitcode.Usage, fmt.Errorf("unknown cluster %q (available: %s)", inCluster, strings.Join(names, ", ")))
			}
		}
	}
	sock := loaded.Config.Socket
	conn, err := hub.DialSubmit(ctx, sock)
	if err != nil {
		// 与 move / hub dispatch / status 同一句话（同一件事，四个命令不该各说各的）。
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"%w\nno task was submitted. First confirm the hub is running (`nodeferry hub serve`); there is only one submit socket "+
				"(the hub listens, the local client connects; same value), and this machine reads %s", err, loaded.Path))
	}
	defer func() { _ = conn.Close() }()

	// with_movable：可迁移的判据里有一条要读集群 API（冷却看源集群里 Node 的年龄），
	// 因此只有这个命令要求它——`status` 保持"一眼看到 hub 现状"。
	resp, err := wire.NewHubSubmitClient(conn).Status(ctx, &wire.StatusRequest{WithMovable: true})
	if err != nil {
		return submitError(err)
	}

	all := nodeRows(resp.GetNodes())
	rows, missing := selectRows(all, args, inCluster, movable)
	// 筛出空时把"为什么一台都没有"说出来：空表 + 一个数字（mlops 2）会让人以为工具坏了。
	nearMiss := nearMissPool(all, args, inCluster, movable, rows)

	if plain {
		// 注释走 stderr：stdout 会被直接重定向成 `move --nodes` 的清单文件。
		a.printPlainRows(rows, movable || inCluster != "" || len(args) > 0)
		a.printNearMissPlain(nearMiss)
	} else {
		a.printNodeRows(rows, all, movable, why)
		a.printNearMiss(nearMiss)
	}
	for _, entry := range missing {
		fmt.Fprintf(a.ErrOut, "not found %s: no such machine in the online view (name, IP and machine-id all unmatched)\n", entry)
	}
	if len(missing) > 0 {
		// 点查未命中是**失败**而不是"筛出空"：脚本里 `nodes cn01 --plain` 拿到空输出却退 0，
		// 会把打错的名字伪装成"这台不在集群里"。
		return exitcode.Wrap(exitcode.Failure, fmt.Errorf("%d lookup entries not found in the online view", len(missing)))
	}
	return nil
}

// selectRows 应用点查与筛选，返回选中的行与"没找到的点查条目"。
//
// 筛选为空是正常结果（0）；点查未命中是失败（1）——两者的区别在 runNodes 的出口。
func selectRows(rows []nodeRow, args []string, inCluster string, movable bool) ([]nodeRow, []string) {
	out := rows
	var missing []string
	if len(args) > 0 {
		out = nil
		for _, want := range args {
			hit := false
			for _, r := range rows {
				if rowMatches(r, want) {
					out = append(out, r)
					hit = true
				}
			}
			if !hit {
				missing = append(missing, want)
			}
		}
	}
	filtered := make([]nodeRow, 0, len(out))
	for _, r := range out {
		if inCluster != "" && r.ClusterKey != inCluster {
			continue
		}
		if movable && r.Movable != hub.MovableYes {
			// 未知**不算**可迁移：判据读不到时不能当通过（hub 侧同一纪律）。
			continue
		}
		filtered = append(filtered, r)
	}
	// 筛候选时把"能搬的"顶到最前面：这份清单是拿去干活的，顺序就是优先级。
	if movable {
		sort.SliceStable(filtered, func(i, j int) bool {
			if a, b := movableRank(filtered[i].Movable), movableRank(filtered[j].Movable); a != b {
				return a < b
			}
			return false
		})
	}
	return filtered, missing
}

// rowMatches 判一个点查条目是否命中某一行：名字 / machine-id / IP 三者都认。
//
// machine-id 归一化后再比（去 - 与小写）：会照着 `status` 里的形态抄，也会照着
// /etc/machine-id 抄，两者只差连字符。
func rowMatches(r nodeRow, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" {
		return false
	}
	if r.Name == want || r.MachineID == want {
		return true
	}
	if id, err := identity.CanonicalMachineID(want); err == nil && id == r.MachineID {
		return true
	}
	if hostOnlyAddr(r.Address) == hostOnlyAddr(want) {
		return true
	}
	return false
}

// hostOnlyAddr 只留 host（去掉 host:port 的端口），用于把点查条目与对端地址对齐。
func hostOnlyAddr(s string) string {
	s = strings.TrimSpace(s)
	// 在线视图里的 Address 是 nodeferry 看到的**对端地址**：agent 拨号时的临时端口会跟在后面
	// （192.0.2.50:57300）。点查要比的是主机，SSH 目标要的也是主机——那个端口与 SSH 毫无关系。
	// 裸 IPv6（fe80::1）没有可拆的端口，SplitHostPort 会报错，此时原样返回。
	if host, _, err := net.SplitHostPort(s); err == nil {
		return strings.TrimSpace(host)
	}
	return s
}

// nearMissPool 返回"筛出空"时该解释的那几台：候选池里有、但没通过可迁移判据的。
//
// 只在要求判可迁移、且结果为空时返回——那时空表最容易被误读。理由：
//   - `--in mlops --movable` 打出"筛出 0 台"，而上面一行又写着"mlops 2"：
//     没有解释的话，人会以为工具坏了或者数据没同步；
//   - 真到要从 mlops 挪机器的高峰期，"为什么一台都不行"才是要的信息。
//
// 候选池就是**去掉可迁移这一道**的筛选结果：点查与 --in 之外不做任何额外猜测。
func nearMissPool(all []nodeRow, args []string, inCluster string, movable bool, kept []nodeRow) []nodeRow {
	if !movable || len(kept) > 0 {
		return nil
	}
	pool, _ := selectRows(all, args, inCluster, false)
	return pool
}

// nearMissMax 是一次最多列几台：这是给人看的提示，不是清单（要看全部：`--in X --why`）。
const nearMissMax = 8

// printNearMiss 解释"候选有、可迁移 0"：逐台给出最短原因。
func (a *App) printNearMiss(pool []nodeRow) {
	if len(pool) == 0 {
		return
	}
	fmt.Fprintf(a.Out, "\nnone of these %d candidates passed the movable check:\n", len(pool))
	for i, r := range pool {
		if i == nearMissMax {
			fmt.Fprintf(a.Out, "  …%d more (to see all: `nodeferry nodes --why`)\n", len(pool)-nearMissMax)
			break
		}
		fmt.Fprintf(a.Out, "  %s  %s\n", r.Name, dashIfEmpty(r.Reason))
	}
}

// printNearMissPlain 是同一件事的 stderr 版本：`--plain` 的 stdout 只能是清单条目。
func (a *App) printNearMissPlain(pool []nodeRow) {
	if len(pool) == 0 {
		return
	}
	fmt.Fprintf(a.ErrOut, "# none of these %d candidates passed the movable check:\n", len(pool))
	for i, r := range pool {
		if i == nearMissMax {
			fmt.Fprintf(a.ErrOut, "# …%d more\n", len(pool)-nearMissMax)
			break
		}
		fmt.Fprintf(a.ErrOut, "#   %s  %s\n", r.Name, dashIfEmpty(r.Reason))
	}
}

// printNodeRows 打印资产视图表格。
//
// all 是**未经过滤**的全量（调用方给）：带筛选时另起一行给出全体分布，
// 否则"筛出 2 台"会让人以为总共就只有 2 台。
func (a *App) printNodeRows(rows, all []nodeRow, movable, why bool) {
	filtered := len(all) != len(rows)
	label := "nodes"
	if filtered {
		label = "filtered"
	}
	fmt.Fprintln(a.Out, nodeSummary(rows, movable, label))
	if filtered {
		fmt.Fprintln(a.Out, nodeSummary(all, false, "all"))
	}
	if len(rows) == 0 {
		fmt.Fprintln(a.Out, "(no nodes match)")
		return
	}
	header := []string{"name", "cluster", "movable", "reason"}
	if !movable {
		header = []string{"name", "cluster", "reason"}
	}
	table := make([][]string, 0, len(rows))
	for _, r := range rows {
		cells := []string{r.Name, r.Cluster}
		if movable {
			cells = append(cells, movableText(r.Movable))
		}
		cells = append(cells, dashIfEmpty(r.Reason))
		table = append(table, cells)
	}
	writeTable(a.Out, header, table)
	if why {
		for _, r := range rows {
			fmt.Fprintf(a.Out, "\n%s  %s\n", r.Name, r.Cluster)
			for _, line := range r.Why {
				fmt.Fprintf(a.Out, "  %s\n", line)
			}
		}
	}
}

// printPlainRows 只输出名字（一行一台），注释一律走 stderr——
// stdout 会被直接重定向成 `move --nodes` 的清单文件，混进注释就等于清单里多了一行条目。
func (a *App) printPlainRows(rows []nodeRow, filtered bool) {
	for _, r := range rows {
		// 名字为空时退回 machine-id：清单条目要能解析到这台机器，空行不行。
		name := r.Name
		if name == "—" || strings.TrimSpace(name) == "" {
			name = r.MachineID
		}
		fmt.Fprintln(a.Out, name)
	}
	if filtered {
		fmt.Fprintf(a.ErrOut, "# %d nodes (movable reflects static conditions only; unreadable checks do not count. Details: nodeferry nodes --why)\n", len(rows))
		return
	}
	fmt.Fprintf(a.ErrOut, "# %d nodes (all; details: nodeferry nodes --why)\n", len(rows))
}

// clusterNames 读本机注册表里的集群名（读不到返回 false，调用方据此跳过校验）。
//
// 用 SkipValidate：这里只要**名字**。客户端这台机器常常还没配好 hub 那一半（listen、名单、\n// 证书），而 `nodes` 恰恰是用在"环境没配完"时的排障命令——不能因为一个与本命令无关的
// 校验失败就把 --in 的名字核对也丢掉。文件的严格解析（未知键、别的角色的键）照旧生效。
func clusterNames() ([]string, bool) {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return nil, false
	}
	names := make([]string, 0, len(loaded.Config.Clusters))
	for _, c := range loaded.Config.Clusters {
		names = append(names, c.Name)
	}
	return names, len(names) > 0
}

// namesMap 是个小工具：把一个切片变成"存在性集合"。
//
// 用 map 只为让上面那句校验读起来是"名字在不在集合里"，它的值没有含义。
func namesMap(names []string) map[string]struct{} {
	out := make(map[string]struct{}, len(names))
	for _, n := range names {
		out[n] = struct{}{}
	}
	return out
}
