package nodefacts

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// 本文件只测 Env 这一层。它描述的正是操作系统边界（文件系统 + 进程），所以测试不造假文件系统：
// 在一个**真实的临时目录**上造文件、造符号链接、造权限位，让操作系统回答"路径怎么拼、符号链接
// 指向哪、执行位有没有"。这样测试挂了就说明 Env 的实现挂了，而不是模拟器与真实 FS 的语义差。

// fileEnv 返回一个把文件系统根指向临时目录的 Env，以及那个根。
//
// 为什么要把根规范化（EvalSymlinks）：Env.stripRoot 是**字符串前缀裁剪**，而 macOS 上
// t.TempDir() 位于 /var/folders（/var 是指向 /private/var 的符号链接），任何 EvalSymlinks
// 出来的真实路径都会是 /private/var/...，前缀就裁不掉了。先规范化根，测的才是 Env 的前缀裁剪
// 本身，而不是把平台的符号链接行为混进断言里。
func fileEnv(t *testing.T) (*Env, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("failed to resolve temp root: %v", err)
	}
	return &Env{Root: root}, root
}

// mustWrite 在虚拟根之下写一个文件（自动建父目录）。
func mustWrite(t *testing.T, root, path, content string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("failed to create parent dir of %s: %v", path, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

// mustMkdir 在虚拟根之下建一个目录。
func mustMkdir(t *testing.T, root, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, path), 0o755); err != nil {
		t.Fatalf("failed to create dir %s: %v", path, err)
	}
}

// mustChmod 改虚拟根之下某个文件的权限位（用来区分"存在"与"可执行"）。
func mustChmod(t *testing.T, root, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(filepath.Join(root, path), mode); err != nil {
		t.Fatalf("chmod %s failed: %v", path, err)
	}
}

// mustSymlink 在虚拟根之下建一个符号链接，target 与 link 都是节点上的绝对路径。
// 链接目标写成根内的绝对路径：解析后仍落在根里，stripRoot 才有东西可裁。
func mustSymlink(t *testing.T, root, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, link)), 0o755); err != nil {
		t.Fatalf("failed to create parent dir of %s: %v", link, err)
	}
	if err := os.Symlink(filepath.Join(root, target), filepath.Join(root, link)); err != nil {
		t.Fatalf("failed to create symlink %s -> %s: %v", link, target, err)
	}
}

// sortedCopy 复制并排序：ListDir 只承诺"文件系统顺序"，报告顺序不该被测试依赖。
func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func TestEnvRootPrefixMapping(t *testing.T) {
	env, root := fileEnv(t)

	mustWrite(t, root, "/etc/kubernetes/ssl/ca.crt", "PEM-DATA\n")
	mustWrite(t, root, "/usr/local/bin/runc", "#!/bin/sh\n")
	mustChmod(t, root, "/usr/local/bin/runc", 0o755)
	mustWrite(t, root, "/etc/kubernetes/kubelet.env", "  surrounded by blanks  \n")
	mustWrite(t, root, "/etc/nginx/nginx.conf", "regular file\n")
	mustMkdir(t, root, "/etc/kubernetes-identities")

	// 读写都必须落在 Root 之下：内容来自虚拟根里的那份，而不是真实根。
	if got, ok := env.ReadFile("/etc/kubernetes/ssl/ca.crt"); !ok || string(got) != "PEM-DATA\n" {
		t.Fatalf("ReadFile = (%q, %v), want ca.crt under Root", got, ok)
	}
	// ReadText 去首尾空白：事实会进报告与比较，夹带缩进/换行没有意义。
	if got := env.ReadText("/etc/kubernetes/kubelet.env"); got != "surrounded by blanks" {
		t.Fatalf("ReadText = %q, want surrounding whitespace trimmed", got)
	}
	// 目录不是文件：ReadFile 对目录必须 ok=false，否则"读目录失败"会被当成"内容为空"而静默通过。
	if _, ok := env.ReadFile("/etc/kubernetes-identities"); ok {
		t.Fatal("ReadFile on a directory should return ok=false")
	}
	if _, ok := env.ReadFile("/nonexistent"); ok {
		t.Fatal("ReadFile on a missing file should return ok=false")
	}
	if got := env.ReadText("/nonexistent"); got != "" {
		t.Fatalf("ReadText on a missing file = %q, want empty string", got)
	}

	// 存在性：文件与目录是两个判据，谁也不能冒充谁（certs.d 的判据是目录，kubelet.conf 是文件）。
	if !env.FileExists("/etc/nginx/nginx.conf") {
		t.Fatal("FileExists on a regular file should be true")
	}
	if env.FileExists("/etc/kubernetes-identities") {
		t.Fatal("FileExists on a directory should be false")
	}
	if env.FileExists("/nonexistent") {
		t.Fatal("FileExists on a missing path should be false")
	}
	if !env.DirExists("/etc/kubernetes-identities") {
		t.Fatal("DirExists on a directory should be true")
	}
	if env.DirExists("/etc/nginx/nginx.conf") {
		t.Fatal("DirExists on a regular file should be false")
	}
	if env.DirExists("/nonexistent") {
		t.Fatal("DirExists on a missing path should be false")
	}

	// 执行位是"能不能起容器"的分界线：同一类文件，只差一个权限位。
	if !env.Executable("/usr/local/bin/runc") {
		t.Fatal("Executable on a 0755 file should be true")
	}
	if env.Executable("/etc/nginx/nginx.conf") {
		t.Fatal("Executable on a 0644 file should be false")
	}
	if env.Executable("/etc/kubernetes-identities") {
		t.Fatal("Executable on a directory should be false (a directory is not an executable program)")
	}
	if env.Executable("/nonexistent") {
		t.Fatal("Executable on a missing path should be false")
	}
}

