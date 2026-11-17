package cli

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/wire"
	"google.golang.org/grpc"
)

// roleHome 把 $HOME 指向临时目录并返回 ~/.nodeferry 的真实路径。
//
// 两个文件的落点都由 $HOME 决定，测试必须能造"文件在/不在/写错键"三种现场。
func roleHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return filepath.Join(home, ".nodeferry")
}

// shortSock 返回一个短路径的 unix socket 落点。
//
// 为什么不放在 t.TempDir() 里：unix socket 的路径上限是 104 字节（macOS 的 sun_path），
// 而 macOS 上 t.TempDir() 是 /var/folders/.../<很长的测试名>/001，加一个长测试名就超了；
// 超限时报的是 "bind: invalid argument"，看起来像权限问题，其实与权限无关。
func shortSock(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "nd")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "hub.sock")
}

// startSubmitFace 在 sock 上起一个**真的**提交面（gRPC 服务端）并返回收尾函数。
//
// 为什么不用裸 net.Listen：status 现在说的是提交面协议（Submit/Status/Watch），
// 一个只会 accept 的 listener 证明不了它能工作——测试停在那一层的话，
// 协议一侧改坏了它照样绿。这里只替掉 hub 的实现，RPC 名、字段与线格式都走 wire。
func startSubmitFace(t *testing.T, sock string) func() {
	t.Helper()
	return startSubmitFaceWith(t, sock, stubSubmit{})
}

// startSubmitFaceWith 起一个真的提交面，服务实现由调用方给。
//
// 替的只是 hub 的实现：RPC 名、字段类型、线格式全走 wire，连接也走真实的 unix socket。
func startSubmitFaceWith(t *testing.T, sock string, face wire.HubSubmitServer) func() {
	t.Helper()
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen on %s failed: %v", sock, err)
	}
	gs := grpc.NewServer()
	wire.RegisterHubSubmitServer(gs, face)
	go func() { _ = gs.Serve(lis) }()
	return func() {
		gs.Stop()
		_ = lis.Close()
	}
}

// stubSubmit 是提交面的最小服务端：只把 Status 答上来（CLI 的 status 只要这一条）。
type stubSubmit struct {
	wire.UnimplementedHubSubmitServer
}

func (stubSubmit) Status(context.Context, *wire.StatusRequest) (*wire.StatusResponse, error) {
	return &wire.StatusResponse{HubVersion: "0.0.0-test"}, nil
}

func writeRoleFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// exitCodeOf 直接问退出码契约，不重新实现一套分类判断。
func exitCodeOf(err error) (int, bool) { return exitcode.Of(err) }

const validExecYAML = `
listen:
  address: 192.0.2.10
  port: 27443
clusters:
  - name: cluster-a
    controlPlanes: [192.0.2.11, 192.0.2.12, 192.0.2.13]
    caFingerprint: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`

const validAgentYAML = `
hub: 192.0.2.10:27443
`

func TestConfigCheckBothMachinesUsable(t *testing.T) {
	dir := roleHome(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), validExecYAML)
	writeRoleFile(t, filepath.Join(dir, "agent.yaml"), validAgentYAML)

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"config", "check"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("should not error when both machines' config is usable: %v\n%s", err, out.String())
	}
	for _, want := range []string{"hub:", "agent:", "→ usable"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output should contain %q:\n%s", want, out.String())
		}
	}
	// 没有第三个角色：move / status / hub dispatch 读的就是 nodeferry.yaml 那一份。
	if strings.Contains(out.String(), "move:") {
		t.Errorf("there should no longer be a separate move role:\n%s", out.String())
	}
}

// TestConfigCheckMissingFileSaysDefaults：文件不存在**不算错**——它是"还没生成配置"的正常状态；
// 但输出必须把"文件存在"与"文件不存在，用默认值"分开说，并给出该写哪个文件。
func TestConfigCheckMissingFileSaysDefaults(t *testing.T) {
	dir := roleHome(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), validExecYAML)

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"config", "check"})
	// agent.yaml 不存在时用默认值：默认值凑不出一个能入网的 agent，因此整体是"不可用"。
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("when agent.yaml is missing the defaults are unusable and it should error")
	}
	got := out.String()
	if !strings.Contains(got, "nodeferry.yaml (file present)") {
		t.Errorf("the executor line should state the file exists:\n%s", got)
	}
	if !strings.Contains(got, "agent.yaml (file missing, using defaults)") {
		t.Errorf("the node line should state the default is in use:\n%s", got)
	}
	if !strings.Contains(got, "does not exist yet: write it by hand") {
		t.Errorf("when a file is missing, give the next step (which file to write):\n%s", got)
	}
}

