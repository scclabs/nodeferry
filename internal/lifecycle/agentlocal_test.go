package lifecycle

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
		return "", errors.New("empty command")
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
			return "agent self-check output", r.checkEr
		}
		if r.certOn != nil {
			r.certOn()
		}
		return "enrolled with hub", nil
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
	nodeRoot  string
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
		nodeRoot:  t.TempDir(),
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
		NodeRoot: f.nodeRoot,
		Paths:    f.paths,
		SelfPath: f.selfBinary(),
		Runner:   run,
	}
}

// selfBinary 造一份"刚被推上来的二进制"：内容随意，但它必须真的存在（要算 sha256、要复制）。
func (f *agentFixture) selfBinary() string {
	p := filepath.Join(filepath.Dir(f.idFile), "nodeferry-pushed")
	_ = os.WriteFile(p, []byte("#!/bin/sh\n# fake binary: only used to verify identical content is not rewritten\n"), 0o755)
	return p
}

func TestAgentInstallLocalEndToEnd(t *testing.T) {
	f := newAgentFixture(t)
	run := &agentRunner{certOn: func() {
		if err := os.WriteFile(f.certPath, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600); err != nil {
			t.Errorf("write agent.crt: %v", err)
		}
	}}

	res, err := AgentInstallLocal(context.Background(), f.opts(run))
	if err != nil {
		t.Fatalf("install failed: %v", err)
	}
	if !res.Changed() {
		t.Error("a fresh node should report changes")
	}
	if !res.SelfChecked {
		t.Error("when the service was not running, should run once `agent run --once` as the enroll self-check")
	}
	if !res.Enrolled {
		t.Error("after a successful self-check it should report enrolled (agent.crt exists)")
	}
	if res.Service != ServiceActive {
		t.Errorf("service state should be %s, got %q (%s)", ServiceActive, res.Service, res.ServiceReason)
	}
	if res.MachineID != f.machineID {
		t.Errorf("machine-id should come from this machine：want %s got %s", f.machineID, res.MachineID)
	}

	// 二进制：内容一致（payload.Install 用 sha256 比对），且落在约定位置。
	bin := filepath.Join(f.home, ".nodeferry", "bin", systemd.BinaryName)
	if got, err := os.ReadFile(bin); err != nil || string(got) != mustRead(t, f.selfBinary()) {
		t.Errorf("installed binary content is wrong: %v", err)
	}
	// 凭据：0600（它是身份本体）。
	info, err := os.Stat(filepath.Join(f.home, ".nodeferry", "enroll.yaml"))
	if err != nil {
		t.Fatalf("credential not written to disk: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("credential permission should be 0600, got %o", perm)
	}
	// agent.yaml：hub 地址取自凭据（不另立一份来源）。
	cfg, err := os.ReadFile(filepath.Join(f.home, ".nodeferry", "agent.yaml"))
	if err != nil {
		t.Fatalf("agent.yaml not written: %v", err)
	}
	if !strings.Contains(string(cfg), f.hub) {
		t.Errorf("agent.yaml should contain hub address %s：\n%s", f.hub, cfg)
	}
	// 单元：落在指定目录，且 ExecStart 指向刚装好的那份二进制。
	unit, err := os.ReadFile(filepath.Join(f.unitDir, systemd.AgentUnit))
	if err != nil {
		t.Fatalf("unit not written: %v", err)
	}
	if !strings.Contains(string(unit), bin+" agent run") {
		t.Errorf("the unit's ExecStart should point to %s：\n%s", bin, unit)
	}
}

func TestAgentInstallLocalRerunChangesNothing(t *testing.T) {
	f := newAgentFixture(t)
	first := &agentRunner{certOn: func() { _ = os.WriteFile(f.certPath, []byte("cert"), 0o600) }}
	if _, err := AgentInstallLocal(context.Background(), f.opts(first)); err != nil {
		t.Fatalf("first install failed: %v", err)
	}

	second := &agentRunner{active: true} // service already running
	res, err := AgentInstallLocal(context.Background(), f.opts(second))
	if err != nil {
		t.Fatalf("rerun failed: %v", err)
	}
	if res.Changed() {
		t.Errorf("rerun should change nothing：binary=%v token=%v config=%v unit=%v",
			res.BinaryChanged, res.TokenChanged, res.ConfigChanged, res.UnitChanged)
	}
	if res.SelfChecked {
		t.Error("should not run again while the service is running `agent run --once` (it would contend with the running agent for the same session)")
	}
	if second.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("no changes this round and the service is running: should not restart the service")
	}
	sawLatest := false
	for _, s := range res.Steps {
		if s.State == StepSkipped {
			sawLatest = true
		}
	}
	if !sawLatest {
		t.Errorf("rerun should report each item as \"already up to date\"：%v", res.Steps)
	}
}

