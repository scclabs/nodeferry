package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 资产视图的取值层（status 与 nodes 共用）是这一层唯一需要盯住的东西：
// 判据在 hub 侧（已由 internal/hub 的测试覆盖），这里只保证**同一份字段在两个命令里
// 被说成同一句话**——以及那些"拿去干活"的输出（--plain 的清单）真的能用。

// node 造一条在线视图条目（只填与展示有关的部分）。
func node(name, machineID, cluster, membership string) *wire.NodeStatus {
	return &wire.NodeStatus{
		Name: name, MachineId: machineID, Address: "192.0.2.9:5000", AgentVersion: "0.8.0",
		Online: true, LastHeartbeatUnix: 1700000000, HasChannel: true,
		Cluster: cluster, Membership: membership, PointsTo: cluster,
		IdentityAtUnix: 1700000000,
	}
}

// clusterMembershipOf 造一台"某集群的完整成员"。
func clusterMembershipOf(name, machineID, cluster string) *wire.NodeStatus {
	return node(name, machineID, cluster, string(contract.MembershipAssigned))
}

func TestClusterTextVocabulary(t *testing.T) {
	// 五个词就是契约的全部词汇（contract-identity-protocol §3.2）：展示层不许另造词，
	// 所以这里逐词钉死——改词等于改契约，必须有意识地改这条测试。
	cases := []struct {
		name string
		in   *wire.NodeStatus
		want string
	}{
		{"complete member: the cluster name itself", clusterMembershipOf("cn01", "m1", "maas"), "maas"},
		{
			"identity incomplete",
			node("cn02", "m2", "maas", string(contract.MembershipIncomplete)),
			"maas (incomplete identity)",
		},
		{
			"not attached",
			node("cn03", "m3", "", string(contract.MembershipUnassigned)),
			"unassigned",
		},
		{
			"pending manual confirmation",
			node("cn04", "m4", "", string(contract.MembershipUnconfirmed)),
			"pending confirmation",
		},
		{
			"migrating (both ends known)",
			&wire.NodeStatus{
				Name: "cn05", MachineId: "m5", Membership: string(contract.MembershipMigrating),
				MigratingFrom: "maas", MigratingTo: "mlops",
			},
			"migrating maas→mlops",
		},
		{
			"migrating (old identity already cleared, so that end is ?)",
			&wire.NodeStatus{
				Name: "cn06", MachineId: "m6", Membership: string(contract.MembershipMigrating),
				MigratingTo: "mlops",
			},
			"migrating ?→mlops",
		},
		{
			"no identity summary reported (old agent / just connected)",
			node("cn07", "m7", "", ""),
			"unknown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clusterText(tc.in); got != tc.want {
				t.Fatalf("clusterText = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStatusAndNodesAgreeOnTheSameNode(t *testing.T) {
	// 同一条 wire 数据 → status 的表格与 nodes 的表格必须逐字一致。
	// 两个命令各写一份渲染时，"同一台机器两种说法"就只是时间问题。
	entry := clusterMembershipOf("cn01", "m1", "maas")
	entry.Movable = hub.MovableYes
	entry.MovableReason = "complete maas member; cooldown passed (source cluster Node age ≥ 2h)"

	app, out, _ := moveApp()
	app.printNodes([]*wire.NodeStatus{entry}, []string{"maas"}, true)
	statusOut := out.String()

	out.Reset()
	app.printNodeRows(nodeRows([]*wire.NodeStatus{entry}), nodeRows([]*wire.NodeStatus{entry}), true, true)
	nodesOut := out.String()

	// status 只给集群摘要（不逐台列），但它的计数必须与 nodes 的归属同源。
	if !strings.Contains(statusOut, "nodes maas 1, all online") {
		t.Fatalf("status should give the cluster summary:\n%s", statusOut)
	}
	if !strings.Contains(nodesOut, "maas") {
		t.Fatalf("nodes output should include the owning cluster:\n%s", nodesOut)
	}
	if !strings.Contains(nodesOut, "maas") {
		t.Fatalf("nodes output should include the owning cluster:\n%s", nodesOut)
	}
	// 汇总口径同源：都按同一个 row.ClusterKey 归类。
	rows := nodeRows([]*wire.NodeStatus{entry})
	if got, want := nodeSummary(rows, true, "nodes"), "nodes 1 (maas 1); movable 1"; got != want {
		t.Errorf("nodes summary = %q, want %q", got, want)
	}
	if got, want := nodeSummary(rows, false, "nodes"), "nodes 1 (maas 1)"; got != want {
		t.Errorf("status summary = %q, want %q", got, want)
	}
}

func TestNodeSummaryGroupsUnassignedAndMigrating(t *testing.T) {
	// 汇总要能一眼看出"有几台没人管"：没有归属的那几类按词归类，而不是消失在总数里。
	nodes := []*wire.NodeStatus{
		clusterMembershipOf("cn01", "m1", "maas"),
		clusterMembershipOf("cn02", "m2", "maas"),
		clusterMembershipOf("cn03", "m3", "mlops"),
		node("cn04", "m4", "", string(contract.MembershipUnassigned)),
		node("cn05", "m5", "", string(contract.MembershipUnconfirmed)),
		&wire.NodeStatus{Name: "cn06", MachineId: "m6", Membership: string(contract.MembershipMigrating),
			MigratingFrom: "maas", MigratingTo: "mlops"},
	}
	got := nodeSummary(nodeRows(nodes), false, "nodes")
	want := "nodes 6 (maas 2 / mlops 1 / unassigned 1 / pending confirmation 1 / migrating 1)"
	if got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
}

func TestNaturalOrderPutsCN2BeforeCN10(t *testing.T) {
	// 字典序会把 cn-10 排在 cn-2 前面：那不是错误，但会让人怀疑整张表的数据。
	nodes := []*wire.NodeStatus{
		clusterMembershipOf("cn-10", "m10", "maas"),
		clusterMembershipOf("cn-2", "m2", "maas"),
		clusterMembershipOf("cn-1", "m1", "maas"),
	}
	names := []string{}
	for _, r := range nodeRows(nodes) {
		names = append(names, r.Name)
	}
	if got, want := strings.Join(names, ","), "cn-1,cn-2,cn-10"; got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
}

func TestSelectRowsFilters(t *testing.T) {
	nodes := []*wire.NodeStatus{
		clusterMembershipOf("cn01", "m1", "maas"),
		clusterMembershipOf("cn02", "m2", "mlops"),
		node("cn03", "m3", "", string(contract.MembershipUnassigned)),
	}
	// 地址各不相同：点查 IP 时才能分清是命中了哪一台。
	nodes[0].Address, nodes[1].Address, nodes[2].Address = "192.0.2.11:5000", "192.0.2.12:5000", "192.0.2.13:5000"
	// 让 cn01 可迁移、cn02 判据读不到（unknown）。
	nodes[0].Movable = hub.MovableYes
	nodes[1].Movable = hub.MovableUnknown
	rows := nodeRows(nodes)

	// --in：按归属过滤（没有归属的那台不该被任何集群"收进去"）。
	got, missing := selectRows(rows, nil, "maas", false)
	if len(got) != 1 || got[0].Name != "cn01" || len(missing) != 0 {
		t.Fatalf("--in maas should leave only cn01: %+v", got)
	}
	// --movable：unknown **不算**可迁移（判据读不到不能当通过）。
	got, _ = selectRows(rows, nil, "", true)
	if len(got) != 1 || got[0].Name != "cn01" {
		t.Fatalf("--movable should leave only cn01 (unknown does not count): %+v", got)
	}
	// 点查：命中多个（同名同 IP 之类的误配）就全给出来，但未命中的必须报出来。
	got, missing = selectRows(rows, []string{"cn02", "cn99"}, "", false)
	if len(got) != 1 || got[0].Name != "cn02" {
		t.Fatalf("lookup of cn02 should match: %+v", got)
	}
	if len(missing) != 1 || missing[0] != "cn99" {
		t.Fatalf("lookup misses must be reported: %+v", missing)
	}
	// 点查也认 IP 与 machine-id（工单里三种写法都会出现）。
	got, missing = selectRows(rows, []string{"192.0.2.12", "m3"}, "", false)
	if len(missing) != 0 || len(got) != 2 {
		t.Fatalf("both IP and machine-id should match: got=%d missing=%v", len(got), missing)
	}
}

func TestPlainOutputIsAUsableMoveList(t *testing.T) {
	// --plain 的 stdout 会被直接重定向成 `move --nodes` 的清单文件：
	// 注释与空行都不能混进 stdout（否则清单里就多了几行"不存在的节点"）。
	nodes := []*wire.NodeStatus{
		clusterMembershipOf("cn-2", "m2", "mlops"),
		clusterMembershipOf("cn-10", "m10", "mlops"),
	}
	for _, n := range nodes {
		n.Movable = hub.MovableYes
	}
	app, out, errOut := moveApp()
	rows, _ := selectRows(nodeRows(nodes), nil, "mlops", true)
	app.printPlainRows(rows, true)

	if got, want := out.String(), "cn-2\ncn-10\n"; got != want {
		t.Fatalf("--plain stdout = %q, want %q", got, want)
	}
	if strings.Contains(out.String(), "#") {
		t.Fatal("comments must not be written to stdout: they would be read as a manifest entry")
	}
	if !strings.Contains(errOut.String(), "#") {
		t.Error("comments must go to stderr (visible to humans, and redirection does not affect the manifest)")
	}
	// 真的喂给 move 的清单解析器：能读进来、条目正确。
	path := filepath.Join(t.TempDir(), "nodes.txt")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("writing the manifest failed: %v", err)
	}
	entries, err := readNodeList(path)
	if err != nil {
		t.Fatalf("--plain output must be readable by `move --nodes`: %v", err)
	}
	if strings.Join(entries, ",") != "cn-2,cn-10" {
		t.Fatalf("manifest entries = %v, want [cn-2 cn-10]", entries)
	}
}

func TestPlainFallsBackToMachineIDWithoutName(t *testing.T) {
	// 名字缺省（老 agent 没上报名字）时退回 machine-id：清单条目必须能解析到这台机器。
	app, out, _ := moveApp()
	app.printPlainRows(nodeRows([]*wire.NodeStatus{clusterMembershipOf("", "m1", "maas")}), false)
	if strings.TrimSpace(out.String()) != "m1" {
		t.Fatalf("--plain output = %q, want fallback to machine-id m1", out.String())
	}
}

func TestWhyLinesShowEvidenceAndUncheckedPart(t *testing.T) {
	// --why 要把"依据"与"未核对的部分"都说出来：那是这张表唯一能被人工核对的地方。
	entry := clusterMembershipOf("cn01", "m1", "maas")
	entry.Movable = hub.MovableYes
	entry.MovableReason = "complete maas member; cooldown passed (source cluster Node age ≥ 2h)"

	app, out, _ := moveApp()
	app.printNodeRows(nodeRows([]*wire.NodeStatus{entry}), nodeRows([]*wire.NodeStatus{entry}), true, true)
	got := out.String()
	for _, want := range []string{"identity=", "points-to=maas", "action stream", "movable=yes", "not checked", "workload"} {
		if !strings.Contains(got, want) {
			t.Errorf("--why output should contain %q, got:\n%s", want, got)
		}
	}
	// `status` 不判可迁移：展开项必须说清"本次没有判定"，而不是编一个结论。
	plain := clusterMembershipOf("cn01", "m1", "maas")
	out.Reset()
	app.printNodeRows(nodeRows([]*wire.NodeStatus{plain}), nodeRows([]*wire.NodeStatus{plain}), false, true)
	if !strings.Contains(out.String(), "not judged this time") {
		t.Errorf("when not judged, must say \"not judged this time\", got:\n%s", out.String())
	}
}

func TestMovableTextThreeStates(t *testing.T) {
	cases := map[string]string{
		hub.MovableYes:     "yes",
		hub.MovableNo:      "no",
		hub.MovableUnknown: "unknown",
		"":                 "—",
	}
	for in, want := range cases {
		if got := movableText(in); got != want {
			t.Errorf("movableText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNearMissPoolOnlyWhenMovableAndEmpty(t *testing.T) {
	// "为什么一台都没有"这段解释只在**要求判定、且结果为空**时出现：
	// 其余情况要么没什么可解释（没要求判定），要么表里已经有答案（筛出来了）。
	nodes := []*wire.NodeStatus{
		clusterMembershipOf("cn01", "m1", "maas"),
		clusterMembershipOf("cn02", "m2", "mlops"),
	}
	nodes[1].Movable = hub.MovableUnknown
	all := nodeRows(nodes)

	// 要求判定 + 筛出空 → 给出候选池（就是"去掉可迁移这一道"的筛选结果）。
	kept, _ := selectRows(all, []string{"cn02"}, "", true)
	if len(kept) != 0 {
		t.Fatalf("unknown must not be selected by --movable: %+v", kept)
	}
	pool := nearMissPool(all, []string{"cn02"}, "", true, kept)
	if len(pool) != 1 || pool[0].Name != "cn02" {
		t.Fatalf("the candidate pool should contain only the looked-up node: %+v", pool)
	}
	// 候选池不含"可迁移"这一道：否则它自己就空了，什么也解释不了。
	pool = nearMissPool(all, nil, "maas", true, kept)
	if len(pool) != 1 || pool[0].Name != "cn01" {
		t.Fatalf("the --in maas candidate pool should contain cn01 (it only failed a criterion): %+v", pool)
	}
	// 没要求判定：不解释。
	if pool := nearMissPool(all, nil, "", false, nil); pool != nil {
		t.Fatalf("no candidate pool when movable was not requested: %+v", pool)
	}
	// 筛出来了：不解释（表里已经有答案）。
	if pool := nearMissPool(all, nil, "maas", true, all[:1]); pool != nil {
		t.Fatalf("no candidate pool when the filter is non-empty: %+v", pool)
	}
}

func TestDefaultTablesHideSnapshotTime(t *testing.T) {
	// 归属是快照，但默认表**不展示采集时刻**（设计取舍，见 contract-identity-protocol §3.2）：
	// 归属可以合法地陈旧很久，时间阈值只会制造噪声。采集时刻只在 --why 与 --report 里给出。
	entry := clusterMembershipOf("cn01", "m1", "maas") // IdentityAtUnix = 1700000000
	entry.Movable = hub.MovableYes
	entry.MovableReason = "complete maas member; cooldown passed (source cluster Node age ≥ 2h)"

	app, out, _ := moveApp()
	app.printNodes([]*wire.NodeStatus{entry}, []string{"maas"}, true)
	statusOut := out.String()

	out.Reset()
	app.printNodeRows(nodeRows([]*wire.NodeStatus{entry}), nodeRows([]*wire.NodeStatus{entry}), true, false)
	nodesOut := out.String()

	want := time.Unix(1700000000, 0).Local().Format("15:04:05")
	for name, got := range map[string]string{"status": statusOut, "nodes": nodesOut} {
		if strings.Contains(got, "identity collected") {
			t.Errorf("%s default table must no longer have an \"identity collected\" column:\n%s", name, got)
		}
		if strings.Contains(got, want) {
			t.Errorf("%s default table must not show the collection time %s:\n%s", name, want, got)
		}
	}

	// --why 仍然必须给出采集时刻（需要核对时才看）。
	out.Reset()
	app.printNodeRows(nodeRows([]*wire.NodeStatus{entry}), nodeRows([]*wire.NodeStatus{entry}), true, true)
	if !strings.Contains(out.String(), want) {
		t.Errorf("--why should give the collection time %s:\n%s", want, out.String())
	}

	// 没上报过身份摘要（老 agent、或本次连接还没上报）：这一格是 —，不是"1970 年采的"。
	none := node("cn02", "m2", "", "")
	none.IdentityAtUnix = 0
	if got := identityAtText(none); got != "—" {
		t.Errorf("with no identity summary reported, it should show —, got %q", got)
	}
	if got := identityAtText(entry); !strings.Contains(got, "ago)") {
		t.Errorf("with a collection time it should also show how long ago, got %q", got)
	}
}
