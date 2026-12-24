package cli

// `nodes --discover` 的对齐逻辑测试：候选清单的质量全在这一步——对齐错了会让人去重装
// 已经在跑的机器（或漏掉真正没装的机器）。

import (
	"bytes"
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/wire"
)

func k8sNode(name, ip string) corev1.Node {
	n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if ip != "" {
		n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	}
	return n
}

func onlineNode(name, address, cluster, machineID string) nodeRow {
	return nodeRow{Name: name, Address: address, Cluster: cluster, ClusterKey: cluster, MachineID: machineID}
}

func TestDiscoverRowsAlignsByIPThenName(t *testing.T) {
	nodes := []corev1.Node{
		k8sNode("cn-1", "192.0.2.11"),  // 装好了（按 IP 对上）
		k8sNode("cn-2", "192.0.2.12"),  // 没装（在线视图里没有）
		k8sNode("cn-3", ""),            // 没有 InternalIP，但按名字能对上
		k8sNode("cn-10", "192.0.2.20"), // 在线但归属别的集群
	}
	online := []nodeRow{
		onlineNode("cn-1", "192.0.2.11", "maas", "00000000000000000000000000000001"),
		onlineNode("cn-3", "192.0.2.13", "maas", "00000000000000000000000000000003"),
		onlineNode("cn-10", "192.0.2.20", "mlops", "00000000000000000000000000000010"),
	}
	rows := discoverRows(nodes, online, "maas")
	if len(rows) != 4 {
		t.Fatalf("every cluster Node must appear in the table: %+v", rows)
	}
	byName := map[string]discoverRow{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	if got := byName["cn-1"].State; got != discoverEnrolled {
		t.Errorf("cn-1 matches by IP, should be enrolled, got %q", got)
	}
	if got := byName["cn-2"].State; got != discoverCandidate {
		t.Errorf("cn-2 is not in the online view, should be a candidate, got %q", got)
	}
	if got := byName["cn-3"].State; got != discoverEnrolled {
		t.Errorf("without InternalIP, match by name: should be enrolled, got %q", got)
	}
	if got := byName["cn-10"].State; got != discoverConflict {
		t.Errorf("belonging to another cluster must be its own class (not a candidate to install), got %q", got)
	}
	// 自然序：cn-2 要在 cn-10 前面（给人看的清单，顺序错了会被当成数据错了）。
	if rows[1].Name != "cn-2" || rows[2].Name != "cn-3" {
		t.Errorf("sort should be natural order: %v", []string{rows[0].Name, rows[1].Name, rows[2].Name, rows[3].Name})
	}
}

func TestDiscoverRowsMachineIDNote(t *testing.T) {
	rows := discoverRows(
		[]corev1.Node{k8sNode("cn-1", "192.0.2.11")},
		[]nodeRow{onlineNode("cn-1", "192.0.2.11", "maas", "0123456789abcdef0123456789abcdef")},
		"maas",
	)
	if !strings.Contains(rows[0].Note, "01234567") {
		t.Errorf("an enrolled machine must show which one it is (short machine-id): %q", rows[0].Note)
	}
	// 在线但身份没上报：要提醒升级 agent，而不是含糊地说"已接入"。
	rows = discoverRows(
		[]corev1.Node{k8sNode("cn-1", "192.0.2.11")},
		[]nodeRow{onlineNode("cn-1", "192.0.2.11", "maas", "")},
		"maas",
	)
	if !strings.Contains(rows[0].Note, "identity") {
		t.Errorf("an unreadable identity must be reported: %q", rows[0].Note)
	}
}

func TestDiscoverUnknownClusterIsUsageError(t *testing.T) {
	roleHome(t)
	app := NewApp()
	root := app.NewRootCmd()
	root.SetArgs([]string{"nodes", "--discover", "--in", "nope"})
	err := root.ExecuteContext(context.Background())
	// 本机没有配置时读不出集群名（那是 1），有配置时是用法错（2）：两种都不能"发现 0 台"。
	if err == nil {
		t.Fatal("an unknown cluster name must error, not silently discover 0 machines")
	}
}

func TestDiscoverUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"missing --in", []string{"nodes", "--discover"}},
		{"combined with --movable", []string{"nodes", "--discover", "--in", "maas", "--movable"}},
		{"combined with --why", []string{"nodes", "--discover", "--in", "maas", "--why"}},
		{"with a positional argument", []string{"nodes", "--discover", "--in", "maas", "cn-1"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s: should be a usage error (exit code 2), got %v", c.name, err)
		}
	}
}