func TestAgentInstallLocalDryRunWritesNothing(t *testing.T) {
	f := newAgentFixture(t)
	run := &agentRunner{}
	opts := f.opts(run)
	opts.Token = nil // probing needs no credential
	opts.DryRun = true

	res, err := AgentInstallLocal(context.Background(), opts)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if res.Changed() {
		t.Error("dry-run should not report changes")
	}
	if res.Probe.MachineID != f.machineID || res.Probe.Unit != UnitAbsent || res.Probe.Installed {
		t.Errorf("dry-run should only report current state：%+v", res.Probe)
	}
	for _, p := range []string{
		filepath.Join(f.home, ".nodeferry", "bin", systemd.BinaryName),
		filepath.Join(f.home, ".nodeferry", "enroll.yaml"),
		filepath.Join(f.home, ".nodeferry", "agent.yaml"),
		filepath.Join(f.unitDir, systemd.AgentUnit),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("dry-run should not write %s", p)
		}
	}
	if run.has("systemctl", "restart", systemd.AgentUnit) {
		t.Error("dry-run should not touch the service")
	}
}

func TestAgentInstallLocalWithoutTokenRefuses(t *testing.T) {
	f := newAgentFixture(t)
	opts := f.opts(&agentRunner{})
	opts.Token = nil
	if _, err := AgentInstallLocal(context.Background(), opts); err == nil {
		t.Fatal("must refuse without a credential: hub address and trust anchor both come from the credential")
	}
}

func TestAgentInstallLocalSelfCheckFailureFailsInstall(t *testing.T) {
	f := newAgentFixture(t)
	run := &agentRunner{checkEr: errors.New("connection refused")}
	_, err := AgentInstallLocal(context.Background(), f.opts(run))
	if err == nil {
		t.Fatal("an enroll self-check failure must fail the whole command: installed but unreachable means not installed properly")
	}
	if !strings.Contains(err.Error(), "enrollment self-check failed") {
		t.Errorf("the error text must say which step：%v", err)
	}
}

func TestProbeTextRoundTrip(t *testing.T) {
	p := Probe{MachineID: "0123456789abcdef0123456789abcdef", Installed: true, Enrolled: false, Unit: UnitActive}
	got, err := ParseProbe(p.Text())
	if err != nil {
		t.Fatalf("failed to parse own rendered output: %v", err)
	}
	if got != p {
		t.Errorf("round trip mismatch: want %+v got %+v", p, got)
	}
}

// TestProbeChangedIsOptionalAndAuthoritative 钉住 changed 这一项的两种语义：
// 旧二进制不报它（nil = 不知道，不能当成"没改动"）；报了就以它为准（动过手的是节点那一端）。
func TestProbeChangedIsOptionalAndAuthoritative(t *testing.T) {
	base := Probe{MachineID: "0123456789abcdef0123456789abcdef", Installed: true, Enrolled: true, Unit: UnitActive}

	// 旧二进制：四行，没有 changed。
	old, err := ParseProbe(base.Text())
	if err != nil {
		t.Fatalf("missing changed should not error (older nodes must still answer)：%v", err)
	}
	if old.Changed != nil {
		t.Errorf("when the node does not report changed it should be 'unknown' (nil), got %v", *old.Changed)
	}

	// 新二进制：报了就以它为准。
	yes := true
	withChanged := base
	withChanged.Changed = &yes
	got, err := ParseProbe(withChanged.Text())
	if err != nil {
		t.Fatalf("failed to parse output with changed: %v", err)
	}
	if got.Changed == nil || !*got.Changed {
		t.Fatalf("changed=true was not parsed：%+v", got)
	}

	// 节点说没改动，就压过本机那四个标志位（本机那条路才用它们）。
	local := &LocalResult{BinaryChanged: true, Probe: Probe{Changed: boolPtrFalse()}}
	if local.Changed() {
		t.Error("when the node reports changed=false, trust the node")
	}
	// 节点没报时，退回本机的标志位。
	fallback := &LocalResult{BinaryChanged: true}
	if !fallback.Changed() {
		t.Error("when the node does not report changed, use the local flags")
	}
}

