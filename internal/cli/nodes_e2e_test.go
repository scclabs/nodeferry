package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/wire"
)

// `nodes` 是点查/筛候选的命令，因此它的测试必须走**真实链路**：真实的 unix socket、
// 真的 gRPC 提交面、真的参数解析、真的退出码。只测渲染函数的话，"退 2 还是退 1"
// 这类只有退出码能表达的东西全都不在里面——而那正是脚本唯一看得到的东西。

// nodesSubmitFace 是一个答 Status 的提交面，并记下收到的请求（为了断言 with_movable）。
type nodesSubmitFace struct {
	wire.UnimplementedHubSubmitServer
	resp *wire.StatusResponse
	// gotWithMovable 记下调用方有没有要求"判可迁移"。
	gotWithMovable *bool
	err            error
}

func (s *nodesSubmitFace) Status(_ context.Context, req *wire.StatusRequest) (*wire.StatusResponse, error) {
	v := req.GetWithMovable()
	s.gotWithMovable = &v
	if s.err != nil {
		return nil, s.err
	}
	return s.resp, nil
}

// startNodesFace 在 sock 上起一个真的提交面，并把执行机配置写进 $HOME。
func startNodesFace(t *testing.T, face *nodesSubmitFace) {
	t.Helper()
	dir := roleHome(t)
	sock := shortSock(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), `
clusters:
  - name: maas
    controlPlanes: [192.0.2.11]
    caFingerprint: 1111111111111111111111111111111111111111111111111111111111111111
  - name: mlops
    controlPlanes: [192.0.2.21]
    caFingerprint: 2222222222222222222222222222222222222222222222222222222222222222
socket: `+sock+`
`)
	stop := startSubmitFaceWith(t, sock, face)
	t.Cleanup(stop)
}

// nodesFixture 造一套"两台 maas、一台 mlops 可迁移、一台 mlops 判据读不到"的在线视图。
func nodesFixture() *wire.StatusResponse {
	resp := &wire.StatusResponse{HubVersion: "0.0.0-test", HubStartedUnix: 1700000000}
	add := func(n *wire.NodeStatus) { resp.Nodes = append(resp.Nodes, n) }

	a1 := node("cn01", "m1", "maas", string(contract.MembershipAssigned))
	// cn01 在跑的批次里：不能搬。
	a1.Movable, a1.MovableReason = hub.MovableNo, "this node is in the current batch (cannot be resubmitted while the batch lock is held)"
	a2 := node("cn02", "m2", "maas", string(contract.MembershipAssigned))
	a2.Movable, a2.MovableReason = hub.MovableYes, "complete maas member; cooldown passed (source cluster Node age ≥ 2h)"
	b1 := node("cn03", "m3", "mlops", string(contract.MembershipAssigned))
	b1.Movable, b1.MovableReason = hub.MovableYes, "complete mlops member; cooldown passed (source cluster Node age ≥ 2h)"
	b2 := node("cn04", "m4", "mlops", string(contract.MembershipAssigned))
	b2.Movable, b2.MovableReason = hub.MovableUnknown, "cooling check unreadable (needs mlops cluster API)"
	un := node("cn05", "m5", "", string(contract.MembershipUnassigned))
	un.Movable, un.MovableReason = hub.MovableNo, "membership is not complete (not attached)"
	add(a1)
	add(a2)
	add(b1)
	add(b2)
	add(un)
	return resp
}

