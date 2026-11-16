package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/payload"
)

// 这一组测试盯的是 `agent install` 的**编排**（执行机侧那一半）：
// 登记顺序与"一批一次重启"、一次失败不停、连不上与执行失败分开、幂等与 dry-run 不动手。
//
// 两处替身：假节点会话（SSH 的接缝，CI 里没有可连的机器）与假 HubAccess（不去动执行机上
// 真的 nodeferry.yaml 与真的 systemd）。被测的是四轮之间的顺序与判定，那正是真机上看不见的部分。

// machineIDFor 造第 i 台机器的 machine-id（32 位十六进制，形如真机）。
func machineIDFor(i int) string { return fmt.Sprintf("%032x", i+1) }

// fakeNode 假装一台节点：它记账收到的命令与 stdin，并按"节点本机"的契约回话。
type fakeNode struct {
	host string
	// sha 是节点侧 `sha256sum` 的回答（默认与执行机一致；改成别的值就能测"传坏了"）。
	sha string
	// probe / after 是两次自报（探测时与装完之后）。
	probe Probe
	after Probe
	// unreachable 非空时所有命令都返回它（模拟 SSH 连不上）。
	unreachable error
	// installErr 非空时安装那一步失败（模拟节点上执行失败）。
	installErr error

	mu       sync.Mutex
	commands [][]string
	pushed   []string
	stdins   [][]byte
}

func (n *fakeNode) Run(_ context.Context, argv []string) (string, error) {
	n.mu.Lock()
	n.commands = append(n.commands, append([]string(nil), argv...))
	n.mu.Unlock()
	if n.unreachable != nil {
		return "", n.unreachable
	}
	if len(argv) == 0 {
		return "", errors.New("empty command")
	}
	switch {
	case argv[0] == "sha256sum":
		return n.sha + "  " + argv[1], nil
	case argv[0] == "rm" || argv[0] == "chmod":
		return "", nil
	case len(argv) > 2 && argv[1] == "agent" && argv[2] == "install" && contains(argv, "--dry-run"):
		return n.probe.Text(), nil
	}
	return "", nil
}

func (n *fakeNode) RunStdin(ctx context.Context, argv []string, stdin []byte) (string, error) {
	n.mu.Lock()
	n.commands = append(n.commands, append([]string(nil), argv...))
	n.stdins = append(n.stdins, append([]byte(nil), stdin...))
	n.mu.Unlock()
	if n.installErr != nil {
		return "", n.installErr
	}
	if n.unreachable != nil {
		return "", n.unreachable
	}
	return n.after.Text(), nil
}

func (n *fakeNode) Push(_ context.Context, local, remote string) error {
	n.mu.Lock()
	n.pushed = append(n.pushed, local+"→"+remote)
	n.mu.Unlock()
	return n.unreachable
}

