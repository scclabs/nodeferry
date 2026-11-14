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
		t.Fatalf("解析临时根目录失败: %v", err)
	}
	return &Env{Root: root}, root
}

// mustWrite 在虚拟根之下写一个文件（自动建父目录）。
func mustWrite(t *testing.T, root, path, content string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("创建 %s 的父目录失败: %v", path, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("写 %s 失败: %v", path, err)
	}
}

// mustMkdir 在虚拟根之下建一个目录。
func mustMkdir(t *testing.T, root, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, path), 0o755); err != nil {
		t.Fatalf("建目录 %s 失败: %v", path, err)
	}
}

// mustChmod 改虚拟根之下某个文件的权限位（用来区分"存在"与"可执行"）。
func mustChmod(t *testing.T, root, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(filepath.Join(root, path), mode); err != nil {
		t.Fatalf("chmod %s 失败: %v", path, err)
	}
}

// mustSymlink 在虚拟根之下建一个符号链接，target 与 link 都是节点上的绝对路径。
// 链接目标写成根内的绝对路径：解析后仍落在根里，stripRoot 才有东西可裁。
func mustSymlink(t *testing.T, root, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, link)), 0o755); err != nil {
		t.Fatalf("创建 %s 的父目录失败: %v", link, err)
	}
	if err := os.Symlink(filepath.Join(root, target), filepath.Join(root, link)); err != nil {
		t.Fatalf("建符号链接 %s -> %s 失败: %v", link, target, err)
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
	mustWrite(t, root, "/etc/kubernetes/kubelet.env", "  被空白包围  \n")
	mustWrite(t, root, "/etc/nginx/nginx.conf", "普通文件\n")
	mustMkdir(t, root, "/etc/kubernetes-identities")

	// 读写都必须落在 Root 之下：内容来自虚拟根里的那份，而不是真实根。
	if got, ok := env.ReadFile("/etc/kubernetes/ssl/ca.crt"); !ok || string(got) != "PEM-DATA\n" {
		t.Fatalf("ReadFile = (%q, %v)，期望读到 Root 之下的 ca.crt", got, ok)
	}
	// ReadText 去首尾空白：事实会进报告与比较，夹带缩进/换行没有意义。
	if got := env.ReadText("/etc/kubernetes/kubelet.env"); got != "被空白包围" {
		t.Fatalf("ReadText = %q，期望去掉首尾空白", got)
	}
	// 目录不是文件：ReadFile 对目录必须 ok=false，否则"读目录失败"会被当成"内容为空"而静默通过。
	if _, ok := env.ReadFile("/etc/kubernetes-identities"); ok {
		t.Fatal("ReadFile 对目录应返回 ok=false")
	}
	if _, ok := env.ReadFile("/nonexistent"); ok {
		t.Fatal("ReadFile 对不存在的文件应返回 ok=false")
	}
	if got := env.ReadText("/nonexistent"); got != "" {
		t.Fatalf("ReadText 对缺失文件 = %q，期望空串", got)
	}

	// 存在性：文件与目录是两个判据，谁也不能冒充谁（certs.d 的判据是目录，kubelet.conf 是文件）。
	if !env.FileExists("/etc/nginx/nginx.conf") {
		t.Fatal("FileExists 对普通文件应为 true")
	}
	if env.FileExists("/etc/kubernetes-identities") {
		t.Fatal("FileExists 对目录应为 false")
	}
	if env.FileExists("/nonexistent") {
		t.Fatal("FileExists 对缺失路径应为 false")
	}
	if !env.DirExists("/etc/kubernetes-identities") {
		t.Fatal("DirExists 对目录应为 true")
	}
	if env.DirExists("/etc/nginx/nginx.conf") {
		t.Fatal("DirExists 对普通文件应为 false")
	}
	if env.DirExists("/nonexistent") {
		t.Fatal("DirExists 对缺失路径应为 false")
	}

	// 执行位是"能不能起容器"的分界线：同一类文件，只差一个权限位。
	if !env.Executable("/usr/local/bin/runc") {
		t.Fatal("Executable 对 0755 文件应为 true")
	}
	if env.Executable("/etc/nginx/nginx.conf") {
		t.Fatal("Executable 对 0644 文件应为 false")
	}
	if env.Executable("/etc/kubernetes-identities") {
		t.Fatal("Executable 对目录应为 false（目录不是可执行程序）")
	}
	if env.Executable("/nonexistent") {
		t.Fatal("Executable 对缺失路径应为 false")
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
		t.Fatalf("Glob(/dev/nvidia[0-9]*) = %v，期望只有 nvidia0 与 nvidia1", devices)
	}
	// 只返回名字：这些名字会进事实与报告，带上临时目录前缀既无意义、又让断言随 TMPDIR 变化。
	for _, name := range devices {
		if strings.Contains(name, root) || strings.Contains(name, "/") {
			t.Fatalf("Glob 结果 %q 带上了路径，期望只有条目名", name)
		}
	}
	if got := env.Glob("/dev/nvidia9*"); len(got) != 0 {
		t.Fatalf("无匹配时 Glob = %v，期望一个都匹配不到", got)
	}

	names := env.ListDir("/etc/kubernetes-identities")
	if got := strings.Join(sortedCopy(names), ","); got != "extra,kubelet.kubeconfig" {
		t.Fatalf("ListDir = %v，期望 extra 与 kubelet.kubeconfig 两个条目名", names)
	}
	for _, name := range names {
		if strings.Contains(name, root) || strings.Contains(name, "/") {
			t.Fatalf("ListDir 结果 %q 带上了路径，期望只有条目名", name)
		}
	}
	if got := env.ListDir("/nonexistent"); got != nil {
		t.Fatalf("ListDir 对缺失目录 = %v，期望 nil", got)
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
		t.Fatalf("EvalSymlinks = %q，期望解析后去掉 Root 前缀得到 /etc/kubernetes/ssl", got)
	}
	if strings.Contains(got, root) {
		t.Fatalf("EvalSymlinks 结果不该带 Root 前缀: %q", got)
	}
	if got := env.EvalSymlinks("/nonexistent"); got != "" {
		t.Fatalf("EvalSymlinks 对缺失路径 = %q，期望空串", got)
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
		t.Fatalf("Output 在退出码非零时 = %q，期望仍然拿到 stdout", got)
	}
	got, err := env.RunOK(ctx, "systemctl", "is-active", "kubelet")
	if err == nil {
		t.Fatal("RunOK 必须保留非零退出的 error")
	}
	if got != "inactive" {
		t.Fatalf("RunOK 的 stdout = %q，期望 inactive", got)
	}

	if got := env.Output(ctx, "missing"); got != "" {
		t.Fatalf("命令失败且无输出时 Output = %q，期望空串", got)
	}
	if _, err := env.RunOK(ctx, "missing"); err == nil {
		t.Fatal("命令失败时 RunOK 必须返回 error")
	}
	if got := env.Output(ctx, "hostname"); got != "spaced" {
		t.Fatalf("Output 未去空白: %q", got)
	}
}

