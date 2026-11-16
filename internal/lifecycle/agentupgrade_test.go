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
	if err := os.WriteFile(oldBin, []byte("#!/bin/sh\n# 旧版本\n"), 0o755); err != nil {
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
	next := newBin(t, "#!/bin/sh\n# 新版本\n")
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err != nil {
		t.Fatalf("升级失败: %v", err)
	}
	if !res.Changed || res.Backup == "" {
		t.Fatalf("换了文件就必须有回滚点：%+v", res)
	}
	if res.Unit != UnitActive {
		t.Errorf("升级后服务应当在跑，得到 %q", res.Unit)
	}
	got, _ := os.ReadFile(f.oldBin)
	if !strings.Contains(string(got), "新版本") {
		t.Errorf("落点应当是新二进制的内容：%s", got)
	}
	bak, err := os.ReadFile(res.Backup)
	if err != nil {
		t.Fatalf("回滚点必须真的存在（它就是升级失败时的退路）: %v", err)
	}
	if !strings.Contains(string(bak), "旧版本") {
		t.Errorf("回滚点里应当是旧内容：%s", bak)
	}
	if !f.run.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("换了二进制必须重启服务——否则跑的还是旧进程")
	}
}

func TestAgentUpgradeLocalIsIdempotent(t *testing.T) {
	f := newUpgradeFixture(t)
	next := newBin(t, "#!/bin/sh\n# 新版本\n")
	if _, err := AgentUpgradeLocal(context.Background(), f.opts(next)); err != nil {
		t.Fatalf("第一次升级失败: %v", err)
	}
	restarts := f.run.count("systemctl", "restart")
	before, _ := os.Stat(f.oldBin)
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err != nil {
		t.Fatalf("重跑失败: %v", err)
	}
	if res.Changed {
		t.Error("内容一致时不该改文件（正在跑的 agent 还开着旧 inode）")
	}
	if res.Backup != "" {
		t.Errorf("没换东西就不该报回滚点：%q", res.Backup)
	}
	if got := f.run.count("systemctl", "restart"); got != restarts {
		t.Errorf("内容一致时不该重启服务（重跑升级不该扰动在跑的 agent）：%d → %d", restarts, got)
	}
	after, _ := os.Stat(f.oldBin)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("文件不该被重写")
	}
	if res.Unit != UnitActive {
		t.Errorf("应当如实报告服务现状：%q", res.Unit)
	}
}

func TestAgentUpgradeLocalRefusesMissingInstall(t *testing.T) {
	f := newUpgradeFixture(t)
	if err := os.RemoveAll(filepath.Join(f.home, ".nodeferry")); err != nil {
		t.Fatal(err)
	}
	next := newBin(t, "#!/bin/sh\n# 新版本\n")
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err == nil {
		t.Fatal("没装的机器要拒绝：升级不该悄悄变成没有凭据的安装")
	}
	if res.Installed || res.Changed {
		t.Errorf("被拒绝时不该报装了/改了：%+v", res)
	}
	if !strings.Contains(err.Error(), "agent install") {
		t.Errorf("错误里要写清该用哪条命令：%v", err)
	}
}

