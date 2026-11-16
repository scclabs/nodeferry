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
		t.Fatalf("fixture install failed: %v", err)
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
		t.Fatalf("doctor failed: %v", err)
	}
	if res.Failed() {
		t.Fatalf("this node should be healthy but has failed checks：%s", res.Text())
	}
	if res.MachineID != f.machineID {
		t.Errorf("machine-id should be the local one：want %s got %s", f.machineID, res.MachineID)
	}
	for _, name := range []string{"machine identity", "config", "project root", "enrollment credential", "agent private key", "service"} {
		if _, ok := checkState(res, name); !ok {
			t.Errorf("missing check %q：%s", name, res.Text())
		}
	}
	// 服务在跑：接入自检必须是 skip（不是 ok）——把没查的东西说成好的最误事。
	if state, ok := checkState(res, "enrollment self-check"); !ok || state != StepSkipped {
		t.Errorf("enroll self-check should be recorded as skip while the service is running, got %q（%s）", state, res.Text())
	}
	if !strings.Contains(res.Text(), "skip") {
		t.Errorf("human-readable output should show skipped items：%s", res.Text())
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
		t.Fatalf("doctor failed: %v", err)
	}
	if !res.Failed() {
		t.Fatal("credential at 0644 (any local user can take the identity) must be reported")
	}
	state, ok := checkState(res, "enrollment credential")
	if !ok || state != StepFailed {
		t.Errorf("enrollment credential check should fail, got %q", state)
	}
	if !strings.Contains(res.Text(), "0600") {
		t.Errorf("the report must say what permission to set：%s", res.Text())
	}
}

