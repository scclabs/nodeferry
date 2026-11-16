package lifecycle

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// 这一组测试盯的是 `agent doctor`：体检该发现的要发现、不该动的不要动、
// "没查"与"查过没问题"必须分得开。

// doctorFixture 造一台"已经装好并在跑"的节点：复用安装那套夹具，
// 因为体检本来就是对安装结果做检查。
func doctorFixture(t *testing.T) (*agentFixture, *agentRunner) {
	t.Helper()
	f := newAgentFixture(t)
	pki := filepath.Dir(f.certPath)
	run := &agentRunner{certOn: func() {
		// 真实入网会写这三样：agent 证书、私钥，以及从凭据里落下来的信任锚。
		// 证书按 identity 层的规则写 0644（证书公开分发，秘密是私钥）——夹具要照着真实行为造，
		// 否则体检的期望会漂到"证书也必须 0600"上去（真机 2026-11-15 正是这么漂的）。
		_ = os.WriteFile(f.certPath, []byte("cert"), 0o644)
		_ = os.WriteFile(filepath.Join(pki, "agent.key"), []byte("key"), 0o600)
		_ = os.WriteFile(filepath.Join(pki, "hub-ca.crt"), []byte("ca"), 0o644)
	}}
	if _, err := AgentInstallLocal(context.Background(), f.opts(run)); err != nil {
		t.Fatalf("夹具安装失败: %v", err)
	}
	return f, run
}

func (f *agentFixture) doctorOpts(run Runner) DoctorOptions {
	return DoctorOptions{
		Paths:    f.paths,
		UnitDir:  f.unitDir,
		SelfPath: filepath.Join(f.home, ".nodeferry", "bin", systemd.BinaryName),
		Runner:   run,
	}
}

func checkState(d *DoctorLocal, name string) (string, bool) {
	for _, c := range d.Checks {
		if c.Name == name {
			return c.State, true
		}
	}
	return "", false
}

func TestAgentDoctorLocalHealthyNode(t *testing.T) {
	f, run := doctorFixture(t)
	res, err := AgentDoctorLocal(context.Background(), f.doctorOpts(run))
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if res.Failed() {
		t.Fatalf("这台节点应当是健康的，却有失败项：%s", res.Text())
	}
	if res.MachineID != f.machineID {
		t.Errorf("machine-id 应当是本机的那一份：want %s got %s", f.machineID, res.MachineID)
	}
	for _, name := range []string{"machine identity", "config", "project root", "enrollment credential", "agent private key", "service"} {
		if _, ok := checkState(res, name); !ok {
			t.Errorf("缺了检查项 %q：%s", name, res.Text())
		}
	}
	// 服务在跑：接入自检必须是 skip（不是 ok）——把没查的东西说成好的最误事。
	if state, ok := checkState(res, "enrollment self-check"); !ok || state != StepSkipped {
		t.Errorf("服务在跑时接入自检应当记 skip，得到 %q（%s）", state, res.Text())
	}
	if !strings.Contains(res.Text(), "skip") {
		t.Errorf("人读输出要能看出有项目被跳过：%s", res.Text())
	}
}