func TestConfigCheckReportsProblemsAndFails(t *testing.T) {
	dir := roleHome(t)
	// nodeferry.yaml 缺 listen.address（默认值凑不出能跑的 hub），agent.yaml 里写错键。
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), "clusters: []\n")
	writeRoleFile(t, filepath.Join(dir, "agent.yaml"), "listen:\n  address: 192.0.2.10\n")

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"config", "check"})
	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("an unusable role must error (exit code 1)")
	}
	got := out.String()
	for _, want := range []string{"listen.address", "listen"} {
		if !strings.Contains(got, want) {
			t.Errorf("output should point out %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "not usable") {
		t.Errorf("should clearly say unusable:\n%s", got)
	}
}

func TestConfigCheckRoleFlag(t *testing.T) {
	dir := roleHome(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), validExecYAML)

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"config", "check", "--role", "hub"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("checking only hub should pass: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "agent:") {
		t.Errorf("--role hub should not also check other roles:\n%s", out.String())
	}

	// 角色名写错 = 用法错误（退出码 2），不是"检查失败"（1）。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"config", "check", "--role", "hubb"})
	err := root.ExecuteContext(context.Background())
	if err == nil || !isUsageErr(err) {
		t.Fatalf("a wrong --role should be a usage error, got %v", err)
	}
}

func TestConfigCheckNeedsNothingElseAndReportsMissingHome(t *testing.T) {
	// 这条命令恰恰用在"配置可能有问题"的时候：目录里只有一份能解析的执行机配置，
	// 没有任何别的文件，检查也必须能跑出自己的结论（这里是"缺 listen.address"）。
	dir := roleHome(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), "log:\n  level: info\n")

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"config", "check", "--role", "hub"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatalf("missing listen.address must report unusable: %v", err)
	}
	if !strings.Contains(out.String(), "hub:") {
		t.Errorf("should report the hub check result:\n%s", out.String())
	}

	// 连 $HOME 都没有（容器/systemd 里常见）：必须明确失败，而不是静默换个位置。
	t.Setenv("HOME", "")
	app2 := NewApp()
	var out2 bytes.Buffer
	app2.Out = &out2
	root = app2.NewRootCmd()
	root.SetArgs([]string{"config", "check", "--role", "hub"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("when the home directory cannot be found it must error")
	}
	// 失败原因打在逐项结果里（那是一行总账做不到的信息），因此断言输出而不是错误文本。
	if !strings.Contains(out2.String(), "home directory") {
		t.Errorf("the error should say the home directory cannot be found:\n%s", out2.String())
	}
}

func TestStatusUnreachableIsExitCodeFour(t *testing.T) {
	dir := roleHome(t)
	sock := shortSock(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), "socket: "+sock+"\n")

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"status"})
	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("hub not listening must error")
	}
	code, ok := exitCodeOf(err)
	if !ok || code != 4 {
		t.Fatalf("cannot reach hub must exit 4 (distinct from node execution failure), got (%d, %v): %v", code, ok, err)
	}
	if !strings.Contains(err.Error(), "no task was submitted") {
		t.Errorf("the error must say nothing was done: %v", err)
	}
}

func TestStatusReachable(t *testing.T) {
	dir := roleHome(t)
	sock := shortSock(t)
	// 先写配置文件：它会创建 ~/.nodeferry 目录，socket 才有地方绑。
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), "socket: "+sock+"\n")
	stop := startSubmitFace(t, sock)
	defer stop()

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"status"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("hub listening should pass: %v", err)
	}
	if !strings.Contains(out.String(), "reachable") {
		t.Errorf("should report reachable:\n%s", out.String())
	}
}

