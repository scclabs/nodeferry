package recover

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/agent/actions"
	"github.com/scclabs/nodeferry/internal/agent/state"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/nodeio"
)

// fakeNode 是"规定的节点"：真实临时文件系统 + 命令表。
//
// 这里的假命令是**宽容的**：只按命令名给一个合理结果，不逐字匹配参数。原因是本文件测的是
// recover 的决策（该不该动手、账怎么记），不是 join 的参数拼装——后者由 actions 包自己的
// 用例逐字钉住。若两处都逐字匹配，join 的参数一改，recover 的用例会先红，掩盖真正的回归。
type fakeNode struct {
	t     *testing.T
	root  string
	calls []string
	// kubeadmErr 非 nil 时模拟 kubeadm join 失败。
	kubeadmErr error
}

func newFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("解析临时根目录失败: %v", err)
	}
	return &fakeNode{t: t, root: root}
}

func (n *fakeNode) node() *nodeio.Env {
	env := &nodeio.Env{Env: &nodefacts.Env{
		Root: n.root,
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			line := strings.TrimSpace(name + " " + strings.Join(args, " "))
			n.calls = append(n.calls, line)
			switch name {
			case "systemctl":
				if len(args) >= 2 && args[0] == "is-active" {
					return "active\n", nil
				}
				return "", nil
			case "kubeadm":
				// 假节点**只认 `kubeadm join`**：其它子命令（例如采集事实时问版本的
				// `kubeadm version -o short`）必须当成无副作用的只读命令。
				// 第一版这里对所有 kubeadm 命令都写 kubelet.conf，于是 Facts 采版本时
				// 把 join 刚改写好的 server: 又覆盖回旧值——看起来像"实现没改写"，
				// 实际是假节点的副作用比真节点大。
				if len(args) == 0 || args[0] != "join" {
					return "v1.32.0\n", nil
				}
				if n.kubeadmErr != nil {
					return "", n.kubeadmErr
				}
				path := filepath.Join(n.root, "etc/kubernetes/kubelet.conf")
				_ = os.MkdirAll(filepath.Dir(path), 0o755)
				_ = os.WriteFile(path, []byte("server: https://192.0.2.11:6443\n"), 0o600)
				return "join ok\n", nil
			case "curl":
				return "ok", nil
			case "hostname":
				return "gpu-a1\n", nil
			case "ss":
				return "LISTEN 0 4096 *:10250 *:*\n", nil
			case "crictl":
				return "abc123\n", nil
			default:
				return "", nil
			}
		},
		LookPath: func(name string) (string, error) {
			switch name {
			case "systemctl", "kubeadm", "curl", "hostname", "ss", "crictl", "openssl", "nft", "ip":
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
	}}
	// 两个跑命令的接缝指向同一份假命令表（见 actions 包的同款说明）。
	env.CaptureRun = env.Run
	return env
}

func (n *fakeNode) write(path, content string) {
	n.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(n.root, path)), 0o755); err != nil {
		n.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.root, path), []byte(content), 0o600); err != nil {
		n.t.Fatal(err)
	}
}

func (n *fakeNode) read(path string) string {
	n.t.Helper()
	data, err := os.ReadFile(filepath.Join(n.root, path))
	if err != nil {
		n.t.Fatal(err)
	}
	return string(data)
}

// writeSpec 按**约定格式**（join-spec.json = contract.JoinSpec 的 JSON）落一份凭据。
// 手写编码而不调用 actions 的写函数，是为了让"格式"这件事也有一个独立证人：
// 两边各自编码的一致性靠这个用例保证，而不是靠共用同一个函数自证。
func (n *fakeNode) writeSpec(spec contract.JoinSpec) {
	n.t.Helper()
	data, err := json.Marshal(spec)
	if err != nil {
		n.t.Fatal(err)
	}
	n.write("/var/lib/nodeferry/join-spec.json", string(data))
}

func spec() contract.JoinSpec {
	return contract.JoinSpec{
		URL:            "192.0.2.11:6443",
		Token:          "abcdef.0123456789abcdef",
		CACertHash:     "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		ServerOverride: "localhost:6443",
	}
}

func optsFor(t *testing.T, n *fakeNode, dryRun bool) Options {
	t.Helper()
	return Options{
		StateDir: filepath.Join(n.root, "var/lib/nodeferry/state"),
		Deps:     actions.Deps{Node: n.node(), Host: "gpu-a1", ToolsDir: "/var/lib/nodeferry"},
		DryRun:   dryRun,
		Now:      func() int64 { return 1700000000 },
	}
}