func TestAgentDoctorLocalFindsLoosePermissions(t *testing.T) {
	f, run := doctorFixture(t)
	enroll := filepath.Join(f.home, ".nodeferry", "enroll.yaml")
	if err := os.Chmod(enroll, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := AgentDoctorLocal(context.Background(), f.doctorOpts(run))
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if !res.Failed() {
		t.Fatal("凭据是 0644（同机任何用户都能拿走身份）必须报问题")
	}
	state, ok := checkState(res, "enrollment credential")
	if !ok || state != StepFailed {
		t.Errorf("入网凭据那一项应当失败，得到 %q", state)
	}
	if !strings.Contains(res.Text(), "0600") {
		t.Errorf("报问题时要写清该改成什么权限：%s", res.Text())
	}
}

// TestAgentDoctorLocalAcceptsCertificateModeButNotLooseKey 钉住"秘密 0600、证书 0644"这条判据：
// 证书 0644 是**正常**（identity 就这么写），私钥 0644 才是问题。两者必须分得开，
// 否则一台健康节点会永远挂着一条修不掉的 FAIL。
func TestAgentDoctorLocalAcceptsCertModeButNotLooseKey(t *testing.T) {
	f, run := doctorFixture(t)
	res, err := AgentDoctorLocal(context.Background(), f.doctorOpts(run))
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if state, _ := checkState(res, "agent certificate"); state != StepDone {
		t.Errorf("证书 0644 是正常的，不该报问题，得到 %q（%s）", state, res.Text())
	}
	if state, _ := checkState(res, "agent private key"); state != StepDone {
		t.Errorf("私钥 0600 应当通过，得到 %q", state)
	}

	loose, looseRun := doctorFixture(t)
	if err := os.Chmod(filepath.Join(filepath.Dir(loose.certPath), "agent.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = AgentDoctorLocal(context.Background(), loose.doctorOpts(looseRun))
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	state, ok := checkState(res, "agent private key")
	if !ok || state != StepFailed {
		t.Errorf("私钥 0644 必须报问题（那才是能冒用身份的钥匙），得到 %q（%s）", state, res.Text())
	}
}

func TestAgentDoctorLocalRunsSelfCheckWhenServiceStopped(t *testing.T) {
	f, run := doctorFixture(t)
	stopped := &agentRunner{} // 服务没在跑
	res, err := AgentDoctorLocal(context.Background(), f.doctorOpts(stopped))
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if state, _ := checkState(res, "service"); state != StepFailed {
		t.Errorf("服务没在跑应当报问题，得到 %q", state)
	}
	if state, _ := checkState(res, "enrollment self-check"); state != StepDone {
		t.Errorf("服务没在跑时应当真的连一次 hub（记 done），得到 %q（%s）", state, res.Text())
	}
	if !stopped.has(f.doctorOpts(stopped).SelfPath, "agent", "run") {
		t.Error("接入自检要跑的就是节点上那份二进制")
	}
	if !run.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("体检不该重启服务——它是只读的")
	}
}

func TestAgentDoctorLocalMissingBinary(t *testing.T) {
	f, run := doctorFixture(t)
	opts := f.doctorOpts(run)
	opts.SelfPath = filepath.Join(f.home, "nope", systemd.BinaryName)
	res, err := AgentDoctorLocal(context.Background(), opts)
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if state, _ := checkState(res, "enrollment self-check"); state != StepFailed {
		t.Errorf("找不到二进制应当报问题，得到 %q", state)
	}
}

func TestParseDoctorLocalRejectsBrokenOutput(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"空输出", ""},
		{"不是 JSON", "体检通过，一切正常\n"},
		{"没有检查项", `{"machineId":"0123456789abcdef0123456789abcdef","checks":[]}`},
		{"状态不认识", `{"machineId":"0123456789abcdef0123456789abcdef","checks":[{"name":"service","state":"maybe"}]}`},
	}
	for _, c := range cases {
		if _, err := ParseDoctorLocal(c.in); err == nil {
			t.Errorf("%s：应当报错，但通过了", c.name)
		}
	}
	ok := `{"machineId":"0123456789abcdef0123456789abcdef","checks":[{"name":"service","state":"failed","reason":"not running"}]}`
	parsed, err := ParseDoctorLocal(ok)
	if err != nil {
		t.Fatalf("合法结论应当解析成功: %v", err)
	}
	if !parsed.Failed() || parsed.MachineID == "" {
		t.Errorf("解析结果不对：%+v", parsed)
	}
}

func TestDoctorLocalJSONRoundTrip(t *testing.T) {
	src := &DoctorLocal{
		MachineID: "0123456789abcdef0123456789abcdef",
		Checks: []Check{
			{Name: "service", State: StepDone, Reason: "running"},
			{Name: "enrollment self-check", State: StepSkipped, Reason: "service running"},
		},
	}
	out, err := src.JSON()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseDoctorLocal(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Checks) != 2 || parsed.Checks[0].Name != "service" || parsed.Checks[1].State != StepSkipped {
		t.Errorf("往返不一致：%+v", parsed)
	}
}

// doctorNode 假装一台节点：回一段固定的 stdout（或一个错误）。
type doctorNode struct {
	out      string
	err      error
	mu       sync.Mutex
	commands [][]string
}

