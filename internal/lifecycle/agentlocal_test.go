package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// 这一组测试盯的是 `agent install --local`（节点本机那一半）的端到端行为：
// 一条命令之后节点上该有的东西都在、重跑不再产生任何副作用、"装完能不能接入"有硬证据。
//
// 替身只有两处，都只替"环境"：假 Runner（systemctl 与自检命令不能真跑）与临时 HOME
// （配置、凭据、单元的落点必须由 HOME 决定，否则测的就不是 agent 将来跑的那套路径）。

// agentRunner 假装是节点上的 systemd 与"刚装好的那一份二进制"。
//
// 它真的会写 agent.crt（当被要求跑 `agent run --once` 时）：入网成功的判据就是那个文件，
// 让替身把它写出来，测试才真的验到了"自检成功 → 报告里 enrolled=true"这条链。
type agentRunner struct {
	mu      sync.Mutex
	calls   [][]string
	active  bool
	certOn  func()
	checkEr error
	// staysInactive 让 `systemctl restart` 之后单元**不**变成 active（模拟"新二进制起不来"）。
	staysInactive bool
	// disableErr 是 `systemctl disable --now` 的回答（模拟单元不存在时的非零退出）。
	disableErr error
}

func (r *agentRunner) Run(_ context.Context, argv []string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string(nil), argv...))
	if len(argv) == 0 {
		return "", errors.New("空命令")
	}
	switch {
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "--version":
		return "systemd 249 (249.11-0ubuntu3)", nil
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "is-active":
		if r.active {
			return "active", nil
		}
		return "inactive", errors.New("exit status 3")
	case argv[0] == "systemctl" && len(argv) > 1 && (argv[1] == "restart" || argv[1] == "start"):
		// 默认重启后就是 active；staysInactive 模拟"新二进制起不来"（重启命令返回 0，服务却没活）。
		r.active = !r.staysInactive
		return "", nil
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "disable":
		if r.disableErr != nil {
			return "Failed to disable unit", r.disableErr
		}
		r.active = false
		return "", nil
	case len(argv) > 2 && argv[1] == "agent" && argv[2] == "run":
		if r.checkEr != nil {
			return "agent 自检输出", r.checkEr
		}
		if r.certOn != nil {
			r.certOn()
		}
		return "已接入 hub", nil
	}
	return "", nil
}

// count 数某个前缀开头的命令出现了几次（幂等判据要看"有没有第二次重启"）。
func (r *agentRunner) count(prefix ...string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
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
			n++
		}
	}
	return n
}

func (r *agentRunner) has(prefix ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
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

// agentFixture 造一台"全新节点"：临时 HOME、可读的 machine-id、一套真 CA、一枚真凭据。
type agentFixture struct {
	home      string
	unitDir   string
	idFile    string
	token     []byte
	hub       string
	paths     identity.Paths
	machineID string
	certPath  string
}

func newAgentFixture(t *testing.T) *agentFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)

	idFile := filepath.Join(t.TempDir(), "machine-id")
	machineID := "0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(idFile, []byte(machineID+"\n"), 0o444); err != nil {
		t.Fatal(err)
	}

	pki := filepath.Join(home, ".nodeferry", "pki")
	if err := os.MkdirAll(pki, 0o700); err != nil {
		t.Fatal(err)
	}
	files := identity.CAFiles{
		CACert:     filepath.Join(pki, "ca.crt"),
		CAKey:      filepath.Join(pki, "ca.key"),
		ServerCert: filepath.Join(pki, "hub.crt"),
		ServerKey:  filepath.Join(pki, "hub.key"),
	}
	if _, err := identity.InitHubCA(files, "test-hub", []string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(files.CACert)
	if err != nil {
		t.Fatal(err)
	}

	tok, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	hub := "127.0.0.1:27443"
	tf := identity.TokenFile{Hub: hub, Token: tok.String(), CACertPEM: string(caPEM), MachineID: machineID}
	tokenPath := filepath.Join(t.TempDir(), "enroll.yaml")
	if err := tf.Save(tokenPath); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	return &agentFixture{
		home:      home,
		unitDir:   t.TempDir(),
		idFile:    idFile,
		token:     token,
		hub:       hub,
		paths:     identity.Paths{MachineIDFile: idFile},
		machineID: machineID,
		certPath:  filepath.Join(pki, "agent.crt"),
	}
}

func (f *agentFixture) opts(run Runner) LocalOptions {
	return LocalOptions{
		Token:    f.token,
		UnitDir:  f.unitDir,
		Paths:    f.paths,
		SelfPath: f.selfBinary(),
		Runner:   run,
	}
}

