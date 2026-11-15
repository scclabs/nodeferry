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
	"github.com/scclabs/nodeferry/internal/registry"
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
		t.Fatalf("建临时目录失败: %v", err)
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
		t.Fatalf("监听 %s 失败: %v", sock, err)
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
		t.Fatalf("两台机器的配置都可用时不该报错: %v\n%s", err, out.String())
	}
	for _, want := range []string{"hub:", "agent:", "可用"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("输出里应当有 %q：\n%s", want, out.String())
		}
	}
	// 没有第三个角色：move / status / hub dispatch 读的就是 nodeferry.yaml 那一份。
	if strings.Contains(out.String(), "move:") {
		t.Errorf("不该再有独立的 move 角色：\n%s", out.String())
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
		t.Fatal("agent.yaml 缺失时默认值不可用，应当报错")
	}
	got := out.String()
	if !strings.Contains(got, "nodeferry.yaml（文件存在）") {
		t.Errorf("执行机那一行应当说明文件存在：\n%s", got)
	}
	if !strings.Contains(got, "agent.yaml（文件不存在，用默认值）") {
		t.Errorf("节点那一行应当说明用的是默认值：\n%s", got)
	}
	if !strings.Contains(got, "还不存在：可以手写") {
		t.Errorf("缺文件时要给出下一步（该写哪个文件）：\n%s", got)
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
		t.Fatal("有角色不可用时必须报错（退出码 1）")
	}
	got := out.String()
	for _, want := range []string{"listen.address", "listen"} {
		if !strings.Contains(got, want) {
			t.Errorf("输出里应当指出 %q：\n%s", want, got)
		}
	}
	if !strings.Contains(got, "不可用") {
		t.Errorf("应当明确说不可用：\n%s", got)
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
		t.Fatalf("只查 hub 时应当通过: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "agent:") {
		t.Errorf("--role hub 不该顺带检查别的角色：\n%s", out.String())
	}

	// 角色名写错 = 用法错误（退出码 2），不是"检查失败"（1）。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"config", "check", "--role", "hubb"})
	err := root.ExecuteContext(context.Background())
	if err == nil || !isUsageErr(err) {
		t.Fatalf("--role 写错应当是用法错误，实际 %v", err)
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
		t.Fatalf("缺 listen.address 时必须报不可用: %v", err)
	}
	if !strings.Contains(out.String(), "hub:") {
		t.Errorf("应当报告 hub 的检查结果：\n%s", out.String())
	}

	// 连 $HOME 都没有（容器/systemd 里常见）：必须明确失败，而不是静默换个位置。
	t.Setenv("HOME", "")
	app2 := NewApp()
	var out2 bytes.Buffer
	app2.Out = &out2
	root = app2.NewRootCmd()
	root.SetArgs([]string{"config", "check", "--role", "hub"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("取不到主目录时必须报错")
	}
	// 失败原因打在逐项结果里（那是一行总账做不到的信息），因此断言输出而不是错误文本。
	if !strings.Contains(out2.String(), "主目录") {
		t.Errorf("报错应当说清是找不到主目录：\n%s", out2.String())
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
		t.Fatal("hub 没监听时必须报错")
	}
	code, ok := exitCodeOf(err)
	if !ok || code != 4 {
		t.Fatalf("连不上 hub 必须退 4（与节点执行失败分开），实际 (%d, %v): %v", code, ok, err)
	}
	if !strings.Contains(err.Error(), "没有提交任何任务") {
		t.Errorf("错误信息要说清「什么都没做」：%v", err)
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
		t.Fatalf("hub 在监听时应当通过: %v", err)
	}
	if !strings.Contains(out.String(), "可达") {
		t.Errorf("应当报告可达：\n%s", out.String())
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
		t.Fatalf("hub 那一半配置不完整时 status 也该能查: %v", err)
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
		t.Fatalf("ca init 应当成功: %v\n%s", err, out.String())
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
			t.Fatalf("应当生成 %s: %v", tc.path, err)
		}
		if fi.Mode().Perm() != tc.perm {
			t.Errorf("%s 权限 = %o，期望 %o", tc.path, fi.Mode().Perm(), tc.perm)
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
		t.Errorf("输出里的 CA 指纹应当等于实际证书的指纹 %s：\n%s", fp, out.String())
	}

	// 第二次必须拒绝：换 CA 会让所有已签发证书立即失效，必须是人的决定。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"ca", "init"})
	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("已存在时必须拒绝覆盖")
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
		t.Fatal("缺 listen.address 时必须报错")
	}
	if !strings.Contains(err.Error(), "listen.address") {
		t.Errorf("报错要指出缺的是 listen.address：%v", err)
	}
}

func TestUpsertClusterReplacesByName(t *testing.T) {
	list := []registry.Cluster{{Name: "cluster-a", CAFingerprint: strings.Repeat("a", 64)}}
	upsertCluster(&list, registry.Cluster{Name: "cluster-b"})
	upsertCluster(&list, registry.Cluster{Name: "cluster-a", CAFingerprint: strings.Repeat("b", 64)})
	if len(list) != 2 {
		t.Fatalf("同名集群应当被替换而不是追加，实际 %d 条: %+v", len(list), list)
	}
	if list[0].CAFingerprint != strings.Repeat("b", 64) {
		t.Errorf("同名集群应当被更新: %+v", list[0])
	}
}

func TestCopyKubeconfigRefusesDifferentContent(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.conf")
	dst := filepath.Join(dir, "dst.conf")
	writeRoleFile(t, src, "first")

	if err := copyKubeconfig(src, dst); err != nil {
		t.Fatalf("首次复制应当成功: %v", err)
	}
	// 内容相同 = 已完成：重跑 init 不该被自己上次的产物拦住。
	if err := copyKubeconfig(src, dst); err != nil {
		t.Fatalf("内容相同应当视为已完成: %v", err)
	}
	// 内容不同 = 可能是运维手工换过的凭据，不能覆盖。
	writeRoleFile(t, src, "second")
	err := copyKubeconfig(src, dst)
	if err == nil {
		t.Fatal("内容不同时应当拒绝覆盖")
	}
	if got, _ := os.ReadFile(dst); string(got) != "first" {
		t.Errorf("目标文件被改动了: %q", got)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("kubeconfig 含凭据，权限应当是 0600，实际 %o", fi.Mode().Perm())
	}
}

func TestCopyKubeconfigNeedsSource(t *testing.T) {
	err := copyKubeconfig("", filepath.Join(t.TempDir(), "dst.conf"))
	if err == nil {
		t.Fatal("没有来源文件时必须报错，而不是写一个空凭据")
	}
}