func TestPrintDiscoverPlainOnlyPrintsCandidates(t *testing.T) {
	rows := []discoverRow{
		{Name: "cn-1", Address: "192.0.2.11", State: discoverEnrolled},
		{Name: "cn-2", Address: "192.0.2.12", State: discoverCandidate},
		{Name: "cn-3", State: discoverCandidate}, // 没有 InternalIP：退回名字
		{Name: "cn-10", Address: "192.0.2.20", State: discoverConflict},
	}
	var stdout, stderr bytes.Buffer
	if err := printDiscoverPlain(&stderr, &stdout, rows, "maas"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "192.0.2.12\ncn-3" {
		t.Errorf("stdout should be a candidate list that can be fed directly to install: %q", got)
	}
	if strings.Contains(stdout.String(), "192.0.2.11") || strings.Contains(stdout.String(), "192.0.2.20") {
		t.Errorf("enrolled and other-cluster machines must not appear in the list: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "2 candidate(s)") {
		t.Errorf("the summary must go to stderr (otherwise stdout is not a clean list): %q", stderr.String())
	}
}

func TestDiscoverRowsAgainstWireView(t *testing.T) {
	// 走到 nodeRows 这一层：true 的在线视图字段名与 wire 对齐（这里是它们唯一的会合点）。
	nodes := []*wire.NodeStatus{{
		MachineId: "0123456789abcdef0123456789abcdef",
		Name:      "cn-1",
		Address:   "192.0.2.11",
		Cluster:   "maas",
	}}
	online := nodeRows(nodes)
	rows := discoverRows([]corev1.Node{k8sNode("cn-1", "192.0.2.11")}, online, "maas")
	if rows[0].State != discoverEnrolled {
		t.Errorf("a machine in the online view should be judged enrolled: %+v (online=%+v)", rows[0], online)
	}
}

// TestDiscoverRowsAlignsByIPWhenAddressCarriesAgentPort 是真机事故的回归测试（2026-11-15）：
// 在线视图的 Address 是 hub 看到的对端地址，带着 agent 拨号时的临时端口
// （192.168.3.50:57300），而 API 侧给的是裸 InternalIP。不取主机部分就永远对不上 IP，
// "已接入"只能靠名字兜底——重装改过登记名之后，5 台已装好的机器会被整批当成候选，
// 汇总还写着"已接入的不打进 stdout"。
func TestDiscoverRowsAlignsByIPWhenAddressCarriesAgentPort(t *testing.T) {
	nodes := []corev1.Node{
		k8sNode("cn-1", "192.0.2.11"), // 已装：地址带临时端口，且登记名与 node 名也不一样
		k8sNode("cn-2", "192.0.2.12"), // 真没装
	}
	online := []nodeRow{
		onlineNode("192.0.2.11", "192.0.2.11:57300", "maas", "00000000000000000000000000000001"),
	}
	rows := discoverRows(nodes, online, "maas")
	state := map[string]string{}
	for _, r := range rows {
		state[r.Name] = r.State
	}
	if got := state["cn-1"]; got != discoverEnrolled {
		t.Errorf("with a port in the address, must still match by IP; cn-1 should be enrolled, got %q", got)
	}
	if got := state["cn-2"]; got != discoverCandidate {
		t.Errorf("only machines absent from the online view are candidates, got %q", got)
	}
}

func TestDiscoverExcludesControlPlaneNodes(t *testing.T) {
	cp1 := k8sNode("master-1", "192.0.2.1")
	cp1.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
	cp2 := k8sNode("master-2", "192.0.2.2")
	cp2.Labels = map[string]string{"node-role.kubernetes.io/master": ""}
	w1 := k8sNode("worker-1", "192.0.2.11")
	w1.Labels = map[string]string{"node-role.kubernetes.io/worker": ""}
	w2 := k8sNode("worker-2", "192.0.2.12")

	online := []nodeRow{
		onlineNode("worker-1", "192.0.2.11:51000", "maas", "00000000000000000000000000000011"),
	}
	rows := discoverRows([]corev1.Node{cp1, cp2, w1, w2}, online, "maas")

	byName := map[string]discoverRow{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	for _, cpName := range []string{"master-1", "master-2"} {
		r := byName[cpName]
		if r.State != discoverControlPlane {
			t.Errorf("%s state = %q, want %q", cpName, r.State, discoverControlPlane)
		}
		if r.Note != "control-plane node: excluded from install and migration candidates" {
			t.Errorf("%s note = %q", cpName, r.Note)
		}
	}
	if byName["worker-1"].State != discoverEnrolled {
		t.Errorf("worker-1 state = %q, want %q", byName["worker-1"].State, discoverEnrolled)
	}
	if byName["worker-2"].State != discoverCandidate {
		t.Errorf("worker-2 state = %q, want %q", byName["worker-2"].State, discoverCandidate)
	}

	// --plain 只输出未入网 worker IP，不输出任何控制面 IP。
	var plainOut, plainErr bytes.Buffer
	if err := printDiscoverPlain(&plainErr, &plainOut, rows, "maas"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(plainOut.String()); got != "192.0.2.12" {
		t.Errorf("--plain stdout = %q, want only worker-2 IP 192.0.2.12", got)
	}
	if strings.Contains(plainOut.String(), "192.0.2.1\n") || strings.Contains(plainOut.String(), "192.0.2.2") {
		t.Errorf("--plain stdout must never include control-plane IPs: %q", plainOut.String())
	}
	if !strings.Contains(plainErr.String(), "1 candidate(s)") || !strings.Contains(plainErr.String(), "2 control-plane") {
		t.Errorf("--plain stderr should reflect candidate and excluded control-plane counts: %q", plainErr.String())
	}

	// 人读表应展示 control-plane 状态与统计。
	var tableOut bytes.Buffer
	app := NewApp()
	app.printDiscover(&tableOut, rows, "maas")
	table := tableOut.String()
	if !strings.Contains(table, "master-1") || !strings.Contains(table, "control-plane") {
		t.Errorf("human table should display control-plane rows: %s", table)
	}
	if !strings.Contains(table, "control-plane 2") {
		t.Errorf("human table summary should count control-plane nodes: %s", table)
	}
}
