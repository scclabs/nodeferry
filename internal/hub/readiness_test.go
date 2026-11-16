package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// 就绪核对是"别搬错机器、别把刚搬来的又搬走"这两件事的唯一落点，因此它的每一条判据
// 都要有测试——尤其是**判据读不到时怎么办**：那是最容易写成"读不到就当通过"的地方。

// fakeNodes 是集群 API 的替身：只提供"按名字/按 IP 读 Node"。
type fakeNodes struct {
	nodes map[string]*corev1.Node // key: node 名
	err   error
}

func (f fakeNodes) Node(_ context.Context, name string) (*corev1.Node, error) {
	if f.err != nil {
		return nil, f.err
	}
	if n, ok := f.nodes[name]; ok {
		return n, nil
	}
	return nil, fmt.Errorf("node %q not found", name)
}

func (f fakeNodes) NodeByIP(_ context.Context, ip string) (*corev1.Node, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, n := range f.nodes {
		for _, a := range n.Status.Addresses {
			if a.Address == ip {
				return n, nil
			}
		}
	}
	return nil, fmt.Errorf("no node with address %q", ip)
}

// nodeAt 造一个"在 age 之前加入集群"的 Node。
func nodeAt(name, ip string, now time.Time, age time.Duration) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(now.Add(-age))},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: ip},
			{Type: corev1.NodeHostName, Address: name},
		}},
	}
}

// onlineAgent 把一台 agent 摆进在线视图（连上 + 心跳 + 动作流），addr 是 hub 看到的对端地址。
func (f *fixture) onlineAgent(t *testing.T, machineID, name, addr string) {
	t.Helper()
	f.srv.sessions.hello(machineID, name, addr, "0.0.0-test", nodefacts.Identity{CollectedAt: time.Now()})
	f.srv.sessions.heartbeat(machineID)
	// 用一个"占位流"表示动作流已建立：就绪核对只看"有没有流"，
	// 不看那条流能不能用（那是派发时的事）。
	f.srv.sessions.attachChannel(machineID, contract.NewGRPCChannel(nil, "b-placeholder"))
	v, ok := f.srv.NodeView(machineID)
	if !ok || !v.Online || !v.HasChannel {
		t.Fatalf("摆在线视图失败: %+v", v)
	}
}

func TestReadinessResolvesEntriesByAllFourWays(t *testing.T) {
	f := newFixture(t)
	// 对端地址要可控：清单里写 IP 时，判据就是"这个地址与哪个在线会话一致"。
	f.onlineAgent(t, testMachineID, testName, "198.51.100.7:45678")

	fck := fakeNodes{nodes: map[string]*corev1.Node{
		"gpu-a1": nodeAt("gpu-a1", "198.51.100.7", f.now, 30*time.Hour),
	}}
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fck, nil }

	for _, entry := range []string{testMachineID, testName, "198.51.100.7", "gpu-a1"} {
		res := f.srv.readiness(context.Background(), []string{entry}, "cluster-a", false, []contract.Action{contract.ActionFacts}, false)
		if len(res.reject) != 0 || len(res.skip) != 0 || len(res.ready) != 1 {
			t.Fatalf("条目 %q 应当解析成功：reject=%v skip=%v ready=%v", entry, res.reject, res.skip, res.ready)
		}
		if res.ready[0].MachineID != testMachineID {
			t.Fatalf("条目 %q 解析出的 machine-id = %q", entry, res.ready[0].MachineID)
		}
	}
}

func TestReadinessRejectsUnresolvableAndDuplicates(t *testing.T) {
	f := newFixture(t)
	f.onlineAgent(t, testMachineID, testName, "")
	f.srv.sourceNodes = func(string) (nodeReader, error) { return nil, errors.New("没有登记 kubeconfig") }

	// 重复条目：整批拒绝（去重是调用方的责任）。
	res := f.srv.readiness(context.Background(), []string{testName, testName}, "cluster-a", false, []contract.Action{contract.ActionFacts}, false)
	if len(res.reject) != 1 || len(res.ready) != 0 {
		t.Fatalf("重复条目应当整批拒绝：%+v", res)
	}
	// 空清单。
	if res := f.srv.readiness(context.Background(), nil, "cluster-a", false, nil, false); len(res.reject) != 1 {
		t.Fatalf("空清单应当整批拒绝: %+v", res.reject)
	}
	// 解析不出来的条目（既不是 id/名字/IP，也没有集群可查）：整批拒绝。
	res = f.srv.readiness(context.Background(), []string{"gpu-a1"}, "cluster-a", false, []contract.Action{contract.ActionFacts}, false)
	if len(res.reject) != 1 || len(res.ready) != 0 {
		t.Fatalf("读不到地址时应当整批拒绝：%+v", res)
	}
	if res.reject[0].GetReason() == "" {
		t.Fatal("拒绝必须给出原因")
	}
}

