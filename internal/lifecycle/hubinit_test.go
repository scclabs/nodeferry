package lifecycle

// 这一组测试盯的是 `hub init` 的**端到端行为**：一条命令之后执行机上该有的东西都在、
// 重跑不再产生任何副作用、这台机器没 systemd 时也说得清楚。
//
// 三处替身（都只替"环境"，不替被测逻辑）：
//   - 假 API server：Resolve 要真的问一次 API 才能算出控制面（真集群进不了单测）；
//   - 假 Runner：systemctl 不能真跑（跑起来会动开发机）；
//   - 一个真的 unix 监听：自检那一步就是"真连一下"，用一个真 listener 才算验到。

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/scclabs/nodeferry/internal/exitcode"
)

// fakeRunner 是一个只记账的 Runner：回答 systemctl 的几个问句，其余命令记下就返回空。
type fakeRunner struct {
	mu        sync.Mutex
	calls     [][]string
	active    bool
	noSystemd bool
}

func (f *fakeRunner) Run(_ context.Context, argv []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	if len(argv) == 0 {
		return "", errors.New("empty command")
	}
	switch {
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "--version":
		if f.noSystemd {
			return "", errors.New("exec: \"systemctl\": executable file not found in $PATH")
		}
		return "systemd 249 (249.11-0ubuntu3)", nil
	case argv[0] == "systemctl" && len(argv) > 1 && argv[1] == "is-active":
		if f.active {
			return "active", nil
		}
		return "inactive", errors.New("exit status 3")
	}
	return "", nil
}

// has 报告是否执行过某条命令（按前缀匹配）。
func (f *fakeRunner) has(prefix ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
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

// fakeAPI 是一个只回 NodeList 的假 API server（自签证书）。
type fakeAPI struct {
	server *httptest.Server
	caPEM  []byte
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	nodes := []corev1.Node{{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "cp-1",
			Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""},
		},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "192.0.2.10"},
		}},
	}}
	list := corev1.NodeList{TypeMeta: metav1.TypeMeta{Kind: "NodeList", APIVersion: "v1"}, Items: nodes}
	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/nodes") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}))
	certPEM, tlsCert := selfSignedCert(t)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &fakeAPI{server: srv, caPEM: certPEM}
}