// TestStatusIgnoresUnusableHubHalf：status 只要"往哪儿连"。执行机配置里属于 hub 的那一半
// （listen.address、名单、证书）没配好，不该把排障命令一起挡住——那恰恰是它被用到的时刻。
func TestStatusIgnoresUnusableHubHalf(t *testing.T) {
	dir := roleHome(t)
	sock := shortSock(t)
	// socket 是好的；其余刻意残缺：没有 listen.address，clusters 也是空的。
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), "socket: "+sock+"\nclusters: []\n")
	stop := startSubmitFace(t, sock)
	defer stop()

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"status"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("status should still work when the hub half of the config is incomplete: %v", err)
	}
}

func TestCAInitCreatesCertificates(t *testing.T) {
	dir := roleHome(t)
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), validExecYAML)

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"ca", "init"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("ca init should succeed: %v\n%s", err, out.String())
	}

	loaded, err := rolecfg.LoadHub(rolecfg.Options{})
	if err != nil {
		t.Fatalf("LoadHub: %v", err)
	}
	h := loaded.Config
	for _, tc := range []struct {
		path string
		perm os.FileMode
	}{
		{h.PKI.CACert, 0o644},
		{h.PKI.CAKey, 0o600},
		{h.PKI.ServerCert, 0o644},
		{h.PKI.ServerKey, 0o600},
	} {
		fi, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("should generate %s: %v", tc.path, err)
		}
		if fi.Mode().Perm() != tc.perm {
			t.Errorf("%s permissions = %o, want %o", tc.path, fi.Mode().Perm(), tc.perm)
		}
	}

	// 输出里的指纹必须是真的（agent 拿它核对信任锚，写错了就是让人去核对一个假值）。
	caPEM, err := os.ReadFile(h.PKI.CACert)
	if err != nil {
		t.Fatal(err)
	}
	fp, err := identity.Fingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), fp) {
		t.Errorf("the CA fingerprint in the output should equal the actual certificate fingerprint %s:\n%s", fp, out.String())
	}

	// 第二次必须拒绝：换 CA 会让所有已签发证书立即失效，必须是人的决定。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"ca", "init"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("an existing file must not be overwritten")
	}
}

func TestCAInitNeedsListenAddress(t *testing.T) {
	dir := roleHome(t)
	// 服务端证书的 SAN 就是 listen.address：没有它就没法签发，必须说清楚。
	writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"), "pki:\n  caCert: /tmp/nd-ca.crt\n")

	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"ca", "init"})
	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("missing listen.address must error")
	}
	if !strings.Contains(err.Error(), "listen.address") {
		t.Errorf("the error must name the missing listen.address: %v", err)
	}
}

// TestCAInitRefusesBadListenAddress：帮助文本说 0.0.0.0 / 域名"refused outright"，那它就得自己兑现。
// 地址规则只有一份实现（rolecfg.Listen.Validate，`hub init --listen` 走同一个方法），签发之前先判——
// 证书一旦签出去就改不了，而症状是所有 agent 握手失败。
func TestCAInitRefusesBadListenAddress(t *testing.T) {
	for _, tc := range []struct{ why, address, want string }{
		{"unspecified", "0.0.0.0", "unspecified address"},
		{"loopback", "127.0.0.1", "loopback address"},
		{"domain name", "hub.example.invalid", "is not an IP"},
	} {
		t.Run(tc.why, func(t *testing.T) {
			dir := roleHome(t)
			writeRoleFile(t, filepath.Join(dir, "nodeferry.yaml"),
				"listen:\n  address: "+tc.address+"\n  port: 27443\n")

			root := NewApp().NewRootCmd()
			root.SetArgs([]string{"ca", "init"})
			err := root.ExecuteContext(context.Background())
			if err == nil {
				t.Fatalf("ca init must refuse to put %s into the certificate SAN", tc.address)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error should say why (%q): %v", tc.want, err)
			}

			// 拒绝必须是干净的：四个文件一个都不能留下。
			loaded, loadErr := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			for _, p := range []string{loaded.Config.PKI.CACert, loaded.Config.PKI.CAKey, loaded.Config.PKI.ServerCert, loaded.Config.PKI.ServerKey} {
				if _, statErr := os.Stat(p); statErr == nil {
					t.Errorf("a refused ca init must not leave %s behind", p)
				}
			}
		})
	}
}