// TestCoolingTreatsAbsentSourceRegistrationAsNotApplicable 钉住"源集群里没有这台机器的登记"的处置。
//
// 两件事必须同时成立：
//
//   - **不许崩**（2026-11-14 真机）：集群读接口用 (nil, nil) 表示"没有这个节点"，而调用方
//     只看 err——checkCooling 曾对着 nil 取年龄，hub 当场 SIGSEGV（整个进程连同在跑的批次
//     一起没了，提交面报 "error reading from server: EOF"）。
//   - **不许按"判据读不到"跳过**：源集群里没有登记是一个**正常状态**——上一次搬离成功走完
//     cutover 之后，收尾清理就会把那条登记删掉（nodeprune.go）。此时冷却没有输入、也无从适用
//     （一个在源集群里没有登记的节点不可能是"刚搬来源集群的"）。若仍跳过，窗口内中断的机器
//     就再也重跑不了了（每次都被整批拒绝），而"重跑同一条命令是安全的"正是本工具的核心承诺。
//     真正守门的是决策拍：完整成员只做验收，半途的向前做完 join。
//
// "读失败"（集群不可达）仍然是跳过：那才是"判据读不到 ≠ 通过"，见 TestCoolingJudgement 第 5 条。
func TestCoolingTreatsAbsentSourceRegistrationAsNotApplicable(t *testing.T) {
	f := newFixture(t)
	f.onlineAgent(t, testMachineID, testName, "198.51.100.7:45678")
	window := []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

	res := f.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, window, false)
	if len(res.ready) != 1 || len(res.skip) != 0 || len(res.reject) != 0 {
		t.Fatalf("源集群里没有这台机器的登记时应当继续（冷却不适用）：%+v", res)
	}
	if len(res.notes) != 1 || !contains(res.notes[0], "cooldown does not apply") {
		t.Fatalf("冷却不适用这件事要留痕（审计里要能看出为什么没判冷却）：%+v", res.notes)
	}
}

// TestInferredFromRefusesWhenSourceHasNoRegistration 钉住推断值专属的那道核对（2026-11-15 真机）。
//
// 现场：cn-192-168-3-54 刚从 mlops 搬进 maas，agent 还没重连，于是 hub 手里的身份摘要仍是
// **旧**的 mlops。此时不带 `--from` 再搬它，推断给出 mlops，而 mlops 里那条登记早在搬离时
// 就被清掉了 → 冷却判据走"冷却不适用"（那条本是为"窗口内中断后重跑同一条命令"设计的）→
// "刚搬来的机器不马上再搬走"这条护栏被静默摘掉。真机就是这么发现的。
//
// 处置：**推断值**在这一步被拒（连同一条身份快照的采集时刻），显式 `--from` 不受影响——
// 那条路径上"源集群里没有登记"正是重跑的正常现场（见上一个测试）。
func TestInferredFromRefusesWhenSourceHasNoRegistration(t *testing.T) {
	f := newFixture(t)
	f.onlineWithIdentity(t, nil) // 身份摘要说它是 cluster-a 的完整成员
	window := []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

	// 推断路径：拒绝，且理由要能照做（说清快照采集时刻与下一步）。
	res := f.srv.readiness(context.Background(), []string{testName}, "cluster-a", true, window, false)
	if len(res.reject) != 1 || len(res.ready) != 0 {
		t.Fatalf("推断出来的源集群里没有登记时应当整批拒绝：%+v", res)
	}
	reason := res.reject[0].GetReason()
	for _, want := range []string{"has no Node record for this machine", "identity summary", "connect/reconnect", "--from", "nodes --why"} {
		if !contains(reason, want) {
			t.Errorf("拒绝理由里应含 %q，实际：%s", want, reason)
		}
	}
	// 显式路径：同一条机器、同一个空集群，仍然按"冷却不适用"继续（重跑承诺不变）。
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, window, false)
	if len(res.ready) != 1 || len(res.reject) != 0 {
		t.Fatalf("显式 --from 时这条登记缺失仍应继续：%+v", res)
	}
	// 只读批次不判冷却，因此也不做这道核对：排障要看现状时不该被挡住。
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", true,
		[]contract.Action{contract.ActionFacts}, false)
	if len(res.ready) != 1 || len(res.reject) != 0 {
		t.Fatalf("只读批次不该被这道核对挡住：%+v", res)
	}
}