func boolPtrFalse() *bool { f := false; return &f }

func TestParseProbeRejectsBrokenOutput(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"unknown key", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\nfuture=1\n"},
		{"missing key", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\n"},
		{"duplicate key", "machineId=0123456789abcdef0123456789abcdef\nmachineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\n"},
		{"invalid machine-id", "machineId=cn-1\ninstalled=false\nenrolled=false\nunit=absent\n"},
		{"not a key=value line", "nodeferry: installed\n"},
		{"changed not a bool", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\nchanged=yes\n"},
		{"invalid unit value", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=running\n"},
		{"empty nodeName", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\nnodeName=\n"},
		{"blank nodeName", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\nnodeName=   \n"},
		{"nodeName with whitespace", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\nnodeName=worker 02\n"},
		{"controlPlane not a bool", "machineId=0123456789abcdef0123456789abcdef\ninstalled=false\nenrolled=false\nunit=absent\ncontrolPlane=yes\n"},
	}
	for _, c := range cases {
		if _, err := ParseProbe(c.in); err == nil {
			t.Errorf("%s：should error but passed", c.name)
		}
	}
}

func TestProbeNodeNameAndControlPlaneRoundTripAndCompat(t *testing.T) {
	// 旧格式：没有 nodeName 与 controlPlane，必须向后兼容。
	oldOut := "machineId=0123456789abcdef0123456789abcdef\ninstalled=true\nenrolled=true\nunit=active\n"
	oldProbe, err := ParseProbe(oldOut)
	if err != nil {
		t.Fatalf("legacy probe output should parse without error: %v", err)
	}
	if oldProbe.NodeName != "" || oldProbe.ControlPlane != nil {
		t.Errorf("legacy probe should leave NodeName empty and ControlPlane nil, got %+v", oldProbe)
	}

	// 新格式：含 nodeName、controlPlane、changed，Text -> ParseProbe 完整往返。
	cpTrue := true
	changedTrue := true
	want := Probe{
		MachineID:    "0123456789abcdef0123456789abcdef",
		Installed:    true,
		Enrolled:     false,
		Unit:         UnitInactive,
		Changed:      &changedTrue,
		NodeName:     "worker-02",
		ControlPlane: &cpTrue,
	}
	rendered := want.Text()
	if !strings.Contains(rendered, "nodeName=worker-02\n") || !strings.Contains(rendered, "controlPlane=true\n") {
		t.Fatalf("rendered probe missing new fields:\n%s", rendered)
	}
	got, err := ParseProbe(rendered)
	if err != nil {
		t.Fatalf("ParseProbe failed: %v", err)
	}
	if got.NodeName != want.NodeName {
		t.Errorf("NodeName = %q, want %q", got.NodeName, want.NodeName)
	}
	if got.ControlPlane == nil || *got.ControlPlane != *want.ControlPlane {
		t.Errorf("ControlPlane = %v, want %v", got.ControlPlane, *want.ControlPlane)
	}
	if got.Changed == nil || *got.Changed != *want.Changed {
		t.Errorf("Changed = %v, want %v", got.Changed, *want.Changed)
	}

	// NodeName 为空时 Text 不输出 nodeName= 行。
	cpFalse := false
	noName := Probe{
		MachineID:    "0123456789abcdef0123456789abcdef",
		Installed:    false,
		Enrolled:     false,
		Unit:         UnitAbsent,
		ControlPlane: &cpFalse,
	}
	if strings.Contains(noName.Text(), "nodeName=") {
		t.Errorf("empty NodeName must not be emitted in Probe.Text():\n%s", noName.Text())
	}
	parsedNoName, err := ParseProbe(noName.Text())
	if err != nil {
		t.Fatalf("ParseProbe(noName) failed: %v", err)
	}
	if parsedNoName.NodeName != "" || parsedNoName.ControlPlane == nil || *parsedNoName.ControlPlane {
		t.Errorf("parsedNoName mismatch: %+v", parsedNoName)
	}
}

func makeTestCertPEM(t *testing.T, cn string) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func writeRootFile(t *testing.T, root, absPath string, content []byte) {
	t.Helper()
	full := filepath.Join(root, absPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAgentInstallLocalProbeNodeNameAndControlPlane(t *testing.T) {
	t.Run("priority 1a: kubelet.conf inline client-certificate-data wins over env and hostname", func(t *testing.T) {
		f := newAgentFixture(t)
		certPEM, _ := makeTestCertPEM(t, "system:node:worker-cert-inline")
		conf := "apiVersion: v1\nkind: Config\nusers:\n- name: default-auth\n  user:\n    client-certificate-data: " +
			base64.StdEncoding.EncodeToString(certPEM) + "\n"
		writeRootFile(t, f.nodeRoot, "/etc/kubernetes/kubelet.conf", []byte(conf))
		writeRootFile(t, f.nodeRoot, "/etc/kubernetes/kubelet.env", []byte(`KUBELET_HOSTNAME="--hostname-override=worker-env"`+"\n"))

		opts := f.opts(&agentRunner{})
		opts.DryRun = true
		opts.Token = nil
		opts.Hostname = func() (string, error) { return "worker-host", nil }

		res, err := AgentInstallLocal(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Probe.NodeName != "worker-cert-inline" {
			t.Errorf("NodeName = %q, want %q", res.Probe.NodeName, "worker-cert-inline")
		}
		if res.Probe.ControlPlane == nil || *res.Probe.ControlPlane {
			t.Errorf("ControlPlane = %v, want false", res.Probe.ControlPlane)
		}
	})

	t.Run("priority 1b: kubelet.conf client-certificate file with key+cert PEM", func(t *testing.T) {
		f := newAgentFixture(t)
		certPEM, keyPEM := makeTestCertPEM(t, "system:node:worker-cert-file")
		combined := append(keyPEM, certPEM...)
		writeRootFile(t, f.nodeRoot, "/var/lib/kubelet/pki/kubelet-client-current.pem", combined)
		conf := "apiVersion: v1\nkind: Config\nusers:\n- name: default-auth\n  user:\n    client-certificate: /var/lib/kubelet/pki/kubelet-client-current.pem\n"
		writeRootFile(t, f.nodeRoot, "/etc/kubernetes/kubelet.conf", []byte(conf))

		opts := f.opts(&agentRunner{})
		opts.DryRun = true
		opts.Token = nil
		opts.Hostname = func() (string, error) { return "worker-host", nil }

		res, err := AgentInstallLocal(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Probe.NodeName != "worker-cert-file" {
			t.Errorf("NodeName = %q, want %q", res.Probe.NodeName, "worker-cert-file")
		}
	})

	t.Run("priority 2a: kubelet.env --hostname-override=<name>", func(t *testing.T) {
		f := newAgentFixture(t)
		writeRootFile(t, f.nodeRoot, "/etc/kubernetes/kubelet.env", []byte("# comment\nKUBELET_HOSTNAME=\"--hostname-override=worker-env-eq\"\n"))

		opts := f.opts(&agentRunner{})
		opts.DryRun = true
		opts.Token = nil
		opts.Hostname = func() (string, error) { return "worker-host", nil }

		res, err := AgentInstallLocal(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Probe.NodeName != "worker-env-eq" {
			t.Errorf("NodeName = %q, want %q", res.Probe.NodeName, "worker-env-eq")
		}
	})

	t.Run("priority 2b: kubelet.env --hostname-override <name> with quotes", func(t *testing.T) {
		f := newAgentFixture(t)
		writeRootFile(t, f.nodeRoot, "/etc/kubernetes/kubelet.env", []byte(`KUBELET_ARGS="--node-ip=10.0.0.12 --hostname-override 'worker-env-space'"`+"\n"))

		opts := f.opts(&agentRunner{})
		opts.DryRun = true
		opts.Token = nil
		opts.Hostname = func() (string, error) { return "worker-host", nil }

		res, err := AgentInstallLocal(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Probe.NodeName != "worker-env-space" {
			t.Errorf("NodeName = %q, want %q", res.Probe.NodeName, "worker-env-space")
		}
	})

	t.Run("priority 3: hostname fallback and localhost exclusion", func(t *testing.T) {
		f := newAgentFixture(t)
		opts := f.opts(&agentRunner{})
		opts.DryRun = true
		opts.Token = nil
		opts.Hostname = func() (string, error) { return "worker-host-03", nil }

		res, err := AgentInstallLocal(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Probe.NodeName != "worker-host-03" {
			t.Errorf("NodeName = %q, want %q", res.Probe.NodeName, "worker-host-03")
		}

		opts.Hostname = func() (string, error) { return "localhost", nil }
		res, err = AgentInstallLocal(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Probe.NodeName != "" {
			t.Errorf("localhost must not be used as NodeName, got %q", res.Probe.NodeName)
		}
	})

	t.Run("control-plane manifest detection (.yaml and .yml)", func(t *testing.T) {
		for _, manifest := range []string{
			"/etc/kubernetes/manifests/kube-apiserver.yaml",
			"/etc/kubernetes/manifests/kube-apiserver.yml",
		} {
			f := newAgentFixture(t)
			writeRootFile(t, f.nodeRoot, manifest, []byte("apiVersion: v1\nkind: Pod\n"))
			opts := f.opts(&agentRunner{})
			opts.DryRun = true
			opts.Token = nil
			opts.Hostname = func() (string, error) { return "cp-01", nil }

			res, err := AgentInstallLocal(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			if res.Probe.ControlPlane == nil || !*res.Probe.ControlPlane {
				t.Errorf("%s present: ControlPlane = %v, want true", manifest, res.Probe.ControlPlane)
			}
		}

		// 同名目录不算普通文件。
		f := newAgentFixture(t)
		if err := os.MkdirAll(filepath.Join(f.nodeRoot, "/etc/kubernetes/manifests/kube-apiserver.yaml"), 0o755); err != nil {
			t.Fatal(err)
		}
		opts := f.opts(&agentRunner{})
		opts.DryRun = true
		opts.Token = nil
		res, err := AgentInstallLocal(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Probe.ControlPlane == nil || *res.Probe.ControlPlane {
			t.Errorf("directory at kube-apiserver.yaml must not count as regular file: ControlPlane=%v", res.Probe.ControlPlane)
		}
	})
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// writeFileIfChanged 是凭据落盘的唯一入口，这里锁住它的三条行为。

func TestWriteFileIfChangedDoesNotFollowPlantedTempSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "enroll.yaml")
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("VICTIM"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 预置固定临时名上的符号链接：修复前 WriteFile 的 O_TRUNC 会写穿它。
	if err := os.Symlink(victim, path+".tmp"); err != nil {
		t.Fatal(err)
	}
	if changed, err := writeFileIfChanged(path, []byte("deadbeef"), 0o600); err != nil || !changed {
		t.Fatalf("writeFileIfChanged = (%v, %v), want (true, nil)", changed, err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "VICTIM" {
		t.Errorf("victim was written through the planted symlink: %q", got)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || mustRead(t, path) != "deadbeef" {
		t.Errorf("credential must be a regular 0600 file with the new content, mode %v", info.Mode())
	}
}

func TestWriteFileIfChangedUnchangedContentDoesNotRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "enroll.yaml")
	if _, err := writeFileIfChanged(path, []byte("deadbeef"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := writeFileIfChanged(path, []byte("deadbeef"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if changed || !os.SameFile(before, after) {
		t.Errorf("identical content and mode must not be rewritten: changed=%v", changed)
	}
}

func TestWriteFileIfChangedFixesLoosePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "enroll.yaml")
	if err := os.WriteFile(path, []byte("deadbeef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := writeFileIfChanged(path, []byte("deadbeef"), 0o600); err != nil || !changed {
		t.Fatalf("a permission fix should report changed=true: (%v, %v)", changed, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || mustRead(t, path) != "deadbeef" {
		t.Errorf("loose 0644 must be tightened to 0600 with content unchanged, got %o", info.Mode().Perm())
	}
}