// runNodesCmd 跑一次 nodes 命令并返回 stdout/stderr/错误。
func runNodesCmd(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	app := NewApp()
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	app.Out, app.ErrOut = out, errOut
	root := app.NewRootCmd()
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs(append([]string{"nodes"}, args...))
	err := root.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

func TestNodesAsksHubForMovable(t *testing.T) {
	// 只有 nodes 要求判定（status 不要求）：判据里有一条要读集群 API，
	// 这个开关就是"资产视图慢一点、status 快一点"的分界。
	face := &nodesSubmitFace{resp: nodesFixture()}
	startNodesFace(t, face)

	if _, _, err := runNodesCmd(t); err != nil {
		t.Fatalf("nodes must not fail: %v", err)
	}
	if face.gotWithMovable == nil || !*face.gotWithMovable {
		t.Fatalf("nodes must require with_movable=true (got %v)", face.gotWithMovable)
	}
}

func TestNodesColumnsAndSummary(t *testing.T) {
	face := &nodesSubmitFace{resp: nodesFixture()}
	startNodesFace(t, face)

	out, _, err := runNodesCmd(t, "--movable")
	if err != nil {
		t.Fatalf("nodes --movable must not fail: %v", err)
	}
	// With a filter: one line says what was selected, one line gives the overall distribution (otherwise "filtered 2" would look like the total).
	if !strings.Contains(out, "filtered 2 (maas 1 / mlops 1); movable 2") {
		t.Errorf("summary line is wrong:\n%s", out)
	}
	if !strings.Contains(out, "all 5 (maas 2 / mlops 2 / unassigned 1)") {
		t.Errorf("filtered output must include the overall distribution:\n%s", out)
	}
	for _, want := range []string{"name", "cluster", "movable", "reason", "cn02", "movable"} {
		if !strings.Contains(out, want) {
			t.Errorf("output should contain %q:\n%s", want, out)
		}
	}
	// Unknown is not movable: cn04 must not appear in the --movable table.
	if strings.Contains(out, "cn04") {
		t.Errorf("--movable must not include \"unknown\" entries:\n%s", out)
	}
}

func TestNodesPointQuery(t *testing.T) {
	face := &nodesSubmitFace{resp: nodesFixture()}
	startNodesFace(t, face)

	out, _, err := runNodesCmd(t, "cn03")
	if err != nil {
		t.Fatalf("lookup of cn03 must not fail: %v", err)
	}
	if !strings.Contains(out, "cn03") || strings.Contains(out, "cn01") {
		t.Errorf("lookup should return only cn03:\n%s", out)
	}

	// 点查未命中 = 失败（退 1）：脚本里 `nodes cn99 --plain` 拿到空输出却退 0，
	// 会把打错的名字伪装成"这台不在集群里"。
	out, errOut, err := runNodesCmd(t, "cn99")
	code, ok := exitcode.Of(err)
	if !ok || code != exitcode.Failure {
		t.Fatalf("a lookup miss should exit 1, got code=%d ok=%v err=%v", code, ok, err)
	}
	if !strings.Contains(errOut, "cn99") {
		t.Errorf("missed entries must be named on stderr:\n%s", errOut)
	}
	if strings.Contains(out, "cn03") {
		t.Errorf("a lookup miss must not print other nodes:\n%s", out)
	}
}

func TestNodesUnknownClusterIsUsageError(t *testing.T) {
	// --in 打错集群名是最难发现的错误（筛出空看起来跟"这台没有"一模一样），
	// 因此它必须是用法错误（退 2），而不是"筛出空、退 0"。
	face := &nodesSubmitFace{resp: nodesFixture()}
	startNodesFace(t, face)

	_, _, err := runNodesCmd(t, "--in", "mlop")
	code, ok := exitcode.Of(err)
	if !ok || code != exitcode.Usage {
		t.Fatalf("an unknown cluster name should exit 2, got code=%d ok=%v err=%v", code, ok, err)
	}
	if err == nil || !strings.Contains(err.Error(), "maas") || !strings.Contains(err.Error(), "mlops") {
		t.Fatalf("the error must list the available cluster names, got %v", err)
	}
}

func TestNodesEmptyFilterIsSuccess(t *testing.T) {
	// "筛出来是空的"是正常结果（退 0）：mlops 里没有可迁移的机器不是错误。
	resp := &wire.StatusResponse{HubVersion: "0.0.0-test"}
	b1 := node("cn03", "m3", "mlops", string(contract.MembershipAssigned))
	b1.Movable, b1.MovableReason = hub.MovableNo, "agent is offline (last heartbeat 2026-11-17T10:00:00Z)"
	resp.Nodes = append(resp.Nodes, b1)
	face := &nodesSubmitFace{resp: resp}
	startNodesFace(t, face)

	out, errOut, err := runNodesCmd(t, "--in", "mlops", "--movable", "--plain")
	if err != nil {
		t.Fatalf("an empty filter result must not fail: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("--plain stdout must contain only manifest entries, got %q", out)
	}
	if !strings.Contains(errOut, "0") {
		t.Errorf("an empty filter result must say so on stderr:\n%s", errOut)
	}
}

func TestNodesPlainIsAPasteReadyList(t *testing.T) {
	face := &nodesSubmitFace{resp: nodesFixture()}
	startNodesFace(t, face)

	out, errOut, err := runNodesCmd(t, "--in", "mlops", "--movable", "--plain")
	if err != nil {
		t.Fatalf("nodes --plain must not fail: %v", err)
	}
	if out != "cn03\n" {
		t.Fatalf("--plain output = %q, want \"cn03\\n\" (one node per line)", out)
	}
	// 注释在 stderr，而且注释里给了"细看 --why"的下一步。
	if !strings.Contains(errOut, "#") || !strings.Contains(errOut, "--why") {
		t.Errorf("stderr should be human-readable comments:\n%s", errOut)
	}
	// 真的当成 move 的清单读一遍：这份输出是拿去干活的。
	path := filepath.Join(t.TempDir(), "nodes.txt")
	if err := os.WriteFile(path, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := readNodeList(path)
	if err != nil {
		t.Fatalf("--plain output must be readable by `move --nodes`: %v", err)
	}
	if len(entries) != 1 || entries[0] != "cn03" {
		t.Fatalf("manifest entries = %v, want [cn03]", entries)
	}
}

func TestNodesWhyAndPlainTogether(t *testing.T) {
	face := &nodesSubmitFace{resp: nodesFixture()}
	startNodesFace(t, face)

	// --why 与 --plain 同时给：stdout 仍是干净清单，依据不混进去（否则清单就废了）。
	out, _, err := runNodesCmd(t, "--in", "maas", "--why", "--plain")
	if err != nil {
		t.Fatalf("nodes --why --plain must not fail: %v", err)
	}
	if strings.Contains(out, "identity=") {
		t.Fatalf("with --plain, the reasons must not leak into stdout (they would be read as manifest entries):\n%s", out)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, "=") || strings.Contains(line, "｜") {
			t.Errorf("stdout contains non-entry content: %q", line)
		}
	}
}

func TestNodesExplainsAnEmptyMovableSelection(t *testing.T) {
	// 高峰期的真实现场：`nodes --in mlops --movable` 打出「筛出 0 台」，而上一行写着「mlops 2」。
	// 没有解释的话，人会以为工具坏了或数据没同步——而真正要的信息恰恰是「为什么一台都不行」。
	face := &nodesSubmitFace{resp: nodesFixture()}
	startNodesFace(t, face)

	// cn04 是 mlops 的完整成员，但冷却判据读不到 → 不算可迁移（unknown）。
	out, _, err := runNodesCmd(t, "cn04", "--movable")
	if err != nil {
		t.Fatalf("looking up an unknown node must not fail: %v", err)
	}
	if !strings.Contains(out, "passed the movable check") {
		t.Fatalf("an empty filter result must explain why:\n%s", out)
	}
	if !strings.Contains(out, "cooling check unreadable") || !strings.Contains(out, "cn04") {
		t.Fatalf("the explanation must give a reason per node:\n%s", out)
	}

	// `--plain`：解释只能走 stderr，stdout 保持是（空的）清单。
	out, errOut, err := runNodesCmd(t, "cn04", "--movable", "--plain")
	if err != nil {
		t.Fatalf("looking up an unknown node must not fail: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("--plain stdout must remain an empty manifest, got %q", out)
	}
	if !strings.Contains(errOut, "passed the movable check") {
		t.Fatalf("with --plain, the explanation must go to stderr:\n%s", errOut)
	}

	// 不判可迁移时不解释（没要求判定，就没有「为什么没通过」这回事）。
	out, _, _ = runNodesCmd(t, "cn04")
	if strings.Contains(out, "none of these") {
		t.Fatalf("the movable explanation must not appear when movable was not requested:\n%s", out)
	}
}