// selfBinary 造一份"刚被推上来的二进制"：内容随意，但它必须真的存在（要算 sha256、要复制）。
func (f *agentFixture) selfBinary() string {
	p := filepath.Join(filepath.Dir(f.idFile), "nodeferry-pushed")
	_ = os.WriteFile(p, []byte("#!/bin/sh\n# 假二进制：只用来验证“内容一致就不重写”\n"), 0o755)
	return p
}

func TestAgentInstallLocalEndToEnd(t *testing.T) {
	f := newAgentFixture(t)
	run := &agentRunner{certOn: func() {
		if err := os.WriteFile(f.certPath, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600); err != nil {
			t.Errorf("写 agent.crt: %v", err)
		}
	}}

	res, err := AgentInstallLocal(context.Background(), f.opts(run))
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if !res.Changed() {
		t.Error("全新节点上应当报告有改动")
	}
	if !res.SelfChecked {
		t.Error("服务原本没在跑时应当跑一次 `agent run --once` 作接入自检")
	}
	if !res.Enrolled {
		t.Error("自检成功后应当报告已入网（agent.crt 存在）")
	}
	if res.Service != ServiceActive {
		t.Errorf("服务状态应为 %s，得到 %q（%s）", ServiceActive, res.Service, res.ServiceReason)
	}
	if res.MachineID != f.machineID {
		t.Errorf("machine-id 应取自本机：want %s got %s", f.machineID, res.MachineID)
	}

	// 二进制：内容一致（payload.Install 用 sha256 比对），且落在约定位置。
	bin := filepath.Join(f.home, ".nodeferry", "bin", systemd.BinaryName)
	if got, err := os.ReadFile(bin); err != nil || string(got) != mustRead(t, f.selfBinary()) {
		t.Errorf("装好的二进制内容不对: %v", err)
	}
	// 凭据：0600（它是身份本体）。
	info, err := os.Stat(filepath.Join(f.home, ".nodeferry", "enroll.yaml"))
	if err != nil {
		t.Fatalf("凭据没落盘: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("凭据权限应为 0600，得到 %o", perm)
	}
	// agent.yaml：hub 地址取自凭据（不另立一份来源）。
	cfg, err := os.ReadFile(filepath.Join(f.home, ".nodeferry", "agent.yaml"))
	if err != nil {
		t.Fatalf("agent.yaml 没落盘: %v", err)
	}
	if !strings.Contains(string(cfg), f.hub) {
		t.Errorf("agent.yaml 里应当有 hub 地址 %s：\n%s", f.hub, cfg)
	}
	// 单元：落在指定目录，且 ExecStart 指向刚装好的那份二进制。
	unit, err := os.ReadFile(filepath.Join(f.unitDir, systemd.AgentUnit))
	if err != nil {
		t.Fatalf("单元没落盘: %v", err)
	}
	if !strings.Contains(string(unit), bin+" agent run") {
		t.Errorf("单元的 ExecStart 应当指向 %s：\n%s", bin, unit)
	}
}

func TestAgentInstallLocalRerunChangesNothing(t *testing.T) {
	f := newAgentFixture(t)
	first := &agentRunner{certOn: func() { _ = os.WriteFile(f.certPath, []byte("cert"), 0o600) }}
	if _, err := AgentInstallLocal(context.Background(), f.opts(first)); err != nil {
		t.Fatalf("第一次安装失败: %v", err)
	}

	second := &agentRunner{active: true} // 服务已经在跑
	res, err := AgentInstallLocal(context.Background(), f.opts(second))
	if err != nil {
		t.Fatalf("重跑失败: %v", err)
	}
	if res.Changed() {
		t.Errorf("重跑不该改动任何东西：binary=%v token=%v config=%v unit=%v",
			res.BinaryChanged, res.TokenChanged, res.ConfigChanged, res.UnitChanged)
	}
	if res.SelfChecked {
		t.Error("服务已经在跑时不该再跑 `agent run --once`（那会与在跑的 agent 抢同一条会话）")
	}
	if second.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("本轮无改动且服务在跑，不该重启服务")
	}
	sawLatest := false
	for _, s := range res.Steps {
		if s.State == StepSkipped {
			sawLatest = true
		}
	}
	if !sawLatest {
		t.Errorf("重跑应当逐项报\"已是最新\"：%v", res.Steps)
	}
}

