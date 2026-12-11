package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/payload"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// 这一组测试盯的是 P4 的两条判据：
//   - upgrade：内容一致时**什么都不做**（不换文件、不重启），换了就必须留下回滚点；
//   - uninstall：把安装反过来做干净，重复卸载一台干净机器是成功而不是失败。

// upgradeFixture 造一台"已经装好并在跑"的节点，外加一份"要升上去的新二进制"。
type upgradeFixture struct {
	home   string
	unit   *unitDirFixture
	run    *agentRunner
	oldBin string
	paths  identity.Paths
}

type unitDirFixture struct{ dir string }

func (f *unitDirFixture) path(unit string) string { return filepath.Join(f.dir, unit) }

func newUpgradeFixture(t *testing.T) *upgradeFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".nodeferry")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := &unitDirFixture{dir: t.TempDir()}
	// 单元与旧二进制：这台机器是装好的。
	if err := os.WriteFile(unit.path(systemd.AgentUnit), []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldBin := filepath.Join(root, "bin", systemd.BinaryName)
	if err := os.WriteFile(oldBin, []byte("#!/bin/sh\n# old version\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// machine-id 指到夹具里：本机的 /etc/machine-id 在开发机上不一定存在（macOS 就没有），
	// 而"升级/卸载前先确认这台机器是谁"这条判据必须每次都真的跑到。
	idFile := filepath.Join(t.TempDir(), "machine-id")
	if err := os.WriteFile(idFile, []byte(machineIDFor(0)+"\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	return &upgradeFixture{home: home, unit: unit, run: &agentRunner{active: true}, oldBin: oldBin,
		paths: identity.Paths{MachineIDFile: idFile}}
}

// newBin 造一份内容不同的"新二进制"（内容不同 = 真的要升）。
func newBin(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "nodeferry-new")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *upgradeFixture) opts(self string) UpgradeOptions {
	return UpgradeOptions{
		SelfPath: self,
		UnitDir:  f.unit.dir,
		Runner:   f.run,
		Paths:    f.paths,
		Wait:     500 * time.Millisecond,
	}
}

func TestAgentUpgradeLocalReplacesAndBacksUp(t *testing.T) {
	f := newUpgradeFixture(t)
	next := newBin(t, "#!/bin/sh\n# new version\n")
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if !res.Changed || res.Backup == "" {
		t.Fatalf("a replaced file must leave a rollback point：%+v", res)
	}
	if res.Unit != UnitActive {
		t.Errorf("after upgrade the service should be running, got %q", res.Unit)
	}
	got, _ := os.ReadFile(f.oldBin)
	if !strings.Contains(string(got), "new version") {
		t.Errorf("the destination should contain the new binary：%s", got)
	}
	bak, err := os.ReadFile(res.Backup)
	if err != nil {
		t.Fatalf("the rollback point must really exist (it is the way back when upgrade fails): %v", err)
	}
	if !strings.Contains(string(bak), "old version") {
		t.Errorf("the rollback point should contain the old content：%s", bak)
	}
	if !f.run.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("replacing the binary must restart the service; otherwise the old process keeps running")
	}
}

func TestAgentUpgradeLocalIsIdempotent(t *testing.T) {
	f := newUpgradeFixture(t)
	next := newBin(t, "#!/bin/sh\n# new version\n")
	if _, err := AgentUpgradeLocal(context.Background(), f.opts(next)); err != nil {
		t.Fatalf("first upgrade failed: %v", err)
	}
	restarts := f.run.count("systemctl", "restart")
	before, _ := os.Stat(f.oldBin)
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err != nil {
		t.Fatalf("rerun failed: %v", err)
	}
	if res.Changed {
		t.Error("identical content should not modify the file (the running agent still holds the old inode)")
	}
	if res.Backup != "" {
		t.Errorf("nothing replaced so no rollback point should be reported：%q", res.Backup)
	}
	if got := f.run.count("systemctl", "restart"); got != restarts {
		t.Errorf("identical content should not restart the service (rerunning upgrade should not disturb the running agent)：%d → %d", restarts, got)
	}
	after, _ := os.Stat(f.oldBin)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("the file should not be rewritten")
	}
	if res.Unit != UnitActive {
		t.Errorf("should honestly report the service state：%q", res.Unit)
	}
}

