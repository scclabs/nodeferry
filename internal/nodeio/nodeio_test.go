package nodeio

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// newNodeEnv 造一个"以临时目录为根"的节点环境。
//
// 根目录先做 EvalSymlinks 规范化：macOS 上 t.TempDir() 走 /var → /private/var，
// 而 Path() 是字符串前缀拼接，不规范化的话符号链接相关断言会"偶尔带前缀"。
func newNodeEnv(t *testing.T) *Env {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("解析临时根目录失败: %v", err)
	}
	return &Env{Env: &nodefacts.Env{Root: root, Run: nodefacts.RunLocal, LookPath: nodefacts.LookPathLocal}}
}

func TestWriteFileIsAtomicAndKeepsMode(t *testing.T) {
	env := newNodeEnv(t)

	if err := env.WriteFile("/etc/containerd/config.toml", []byte("version = 2\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	got, ok := env.ReadFile("/etc/containerd/config.toml")
	if !ok || string(got) != "version = 2\n" {
		t.Fatalf("读回的内容不对: ok=%v content=%q", ok, got)
	}
	st, err := os.Stat(env.Path("/etc/containerd/config.toml"))
	if err != nil {
		t.Fatalf("stat 失败: %v", err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("权限应为 0644，实际 %v", st.Mode().Perm())
	}

	// 覆盖写：内容换成新的，且同目录不留临时文件。
	if err := env.WriteFile("/etc/containerd/config.toml", []byte("version = 3\n"), 0o600); err != nil {
		t.Fatalf("覆盖写失败: %v", err)
	}
	got, _ = env.ReadFile("/etc/containerd/config.toml")
	if string(got) != "version = 3\n" {
		t.Fatalf("覆盖后的内容不对: %q", got)
	}
	if st, _ := os.Stat(env.Path("/etc/containerd/config.toml")); st.Mode().Perm() != 0o600 {
		t.Fatalf("覆盖后权限应为 0600，实际 %v", st.Mode().Perm())
	}
	entries, err := os.ReadDir(env.Path("/etc/containerd"))
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".nodeferry-tmp-") {
			t.Fatalf("原子写不该留下临时文件，发现 %s", e.Name())
		}
	}
}

func TestWriteFileCreatesParentDirs(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/etc/kubernetes/manifests/proxy.yml", []byte("kind: Pod\n"), 0o644); err != nil {
		t.Fatalf("写文件失败: %v", err)
	}
	if !env.DirExists("/etc/kubernetes/manifests") {
		t.Fatal("父目录应被自动创建")
	}
}

func TestRemoveIsIdempotent(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/etc/x", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.Remove("/etc/x"); err != nil {
		t.Fatalf("删存在的文件不该报错: %v", err)
	}
	if env.FileExists("/etc/x") {
		t.Fatal("文件应已删除")
	}
	if err := env.Remove("/etc/x"); err != nil {
		t.Fatalf("删不存在的文件不该报错（动作要幂等）: %v", err)
	}
}

func TestRemoveAllRefusesRoot(t *testing.T) {
	env := newNodeEnv(t)
	for _, p := range []string{"/", ""} {
		if err := env.RemoveAll(p); err == nil {
			t.Fatalf("递归删 %q 必须被拒绝", p)
		}
	}
	if err := env.MkdirAll("/var/lib/nodeferry/tools/staging", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := env.RemoveAll("/var/lib/nodeferry/tools/staging"); err != nil {
		t.Fatalf("正常路径应能删: %v", err)
	}
	if env.DirExists("/var/lib/nodeferry/tools/staging") {
		t.Fatal("目录应已删除")
	}
}

func TestSymlinkAbsoluteTargetGetsRootPrefix(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/etc/kubernetes/ssl/ca.crt", []byte("ca"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.Symlink("/etc/kubernetes/ssl", "/etc/kubernetes/pki"); err != nil {
		t.Fatalf("建链接失败: %v", err)
	}

	// 链接目标必须落在同一棵临时树下，否则测试就会去真的动宿主机的 /etc。
	target, err := os.Readlink(env.Path("/etc/kubernetes/pki"))
	if err != nil {
		t.Fatalf("readlink 失败: %v", err)
	}
	if !strings.HasPrefix(target, env.Root) {
		t.Fatalf("绝对目标应带根前缀，实际 %q（根 %q）", target, env.Root)
	}
	// 解析回来时根前缀要去掉，事实里不能出现测试的临时目录。
	if got := env.EvalSymlinks("/etc/kubernetes/pki"); got != "/etc/kubernetes/ssl" {
		t.Fatalf("EvalSymlinks 应返回去前缀的节点路径，实际 %q", got)
	}

	// 重复建同一个链接不该报 "file exists"。
	if err := env.Symlink("/etc/kubernetes/ssl", "/etc/kubernetes/pki"); err != nil {
		t.Fatalf("重复建链接应幂等: %v", err)
	}
}