func TestEnvListDirAndGlobReturnNamesNotPaths(t *testing.T) {
	env, root := fileEnv(t)

	mustWrite(t, root, "/dev/nvidia0", "")
	mustWrite(t, root, "/dev/nvidia1", "")
	mustWrite(t, root, "/dev/nvidiactl", "") // 名字里没有数字，不该被 /dev/nvidia[0-9]* 命中
	mustWrite(t, root, "/etc/kubernetes-identities/kubelet.kubeconfig", "")
	mustMkdir(t, root, "/etc/kubernetes-identities/extra")

	devices := env.Glob("/dev/nvidia[0-9]*")
	if got := strings.Join(sortedCopy(devices), ","); got != "nvidia0,nvidia1" {
		t.Fatalf("Glob(/dev/nvidia[0-9]*) = %v, want only nvidia0 and nvidia1", devices)
	}
	// 只返回名字：这些名字会进事实与报告，带上临时目录前缀既无意义、又让断言随 TMPDIR 变化。
	for _, name := range devices {
		if strings.Contains(name, root) || strings.Contains(name, "/") {
			t.Fatalf("Glob result %q contains a path, want only entry names", name)
		}
	}
	if got := env.Glob("/dev/nvidia9*"); len(got) != 0 {
		t.Fatalf("Glob with no match = %v, want no matches", got)
	}

	names := env.ListDir("/etc/kubernetes-identities")
	if got := strings.Join(sortedCopy(names), ","); got != "extra,kubelet.kubeconfig" {
		t.Fatalf("ListDir = %v, want entry names extra and kubelet.kubeconfig", names)
	}
	for _, name := range names {
		if strings.Contains(name, root) || strings.Contains(name, "/") {
			t.Fatalf("ListDir result %q contains a path, want only entry names", name)
		}
	}
	if got := env.ListDir("/nonexistent"); got != nil {
		t.Fatalf("ListDir on a missing dir = %v, want nil", got)
	}
}

func TestEnvEvalSymlinksResolvesThenStripsRoot(t *testing.T) {
	env, root := fileEnv(t)

	mustMkdir(t, root, "/etc/kubernetes/ssl")
	mustSymlink(t, root, "/etc/kubernetes/ssl", "/etc/kubernetes/pki")

	// kubespray 现场里 /etc/kubernetes/pki 是指向 ssl 的符号链接：事实要记**最终目标**，
	// 而不是链接自己——否则"布局对不对"这个判断就被链接骗过去了。
	got := env.EvalSymlinks("/etc/kubernetes/pki")
	if got != "/etc/kubernetes/ssl" {
		t.Fatalf("EvalSymlinks = %q, want /etc/kubernetes/ssl after stripping the Root prefix", got)
	}
	if strings.Contains(got, root) {
		t.Fatalf("EvalSymlinks result should not carry the Root prefix: %q", got)
	}
	if got := env.EvalSymlinks("/nonexistent"); got != "" {
		t.Fatalf("EvalSymlinks on a missing path = %q, want empty string", got)
	}
}