func TestAgentUpgradeLocalReportsRestartFailureWithBackup(t *testing.T) {
	f := newUpgradeFixture(t)
	f.run.staysInactive = true // 新二进制起不来
	next := newBin(t, "#!/bin/sh\n# 坏掉的新版本\n")
	res, err := AgentUpgradeLocal(context.Background(), f.opts(next))
	if err == nil {
		t.Fatal("换了二进制但服务没起来必须失败")
	}
	if res.Backup == "" {
		t.Error("失败路径更要留下回滚点")
	}
	if !strings.Contains(err.Error(), res.Backup) {
		t.Errorf("错误里要写清回滚点在哪：%v", err)
	}
	if s := stepWith(res.Steps, "restart service"); s == nil || s.State != StepFailed {
		t.Errorf("步骤里要有失败的重启：%+v", res.Steps)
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
		t.Fatalf("往返解析失败: %v", err)
	}
	if parsed.Backup != src.Backup || !parsed.Changed || !parsed.Installed || parsed.Unit != UnitActive {
		t.Errorf("往返不一致：%+v", parsed)
	}
	// 没有回滚点时是 `-`，不是空字符串：空值会被当成"漏了一个键"。
	none := &UpgradeLocal{MachineID: src.MachineID, Installed: true, Changed: false, Unit: UnitActive}
	parsed, err = ParseUpgradeLocal(none.Text())
	if err != nil {
		t.Fatalf("没有备份时也要能解析: %v", err)
	}
	if parsed.Backup != "" {
		t.Errorf("`-` 应当解析成空：%q", parsed.Backup)
	}
	for _, bad := range []string{
		"",
		"machineId=0123456789abcdef0123456789abcdef\nchanged=true\n", // 缺 installed/backup/binaryPath/unit
		"machineId=0123456789abcdef0123456789abcdef\ninstalled=true\nchanged=true\nbackup=-\nbinaryPath=/x\nunit=maybe\n",
	} {
		if _, err := ParseUpgradeLocal(bad); err == nil {
			t.Errorf("坏输出应当报错：%q", bad)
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
		t.Fatalf("卸载失败: %v", err)
	}
	if !res.Changed || !res.RootGone || !res.UnitGone {
		t.Fatalf("卸载后目录与单元都该不在：%+v", res)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".nodeferry")); !os.IsNotExist(err) {
		t.Error("~/.nodeferry 必须被清掉（凭据与私钥都在里面）")
	}
	if _, err := os.Stat(f.unit.path(systemd.AgentUnit)); !os.IsNotExist(err) {
		t.Error("单元文件必须被删掉")
	}
	if !f.run.has("systemctl", "disable", "--now", systemd.AgentUnit) {
		t.Error("要先停服务再删单元（否则会留下一个还在跑的进程）")
	}
	if !f.run.has("systemctl", "daemon-reload") {
		t.Error("删了单元要 daemon-reload")
	}
	if !res.TextHas("rootGone=true") {
		t.Errorf("kv 行要带上复核结果：%s", res.Text())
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
		t.Fatalf("已经干净的机器不该报失败（幂等）: %v", err)
	}
	if res.Changed {
		t.Error("什么都没删就不该说 changed")
	}
	if !res.RootGone || !res.UnitGone {
		t.Errorf("复核结果要说明它本来就是干净的：%+v", res)
	}
	if run.count("systemctl", "disable") != 0 {
		t.Error("没有痕迹时不该去动 systemd（会白白报一句错）")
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
		t.Fatalf("单元不存在不该拦住卸载: %v", err)
	}
	if !res.RootGone {
		t.Error("目录还是要清掉")
	}
}

func TestUninstallLocalTextRoundTrip(t *testing.T) {
	src := &UninstallLocal{MachineID: "0123456789abcdef0123456789abcdef", Changed: true, RootGone: true, UnitGone: true}
	parsed, err := ParseUninstallLocal(src.Text())
	if err != nil {
		t.Fatalf("往返解析失败: %v", err)
	}
	if !parsed.Changed || !parsed.RootGone || !parsed.UnitGone || parsed.MachineID != src.MachineID {
		t.Errorf("往返不一致：%+v", parsed)
	}
	for _, bad := range []string{"", "machineId=x\n", "machineId=0123456789abcdef0123456789abcdef\nchanged=maybe\nrootGone=true\nunitGone=true\n"} {
		if _, err := ParseUninstallLocal(bad); err == nil {
			t.Errorf("坏输出应当报错：%q", bad)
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
}

func (n *upgradeNode) Run(_ context.Context, argv []string) (string, error) {
	n.ran = append(n.ran, append([]string(nil), argv...))
	switch {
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

func (n *upgradeNode) Push(_ context.Context, local, remote string) error {
	body, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	n.pushed = append(n.pushed, remote)
	return os.WriteFile(remote, body, 0o600)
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
	self := newBin(t, "#!/bin/sh\n# 执行机上正在跑的这一份\n")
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
		t.Fatalf("升级失败: %v", err)
	}
	n := res.Nodes[0]
	if n.Err != nil || !n.Changed || n.Backup == "" {
		t.Fatalf("结果不对：%+v", n)
	}
	if len(node.pushed) != 1 || !strings.HasPrefix(node.pushed[0], "/tmp/nodeferry-upgrade-") {
		t.Errorf("二进制要推到节点的临时路径：%v", node.pushed)
	}
	if !node.did("rm", "-f") {
		t.Error("临时二进制用完要删")
	}
	if !node.did(node.pushed[0], "agent", "upgrade", "--local") {
		t.Errorf("要执行推上去那一份的 upgrade --local：%v", node.ran)
	}
}

func TestAgentUpgradeRefusesNodeWithoutInstall(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# 执行机上正在跑的这一份\n")
	fp, _ := payload.Fingerprint(self)
	node := &upgradeNode{sha: fp, probe: Probe{MachineID: machineIDFor(1), Installed: false, Unit: UnitAbsent}}
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-2"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("升级失败: %v", err)
	}
	if res.Nodes[0].Err == nil {
		t.Fatal("没装的机器要报出来（并指向 agent install）")
	}
	if !strings.Contains(res.Nodes[0].Err.Error(), "agent install") {
		t.Errorf("要写清下一步：%v", res.Nodes[0].Err)
	}
	if node.did("/tmp/nodeferry-upgrade", "agent", "upgrade") {
		t.Error("被拒绝时不该真的去升级")
	}
}

func TestAgentUpgradeShaMismatchRefuses(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# 执行机上正在跑的这一份\n")
	node := &upgradeNode{sha: "0000000000000000000000000000000000000000000000000000000000000000"}
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-1"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("升级失败: %v", err)
	}
	if res.Nodes[0].Err == nil || !strings.Contains(res.Nodes[0].Err.Error(), "sha256") {
		t.Errorf("传坏了必须拒绝执行：%v", res.Nodes[0].Err)
	}
}

func TestAgentUpgradeKeepsRollbackPointOnRestartFailure(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# 执行机上正在跑的这一份\n")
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
		t.Fatalf("升级失败: %v", err)
	}
	n := res.Nodes[0]
	if n.Err == nil || !n.Changed || n.Backup != backup {
		t.Errorf("失败路径必须留下回滚点：%+v", n)
	}
}