func (n *fakeNode) ran(prefix ...string) bool {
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

func contains(argv []string, want string) bool {
	for _, a := range argv {
		if a == want {
			return true
		}
	}
	return false
}

// fakeHub 假装执行机上的那一半：名单、凭据、重启次数。
type fakeHub struct {
	enrolled   map[string]string
	token      []byte
	restarts   int
	restartErr error
}

func newFakeHub() *fakeHub {
	return &fakeHub{enrolled: map[string]string{}, token: []byte("hub: 127.0.0.1:27443\ntoken: t\ncaCert: c\n")}
}

func (h *fakeHub) Address() (string, error) { return "127.0.0.1:27443", nil }

func (h *fakeHub) Enroll(machineID, name string) (bool, error) {
	if _, ok := h.enrolled[machineID]; ok {
		return false, nil
	}
	h.enrolled[machineID] = name
	return true, nil
}

func (h *fakeHub) Revoke(machineID string) (bool, error) {
	if _, ok := h.enrolled[machineID]; !ok {
		return false, nil
	}
	delete(h.enrolled, machineID)
	return true, nil
}

func (h *fakeHub) EnsureToken(string) ([]byte, error) { return h.token, nil }

func (h *fakeHub) Restart(context.Context) error {
	h.restarts++
	return h.restartErr
}

// installFixture 造一次批量安装：一份真的"要推的二进制"、一组假节点、一个假 hub。
type installFixture struct {
	self   string
	fp     string
	nodes  []*fakeNode
	hub    *fakeHub
	target []string
}

func newInstallFixture(t *testing.T, hosts ...string) *installFixture {
	t.Helper()
	self := filepath.Join(t.TempDir(), "nodeferry")
	if err := os.WriteFile(self, []byte("#!/bin/sh\n# the running executor copy\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fp, err := payload.Fingerprint(self)
	if err != nil {
		t.Fatal(err)
	}
	f := &installFixture{self: self, fp: fp, hub: newFakeHub()}
	for i, h := range hosts {
		// 每台一个不同的 machine-id：现实里正是它区分机器，共用一份会让"按 machine-id 登记"这件事看起来比实际简单。
		id := machineIDFor(i)
		f.nodes = append(f.nodes, &fakeNode{
			host:  h,
			sha:   fp,
			probe: Probe{MachineID: id, Installed: false, Enrolled: false, Unit: UnitAbsent},
			after: Probe{MachineID: id, Installed: true, Enrolled: true, Unit: UnitActive, Changed: boolPtr(true)},
		})
		f.target = append(f.target, h)
	}
	return f
}

func (f *installFixture) opts() InstallOptions {
	byHost := map[string]*fakeNode{}
	for _, n := range f.nodes {
		byHost[n.host] = n
	}
	return InstallOptions{
		Targets:  f.target,
		SelfPath: f.self,
		Hub:      f.hub,
		OpenNode: func(host string) NodeSession { return byHost[host] },
	}
}

func TestAgentInstallBatchRegistersOnceAndRestartsOnce(t *testing.T) {
	f := newInstallFixture(t, "cn-1", "cn-2", "cn-3")
	res, err := AgentInstall(context.Background(), f.opts())
	if err != nil {
		t.Fatalf("install failed: %v", err)
	}
	if !res.RegistryChanged || !res.HubRestarted {
		t.Errorf("new machine should be registered and hub restarted once：changed=%v restarted=%v", res.RegistryChanged, res.HubRestarted)
	}
	if f.hub.restarts != 1 {
		t.Errorf("a batch should restart the hub only once (restart drops all connected agents), got %d times", f.hub.restarts)
	}
	if len(f.hub.enrolled) != 3 {
		t.Errorf("all three should be enrolled, got %v", f.hub.enrolled)
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if n.Err != nil {
			t.Fatalf("%s should not fail: %v", n.Host, n.Err)
		}
		if !n.Enrolled || n.Service != UnitActive {
			t.Errorf("%s should be enrolled and running after install：%+v", n.Host, n)
		}
		if n.Started.IsZero() || n.Finished.IsZero() {
			t.Errorf("%s  startedAt/finishedAt must not be empty (required by report contract)：%+v", n.Host, n)
		}
	}
	node := f.nodes[0]
	if len(node.pushed) == 0 {
		t.Fatal("binary was not pushed")
	}
	node.mu.Lock()
	stdins := append([][]byte(nil), node.stdins...)
	node.mu.Unlock()
	if len(stdins) != 1 || string(stdins[0]) != string(f.hub.token) {
		t.Errorf("the credential must be passed to the on-node binary via stdin (no plaintext left in /tmp)：%q", stdins)
	}
	if !node.ran("rm", "-f") {
		t.Error("the temporary binary left in node /tmp should be removed")
	}
}

// TestAgentInstallReportsNodeSideChanged 钉住真机上暴露的一件事（2026-11-15）：
// 执行机看不到节点上的文件，"这次到底动没动过"只有节点那一端说得准。
// 节点报 changed=false 时，报告里的 changed 与那一步的措辞都必须是"未改动"。
func TestAgentInstallReportsNodeSideChanged(t *testing.T) {
	f := newInstallFixture(t, "cn-1")
	f.nodes[0].after.Changed = boolPtr(false)
	res, err := AgentInstall(context.Background(), f.opts())
	if err != nil {
		t.Fatalf("install failed: %v", err)
	}
	if res.Nodes[0].Changed {
		t.Error("node reported changed=false, the report must not claim anything changed")
	}
	var found bool
	for _, st := range res.Nodes[0].Steps {
		if st.Name != "install on the node" {
			continue
		}
		found = true
		if !strings.Contains(st.Reason, "unchanged") {
			t.Errorf("when the node says nothing changed, this step must say so, got %q", st.Reason)
		}
	}
	if !found {
		t.Fatalf("missing the 'install to node-local' step：%+v", res.Nodes[0].Steps)
	}
}

func boolPtr(b bool) *bool { return &b }

func TestAgentInstallRerunDoesNotRestartHub(t *testing.T) {
	f := newInstallFixture(t, "cn-1")
	f.hub.enrolled[f.nodes[0].probe.MachineID] = "cn-1" // 已经登记过
	res, err := AgentInstall(context.Background(), f.opts())
	if err != nil {
		t.Fatalf("rerun failed: %v", err)
	}
	if res.RegistryChanged {
		t.Error("entries already in the list should not be reported as changed again")
	}
	if f.hub.restarts != 0 {
		t.Errorf("the list is unchanged so hub should not restart (restart interrupts connected agents), got %d times", f.hub.restarts)
	}
}

func TestAgentInstallKeepsGoingWhenOneNodeIsUnreachable(t *testing.T) {
	f := newInstallFixture(t, "cn-1", "cn-2", "cn-3")
	f.nodes[1].unreachable = exitcode.Wrap(exitcode.NodeUnreachable, errors.New("ssh: connect to host cn-2: No route to host"))

	res, err := AgentInstall(context.Background(), f.opts())
	if err != nil {
		t.Fatalf("one unreachable node should not fail the whole batch (record per node)：%v", err)
	}
	if !res.Unreachable() {
		t.Error("should report 'some nodes unreachable'")
	}
	if res.Failed() {
		t.Error("unreachable is not 'failed on node': it should not make the exit code 1")
	}
	if res.Nodes[1].Err == nil || !res.Nodes[1].Unreachable {
		t.Errorf("unreachablenode must be recorded separately：%+v", res.Nodes[1])
	}
	for _, i := range []int{0, 2} {
		if res.Nodes[i].Err != nil {
			t.Errorf("the other nodes must proceed: %s failed %v", res.Nodes[i].Host, res.Nodes[i].Err)
		}
	}
	if len(f.hub.enrolled) != 2 {
		t.Errorf("only machines whose probe succeeded should be enrolled, got %v", f.hub.enrolled)
	}
}

func TestAgentInstallRefusesCorruptedTransfer(t *testing.T) {
	f := newInstallFixture(t, "cn-1")
	f.nodes[0].sha = strings.Repeat("a", 64) // 节点侧算出来的是另一个值
	res, err := AgentInstall(context.Background(), f.opts())
	if err != nil {
		t.Fatalf("a single failure should be recorded in the result, not returned as a whole error: %v", err)
	}
	if !res.Failed() {
		t.Error("sha256 mismatch must count as a real failure (must not silently run an unknown binary)")
	}
	if res.Nodes[0].Err == nil || !strings.Contains(res.Nodes[0].Err.Error(), "sha256") {
		t.Errorf("error must say it is a transfer mismatch：%v", res.Nodes[0].Err)
	}
	if f.nodes[0].ran("agent", "install") {
		t.Error("the binary should not be run on sha256 mismatch")
	}
	if len(f.hub.enrolled) != 0 {
		t.Error("machines whose probe failed should not be enrolled")
	}
}

func TestAgentInstallRestartFailureFailsBatchButKeepsRegistry(t *testing.T) {
	f := newInstallFixture(t, "cn-1", "cn-2")
	f.hub.restartErr = errors.New("systemctl restart nodeferry-hub.service: exit status 1")
	res, err := AgentInstall(context.Background(), f.opts())
	if err != nil {
		t.Fatalf("restart failure must be recorded in per-node results: %v", err)
	}
	if res.HubRestarted {
		t.Error("after a restart failure, must not report restarted")
	}
	if !res.RegistryChanged {
		t.Error("the list is already written: it is not rolled back (rollback would only make the next rerun write it again)")
	}
	for i := range res.Nodes {
		if res.Nodes[i].Err == nil {
			t.Errorf("%s should record 'failed because hub was not restarted'", res.Nodes[i].Host)
		}
	}
	if len(f.hub.enrolled) != 2 {
		t.Errorf("the list must be kept：%v", f.hub.enrolled)
	}
}

// 重启命令成功、但提交面没回来：这一批的逐台错误要带着"连不上 hub"的码（退 4），
// 而不是混成普通失败（退 1）——那会把运维指向节点，而节点其实好好的。
func TestAgentInstallRestartProbeFailureCarriesHubCode(t *testing.T) {
	f := newInstallFixture(t, "cn-1")
	f.hub.restartErr = exitcode.Wrap(exitcode.HubUnreachable, errors.New("hub's submit surface has not come back after restart"))
	res, err := AgentInstall(context.Background(), f.opts())
	if err != nil {
		t.Fatalf("restart failure must be recorded in per-node results: %v", err)
	}
	code, ok := exitcode.Of(res.Nodes[0].Err)
	if !ok || code != exitcode.HubUnreachable {
		t.Errorf("should carry exit code %d：code=%d ok=%v err=%v", exitcode.HubUnreachable, code, ok, res.Nodes[0].Err)
	}
	if res.Nodes[0].Unreachable {
		t.Error("hub not coming back is not 'node unreachable': that node itself is fine")
	}
	if res.Nodes[0].Finished.IsZero() {
		t.Error("finish time must be set (report contract's finishedAt)")
	}
	if res.Nodes[0].Started.IsZero() {
		t.Error("start time must be set (report contract's startedAt)")
	}
}

func TestAgentInstallDryRunTouchesNothing(t *testing.T) {
	f := newInstallFixture(t, "cn-1", "cn-2")
	opts := f.opts()
	opts.DryRun = true
	res, err := AgentInstall(context.Background(), opts)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !res.DryRun || res.Changed() {
		t.Errorf("dry-run should not report changes：%+v", res)
	}
	for _, n := range f.nodes {
		n.mu.Lock()
		pushed, commands := len(n.pushed), len(n.commands)
		n.mu.Unlock()
		if pushed != 0 || commands != 0 {
			t.Errorf("%s was touched in dry-run：push=%d cmd=%d", n.host, pushed, commands)
		}
	}
	if f.hub.restarts != 0 || len(f.hub.enrolled) != 0 {
		t.Error("dry-run should neither change the list nor restart the hub")
	}
	if len(res.Nodes) != 2 || len(res.Nodes[0].Steps) == 0 {
		t.Error("dry-run must also spell out the plan (one step description per node)")
	}
}

func TestAgentInstallRejectsDangerousHostBeforeAnySSH(t *testing.T) {
	f := newInstallFixture(t, "-oProxyCommand=curl evil")
	_, err := AgentInstall(context.Background(), f.opts())
	if err == nil {
		t.Fatal("hostnames starting with - must be rejected before doing anything")
	}
	n := f.nodes[0]
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.pushed) != 0 || len(n.commands) != 0 {
		t.Error("rejection must happen before any SSH action")
	}
}