func TestAgentInstallLocalDryRunWritesNothing(t *testing.T) {
	f := newAgentFixture(t)
	run := &agentRunner{}
	opts := f.opts(run)
	opts.Token = nil // 探测不需要凭据
	opts.DryRun = true

	res, err := AgentInstallLocal(context.Background(), opts)
	if err != nil {
		t.Fatalf("dry-run 失败: %v", err)
	}
	if res.Changed() {
		t.Error("dry-run 不该报告改动")
	}
	if res.Probe.MachineID != f.machineID || res.Probe.Unit != UnitAbsent || res.Probe.Installed {
		t.Errorf("dry-run 应当只报现状：%+v", res.Probe)
	}
	for _, p := range []string{
		filepath.Join(f.home, ".nodeferry", "bin", systemd.BinaryName),
		filepath.Join(f.home, ".nodeferry", "enroll.yaml"),
		filepath.Join(f.home, ".nodeferry", "agent.yaml"),
		filepath.Join(f.unitDir, systemd.AgentUnit),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("dry-run 不该写出 %s", p)
		}
	}
	if run.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("dry-run 不该动服务")
	}
}

func TestAgentInstallLocalWithoutTokenRefuses(t *testing.T) {
	f := newAgentFixture(t)
	opts := f.opts(&agentRunner{})
	opts.Token = nil
	if _, err := AgentInstallLocal(context.Background(), opts); err == nil {
		t.Fatal("没有凭据时必须拒绝：hub 地址与信任锚都从凭据来")
	}
}

func TestAgentInstallLocalSelfCheckFailureFailsInstall(t *testing.T) {
	f := newAgentFixture(t)
	run := &agentRunner{checkEr: errors.New("connection refused")}
	_, err := AgentInstallLocal(context.Background(), f.opts(run))
	if err == nil {
		t.Fatal("接入自检失败必须让整条命令失败：装完却连不上等于没装好")
	}
	if !strings.Contains(err.Error(), "enrollment self-check failed") {
		t.Errorf("错误文本要指出是哪一步：%v", err)
	}
}

func TestProbeTextRoundTrip(t *testing.T) {
	p := Probe{MachineID: "0123456789abcdef0123456789abcdef", Installed: true, Enrolled: false, Unit: UnitActive}
	got, err := ParseProbe(p.Text())
	if err != nil {
		t.Fatalf("解析自己渲染的输出失败: %v", err)
	}
	if got != p {
		t.Errorf("往返不一致：want %+v got %+v", p, got)
	}
}

// TestProbeChangedIsOptionalAndAuthoritative 钉住 changed 这一项的两种语义：
// 旧二进制不报它（nil = 不知道，不能当成"没改动"）；报了就以它为准（动过手的是节点那一端）。
func TestProbeChangedIsOptionalAndAuthoritative(t *testing.T) {
	base := Probe{MachineID: "0123456789abcdef0123456789abcdef", Installed: true, Enrolled: true, Unit: UnitActive}

	// 旧二进制：四行，没有 changed。
	old, err := ParseProbe(base.Text())
	if err != nil {
		t.Fatalf("缺 changed 时不该报错（更旧的节点也要能回话）：%v", err)
	}
	if old.Changed != nil {
		t.Errorf("节点没报 changed 时应当是「不知道」（nil），得到 %v", *old.Changed)
	}

	// 新二进制：报了就以它为准。
	yes := true
	withChanged := base
	withChanged.Changed = &yes
	got, err := ParseProbe(withChanged.Text())
	if err != nil {
		t.Fatalf("解析带 changed 的输出失败: %v", err)
	}
	if got.Changed == nil || !*got.Changed {
		t.Fatalf("changed=true 没解析出来：%+v", got)
	}

	// 节点说没改动，就压过本机那四个标志位（本机那条路才用它们）。
	local := &LocalResult{BinaryChanged: true, Probe: Probe{Changed: boolPtrFalse()}}
	if local.Changed() {
		t.Error("节点报 changed=false 时必须听节点的")
	}
	// 节点没报时，退回本机的标志位。
	fallback := &LocalResult{BinaryChanged: true}
	if !fallback.Changed() {
		t.Error("节点没报 changed 时要用本机标志位判断")
	}
}

func boolPtrFalse() *bool { f := false; return &f }

func TestParseProbeRejectsBrokenOutput(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"未知键", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\nfuture=1\n"},
		{"缺键", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\n"},
		{"重复键", "machineId=0123456789abcdef0123456789abcdef\nmachineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\n"},
		{"machine-id 非法", "machineId=cn-1\ninstalled=false\nenrolled=false\nunit=absent\n"},
		{"不是键值行", "nodeferry: 装好了\n"},
		{"changed 不是布尔", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\nchanged=yes\n"},
		{"unit 取值非法", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=running\n"},
	}
	for _, c := range cases {
		if _, err := ParseProbe(c.in); err == nil {
			t.Errorf("%s：应当报错，但通过了", c.name)
		}
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