func TestAgentUpgradeUnreachableNodeStaysSeparate(t *testing.T) {
	self := newBin(t, "#!/bin/sh\n# 执行机上正在跑的这一份\n")
	fp, _ := payload.Fingerprint(self)
	dead := exitcode.Wrap(exitcode.NodeUnreachable, errors.New("ssh: connect to host cn-9: No route to host"))
	res, err := AgentUpgrade(context.Background(), UpgradeRunOptions{
		Targets:  []string{"cn-9"},
		SelfPath: self,
		OpenNode: func(string) NodeSession { return &upgradeNode{host: "cn-9", sha: fp, probeErr: dead} },
	})
	if err != nil {
		t.Fatalf("升级失败: %v", err)
	}
	if !res.Unreachable() || res.Nodes[0].Err == nil {
		t.Errorf("连不上要单独记：%+v", res.Nodes[0])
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
		t.Fatalf("卸载失败: %v", err)
	}
	if !res.RegistryChanged || !res.HubRestarted {
		t.Fatalf("撤销了登记就要重启一次 hub：%+v", res)
	}
	if hub.restarts != 1 {
		t.Errorf("一批只重启一次 hub（设计稿 §6.2）：%d", hub.restarts)
	}
	if len(hub.enrolled) != 0 {
		t.Errorf("两台都该从名单里消失：%v", hub.enrolled)
	}
	if !nodes[0].did(string(nodeBinaryPath()), "agent", "uninstall", "--local") {
		t.Errorf("节点本机要执行 uninstall：%v", nodes[0].ran)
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
		t.Fatalf("卸载失败: %v", err)
	}
	if res.RegistryChanged || hub.restarts != 0 {
		t.Error("--keep-registry 时名单一个字都不该动、hub 也不该重启")
	}
	if _, ok := hub.enrolled[id]; !ok {
		t.Error("名单要保持原样")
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
		t.Fatalf("卸载失败: %v", err)
	}
	if res.Nodes[0].Err != nil || res.Nodes[0].Changed {
		t.Errorf("已经干净的机器是成功而不是失败：%+v", res.Nodes[0])
	}
	if node.did(nodeBinaryPath(), "agent", "uninstall") {
		t.Error("没有痕迹时不该去卸")
	}
	if hub.restarts != 0 {
		t.Error("名单没变就不该重启 hub")
	}
	if len(res.Nodes[0].Steps) == 0 || res.Nodes[0].Steps[0].State != StepSkipped {
		t.Errorf("要如实说 skip：%+v", res.Nodes[0].Steps)
	}
}

func TestAgentUninstallHubRestartFailureReported(t *testing.T) {
	hub := newFakeHub()
	id := machineIDFor(0)
	hub.enrolled[id] = "cn"
	hub.restartErr = errors.New("提交面还没回来")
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
		t.Fatalf("卸载失败: %v", err)
	}
	if res.Nodes[0].Err == nil || res.HubRestarted {
		t.Errorf("名单改了但 hub 没重启，必须报出来（重跑即可）：%+v", res.Nodes[0])
	}
	if _, ok := hub.enrolled[id]; ok {
		t.Error("名单不回滚：回滚只会让重跑再写一遍")
	}
}