func selfSignedCert(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// writeKubeconfig 造一份能通过 setup.Resolve 的登记凭据。
func writeKubeconfig(t *testing.T, api *fakeAPI) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster-a.conf")
	body := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
  - name: cluster-a
    cluster:
      server: %s
      certificate-authority-data: %s
users:
  - name: admin
    user:
      token: test-token
contexts:
  - name: cluster-a-ctx
    context:
      cluster: cluster-a
      user: admin
current-context: cluster-a-ctx
`, api.server.URL, base64.StdEncoding.EncodeToString(api.caPEM))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// initFixture 备好一次 hub init 所需的现场：临时 HOME、短 socket 路径、假的启停器。
//
// 为什么预写一份只含 socket 的 nodeferry.yaml：socket 的默认值跟着 $HOME 走，
// 而 macOS 上 t.TempDir() 的路径很长，unix socket 的 104 字节上限会被撞到。
// 顺带这条也验了 LandArtifacts 的行为：它加载既有配置、只覆盖 clusters。
type initFixture struct {
	home     string
	root     string
	unitDir  string
	socket   string
	self     string
	runner   *fakeRunner
	listener net.Listener
}

func newInitFixture(t *testing.T) *initFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".nodeferry")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// 短路径：把 socket 放在一个独立的短目录下。
	sockDir, err := os.MkdirTemp("", "nf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socket := filepath.Join(sockDir, "hub.sock")
	if err := os.WriteFile(filepath.Join(root, "nodeferry.yaml"), []byte("socket: "+socket+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(t.TempDir(), "nodeferry")
	if err := os.WriteFile(self, []byte("#!/bin/sh\n# fake binary: identifiable content is enough\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 一个真的 unix 监听：自检要求"提交面真的连得上"。
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("failed to start test unix listener: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return &initFixture{
		home: home, root: root,
		unitDir: filepath.Join(t.TempDir(), "units"),
		socket:  socket, self: self,
		runner: &fakeRunner{active: true}, listener: ln,
	}
}

func (f *initFixture) options(kubeconfig string) HubOptions {
	return HubOptions{
		Kubeconfigs: []string{kubeconfig},
		Listen:      "192.0.2.5", // 节点能连到的文档地址段 IP：回环/0.0.0.0/域名都会被 Listen.Validate 拒
		UnitDir:     f.unitDir,
		SelfPath:    f.self,
		Runner:      f.runner,
	}
}

func TestHubInitEndToEnd(t *testing.T) {
	fx := newInitFixture(t)
	kubeconfig := writeKubeconfig(t, newFakeAPI(t))

	res, err := HubInit(context.Background(), fx.options(kubeconfig))
	if err != nil {
		t.Fatalf("hub init should succeed: %v", err)
	}
	if !res.Changed() {
		t.Error("first initialization must have changes")
	}
	if res.Listen != "192.0.2.5" {
		t.Errorf("listen.address should be the --listen value, actual %q", res.Listen)
	}
	if res.CAReused {
		t.Error("first initialization should create a new CA")
	}
	if len(res.CAFingerprint) != 64 {
		t.Errorf("CA fingerprint should be sha256 (64-digit hex), actual %q", res.CAFingerprint)
	}
	if res.Service != ServiceActive {
		t.Errorf("service should be active, actual %q（%s）", res.Service, res.ServiceReason)
	}
	if !res.SocketProbed {
		t.Error("self-check must have actually connected to the submit surface once")
	}

	// 配置文件：listen.address 与集群都写进去了。
	cfg, err := os.ReadFile(filepath.Join(fx.root, "nodeferry.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"192.0.2.5", "cluster-a"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("config should contain %q：\n%s", want, cfg)
		}
	}
	// 登记凭据落到了约定位置。
	if _, err := os.Stat(filepath.Join(fx.root, "kubeconfig", "cluster-a.conf")); err != nil {
		t.Errorf("enrollment credential should be copied to the agreed location: %v", err)
	}

	// 四件套齐全，且私钥 0600。
	for name, mode := range map[string]os.FileMode{
		"ca.crt": 0o644, "ca.key": 0o600, "hub.crt": 0o644, "hub.key": 0o600,
	} {
		p := filepath.Join(fx.root, "pki", name)
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("%s should exist: %v", name, err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("%s permission should be %o, actual %o", name, mode, fi.Mode().Perm())
		}
	}

	// 二进制：内容 = 传入的那一份，权限 0755。
	binPath := filepath.Join(fx.root, "bin", "nodeferry")
	got, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("binary should be installed: %v", err)
	}
	want, _ := os.ReadFile(fx.self)
	if string(got) != string(want) {
		t.Error("the installed one should be exactly the given binary (what's pushed is always the local copy)")
	}
	if fi, err := os.Stat(binPath); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("binary permission should be 0755, actual %v", fi.Mode().Perm())
	}

	// 单元：路径、HOME、ExecStart 都写对。
	unit, err := os.ReadFile(filepath.Join(fx.unitDir, "nodeferry-hub.service"))
	if err != nil {
		t.Fatalf("unit should be installed: %v", err)
	}
	for _, want := range []string{
		"Environment=HOME=" + fx.home,
		"ExecStart=" + binPath + " hub serve",
		"Restart=always",
	} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit should contain %q：\n%s", want, unit)
		}
	}

	// 启停动作：daemon-reload → enable → restart → is-active。
	for _, want := range [][]string{
		{"systemctl", "daemon-reload"},
		{"systemctl", "enable", "nodeferry-hub.service"},
		{"systemctl", "restart", "nodeferry-hub.service"},
		{"systemctl", "is-active", "nodeferry-hub.service"},
	} {
		if !fx.runner.has(want...) {
			t.Errorf("should have executed %v", want)
		}
	}
}

func TestHubInitRerunIsIdempotent(t *testing.T) {
	fx := newInitFixture(t)
	kubeconfig := writeKubeconfig(t, newFakeAPI(t))

	if _, err := HubInit(context.Background(), fx.options(kubeconfig)); err != nil {
		t.Fatalf("first initialization should succeed: %v", err)
	}
	cfgPath := filepath.Join(fx.root, "nodeferry.yaml")
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	caBefore, err := os.ReadFile(filepath.Join(fx.root, "pki", "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	// 重新记账：这一轮里不该出现 restart。
	fx.runner.mu.Lock()
	fx.runner.calls = nil
	fx.runner.mu.Unlock()

	res, err := HubInit(context.Background(), fx.options(kubeconfig))
	if err != nil {
		t.Fatalf("rerun should succeed (idempotent): %v", err)
	}
	if res.Changed() {
		t.Errorf("rerun should produce no changes：%+v", res)
	}
	if !res.CAReused {
		t.Error("rerun must reuse the existing CA (rebuilding it would invalidate all issued certs)")
	}
	if res.Service != ServiceActive {
		t.Errorf("service should still be active on rerun, actual %q（%s）", res.Service, res.ServiceReason)
	}
	if !strings.Contains(res.ServiceReason, "not restarted") {
		t.Errorf("on rerun without changes the service should not restart, actual note：%q", res.ServiceReason)
	}
	if fx.runner.has("systemctl", "restart") {
		t.Error("rerun without changes should not restart the service (it would interrupt the running hub)")
	}
	after, _ := os.ReadFile(cfgPath)
	if string(before) != string(after) {
		t.Error("rerun should not change the config file content")
	}
	caAfter, _ := os.ReadFile(filepath.Join(fx.root, "pki", "ca.crt"))
	if string(caBefore) != string(caAfter) {
		t.Error("rerun should not rebuild the CA")
	}
}

func TestHubInitDryRunWritesNothing(t *testing.T) {
	fx := newInitFixture(t)
	kubeconfig := writeKubeconfig(t, newFakeAPI(t))
	opts := fx.options(kubeconfig)
	opts.DryRun = true

	res, err := HubInit(context.Background(), opts)
	if err != nil {
		t.Fatalf("dry-run should succeed: %v", err)
	}
	if !res.DryRun {
		t.Error("the result should be marked as dry-run")
	}
	if res.Listen != "192.0.2.5" {
		t.Errorf("dry-run must also report the derived result, actual %q", res.Listen)
	}
	for _, p := range []string{
		filepath.Join(fx.root, "bin"),
		filepath.Join(fx.root, "pki"),
		filepath.Join(fx.unitDir, "nodeferry-hub.service"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("dry-run should not create %s", p)
		}
	}
	if fx.runner.has("systemctl", "restart") {
		t.Error("dry-run should not touch the service")
	}
}

func TestHubInitWithoutSystemdStillInstalls(t *testing.T) {
	fx := newInitFixture(t)
	fx.runner = &fakeRunner{noSystemd: true}
	kubeconfig := writeKubeconfig(t, newFakeAPI(t))

	res, err := HubInit(context.Background(), fx.options(kubeconfig))
	if err != nil {
		t.Fatalf("install should still complete without systemd: %v", err)
	}
	if res.Service != ServiceSkipped {
		t.Errorf("without systemctl the service state should be skipped, actual %q", res.Service)
	}
	if res.ServiceReason == "" {
		t.Error("skipping must explain why (otherwise the field can only guess)")
	}
	if _, err := os.Stat(filepath.Join(fx.unitDir, "nodeferry-hub.service")); err != nil {
		t.Errorf("the unit should still be in place (usable directly next time systemd is available): %v", err)
	}
}

// TestHubInitNeedsListenOnFirstInit：首次初始化**必须**由 `--listen` 给出节点能连到的 IP。
//
// 地址不再自动推导（执行机常有多张网卡，推错一次的代价是所有节点握手失败），所以"没给"这件事
// 必须是**用法错误**（退出码 2：什么都没做），而且不能顺手写下半份配置。
func TestHubInitNeedsListenOnFirstInit(t *testing.T) {
	fx := newInitFixture(t)
	opts := fx.options(writeKubeconfig(t, newFakeAPI(t)))
	opts.Listen = ""

	_, err := HubInit(context.Background(), opts)
	if err == nil {
		t.Fatal("without --listen and without a configured address it must refuse")
	}
	if code, _ := exitcode.Of(err); code != exitcode.Usage {
		t.Errorf("a missing --listen is a usage error (2), got exit code %d: %v", code, err)
	}
	for _, want := range []string{"--listen", "ip route get"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must say what to do next (contain %q): %v", want, err)
		}
	}
	assertNothingInstalled(t, fx)
}

// TestHubInitRejectsBadListen：给的 IP 必须合格——含糊的（0.0.0.0）、节点连不到的（回环）、
// 名字而不是地址的，都在写任何东西之前就被拒。判据来自 rolecfg.Listen.Validate（配置层同一份规则）。
func TestHubInitRejectsBadListen(t *testing.T) {
	cases := []struct{ why, listen, want string }{
		{"unspecified", "0.0.0.0", "unspecified address"},
		{"loopback", "127.0.0.1", "loopback address"},
		{"hostname, not a literal", "hub.example.invalid", "is not an IP"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			fx := newInitFixture(t)
			opts := fx.options(writeKubeconfig(t, newFakeAPI(t)))
			opts.Listen = tc.listen

			_, err := HubInit(context.Background(), opts)
			if err == nil {
				t.Fatalf("--listen %s must be refused", tc.listen)
			}
			if code, _ := exitcode.Of(err); code != exitcode.Usage {
				t.Errorf("a bad --listen is a usage error (2), got exit code %d: %v", code, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error should contain %q: %v", tc.want, err)
			}
			assertNothingInstalled(t, fx)
		})
	}
}

// TestHubInitReusesListenOnRerun：重跑（= 文档里的"执行机升级"）不必重敲 --listen——
// 配置里已经有值就沿用。这条是"强制首次"与"重跑幂等"能同时成立的关键。
func TestHubInitReusesListenOnRerun(t *testing.T) {
	fx := newInitFixture(t)
	kubeconfig := writeKubeconfig(t, newFakeAPI(t))
	if _, err := HubInit(context.Background(), fx.options(kubeconfig)); err != nil {
		t.Fatalf("first initialization should succeed: %v", err)
	}

	opts := fx.options(kubeconfig)
	opts.Listen = "" // 不给：应当沿用配置里那一份
	res, err := HubInit(context.Background(), opts)
	if err != nil {
		t.Fatalf("rerun without --listen must reuse the configured address: %v", err)
	}
	if res.Listen != "192.0.2.5" {
		t.Errorf("rerun should reuse 192.0.2.5, got %q", res.Listen)
	}
	if res.Changed() {
		t.Errorf("rerun must stay idempotent: %+v", res.Steps)
	}
}

// TestHubInitRefusesListenChange：已有地址时想换一个——拒绝。地址已经被签进服务端证书的 SAN，
// 悄悄改配置只会让"配置说新地址、证书还是老地址"，而症状是所有节点握手失败。
func TestHubInitRefusesListenChange(t *testing.T) {
	fx := newInitFixture(t)
	kubeconfig := writeKubeconfig(t, newFakeAPI(t))
	if _, err := HubInit(context.Background(), fx.options(kubeconfig)); err != nil {
		t.Fatalf("first initialization should succeed: %v", err)
	}
	before := readConfig(t, fx)

	opts := fx.options(kubeconfig)
	opts.Listen = "192.0.2.6"
	_, err := HubInit(context.Background(), opts)
	if err == nil {
		t.Fatal("changing an address that is already in the certificate must be refused, not silently applied")
	}
	for _, want := range []string{"192.0.2.5", "192.0.2.6", "SAN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error should contain %q: %v", want, err)
		}
	}
	if after := readConfig(t, fx); after != before {
		t.Errorf("a refused run must not touch the config:\nbefore: %s\nafter: %s", before, after)
	}
}

// TestHubInitRejectsCertNotCoveringListen：配置被手工改成另一个（合法）IP 时，证书的 SAN 对不上——
// 必须在复用分支当场报错。否则服务起得来、自检也过，但每个 agent 都会因 ServerName 不匹配失败。
func TestHubInitRejectsCertNotCoveringListen(t *testing.T) {
	fx := newInitFixture(t)
	kubeconfig := writeKubeconfig(t, newFakeAPI(t))
	if _, err := HubInit(context.Background(), fx.options(kubeconfig)); err != nil {
		t.Fatalf("first initialization should succeed: %v", err)
	}
	cfgPath := filepath.Join(fx.root, "nodeferry.yaml")
	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.Replace(string(body), "address: 192.0.2.5", "address: 192.0.2.6", 1)
	if patched == string(body) {
		t.Fatalf("test setup: listen.address not found in the config:\n%s", body)
	}
	if err := os.WriteFile(cfgPath, []byte(patched), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := fx.options(kubeconfig)
	opts.Listen = "" // 沿用配置里的 192.0.2.6，而证书的 SAN 还是 192.0.2.5
	_, err = HubInit(context.Background(), opts)
	if err == nil {
		t.Fatal("a certificate that does not cover the configured address must be reported, not reused silently")
	}
	for _, want := range []string{"192.0.2.6", "SAN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error should contain %q: %v", want, err)
		}
	}
}

// assertNothingInstalled 断言这一轮什么都没落盘（失败发生在写文件之前）。
func assertNothingInstalled(t *testing.T, fx *initFixture) {
	t.Helper()
	for _, p := range []string{
		filepath.Join(fx.root, "bin"),
		filepath.Join(fx.root, "pki"),
		filepath.Join(fx.unitDir, "nodeferry-hub.service"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("nothing should be written when the inputs are refused, but %s exists", p)
		}
	}
}

// readConfig 读回执行机配置原文（判"有没有被改"用字节比较，不看时间戳）。
func readConfig(t *testing.T, fx *initFixture) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fx.root, "nodeferry.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestHubInitNeedsKubeconfig(t *testing.T) {
	if _, err := HubInit(context.Background(), HubOptions{}); err == nil {
		t.Fatal("without kubeconfig it must error")
	}
}