func TestAgentUpgradeLocalRefusesMissingInstall(t *testing.T) {
	f := newUpgradeFixture(t)
	if err := os.RemoveAll(filepath.Join(f.home, ".nodeferry")); err != nil {
		t.Fatal(err)
	}
	next := newBin(t, "#!/bin/sh\n# new version\n")
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err == nil {
		t.Fatal("a machine without install must be refused: upgrade must not silently become a credential-less install")
	}
	if res.Installed || res.Changed {
		t.Errorf("when refused, should not report installed/changed：%+v", res)
	}
	if !strings.Contains(err.Error(), "agent install") {
		t.Errorf("the error must say which command to use：%v", err)
	}
}

func TestAgentUpgradeLocalReportsRestartFailureWithBackup(t *testing.T) {
	f := newUpgradeFixture(t)
	f.run.staysInactive = true // 新二进制起不来
	next := newBin(t, "#!/bin/sh\n# broken new version\n")
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err == nil {
		t.Fatal("replacing the binary but the service not starting must fail")
	}
	if res.Backup == "" {
		t.Error("the failure path must leave a rollback point even more")
	}
	if !strings.Contains(err.Error(), res.Backup) {
		t.Errorf("the error must say where the rollback point is：%v", err)
	}
	if s := stepWith(res.Steps, "restart service"); s == nil || s.State != StepFailed {
		t.Errorf("steps must include the failed restart：%+v", res.Steps)
	}
}

func stepWith(steps []Step, name string) *Step {
	for i := range steps {
		if steps[i].Name == name {
			return &steps[i]
		}
	}
	return nil
}

func TestUpgradeLocalTextRoundTrip(t *testing.T) {
	src := &UpgradeLocal{
		MachineID:  "0123456789abcdef0123456789abcdef",
		Installed:  true,
		Changed:    true,
		Backup:     "/root/.nodeferry/bin/nodeferry.bak",
		BinaryPath: "/root/.nodeferry/bin/nodeferry",
		Unit:       UnitActive,
	}
	parsed, err := ParseUpgradeLocal(src.Text())
	if err != nil {
		t.Fatalf("round-trip parse failed: %v", err)
	}
	if parsed.Backup != src.Backup || !parsed.Changed || !parsed.Installed || parsed.Unit != UnitActive {
		t.Errorf("round trip mismatch：%+v", parsed)
	}
	// 没有回滚点时是 `-`，不是空字符串：空值会被当成"漏了一个键"。
	none := &UpgradeLocal{MachineID: src.MachineID, Installed: true, Changed: false, Unit: UnitActive}
	parsed, err = ParseUpgradeLocal(none.Text())
	if err != nil {
		t.Fatalf("must parse even without a backup: %v", err)
	}
	if parsed.Backup != "" {
		t.Errorf("`-` should parse to empty：%q", parsed.Backup)
	}
	for _, bad := range []string{
		"",
		"machineId=0123456789abcdef0123456789abcdef\nchanged=true\n", // 缺 installed/backup/binaryPath/unit
		"machineId=0123456789abcdef0123456789abcdef\ninstalled=true\nchanged=true\nbackup=-\nbinaryPath=/x\nunit=maybe\n",
	} {
		if _, err := ParseUpgradeLocal(bad); err == nil {
			t.Errorf("bad output should error：%q", bad)
		}
	}
}