func TestEnvOutputIgnoresExitCodeRunOKKeepsIt(t *testing.T) {
	// systemctl is-active 的典型形状：退出码非零，但 stdout 里就是事实本身。
	// 只留 error 或只留输出都会丢事实，所以两个入口都要测。
	env := &Env{Run: func(_ context.Context, name string, args ...string) (string, error) {
		key := strings.TrimSpace(name + " " + strings.Join(args, " "))
		switch key {
		case "systemctl is-active kubelet":
			return "inactive\n", errors.New("exit status 3")
		case "hostname":
			return "  spaced  \n\n", nil
		default:
			return "", errors.New("exit status 127")
		}
	}}
	ctx := context.Background()

	if got := env.Output(ctx, "systemctl", "is-active", "kubelet"); got != "inactive" {
		t.Fatalf("Output on non-zero exit = %q, want stdout still returned", got)
	}
	got, err := env.RunOK(ctx, "systemctl", "is-active", "kubelet")
	if err == nil {
		t.Fatal("RunOK must keep the error for non-zero exit")
	}
	if got != "inactive" {
		t.Fatalf("RunOK stdout = %q, want inactive", got)
	}

	if got := env.Output(ctx, "missing"); got != "" {
		t.Fatalf("Output = %q on failure with no output, want empty string", got)
	}
	if _, err := env.RunOK(ctx, "missing"); err == nil {
		t.Fatal("RunOK must return an error when the command fails")
	}
	if got := env.Output(ctx, "hostname"); got != "spaced" {
		t.Fatalf("Output not trimmed: %q", got)
	}
}

func TestRunLocalCombinedKeepsStderrRunLocalDropsIt(t *testing.T) {
	// 两个生产实现的分工就是这条用例：采集只要 stdout，动作命令的诊断在 stderr。
	// 这条判据不是洁癖——真机上 kubeadm join 的失败结论全在 stderr，用 RunLocal 收
	// 的结果是"exit status 1 + 一份空日志"，一次排障就此被耽误（2026-11-14 验收记录）。
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh, skipping")
	}
	ctx := context.Background()
	script := `printf 'out-line\n'; printf 'err-line\n' >&2; exit 3`

	combined, err := RunLocalCombined(ctx, "sh", "-c", script)
	if err == nil {
		t.Fatal("non-zero exit must keep the error")
	}
	for _, want := range []string{"out-line", "err-line"} {
		if !strings.Contains(combined, want) {
			t.Fatalf("RunLocalCombined is missing %q, got:\n%s", want, combined)
		}
	}

	stdoutOnly, err := RunLocal(ctx, "sh", "-c", script)
	if err == nil {
		t.Fatal("non-zero exit must keep the error")
	}
	if !strings.Contains(stdoutOnly, "out-line") {
		t.Fatalf("RunLocal should keep stdout, got:\n%s", stdoutOnly)
	}
	if strings.Contains(stdoutOnly, "err-line") {
		t.Fatalf("RunLocal should not collect stderr (collection parses stdout), got:\n%s", stdoutOnly)
	}
}

func TestEnvHasCommandUsesLookPath(t *testing.T) {
	env := &Env{LookPath: func(name string) (string, error) {
		if name == "nft" {
			return "/usr/sbin/nft", nil
		}
		return "", errors.New("not found")
	}}

	if !env.HasCommand("nft") {
		t.Fatal("HasCommand should be true when LookPath hits")
	}
	if env.HasCommand("swapon") {
		t.Fatal("HasCommand should be false when LookPath misses")
	}
	// Env 是零值可用的结构体：LookPath 缺省时不能 panic（否则忘配 LookPath 的调用方会当场崩）。
	var zero Env
	if zero.HasCommand("nft") {
		t.Fatal("HasCommand should be false when LookPath is nil")
	}
}

func TestEnvLocalUsesRealRootAndRealCommands(t *testing.T) {
	env := Local()

	if env.Root != "" {
		t.Fatalf("Local() Root = %q, want empty string (real root)", env.Root)
	}
	if env.Run == nil || env.LookPath == nil {
		t.Fatal("Local() must carry the real Run and LookPath")
	}
	// Root 为空时路径映射是恒等的：生产路径不该被改写。
	if got := env.path("/etc/hosts"); got != "/etc/hosts" {
		t.Fatalf("with empty Root, path(/etc/hosts) = %q, want it returned as-is", got)
	}
	// 真跑一条命令：证明 Run 真的打到了操作系统，而不是被替换成了别的什么。
	out, err := env.RunOK(context.Background(), "echo", "nodeferry")
	if err != nil {
		t.Fatalf("real echo execution failed: %v", err)
	}
	if out != "nodeferry" {
		t.Fatalf("echo output = %q, want nodeferry", out)
	}
}