// fakeNodesAbsent 照抄真实集群读接口的"没有这个节点"：(nil, nil)，且 err 也是 nil。
type fakeNodesAbsent struct{}

func (fakeNodesAbsent) Node(context.Context, string) (*corev1.Node, error) { return nil, nil }

func (fakeNodesAbsent) NodeByIP(context.Context, string) (*corev1.Node, error) { return nil, nil }

func TestCoolingJudgement(t *testing.T) {
	f := newFixture(t)
	f.onlineAgent(t, testMachineID, testName, "198.51.100.7:45678")
	window := []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}

	// 1) 刚搬来的节点 + 窗口动作 → 按台跳过（不是整批拒绝）。
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		return fakeNodes{nodes: map[string]*corev1.Node{"gpu-a1": nodeAt("gpu-a1", "198.51.100.7", f.now, 10*time.Minute)}}, nil
	}
	res := f.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, window, false)
	if len(res.skip) != 1 || len(res.reject) != 0 || len(res.ready) != 0 {
		t.Fatalf("冷却拦截应当是「按台跳过」：%+v", res)
	}
	if got := res.skip[0].GetReason(); got == "" || !contains(got, "cooldown") {
		t.Fatalf("冷却原因要说清判据：%q", got)
	}

	// 2) force_cooling 放行，但**实测值必须留痕**。
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, window, true)
	if len(res.ready) != 1 || len(res.skip) != 0 {
		t.Fatalf("force_cooling 应当放行：%+v", res)
	}
	if len(res.notes) != 1 || !contains(res.notes[0], "force_cooling") {
		t.Fatalf("放行必须留下实测值的说明：%+v", res.notes)
	}

	// 3) 年龄够了 → 通过。
	f.srv.sourceNodes = func(string) (nodeReader, error) {
		return fakeNodes{nodes: map[string]*corev1.Node{"gpu-a1": nodeAt("gpu-a1", "198.51.100.7", f.now, 5*time.Hour)}}, nil
	}
	if res := f.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, window, false); len(res.ready) != 1 {
		t.Fatalf("年龄超过冷却期应当通过：%+v", res)
	}

	// 4) 只读批次不判冷却：即使节点刚搬来、即使集群读不到，facts 也该能跑。
	f.srv.sourceNodes = func(string) (nodeReader, error) { return nil, errors.New("没有登记 kubeconfig") }
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, []contract.Action{contract.ActionFacts}, false)
	if len(res.ready) != 1 || len(res.skip) != 0 {
		t.Fatalf("只读批次不该被冷却拦住：%+v", res)
	}

	// 5) 判据读不到 + 窗口动作 → 按台跳过（读不到不能当通过）。
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, window, false)
	if len(res.skip) != 1 || len(res.ready) != 0 {
		t.Fatalf("判据读不到应当按台跳过：%+v", res)
	}
	if !contains(res.skip[0].GetReason(), "cooling check unreadable") {
		t.Fatalf("原因要说明是判据读不到：%q", res.skip[0].GetReason())
	}

	// 6) 冷却配置为 0 = 关掉这道护栏（此时不该再去读集群）。
	// 换一个"冷却关掉"的 fixture：配置在构造前定好，服务端不会读到一半被改。
	f2 := newFixtureWith(t, func(h *rolecfg.Hub) { h.Limits.Cooldown = rolecfg.Duration(0) })
	f2.onlineAgent(t, testMachineID, testName, "198.51.100.7:45678")
	f2.srv.sourceNodes = func(string) (nodeReader, error) { return nil, errors.New("冷却关掉后不该读集群") }
	if res := f2.srv.readiness(context.Background(), []string{testName}, "cluster-a", false, window, false); len(res.ready) != 1 {
		t.Fatalf("冷却为 0 时应当直接通过：%+v", res)
	}
}

func TestNeedsCoolingOnlyForWindowActions(t *testing.T) {
	for _, tc := range []struct {
		actions []contract.Action
		want    bool
	}{
		{nil, false},
		{[]contract.Action{contract.ActionFacts}, false},
		{[]contract.Action{contract.ActionVerify}, false},
		{[]contract.Action{contract.ActionReset}, false},
		{[]contract.Action{contract.ActionPrep}, false},
		{[]contract.Action{contract.ActionPrep, contract.ActionCutover}, true},
		{[]contract.Action{contract.ActionJoin}, true},
	} {
		if got := needsCooling(tc.actions); got != tc.want {
			t.Errorf("needsCooling(%v) = %v，期望 %v", tc.actions, got, tc.want)
		}
	}
}

