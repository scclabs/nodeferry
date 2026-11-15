package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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
		res := f.srv.readiness(context.Background(), []string{entry}, "cluster-a", []contract.Action{contract.ActionFacts}, false)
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
	res := f.srv.readiness(context.Background(), []string{testName, testName}, "cluster-a", []contract.Action{contract.ActionFacts}, false)
	if len(res.reject) != 1 || len(res.ready) != 0 {
		t.Fatalf("重复条目应当整批拒绝：%+v", res)
	}
	// 空清单。
	if res := f.srv.readiness(context.Background(), nil, "cluster-a", nil, false); len(res.reject) != 1 {
		t.Fatalf("空清单应当整批拒绝: %+v", res.reject)
	}
	// 解析不出来的条目（既不是 id/名字/IP，也没有集群可查）：整批拒绝。
	res = f.srv.readiness(context.Background(), []string{"gpu-a1"}, "cluster-a", []contract.Action{contract.ActionFacts}, false)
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

	res := f.srv.readiness(context.Background(), []string{testName}, "cluster-a", window, false)
	if len(res.ready) != 1 || len(res.skip) != 0 || len(res.reject) != 0 {
		t.Fatalf("源集群里没有这台机器的登记时应当继续（冷却不适用）：%+v", res)
	}
	if len(res.notes) != 1 || !contains(res.notes[0], "冷却不适用") {
		t.Fatalf("冷却不适用这件事要留痕（审计里要能看出为什么没判冷却）：%+v", res.notes)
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
	res := f.srv.readiness(context.Background(), []string{testName}, "cluster-a", window, false)
	if len(res.skip) != 1 || len(res.reject) != 0 || len(res.ready) != 0 {
		t.Fatalf("冷却拦截应当是「按台跳过」：%+v", res)
	}
	if got := res.skip[0].GetReason(); got == "" || !contains(got, "冷却") {
		t.Fatalf("冷却原因要说清判据：%q", got)
	}

	// 2) force_cooling 放行，但**实测值必须留痕**。
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", window, true)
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
	if res := f.srv.readiness(context.Background(), []string{testName}, "cluster-a", window, false); len(res.ready) != 1 {
		t.Fatalf("年龄超过冷却期应当通过：%+v", res)
	}

	// 4) 只读批次不判冷却：即使节点刚搬来、即使集群读不到，facts 也该能跑。
	f.srv.sourceNodes = func(string) (nodeReader, error) { return nil, errors.New("没有登记 kubeconfig") }
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", []contract.Action{contract.ActionFacts}, false)
	if len(res.ready) != 1 || len(res.skip) != 0 {
		t.Fatalf("只读批次不该被冷却拦住：%+v", res)
	}

	// 5) 判据读不到 + 窗口动作 → 按台跳过（读不到不能当通过）。
	res = f.srv.readiness(context.Background(), []string{testName}, "cluster-a", window, false)
	if len(res.skip) != 1 || len(res.ready) != 0 {
		t.Fatalf("判据读不到应当按台跳过：%+v", res)
	}
	if !contains(res.skip[0].GetReason(), "冷却判据读不到") {
		t.Fatalf("原因要说明是判据读不到：%q", res.skip[0].GetReason())
	}

	// 6) 冷却配置为 0 = 关掉这道护栏（此时不该再去读集群）。
	// 换一个"冷却关掉"的 fixture：配置在构造前定好，服务端不会读到一半被改。
	f2 := newFixtureWith(t, func(h *rolecfg.Hub) { h.Limits.Cooldown = rolecfg.Duration(0) })
	f2.onlineAgent(t, testMachineID, testName, "198.51.100.7:45678")
	f2.srv.sourceNodes = func(string) (nodeReader, error) { return nil, errors.New("冷却关掉后不该读集群") }
	if res := f2.srv.readiness(context.Background(), []string{testName}, "cluster-a", window, false); len(res.ready) != 1 {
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