func TestAgentUninstallLocalCleansEverything(t *testing.T) {
	f := newUpgradeFixture(t)
	res, err := AgentUninstallLocal(context.Background(), UninstallOptions{
		UnitDir: f.unit.dir,
		Runner:  f.run,
		Paths:   f.paths,
	})
	if err != nil {
		t.Fatalf("uninstall failed: %v", err)
	}
	if !res.Changed || !res.RootGone || !res.UnitGone {
		t.Fatalf("after uninstall both directory and unit should be gone：%+v", res)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".nodeferry")); !os.IsNotExist(err) {
		t.Error("~/.nodeferry must be removed (credentials and keys are in there)")
	}
	if _, err := os.Stat(f.unit.path(systemd.AgentUnit)); !os.IsNotExist(err) {
		t.Error("the unit file must be deleted")
	}
	if !f.run.has("systemctl", "disable", "--now", systemd.AgentUnit) {
		t.Error("must stop the service before deleting the unit (otherwise a process keeps running)")
	}
	if !f.run.has("systemctl", "daemon-reload") {
		t.Error("deleting the unit requires daemon-reload")
	}
	if !res.TextHas("rootGone=true") {
		t.Errorf("kv lines must include the verification result：%s", res.Text())
	}
}

func (u UninstallLocal) TextHas(s string) bool { return strings.Contains(u.Text(), s) }

func TestAgentUninstallLocalOnCleanMachineIsSuccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	unit := &unitDirFixture{dir: t.TempDir()}
	run := &agentRunner{}
	idFile := filepath.Join(t.TempDir(), "machine-id")
	if err := os.WriteFile(idFile, []byte(machineIDFor(0)), 0o444); err != nil {
		t.Fatal(err)
	}
	res, err := AgentUninstallLocal(context.Background(), UninstallOptions{
		UnitDir: unit.dir, Runner: run, Paths: identity.Paths{MachineIDFile: idFile}})
	if err != nil {
		t.Fatalf("an already clean machine should not report failure (idempotent): %v", err)
	}
	if res.Changed {
		t.Error("should not say changed when nothing was deleted")
	}
	if !res.RootGone || !res.UnitGone {
		t.Errorf("verification result should say it was already clean：%+v", res)
	}
	if run.count("systemctl", "disable") != 0 {
		t.Error("without traces systemd should not be touched (it would needlessly report an error)")
	}
}