// contains 是 strings.Contains 的短名：本文件里到处都是"原因里必须提到判据"的断言。
func contains(s, sub string) bool { return strings.Contains(s, sub) }

// TestSubmitInfersFromClusterWhenOmitted 钉住 `--from` 缺省时的推断（2026-11-15 拍板）：
// 方向由**每台机器的当前归属**给出（CA 指纹命中注册表，与 `nodes` 的"身份="同一份判据），
// 并且必须落进批次、回给调用方——报告与审计都以它为准。
func TestSubmitInfersFromClusterWhenOmitted(t *testing.T) {
	f := newFixture(t)
	f.onlineRealAgent(t, nil) // cluster-a 的完整成员，且动作流可用（批次要真跑）
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

	resp, err := f.srv.Submit(context.Background(), &wire.SubmitRequest{
		ToCluster: "cluster-b", Nodes: []string{testName}, Actions: []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 不该以 RPC 错误失败: %v", err)
	}
	if resp.GetAccepted() != 1 {
		t.Fatalf("应当受理这一台：%+v", resp)
	}
	if got := resp.GetFromCluster(); got != "cluster-a" {
		t.Errorf("推断出来的源集群应当是 cluster-a，得到 %q", got)
	}
	b, ok := f.srv.batches.get(resp.GetBatchId())
	if !ok {
		t.Fatalf("批次没登记: %s", resp.GetBatchId())
	}
	if b.spec.FromCluster != "cluster-a" {
		t.Errorf("批次里记的方向必须是推断值（冷却判据读的就是它）：%q", b.spec.FromCluster)
	}
}

// TestSubmitExplicitFromWinsOverInference：写清楚了就用写的（孤儿机器、窗口内中断、
// 跨集群分批都靠它）——推断只是缺省路径，不能反过来把人的话吞掉。
func TestSubmitExplicitFromWinsOverInference(t *testing.T) {
	f := newFixture(t)
	f.onlineRealAgent(t, nil) // 归属是 cluster-a
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

	resp, err := f.srv.Submit(context.Background(), &wire.SubmitRequest{
		FromCluster: "cluster-b", ToCluster: "cluster-a", Nodes: []string{testName},
		Actions:       []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 不该以 RPC 错误失败: %v", err)
	}
	if resp.GetAccepted() != 1 || resp.GetFromCluster() != "cluster-b" {
		t.Fatalf("显式 --from 必须优先：%+v", resp)
	}
}

// TestSubmitRefusesWhenFromCannotBeInferred 钉住"推不出来就整批拒绝，不猜方向"：
// 猜错的代价是把批次记到别的集群上——日志、报告与冷却判据都会跟着错。
func TestSubmitRefusesWhenFromCannotBeInferred(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *fixture)
		entry string
		want  string
	}{
		{
			name:  "归属未知（没有身份摘要）",
			setup: func(t *testing.T, f *fixture) { f.onlineAgent(t, testMachineID, testName, "198.51.100.7:45678") },
			entry: testName,
			want:  "cannot infer source cluster",
		},
		{
			name: "未接入（CA 不属于任何登记集群）",
			setup: func(t *testing.T, f *fixture) {
				f.onlineWithIdentity(t, func(id *nodefacts.Identity) { id.CAFingerprint = strings.Repeat("f", 64) })
			},
			entry: testName,
			want:  "cannot infer source cluster",
		},
		{
			name: "身份不齐（join 半途）",
			setup: func(t *testing.T, f *fixture) {
				f.onlineWithIdentity(t, func(id *nodefacts.Identity) { id.ClientCertCN = "" })
			},
			entry: testName,
			want:  "cannot infer source cluster",
		},
		{
			name:  "在线视图里找不到的 node 名",
			setup: func(t *testing.T, f *fixture) { f.onlineWithIdentity(t, nil) },
			entry: "gpu-zzz",
			want:  "not in the online view",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.onlineWithIdentity(t, nil)
			c.setup(t, f)
			f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

			resp, err := f.srv.Submit(context.Background(), &wire.SubmitRequest{
				ToCluster: "cluster-b", Nodes: []string{c.entry}, Actions: []wire.Action{wire.Action_FACTS},
				ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
			})
			if err != nil {
				t.Fatalf("推不出来是「整批拒绝」，不该是 RPC 错误: %v", err)
			}
			if resp.GetAccepted() != 0 || len(resp.GetSkipped()) == 0 {
				t.Fatalf("应当整批拒绝：%+v", resp)
			}
			if !strings.Contains(resp.GetSkipped()[0].GetReason(), c.want) {
				t.Errorf("原因要能照做（缺 %q）：%s", c.want, resp.GetSkipped()[0].GetReason())
			}
			if resp.GetBatchId() != "" || len(f.srv.batches.list()) != 0 {
				t.Error("整批拒绝不该产生批次")
			}
		})
	}
}

