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
		t.Fatalf("failed to resolve temp root directory: %v", err)
	}
	return &Env{Env: &nodefacts.Env{Root: root, Run: nodefacts.RunLocal, LookPath: nodefacts.LookPathLocal}}
}

func TestWriteFileIsAtomicAndKeepsMode(t *testing.T) {
	env := newNodeEnv(t)

	if err := env.WriteFile("/etc/containerd/config.toml", []byte("version = 2\n"), 0o644); err != nil {
		t.Fatalf("write file failed: %v", err)
	}
	got, ok := env.ReadFile("/etc/containerd/config.toml")
	if !ok || string(got) != "version = 2\n" {
		t.Fatalf("content read back is wrong: ok=%v content=%q", ok, got)
	}
	st, err := os.Stat(env.Path("/etc/containerd/config.toml"))
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("permissions should be 0644, got %v", st.Mode().Perm())
	}

	// 覆盖写：内容换成新的，且同目录不留临时文件。
	if err := env.WriteFile("/etc/containerd/config.toml", []byte("version = 3\n"), 0o600); err != nil {
		t.Fatalf("overwrite failed: %v", err)
	}
	got, _ = env.ReadFile("/etc/containerd/config.toml")
	if string(got) != "version = 3\n" {
		t.Fatalf("content after overwrite is wrong: %q", got)
	}
	if st, _ := os.Stat(env.Path("/etc/containerd/config.toml")); st.Mode().Perm() != 0o600 {
		t.Fatalf("permissions after overwrite should be 0600, got %v", st.Mode().Perm())
	}
	entries, err := os.ReadDir(env.Path("/etc/containerd"))
	if err != nil {
		t.Fatalf("read directory failed: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".nodeferry-tmp-") {
			t.Fatalf("atomic write must not leave a temp file behind, found %s", e.Name())
		}
	}
}

func TestWriteFileCreatesParentDirs(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/etc/kubernetes/manifests/proxy.yml", []byte("kind: Pod\n"), 0o644); err != nil {
		t.Fatalf("write file failed: %v", err)
	}
	if !env.DirExists("/etc/kubernetes/manifests") {
		t.Fatal("parent directory should be created automatically")
	}
}

func TestRemoveIsIdempotent(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/etc/x", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.Remove("/etc/x"); err != nil {
		t.Fatalf("removing an existing file should not error: %v", err)
	}
	if env.FileExists("/etc/x") {
		t.Fatal("file should be removed")
	}
	if err := env.Remove("/etc/x"); err != nil {
		t.Fatalf("removing a nonexistent file should not error (action must be idempotent): %v", err)
	}
}

func TestRemoveAllRefusesRoot(t *testing.T) {
	env := newNodeEnv(t)
	for _, p := range []string{"/", ""} {
		if err := env.RemoveAll(p); err == nil {
			t.Fatalf("recursive delete of %q must be refused", p)
		}
	}
	if err := env.MkdirAll("/var/lib/nodeferry/tools/staging", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := env.RemoveAll("/var/lib/nodeferry/tools/staging"); err != nil {
		t.Fatalf("a normal path should be removable: %v", err)
	}
	if env.DirExists("/var/lib/nodeferry/tools/staging") {
		t.Fatal("directory should be removed")
	}
}

func TestSymlinkAbsoluteTargetGetsRootPrefix(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/etc/kubernetes/ssl/ca.crt", []byte("ca"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.Symlink("/etc/kubernetes/ssl", "/etc/kubernetes/pki"); err != nil {
		t.Fatalf("create link failed: %v", err)
	}

	// 链接目标必须落在同一棵临时树下，否则测试就会去真的动宿主机的 /etc。
	target, err := os.Readlink(env.Path("/etc/kubernetes/pki"))
	if err != nil {
		t.Fatalf("readlink failed: %v", err)
	}
	if !strings.HasPrefix(target, env.Root) {
		t.Fatalf("absolute target should carry the root prefix, got %q (root %q)", target, env.Root)
	}
	// 解析回来时根前缀要去掉，事实里不能出现测试的临时目录。
	if got := env.EvalSymlinks("/etc/kubernetes/pki"); got != "/etc/kubernetes/ssl" {
		t.Fatalf("EvalSymlinks should return the node path without the prefix, got %q", got)
	}

	// 重复建同一个链接不该报 "file exists"。
	if err := env.Symlink("/etc/kubernetes/ssl", "/etc/kubernetes/pki"); err != nil {
		t.Fatalf("creating the link twice should be idempotent: %v", err)
	}
}

func TestCopyFileCopiesContentAndMode(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/var/lib/nodeferry/tools/staging/cilium-cni", []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.CopyFile("/var/lib/nodeferry/tools/staging/cilium-cni", "/opt/cni/bin/cilium-cni", 0o755); err != nil {
		t.Fatalf("copy failed: %v", err)
	}
	got, ok := env.ReadFile("/opt/cni/bin/cilium-cni")
	if !ok || string(got) != "#!/bin/sh\n" {
		t.Fatalf("copied content is wrong: ok=%v content=%q", ok, got)
	}
	if !env.Executable("/opt/cni/bin/cilium-cni") {
		t.Fatal("copied permission bits should be executable")
	}
	if err := env.CopyFile("/var/lib/nodeferry/tools/staging/nope", "/opt/cni/bin/nope", 0o755); err == nil {
		t.Fatal("must error when the source file does not exist, not silently skip")
	}
}

func TestChmod(t *testing.T) {
	env := newNodeEnv(t)
	if err := env.WriteFile("/root/tools/run.sh", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.Chmod("/root/tools/run.sh", 0o700); err != nil {
		t.Fatalf("chmod failed: %v", err)
	}
	st, err := os.Stat(env.Path("/root/tools/run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("permissions should be 0700, got %v", st.Mode().Perm())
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
			t.Errorf("SafeRemovePrefix(%q, %v) = %v, want %v", tc.path, tc.allowed, got, tc.want)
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
		t.Fatalf("Path should carry the root prefix, got %q", got)
	}
	if got := env.Output(context.Background(), "systemctl", "is-active", "containerd"); got != "active" {
		t.Fatalf("command output should come from the injected implementation, got %q", got)
	}
	if len(called) != 1 || called[0] != "systemctl is-active containerd" {
		t.Fatalf("injected command table was not used: %v", called)
	}
	if !env.HasCommand("crictl") {
		t.Fatal("HasCommand should use the injected LookPath")
	}
}