// TestAgentDoctorLocalAcceptsCertificateModeButNotLooseKey 钉住"秘密 0600、证书 0644"这条判据：
// 证书 0644 是**正常**（identity 就这么写），私钥 0644 才是问题。两者必须分得开，
// 否则一台健康节点会永远挂着一条修不掉的 FAIL。
func TestAgentDoctorLocalAcceptsCertModeButNotLooseKey(t *testing.T) {
	f, run := doctorFixture(t)
	res, err := AgentDoctorLocal(context.Background(), f.doctorOpts(run))
	if err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	if state, _ := checkState(res, "agent certificate"); state != StepDone {
		t.Errorf("cert at 0644 is normal and should not be reported, got %q（%s）", state, res.Text())
	}
	if state, _ := checkState(res, "agent private key"); state != StepDone {
		t.Errorf("private key at 0600 should pass, got %q", state)
	}

	loose, looseRun := doctorFixture(t)
	if err := os.Chmod(filepath.Join(filepath.Dir(loose.certPath), "agent.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = AgentDoctorLocal(context.Background(), loose.doctorOpts(looseRun))
	if err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	state, ok := checkState(res, "agent private key")
	if !ok || state != StepFailed {
		t.Errorf("private key at 0644 must be reported (that is the key that can impersonate the identity), got %q（%s）", state, res.Text())
	}
}

func TestAgentDoctorLocalRunsSelfCheckWhenServiceStopped(t *testing.T) {
	f, run := doctorFixture(t)
	stopped := &agentRunner{} // 服务没在跑
	res, err := AgentDoctorLocal(context.Background(), f.doctorOpts(stopped))
	if err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	if state, _ := checkState(res, "service"); state != StepFailed {
		t.Errorf("stopped service should report a problem, got %q", state)
	}
	if state, _ := checkState(res, "enrollment self-check"); state != StepDone {
		t.Errorf("when the service is not running it should really contact the hub once (record done), got %q（%s）", state, res.Text())
	}
	if !stopped.has(f.doctorOpts(stopped).SelfPath, "agent", "run") {
		t.Error("the enroll self-check must run the on-node binary")
	}
	if !run.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("doctor should not restart the service; it is read-only")
	}
}

func TestAgentDoctorLocalMissingBinary(t *testing.T) {
	f, run := doctorFixture(t)
	opts := f.doctorOpts(run)
	opts.SelfPath = filepath.Join(f.home, "nope", systemd.BinaryName)
	res, err := AgentDoctorLocal(context.Background(), opts)
	if err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	if state, _ := checkState(res, "enrollment self-check"); state != StepFailed {
		t.Errorf("missing binary should report a problem, got %q", state)
	}
}

func TestParseDoctorLocalRejectsBrokenOutput(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty output", ""},
		{"not JSON", "doctor passed, all good\n"},
		{"no checks", `{"machineId":"0123456789abcdef0123456789abcdef","checks":[]}`},
		{"unknown state", `{"machineId":"0123456789abcdef0123456789abcdef","checks":[{"name":"service","state":"maybe"}]}`},
	}
	for _, c := range cases {
		if _, err := ParseDoctorLocal(c.in); err == nil {
			t.Errorf("%s：should error but passed", c.name)
		}
	}
	ok := `{"machineId":"0123456789abcdef0123456789abcdef","checks":[{"name":"service","state":"failed","reason":"not running"}]}`
	parsed, err := ParseDoctorLocal(ok)
	if err != nil {
		t.Fatalf("valid verdict should parse: %v", err)
	}
	if !parsed.Failed() || parsed.MachineID == "" {
		t.Errorf("parse result wrong：%+v", parsed)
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
		t.Errorf("round trip mismatch：%+v", parsed)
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
		t.Fatalf("doctor failed: %v", err)
	}
	if res.Failed() || res.Unreachable() {
		t.Errorf("healthy node should not report failure：%+v", res.Nodes[0])
	}
	if !node.ran("/root/.nodeferry/bin/nodeferry", "agent", "doctor", "--local") {
		t.Errorf("the executor should call exactly the on-node command：%v", node.commands)
	}
	if res.Nodes[0].MachineID == "" || res.Nodes[0].Started.IsZero() || res.Nodes[0].Finished.IsZero() {
		t.Errorf("report fields must not be empty：%+v", res.Nodes[0])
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
		t.Fatalf("doctor failed: %v", err)
	}
	if !res.Nodes[0].NotInstalled {
		t.Error("command not found = machine not installed (a human must install it), not a tool failure")
	}
	if res.Nodes[0].Unreachable {
		t.Error("not installed is not unreachable: SSH works")
	}
	if !res.Failed() || res.Unreachable() {
		t.Errorf("not installed should count as a problem (exit 1), not unreachable (exit 5)")
	}
}

func TestAgentDoctorMarksUnreachableNode(t *testing.T) {
	dead := exitcode.Wrap(exitcode.NodeUnreachable, errors.New("ssh: connect to host cn-2: No route to host"))
	res, err := AgentDoctor(context.Background(), DoctorRunOptions{
		Targets:  []string{"cn-2"},
		OpenNode: func(string) NodeSession { return &doctorNode{err: dead} },
	})
	if err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	if !res.Unreachable() || res.Nodes[0].NotInstalled {
		t.Errorf("unreachable must be recorded separately：%+v", res.Nodes[0])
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
		t.Fatalf("dry-run failed: %v", err)
	}
	if len(node.commands) != 0 {
		t.Errorf("dry-run should not touch the node：%v", node.commands)
	}
	if res.Nodes[0].Checks[0].State != StepSkipped {
		t.Errorf("dry-run verdict should be skip：%+v", res.Nodes[0])
	}
}

// 编译期确认 *exec.ExitError 的分支真的可达（exitCode 依赖它）。
func TestExitCodeReadsRealExitStatus(t *testing.T) {
	err := exec.Command("sh", "-c", "exit 3").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Skip("local sh unavailable, skipping")
	}
	if got := exitCode(commandError([]string{"systemctl", "status"}, "inactive", err)); got != 3 {
		t.Errorf("exit code should be read, got %d", got)
	}
}