// TestSubmitRefusesMixedClustersWithoutFrom：一次提交只记一个方向。
// 一批分属两套集群时推断不出唯一答案——要人按集群分批，或显式写 --from。
func TestSubmitRefusesMixedClustersWithoutFrom(t *testing.T) {
	const otherID = "ffffffffffffffffffffffffffffffff"
	f := newFixtureWith(t, func(cfg *rolecfg.Hub) {
		cfg.Identity.Enrolled = append(cfg.Identity.Enrolled, rolecfg.Node{MachineID: otherID, Name: "gpu-b1"})
	})
	f.onlineWithIdentity(t, nil) // cluster-a
	f.srv.sessions.hello(otherID, "gpu-b1", "198.51.100.8:45678", "0.0.0-test", f.member(func(id *nodefacts.Identity) {
		id.CAFingerprint = strings.Repeat("b", 64) // cluster-b
		id.ProxyUpstreams = []string{"192.0.2.2"}  // 且代理也指着 cluster-b：完整成员，不是搬家中
	}))
	f.srv.sessions.heartbeat(otherID)
	f.srv.sessions.attachChannel(otherID, contract.NewGRPCChannel(nil, "b-placeholder"))
	f.srv.sourceNodes = func(string) (nodeReader, error) { return fakeNodesAbsent{}, nil }

	resp, err := f.srv.Submit(context.Background(), &wire.SubmitRequest{
		ToCluster: "cluster-a", Nodes: []string{testName, "gpu-b1"}, Actions: []wire.Action{wire.Action_FACTS},
		ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		t.Fatalf("Submit 不该以 RPC 错误失败: %v", err)
	}
	if resp.GetAccepted() != 0 {
		t.Fatalf("跨集群的一批必须整批拒绝：%+v", resp)
	}
	if len(resp.GetSkipped()) == 0 || !strings.Contains(resp.GetSkipped()[0].GetReason(), "spans") {
		t.Fatalf("原因要说清「分属两个集群」(spans two clusters)：%+v", resp.GetSkipped())
	}
}

// onlineRealAgent 用**真实拨号**那条路径把一台 agent 摆上来（身份随 Hello 上报），
// 动作流由 fakeHandlers 服务——受理后的批次会真的跑，因此推断的测试必须走这一条，
// 占位流一被派发就崩（那是刻意的：占位流只用于"只看受理"的测试）。
func (f *fixture) onlineRealAgent(t *testing.T, mut func(*nodefacts.Identity)) {
	t.Helper()
	f.onlineRealAgentWith(t, mut, fakeHandlers{})
}

// onlineRealAgentWith 同 onlineRealAgent，但动作实现由调用方给出（例如让 facts 带回一份新身份）。
func (f *fixture) onlineRealAgentWith(t *testing.T, mut func(*nodefacts.Identity), handlers contract.ActionHandler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	kp, certPEM := f.enrolled(t, ctx)
	conn, err := f.dialWithCert(ctx, certPEM, kp)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := wire.NewNodeAgentClient(conn)
	id := f.member(mut)
	req := helloRequest()
	req.Identity = &wire.NodeIdentity{
		CollectedAtUnix: id.CollectedAt.Unix(),
		CaFingerprint:   id.CAFingerprint,
		KubeletConf:     id.KubeletConf,
		ClientCertCn:    id.ClientCertCN,
		ProxyUpstreams:  id.ProxyUpstreams,
	}
	if _, err := client.Hello(ctx, req); err != nil {
		t.Fatalf("Hello 失败: %v", err)
	}
	stream, err := client.ActionChannel(ctx)
	if err != nil {
		t.Fatalf("开动作流失败: %v", err)
	}
	go func() { _ = contract.ServeActionChannel(ctx, stream, handlers) }()
	waitFor(t, func() bool {
		v, ok := f.srv.NodeView(testMachineID)
		return ok && v.HasChannel && contract.DeriveMembership(v.Identity, f.srv.reg).Known()
	}, "等待动作流与身份就绪")
}