func TestAgentUninstallLocalToleratesMissingUnit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".nodeferry")
	if err := os.MkdirAll(filepath.Join(root, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	unit := &unitDirFixture{dir: t.TempDir()} // 单元文件不存在
	// 单元不存在时 systemctl 退 5：那正是"已经不在跑了"，不该拦住卸载。
	run := &agentRunner{disableErr: exitStatus(5)}
	res, err := AgentUninstallLocal(context.Background(), UninstallOptions{UnitDir: unit.dir, Runner: run})
	if err != nil {
		t.Fatalf("a missing unit should not block uninstall: %v", err)
	}
	if !res.RootGone {
		t.Error("the directory must still be removed")
	}
}

func TestUninstallLocalTextRoundTrip(t *testing.T) {
	src := &UninstallLocal{MachineID: "0123456789abcdef0123456789abcdef", Changed: true, RootGone: true, UnitGone: true}
	parsed, err := ParseUninstallLocal(src.Text())
	if err != nil {
		t.Fatalf("round-trip parse failed: %v", err)
	}
	if !parsed.Changed || !parsed.RootGone || !parsed.UnitGone || parsed.MachineID != src.MachineID {
		t.Errorf("round trip mismatch：%+v", parsed)
	}
	for _, bad := range []string{"", "machineId=x\n", "machineId=0123456789abcdef0123456789abcdef\nchanged=maybe\nrootGone=true\nunitGone=true\n"} {
		if _, err := ParseUninstallLocal(bad); err == nil {
			t.Errorf("bad output should error：%q", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// 执行机侧

// upgradeNode 记账执行机下发的远程命令，并按脚本回答每一次调用。
type upgradeNode struct {
	host     string
	sha      string
	probe    Probe
	upOutput string
	upErr    error
	// probeErr 是探测那一步的回答（用它模拟"SSH 连不上"）。
	probeErr error
	ran      [][]string
	pushed   []string
	// onPush 在推送记账之后调用（测试用它模拟"推送之后调用方的 ctx 被取消"）。
	onPush func()
}

// upgradeTestDir 是假节点的 mktemp -d 回答（形态与真机一致：/tmp/<前缀>.<随机>）。
const upgradeTestDir = "/tmp/nodeferry-upgrade.Hq3vL0"

func (n *upgradeNode) Run(ctx context.Context, argv []string) (string, error) {
	// 与 exec.CommandContext 一致：ctx 已取消时命令不会启动，既不执行也不记账。
	if err := ctx.Err(); err != nil {
		return "", err
	}
	n.ran = append(n.ran, append([]string(nil), argv...))
	switch {
	case argv[0] == "mktemp":
		return upgradeTestDir + "\n", nil
	case len(argv) > 1 && argv[1] == "agent" && len(argv) > 2 && argv[2] == "install":
		if n.probeErr != nil {
			return "", n.probeErr
		}
		return n.probe.Text(), nil
	case len(argv) > 2 && argv[2] == "upgrade":
		return n.upOutput, n.upErr
	case len(argv) > 2 && argv[2] == "uninstall":
		return n.upOutput, n.upErr
	case argv[0] == "sha256sum":
		return n.sha + "  " + argv[1], nil
	}
	return "", nil
}

func (n *upgradeNode) RunStdin(ctx context.Context, argv []string, _ []byte) (string, error) {
	return n.Run(ctx, argv)
}

// Push 只记账：远端路径在执行机上并不存在，不能去写（旧实现会写进执行机真的 /tmp）。
func (n *upgradeNode) Push(_ context.Context, local, remote string) error {
	if _, err := os.Stat(local); err != nil {
		return err
	}
	n.pushed = append(n.pushed, remote)
	if n.onPush != nil {
		n.onPush()
	}
	return nil
}

func (n *upgradeNode) did(prefix ...string) bool {
	for _, c := range n.ran {
		if len(c) < len(prefix) {
			continue
		}
		ok := true
		for i := range prefix {
			if c[i] != prefix[i] {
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

func TestAgentUpgradePushesAndParses(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# the running executor copy\n")
	fp, err := payload.Fingerprint(self)
	if err != nil {
		t.Fatal(err)
	}
	node := &upgradeNode{
		host:  "cn-1",
		sha:   fp,
		probe: Probe{MachineID: machineIDFor(0), Installed: true, Enrolled: true, Unit: UnitActive},
		upOutput: UpgradeLocal{
			MachineID: machineIDFor(0), Installed: true, Changed: true,
			Backup: "/root/.nodeferry/bin/nodeferry.bak", BinaryPath: "/root/.nodeferry/bin/nodeferry",
			Unit: UnitActive,
		}.Text(),
	}
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-1"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	n := res.Nodes[0]
	if n.Err != nil || !n.Changed || n.Backup == "" {
		t.Fatalf("result wrong：%+v", n)
	}
	if len(node.pushed) != 1 || filepath.Dir(node.pushed[0]) != upgradeTestDir || filepath.Base(node.pushed[0]) != "nodeferry" {
		t.Errorf("the binary must be pushed inside the private mktemp directory on the node：%v", node.pushed)
	}
	if !node.did("rm", "-rf", upgradeTestDir) {
		t.Error("the private temporary directory must be deleted after use (rm -rf <mktemp dir>)")
	}
	if !node.did(node.pushed[0], "agent", "upgrade", "--local") {
		t.Errorf("must run the pushed copy's upgrade --local：%v", node.ran)
	}
}

// TestAgentUpgradeCleansRemoteDirWhenCallerCancelsAfterPush 与 install 同一条判据：推送之后 ctx 被取消，
// 探测失败，私有目录仍必须被删。
func TestAgentUpgradeCleansRemoteDirWhenCallerCancelsAfterPush(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# the running executor copy\n")
	fp, _ := payload.Fingerprint(self)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node := &upgradeNode{sha: fp, probe: Probe{MachineID: machineIDFor(0), Installed: true, Unit: UnitActive}, onPush: cancel}
	res, err := AgentUpgrade(ctx, UpgradeRunOptions{
		Targets:  []string{"cn-1"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if res.Nodes[0].Err == nil {
		t.Fatal("the probe runs after cancel and must fail")
	}
	if !node.did("rm", "-rf", upgradeTestDir) {
		t.Errorf("the private directory must still be removed after the caller cancelled：%v", node.ran)
	}
}

func TestAgentUpgradeRefusesNodeWithoutInstall(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# the running executor copy\n")
	fp, _ := payload.Fingerprint(self)
	node := &upgradeNode{sha: fp, probe: Probe{MachineID: machineIDFor(1), Installed: false, Unit: UnitAbsent}}
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-2"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if res.Nodes[0].Err == nil {
		t.Fatal("an uninstalled machine must be reported (pointing to agent install)")
	}
	if !strings.Contains(res.Nodes[0].Err.Error(), "agent install") {
		t.Errorf("must say the next step：%v", res.Nodes[0].Err)
	}
	if node.did(upgradeTestDir+"/nodeferry", "agent", "upgrade") {
		t.Error("when refused, must not actually upgrade")
	}
}

func TestAgentUpgradeShaMismatchRefuses(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# the running executor copy\n")
	node := &upgradeNode{sha: "0000000000000000000000000000000000000000000000000000000000000000"}
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-1"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if res.Nodes[0].Err == nil || !strings.Contains(res.Nodes[0].Err.Error(), "sha256") {
		t.Errorf("a corrupted transfer must be refused：%v", res.Nodes[0].Err)
	}
}

func TestAgentUpgradeKeepsRollbackPointOnRestartFailure(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# the running executor copy\n")
	fp, _ := payload.Fingerprint(self)
	backup := "/root/.nodeferry/bin/nodeferry.bak"
	node := &upgradeNode{
		sha:   fp,
		probe: Probe{MachineID: machineIDFor(0), Installed: true, Unit: UnitActive},
		// 节点侧换了二进制但服务没起来：它把回滚点写在 stdout 上（执行机必须留下这个信息）。
		upOutput: UpgradeLocal{MachineID: machineIDFor(0), Installed: true, Changed: true,
			Backup: backup, BinaryPath: "/root/.nodeferry/bin/nodeferry", Unit: UnitInactive}.Text(),
		upErr: errors.New("exit status 1"),
	}
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-1"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	n := res.Nodes[0]
	if n.Err == nil || !n.Changed || n.Backup != backup {
		t.Errorf("failure path must leave a rollback point：%+v", n)
	}
}

func TestAgentUpgradeUnreachableNodeStaysSeparate(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# the running executor copy\n")
	fp, _ := payload.Fingerprint(self)
	dead := exitcode.Wrap(exitcode.NodeUnreachable, errors.New("ssh: connect to host cn-9: No route to host"))
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-9"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return &upgradeNode{host: "cn-9", sha: fp, probeErr: dead} },
	})
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if !res.Unreachable() || res.Nodes[0].Err == nil {
		t.Errorf("unreachable must be recorded separately：%+v", res.Nodes[0])
	}
}

// 卸载：执行机侧
func TestAgentUninstallRevokesRegistryOnceAndRestartsHub(t *testing.T) {
	nodes := []*upgradeNode{}
	hub := newFakeHub()
	for i := 0; i < 2; i++ {
		id := machineIDFor(i)
		hub.enrolled[id] = "cn"
		nodes = append(nodes, &upgradeNode{
			host:     "cn-" + string(rune('1'+i)),
			probe:    Probe{MachineID: id, Installed: true, Enrolled: true, Unit: UnitActive},
			upOutput: UninstallLocal{MachineID: id, Changed: true, RootGone: true, UnitGone: true}.Text(),
		})
	}
	res, err := AgentUninstall(context.Background(), UninstallRunOptions{
		Targets: []string{"cn-1", "cn-2"},
		Hub:     hub,
		OpenNode: func(host string) NodeSession {
			if host == "cn-1" {
				return nodes[0]
			}
			return nodes[1]
		},
	})
	if err != nil {
		t.Fatalf("uninstall failed: %v", err)
	}
	if !res.RegistryChanged || !res.HubRestarted {
		t.Fatalf("revoking the enrollment requires restarting the hub once：%+v", res)
	}
	if hub.restarts != 1 {
		t.Errorf("a batch restarts the hub only once (design doc §6.2)：%d", hub.restarts)
	}
	if len(hub.enrolled) != 0 {
		t.Errorf("both machines should disappear from the list：%v", hub.enrolled)
	}
	if !nodes[0].did(string(nodeBinaryPath()), "agent", "uninstall", "--local") {
		t.Errorf("the node-local must run uninstall：%v", nodes[0].ran)
	}
}

func TestAgentUninstallKeepRegistryTouchesNothing(t *testing.T) {
	hub := newFakeHub()
	id := machineIDFor(0)
	hub.enrolled[id] = "cn"
	node := &upgradeNode{
		probe:    Probe{MachineID: id, Installed: true, Unit: UnitActive},
		upOutput: UninstallLocal{MachineID: id, Changed: true, RootGone: true, UnitGone: true}.Text(),
	}
	res, err := AgentUninstall(context.Background(), UninstallRunOptions{
		Targets:      []string{"cn-1"},
		KeepRegistry: true,
		Hub:          hub,
		OpenNode:     func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("uninstall failed: %v", err)
	}
	if res.RegistryChanged || hub.restarts != 0 {
		t.Error("with --keep-registry the list must not change at all and the hub must not restart")
	}
	if _, ok := hub.enrolled[id]; !ok {
		t.Error("the list must stay as is")
	}
}

func TestAgentUninstallCleanNodeSkipsBothHalves(t *testing.T) {
	hub := newFakeHub()
	node := &upgradeNode{probe: Probe{MachineID: machineIDFor(0), Installed: false, Unit: UnitAbsent}}
	res, err := AgentUninstall(context.Background(), UninstallRunOptions{
		Targets:  []string{"cn-1"},
		Hub:      hub,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("uninstall failed: %v", err)
	}
	if res.Nodes[0].Err != nil || res.Nodes[0].Changed {
		t.Errorf("an already clean machine is success, not failure：%+v", res.Nodes[0])
	}
	if node.did(nodeBinaryPath(), "agent", "uninstall") {
		t.Error("without traces it should not uninstall")
	}
	if hub.restarts != 0 {
		t.Error("the list is unchanged so hub should not restart")
	}
	if len(res.Nodes[0].Steps) == 0 || res.Nodes[0].Steps[0].State != StepSkipped {
		t.Errorf("must honestly say skip：%+v", res.Nodes[0].Steps)
	}
}

func TestAgentUninstallHubRestartFailureReported(t *testing.T) {
	hub := newFakeHub()
	id := machineIDFor(0)
	hub.enrolled[id] = "cn"
	hub.restartErr = errors.New("submit surface has not come back yet")
	node := &upgradeNode{
		probe:    Probe{MachineID: id, Installed: true, Unit: UnitActive},
		upOutput: UninstallLocal{MachineID: id, Changed: true, RootGone: true, UnitGone: true}.Text(),
	}
	res, err := AgentUninstall(context.Background(), UninstallRunOptions{
		Targets:  []string{"cn-1"},
		Hub:      hub,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("uninstall failed: %v", err)
	}
	if res.Nodes[0].Err == nil || res.HubRestarted {
		t.Errorf("list changed but hub not restarted, must be reported (rerun suffices)：%+v", res.Nodes[0])
	}
	if _, ok := hub.enrolled[id]; ok {
		t.Error("the list is not rolled back: rollback would only make the rerun write it again")
	}
}
