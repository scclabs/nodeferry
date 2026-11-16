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
		t.Fatalf("每台集群 Node 都要出现在表里：%+v", rows)
	}
	byName := map[string]discoverRow{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	if got := byName["cn-1"].State; got != discoverEnrolled {
		t.Errorf("cn-1 按 IP 对上，应当已接入，得到 %q", got)
	}
	if got := byName["cn-2"].State; got != discoverCandidate {
		t.Errorf("cn-2 在线视图里没有，应当是候选，得到 %q", got)
	}
	if got := byName["cn-3"].State; got != discoverEnrolled {
		t.Errorf("没有 InternalIP 时按名字对齐：应当已接入，得到 %q", got)
	}
	if got := byName["cn-10"].State; got != discoverConflict {
		t.Errorf("归属别的集群要单独一类（不能当成候选去装），得到 %q", got)
	}
	// 自然序：cn-2 要在 cn-10 前面（给人看的清单，顺序错了会被当成数据错了）。
	if rows[1].Name != "cn-2" || rows[2].Name != "cn-3" {
		t.Errorf("排序应当是自然序：%v", []string{rows[0].Name, rows[1].Name, rows[2].Name, rows[3].Name})
	}
}

func TestDiscoverRowsMachineIDNote(t *testing.T) {
	rows := discoverRows(
		[]corev1.Node{k8sNode("cn-1", "192.0.2.11")},
		[]nodeRow{onlineNode("cn-1", "192.0.2.11", "maas", "0123456789abcdef0123456789abcdef")},
		"maas",
	)
	if !strings.Contains(rows[0].Note, "01234567") {
		t.Errorf("已接入的机器要能看出是哪一台（machine-id 短号）：%q", rows[0].Note)
	}
	// 在线但身份没上报：要提醒升级 agent，而不是含糊地说"已接入"。
	rows = discoverRows(
		[]corev1.Node{k8sNode("cn-1", "192.0.2.11")},
		[]nodeRow{onlineNode("cn-1", "192.0.2.11", "maas", "")},
		"maas",
	)
	if !strings.Contains(rows[0].Note, "identity") {
		t.Errorf("身份读不到要说出来：%q", rows[0].Note)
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
		t.Fatal("未知集群名必须报错，不能静默发现 0 台")
	}
}

func TestDiscoverUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"没给 --in", []string{"nodes", "--discover"}},
		{"和 --movable 一起用", []string{"nodes", "--discover", "--in", "maas", "--movable"}},
		{"和 --why 一起用", []string{"nodes", "--discover", "--in", "maas", "--why"}},
		{"带了位置参数", []string{"nodes", "--discover", "--in", "maas", "cn-1"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s：应当是用法错误（退出码 2），实际 %v", c.name, err)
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
		t.Errorf("stdout 应当是可直接喂 install 的候选清单：%q", got)
	}
	if strings.Contains(stdout.String(), "192.0.2.11") || strings.Contains(stdout.String(), "192.0.2.20") {
		t.Errorf("已接入与归属别的集群都不该进清单：%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "2 candidate(s)") {
		t.Errorf("汇总要走 stderr（否则 stdout 不是干净的清单）：%q", stderr.String())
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
		t.Errorf("在线视图里的机器应当被判为已接入：%+v（online=%+v）", rows[0], online)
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
		t.Errorf("地址带端口时也必须按 IP 对齐，cn-1 应当已接入，得到 %q", got)
	}
	if got := state["cn-2"]; got != discoverCandidate {
		t.Errorf("在线视图里没有的才是候选，得到 %q", got)
	}
}