func TestCopyFileCopiesContentAndMode(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/var/lib/nodeferry/tools/staging/cilium-cni", []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.CopyFile("/var/lib/nodeferry/tools/staging/cilium-cni", "/opt/cni/bin/cilium-cni", 0o755); err != nil {
		t.Fatalf("复制失败: %v", err)
	}
	got, ok := env.ReadFile("/opt/cni/bin/cilium-cni")
	if !ok || string(got) != "#!/bin/sh\n" {
		t.Fatalf("复制内容不对: ok=%v content=%q", ok, got)
	}
	if !env.Executable("/opt/cni/bin/cilium-cni") {
		t.Fatal("复制后的权限位应可执行")
	}
	if err := env.CopyFile("/var/lib/nodeferry/tools/staging/nope", "/opt/cni/bin/nope", 0o755); err == nil {
		t.Fatal("源文件不存在时必须报错，不能静默跳过")
	}
}

func TestChmod(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/root/tools/run.sh", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.Chmod("/root/tools/run.sh", 0o700); err != nil {
		t.Fatalf("改权限失败: %v", err)
	}
	st, err := os.Stat(env.Path("/root/tools/run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("权限应为 0700，实际 %v", st.Mode().Perm())
	}
}

func TestSafeRemovePrefix(t *testing.T) {
	cases := []struct {
		path    string
		allowed []string
		want    bool
	}{
		{"/etc/kubernetes-identities", []string{"/etc/kubernetes-identities"}, true},
		{"/etc/kubernetes-identities/a", []string{"/etc/kubernetes-identities"}, true},
		{"/etc/kubernetes-identitiesX", []string{"/etc/kubernetes-identities"}, false},
		{"/etc/kubernetes", []string{"/etc/kubernetes-identities"}, false},
		{"/var/lib/nodeferry/tools/staging", []string{"/var/lib/nodeferry"}, true},
		{"/var/lib/nodeferryX", []string{"/var/lib/nodeferry"}, false},
		{"/etc/passwd", []string{"/var/lib/nodeferry", "/etc/kubernetes"}, false},
	}
	for _, tc := range cases {
		if got := SafeRemovePrefix(tc.path, tc.allowed...); got != tc.want {
			t.Errorf("SafeRemovePrefix(%q, %v) = %v，期望 %v", tc.path, tc.allowed, got, tc.want)
		}
	}
}

func TestEnvSharesRootAndInjectedCommands(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// 注入命令表：动作代码里的 systemctl/containerd 调用在测试里必须走这张表，
	// 而不是真的去动宿主机的服务。
	var called []string
	env := &Env{Env: &nodefacts.Env{
		Root: root,
		Run: func(_ context.Context, name string, args ...string) (string, error) {
			called = append(called, name+" "+strings.Join(args, " "))
			return "active\n", nil
		},
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
	}}
	// 用例注入的是"这个节点能跑的命令"，两个接缝都得看到它。
	env.CaptureRun = env.Run

	if got := env.Path("/etc/kubernetes"); got != filepath.Join(root, "/etc/kubernetes") {
		t.Fatalf("Path 应带根前缀，实际 %q", got)
	}
	if got := env.Output(context.Background(), "systemctl", "is-active", "containerd"); got != "active" {
		t.Fatalf("命令输出应来自注入的实现，实际 %q", got)
	}
	if len(called) != 1 || called[0] != "systemctl is-active containerd" {
		t.Fatalf("注入的命令表没被用上: %v", called)
	}
	if !env.HasCommand("crictl") {
		t.Fatal("HasCommand 应走注入的 LookPath")
	}
}