func TestRunLocalCombinedKeepsStderrRunLocalDropsIt(t *testing.T) {
	// 两个生产实现的分工就是这条用例：采集只要 stdout，动作命令的诊断在 stderr。
	// 这条判据不是洁癖——真机上 kubeadm join 的失败结论全在 stderr，用 RunLocal 收
	// 的结果是"exit status 1 + 一份空日志"，一次排障就此被耽误（2026-11-14 验收记录）。
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("没有 sh，跳过")
	}
	ctx := context.Background()
	script := `printf 'out-line\n'; printf 'err-line\n' >&2; exit 3`

	combined, err := RunLocalCombined(ctx, "sh", "-c", script)
	if err == nil {
		t.Fatal("非零退出必须保留 error")
	}
	for _, want := range []string{"out-line", "err-line"} {
		if !strings.Contains(combined, want) {
			t.Fatalf("RunLocalCombined 少了 %q，实际:\n%s", want, combined)
		}
	}

	stdoutOnly, err := RunLocal(ctx, "sh", "-c", script)
	if err == nil {
		t.Fatal("非零退出必须保留 error")
	}
	if !strings.Contains(stdoutOnly, "out-line") {
		t.Fatalf("RunLocal 应保留 stdout，实际:\n%s", stdoutOnly)
	}
	if strings.Contains(stdoutOnly, "err-line") {
		t.Fatalf("RunLocal 不该收 stderr（采集解析的是 stdout），实际:\n%s", stdoutOnly)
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
		t.Fatal("LookPath 命中时 HasCommand 应为 true")
	}
	if env.HasCommand("swapon") {
		t.Fatal("LookPath 未命中时 HasCommand 应为 false")
	}
	// Env 是零值可用的结构体：LookPath 缺省时不能 panic（否则忘配 LookPath 的调用方会当场崩）。
	var zero Env
	if zero.HasCommand("nft") {
		t.Fatal("LookPath 为 nil 时 HasCommand 应为 false")
	}
}

func TestEnvLocalUsesRealRootAndRealCommands(t *testing.T) {
	env := Local()

	if env.Root != "" {
		t.Fatalf("Local() 的 Root = %q，期望空串（真实根）", env.Root)
	}
	if env.Run == nil || env.LookPath == nil {
		t.Fatal("Local() 必须带上真实的 Run 与 LookPath")
	}
	// Root 为空时路径映射是恒等的：生产路径不该被改写。
	if got := env.path("/etc/hosts"); got != "/etc/hosts" {
		t.Fatalf("Root 为空时 path(/etc/hosts) = %q，期望原样返回", got)
	}
	// 真跑一条命令：证明 Run 真的打到了操作系统，而不是被替换成了别的什么。
	out, err := env.RunOK(context.Background(), "echo", "nodeferry")
	if err != nil {
		t.Fatalf("真实执行 echo 失败: %v", err)
	}
	if out != "nodeferry" {
		t.Fatalf("echo 输出 = %q，期望 nodeferry", out)
	}
}