// TestNoSpecIsNoop 是契约里 recover 的前提：没收到过动作的节点没有可收尾的东西。
func TestNoSpecIsNoop(t *testing.T) {
	n := newFakeNode(t)
	rep, err := Run(context.Background(), optsFor(t, n, false))
	if err != nil {
		t.Fatalf("没有凭据时不该报错: %v", err)
	}
	if !rep.Noop || !strings.Contains(rep.NoopReason, "没有可收尾的东西") {
		t.Fatalf("应报「没有可收尾的东西」: %+v", rep)
	}
	if len(rep.Steps) != 0 || len(n.calls) != 0 {
		t.Fatalf("无事可做时不该执行任何命令: steps=%v calls=%v", rep.Steps, n.calls)
	}
}

// TestNeedsHubForNonJoinActions 锁住"带外通道不擅自改方向/清身份"：
// 账上停着 cutover 时，recover 只报告"需要 hub"，绝不自己动手。
func TestNeedsHubForNonJoinActions(t *testing.T) {
	n := newFakeNode(t)
	o := optsFor(t, n, false)
	j, err := state.Open(o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Record(context.Background(), contract.ActionState{
		ActionID: "batch-1/gpu-a1/cutover", Action: contract.ActionCutover,
		State: contract.StateRunning, UpdatedAtUnix: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	rep, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if len(rep.NeedsHub) != 1 || !strings.Contains(rep.NeedsHub[0], "cutover") {
		t.Fatalf("停在中间的 cutover 应被列为需要 hub: %+v", rep.NeedsHub)
	}
	if !rep.Noop {
		t.Fatal("没有本地凭据时不应执行任何动作")
	}
	if len(n.calls) != 0 {
		t.Fatalf("不该执行命令: %v", n.calls)
	}
}

// TestDryRunWritesNothing 锁住"计划可见、但一个字节都不写"。
func TestDryRunWritesNothing(t *testing.T) {
	n := newFakeNode(t)
	n.writeSpec(spec())
	o := optsFor(t, n, true)

	rep, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("dry-run 不该报错: %v", err)
	}
	if len(rep.Plan) == 0 || !strings.Contains(strings.Join(rep.Plan, " "), "把窗口内的入网做完") {
		t.Fatalf("dry-run 应给出计划: %v", rep.Plan)
	}
	if len(rep.Steps) != 0 {
		t.Fatalf("dry-run 不该执行步骤: %v", rep.Steps)
	}
	if len(n.calls) != 0 {
		t.Fatalf("dry-run 不该执行命令: %v", n.calls)
	}
	if _, err := os.Stat(o.StateDir); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不该创建进度账目录: %v", err)
	}
}

// TestRunCompletesJoinAndRecordsIt 是最核心的一条：带外把入网做完，并把结果落进进度账
// （先落盘、后回执；hub 恢复连接后能从这条上报里对上号）。
func TestRunCompletesJoinAndRecordsIt(t *testing.T) {
	n := newFakeNode(t)
	n.writeSpec(spec())
	o := optsFor(t, n, false)

	rep, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("带外收尾失败: %v", err)
	}
	if len(rep.Steps) != 1 || !rep.Steps[0].OK {
		t.Fatalf("应有一步成功的 join: %+v", rep.Steps)
	}
	if rep.Steps[0].ActionID != "local-recover/gpu-a1/join" {
		t.Fatalf("没有 hub 的 actionId 时应造一个本地命名空间的 id，实际 %q", rep.Steps[0].ActionID)
	}
	if !strings.Contains(n.read("/etc/kubernetes/kubelet.conf"), "https://localhost:6443") {
		t.Fatalf("join 收尾应把 server: 改写成 ServerOverride，实际:\n%s", n.read("/etc/kubernetes/kubelet.conf"))
	}
	if _, err := os.Stat(filepath.Join(n.root, "var/lib/nodeferry/join-spec.json")); !os.IsNotExist(err) {
		t.Fatalf("join 成功后凭据必须被删掉（契约 §3）: %v", err)
	}

	j, err := state.OpenReadOnly(o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	st, ok, err := j.Lookup(context.Background(), "local-recover/gpu-a1/join")
	if err != nil || !ok {
		t.Fatalf("结果必须落进进度账: ok=%v err=%v", ok, err)
	}
	if st.State != contract.StateSucceeded {
		t.Fatalf("账上状态应为 succeeded，实际 %q（result=%s）", st.State, st.Result)
	}
	decoded, err := contract.DecodeResult(contract.ActionJoin, st.Result)
	if err != nil {
		t.Fatalf("结果必须能按契约解码（hub 要读它）: %v", err)
	}
	res, ok := decoded.(contract.JoinResult)
	if !ok {
		t.Fatalf("解码结果类型不对: %T", decoded)
	}
	if !res.KubeletConfGenerated {
		t.Fatalf("kubelet.conf 已生成，结果里应为真: %+v", res)
	}
}

// TestRunReusesHubActionID 锁住幂等键的来源：账上已有 hub 下发的 join 时，
// 带外收尾必须用**同一个** actionId 记账，否则 hub 恢复后会把它当成另一个动作。
func TestRunReusesHubActionID(t *testing.T) {
	n := newFakeNode(t)
	n.writeSpec(spec())
	o := optsFor(t, n, false)

	j, err := state.Open(o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Record(context.Background(), contract.ActionState{
		ActionID: "batch-9/gpu-a1/join", Action: contract.ActionJoin,
		State: contract.StateRunning, UpdatedAtUnix: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	rep, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("带外收尾失败: %v", err)
	}
	if rep.Steps[0].ActionID != "batch-9/gpu-a1/join" {
		t.Fatalf("应复用 hub 的 actionId，实际 %q", rep.Steps[0].ActionID)
	}
	j2, err := state.OpenReadOnly(o.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	if _, ok, _ := j2.Lookup(context.Background(), "batch-9/gpu-a1/join"); !ok {
		t.Fatal("结果应记在 hub 的 actionId 上")
	}
	if pending, _ := j2.Pending(context.Background()); len(pending) != 0 {
		t.Fatalf("收尾之后不该还留着未完成的动作: %+v", pending)
	}
}

// TestFailureIsRecordedAndReturned 锁住失败也要落盘：否则下次带外进来会以为这台机器没动过。
func TestFailureIsRecordedAndReturned(t *testing.T) {
	n := newFakeNode(t)
	n.writeSpec(spec())
	n.kubeadmErr = errors.New("kubeadm join 失败")
	o := optsFor(t, n, false)

	rep, err := Run(context.Background(), o)
	if err == nil {
		t.Fatal("join 失败必须返回错误（运维要知道没成）")
	}
	if len(rep.Steps) != 1 || rep.Steps[0].OK {
		t.Fatalf("应记录一步失败的 join: %+v", rep.Steps)
	}
	if _, statErr := os.Stat(filepath.Join(n.root, "var/lib/nodeferry/join-spec.json")); statErr != nil {
		t.Fatalf("失败时凭据必须留着（可重试）: %v", statErr)
	}

	j, openErr := state.OpenReadOnly(o.StateDir)
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer j.Close()
	st, ok, lookErr := j.Lookup(context.Background(), "local-recover/gpu-a1/join")
	if lookErr != nil || !ok {
		t.Fatalf("失败也必须落盘: ok=%v err=%v", ok, lookErr)
	}
	if st.State != contract.StateFailed || !strings.Contains(string(st.Result), "kubeadm join 失败") {
		t.Fatalf("失败记录应带错误文本: state=%q result=%q", st.State, st.Result)
	}
}

func TestEmptyStateDirRejected(t *testing.T) {
	if _, err := Run(context.Background(), Options{}); err == nil {
		t.Fatal("不知道账本在哪时必须报错")
	}
}

// TestNoHubCalls 锁住"不碰 hub"：整个收尾过程里没有任何命令试图连集群 API 或 hub。
// 这是带外路径的前提（hub 不可达），一旦有人"顺手加个健康检查"，这里会红。
func TestNoHubCalls(t *testing.T) {
	n := newFakeNode(t)
	n.writeSpec(spec())
	if _, err := Run(context.Background(), optsFor(t, n, false)); err != nil {
		t.Fatal(err)
	}
	for _, call := range n.calls {
		// 判据按"命令名"与"几条明确的 hub/k8s 通路"来写，而不是拿裸子串去比：
		// ToolsDir 本身就长成 /var/lib/nodeferry，拿 "nodeferry" 做子串会把正常的
		// 节点本地命令（du/df 之类）全判成违规。
		name := strings.Fields(call)[0]
		if name == "kubectl" || name == "nodeferry" {
			t.Fatalf("带外收尾不该调用会连集群/hub 的命令: %q", call)
		}
		for _, banned := range []string{"hub.sock", "grpc", "--kubeconfig"} {
			if strings.Contains(call, banned) {
				t.Fatalf("带外收尾不该碰 hub/集群 API: %q", call)
			}
		}
	}
}