func (n *doctorNode) Run(_ context.Context, argv []string) (string, error) {
	n.mu.Lock()
	n.commands = append(n.commands, append([]string(nil), argv...))
	n.mu.Unlock()
	return n.out, n.err
}

func (n *doctorNode) RunStdin(_ context.Context, argv []string, _ []byte) (string, error) {
	return n.Run(context.Background(), argv)
}

func (n *doctorNode) Push(context.Context, string, string) error { return nil }

func (n *doctorNode) ran(prefix ...string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.commands {
		if len(c) < len(prefix) {
			continue
		}
		ok := true
		for i, p := range prefix {
			if c[i] != p {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func TestAgentDoctorParsesRemoteChecks(t *testing.T) {
	node := &doctorNode{out: `{"machineId":"0123456789abcdef0123456789abcdef","checks":[{"name":"service","state":"done","reason":"running"}]}` + "\n"}
	res, err := AgentDoctor(context.Background(), DoctorRunOptions{
		Targets:    []string{"cn-1"},
		NodeBinary: "/root/.nodeferry/bin/nodeferry",
		OpenNode:   func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if res.Failed() || res.Unreachable() {
		t.Errorf("健康的节点不该报失败：%+v", res.Nodes[0])
	}
	if !node.ran("/root/.nodeferry/bin/nodeferry", "agent", "doctor", "--local") {
		t.Errorf("执行机要调的就是节点本机那条命令：%v", node.commands)
	}
	if res.Nodes[0].MachineID == "" || res.Nodes[0].Started.IsZero() || res.Nodes[0].Finished.IsZero() {
		t.Errorf("报告要的字段不能空：%+v", res.Nodes[0])
	}
}

func TestAgentDoctorTreatsMissingBinaryAsFinding(t *testing.T) {
	notFound := commandError([]string{"nodeferry", "agent", "doctor", "--local"}, "sh: nodeferry: not found",
		errors.New("exit status 127"))
	res, err := AgentDoctor(context.Background(), DoctorRunOptions{
		Targets:  []string{"cn-1"},
		OpenNode: func(string) NodeSession { return &doctorNode{err: notFound} },
	})
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if !res.Nodes[0].NotInstalled {
		t.Error("命令找不到 = 这台机器没装（要人去装），不是工具故障")
	}
	if res.Nodes[0].Unreachable {
		t.Error("没装不是连不上：SSH 是通的")
	}
	if !res.Failed() || res.Unreachable() {
		t.Errorf("没装应当算问题（退 1），不算连不上（退 5）")
	}
}

func TestAgentDoctorMarksUnreachableNode(t *testing.T) {
	dead := exitcode.Wrap(exitcode.NodeUnreachable, errors.New("ssh: connect to host cn-2: No route to host"))
	res, err := AgentDoctor(context.Background(), DoctorRunOptions{
		Targets:  []string{"cn-2"},
		OpenNode: func(string) NodeSession { return &doctorNode{err: dead} },
	})
	if err != nil {
		t.Fatalf("体检失败: %v", err)
	}
	if !res.Unreachable() || res.Nodes[0].NotInstalled {
		t.Errorf("连不上要单独记：%+v", res.Nodes[0])
	}
}

func TestAgentDoctorDryRunTouchesNothing(t *testing.T) {
	node := &doctorNode{}
	res, err := AgentDoctor(context.Background(), DoctorRunOptions{
		Targets:  []string{"cn-1"},
		DryRun:   true,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("dry-run 失败: %v", err)
	}
	if len(node.commands) != 0 {
		t.Errorf("dry-run 不该碰节点：%v", node.commands)
	}
	if res.Nodes[0].Checks[0].State != StepSkipped {
		t.Errorf("dry-run 的结论应当是 skip：%+v", res.Nodes[0])
	}
}

// 编译期确认 *exec.ExitError 的分支真的可达（exitCode 依赖它）。
func TestExitCodeReadsRealExitStatus(t *testing.T) {
	err := exec.Command("sh", "-c", "exit 3").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Skip("本机 sh 不可用，跳过")
	}
	if got := exitCode(commandError([]string{"systemctl", "status"}, "inactive", err)); got != 3 {
		t.Errorf("退出码应当被读出来，得到 %d", got)
	}
}
