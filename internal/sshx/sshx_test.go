package sshx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeSSH 生成一个假的 ssh 可执行文件：把收到的参数逐行打印到 stdout；
// 若参数里出现 -fail=N 则以该退出码结束（用于覆盖退出码与传输失败的区分）。
// 这样测的是"我们怎么调用系统 ssh"，不需要任何真实主机。
func fakeSSH(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "ssh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTestClient(t *testing.T, path string) *Client {
	t.Helper()
	c, err := New(Config{User: "root", Port: 22, SSHPath: path,
		ConnectTimeout: 5 * time.Second, CommandTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestArgvShape 锁定实际调用的命令形态：把远端命令作为**一个**参数交给 ssh，
// 且只加"不交互 + 连接超时"两类选项——主机密钥校验策略由执行机的 ssh 配置决定，
// 工具不得插手（否则就等于又自己管了一套信任）。
func TestArgvShape(t *testing.T) {
	path := fakeSSH(t, `for a in "$@"; do printf '%s\n' "$a"; done`)
	c := newTestClient(t, path)

	got, err := c.Run(context.Background(), "192.0.2.54", "systemctl", "is-active", "kubelet")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-p", "22",
		"-l", "root",
		"--",
		"192.0.2.54",
		"systemctl is-active kubelet",
	}
	if got := strings.Split(strings.TrimRight(got.Stdout, "\n"), "\n"); !equal(got, want) {
		t.Fatalf("ssh 参数不对:\n实际 %q\n期望 %q", got, want)
	}
	for _, bad := range []string{"StrictHostKeyChecking", "UserKnownHostsFile", "IdentityFile", "-i"} {
		for _, a := range want {
			if strings.Contains(a, bad) {
				t.Fatalf("参数里不应出现 %q：信任策略属于执行机的 ssh 配置", bad)
			}
		}
	}
}

// TestArgvQuotesRemoteArgs：远端参数必须逐个引用后再交给 ssh，
// 否则带空格/通配符的参数会在远端被二次解析。
func TestArgvQuotesRemoteArgs(t *testing.T) {
	path := fakeSSH(t, `for a in "$@"; do printf '%s\n' "$a"; done`)
	c := newTestClient(t, path)
	res, err := c.Run(context.Background(), "h1", "kubectl", "get", "node", "n1", "-o", "jsonpath={.spec.podCIDR}")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout, "'jsonpath={.spec.podCIDR}'") {
		t.Fatalf("远端参数应被引用，实际:\n%s", res.Stdout)
	}
}

// TestRunScriptSendsScriptAsOneArg：脚本式调用把整段脚本作为单个参数发送。
func TestRunScriptSendsScriptAsOneArg(t *testing.T) {
	path := fakeSSH(t, `for a in "$@"; do printf '[%s]\n' "$a"; done`)
	c := newTestClient(t, path)
	script := "set -e\nrm -rf /tmp/x\nls /tmp"
	res, err := c.RunScript(context.Background(), "h1", script)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout, "["+script+"]") {
		t.Fatalf("脚本应作为单个参数发送，实际:\n%s", res.Stdout)
	}
}

// TestStdinForwarded：stdin 必须原样透传给远端命令（推文件靠它，不用 scp）。
func TestStdinForwarded(t *testing.T) {
	path := fakeSSH(t, `cat`)
	c := newTestClient(t, path)
	// 超时给足：这里验的是"stdin 有没有透传"，不是"多久算超时"——1s 在 -race + 并行测试的
	// 机器上会偶发地把一次正常的进程启动判成超时（真实的 flaky 来源）。
	res, err := c.RunScriptStdin(context.Background(), "h1", strings.NewReader("PAYLOAD\n"), 30*time.Second, "cat > /tmp/x")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "PAYLOAD\n" {
		t.Fatalf("stdin 未透传，得到 %q", res.Stdout)
	}
}

// TestExitCodeMapping：远端命令的非 0 退出码是"业务结论"（IsExitError），
// 而 ssh 自己的 255 是"传输失败"，两者不能混为一谈。
func TestExitCodeMapping(t *testing.T) {
	c := newTestClient(t, fakeSSH(t, `echo "boom" >&2; exit 3`))
	_, err := c.Run(context.Background(), "h1", "false")
	if !IsExitError(err) {
		t.Fatalf("非 0 退出码应当是 ExitError，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "退出码 3") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("错误信息应含退出码与 stderr，实际 %v", err)
	}

	c = newTestClient(t, fakeSSH(t, `echo "Host key verification failed." >&2; exit 255`))
	_, err = c.Run(context.Background(), "h1", "true")
	if err == nil || IsExitError(err) {
		t.Fatalf("255 是 ssh 自身失败，不应算业务失败，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "known_hosts") {
		t.Fatalf("应提示主机密钥信任如何解决，实际 %v", err)
	}
}

// TestTimeout：命令超时必须返回可读错误，且不能让调用方挂死。
//
// 假 ssh 刻意"派生一个继承 stdout 的后代再等它"，而不是直接 `sleep 5`：在 Linux 的 dash 上，
// 脚本里最后一条命令**不会**被 exec 顶替，于是只杀直接子进程时，那个后代仍持有管道，Wait 会被
// 拖满 5 秒——超时形同虚设。macOS 的 sh 会 exec，本地跑这个形态看不出差别，因此这条用例是在
// 真 Linux 容器里校准的（ubuntu 22.04 / dash：未修复 5.08s FAIL，修复后 0.22s PASS）。
func TestTimeout(t *testing.T) {
	c := newTestClient(t, fakeSSH(t, `sleep 5 & wait`))
	c.cfg.CommandTimeout = 200 * time.Millisecond
	start := time.Now()
	_, err := c.Run(context.Background(), "h1", "sleep", "5")
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("期望超时错误，实际 %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("超时后应立即返回，实际耗时 %s", d)
	}
}

// TestTimeoutBeforeStartStillReportsTimeout：“到点了”不管卡在哪一步，都必须报超时。
//
// 超时预算极短时，`proc.Start()` 会先返回 `context.DeadlineExceeded`（预算在 ssh 启动完成前
// 就用光了）。如果只在 `Wait` 之后判超时，用户拿到的是“启动 ssh 失败：context deadline exceeded”——
// 把“时间不够”报成“命令有问题”，排查方向直接被带偏。
//
// 真机上这条路径是会走到的：`make ci` 并行跑 `-race` 时，命令超时预算可能真的比 fork/exec 还短，
// TestTimeout 就会随机地报“期望超时错误，实际 启动 ssh 失败”。
func TestTimeoutBeforeStartStillReportsTimeout(t *testing.T) {
	c := newTestClient(t, fakeSSH(t, `sleep 5 & wait`))
	c.cfg.CommandTimeout = time.Nanosecond // 到点必然早于、或正好在 ssh 启动那一刻
	_, err := c.Run(context.Background(), "h1", "sleep", "5")
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("不管卡在启动还是卡在命令，都应报超时，实际 %v", err)
	}
}

func TestTransportHints(t *testing.T) {
	cases := []struct{ stderr, want string }{
		{"Host key verification failed.", "known_hosts"},
		{"WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!", "known_hosts"},
		{"root@h: Permission denied (publickey).", "互信"},
		{"ssh: connect to host h port 22: Connection refused", "端口"},
		{"ssh: connect to host h port 22: No route to host", "不可达"},
		{"ssh: Could not resolve hostname h: Name or service not known", "无法解析"},
		{"something else", "255"},
	}
	for _, c := range cases {
		if got := transportHint("h1", c.stderr); !strings.Contains(got, c.want) {
			t.Errorf("transportHint(%q) = %q，期望含 %q", c.stderr, got, c.want)
		}
	}
}

// TestNewNeedsSSHBinary：没有系统 ssh 时立刻说清前提，而不是运行到一半才失败。
func TestNewNeedsSSHBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := New(Config{User: "root"}); err == nil || !strings.Contains(err.Error(), "ssh") {
		t.Fatalf("缺少系统 ssh 应报错，实际 %v", err)
	}
	// 空 user 不再是错误：真正的错误是"找不到系统 ssh"（留空 user 的语义见
	// TestUserAndPortOmittedWhenUnset）
	if _, err := New(Config{}); err == nil || !strings.Contains(err.Error(), "ssh") {
		t.Fatalf("缺少系统 ssh 应报错，实际 %v", err)
	}
}

func TestDefaults(t *testing.T) {
	c := newTestClient(t, fakeSSH(t, "true"))
	if c.CommandTimeout() != 5*time.Second {
		t.Fatalf("CommandTimeout = %s", c.CommandTimeout())
	}
	c2, err := New(Config{User: "root", SSHPath: c.sshPath})
	if err != nil {
		t.Fatal(err)
	}
	if c2.cfg.Port != 0 || c2.cfg.ConnectTimeout != 8*time.Second || c2.CommandTimeout() != 60*time.Second {
		t.Fatalf("默认值不对: port=%d connect=%s timeout=%s", c2.cfg.Port, c2.cfg.ConnectTimeout, c2.CommandTimeout())
	}
}

// TestUserAndPortOmittedWhenUnset：留空 user / port=0 时**不传** -l/-p，把"连谁"交回执行机的
// ssh 配置——工具只是调用系统 ssh，就不该替它规定用户名与端口。
func TestUserAndPortOmittedWhenUnset(t *testing.T) {
	has := func(argv []string, want string) bool {
		for _, a := range argv {
			if a == want {
				return true
			}
		}
		return false
	}
	path := fakeSSH(t, "true")
	c, err := New(Config{SSHPath: path})
	if err != nil {
		t.Fatal(err)
	}
	argv := c.argv("192.0.2.54", command{argv: []string{"true"}})
	if has(argv, "-l") || has(argv, "-p") {
		t.Fatalf("未配置 user/port 时不应传 -l/-p: %v", argv)
	}
	c2, err := New(Config{User: "ops", Port: 2222, SSHPath: path})
	if err != nil {
		t.Fatal(err)
	}
	argv2 := c2.argv("192.0.2.54", command{argv: []string{"true"}})
	if !has(argv2, "-l") || !has(argv2, "-p") {
		t.Fatalf("显式配置 user/port 时应传 -l/-p: %v", argv2)
	}
}

// TestShellQuote 覆盖"拼命令"这一类 bug：jsonpath 里的引号/花括号、单引号、中文、空串。
func TestShellQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"simple", "simple"},
		{"", "''"},
		{"a b", "'a b'"},
		{`{.items[*].metadata.name}`, `'{.items[*].metadata.name}'`},
		{`jsonpath={.spec.ipam.podCIDRs}`, `'jsonpath={.spec.ipam.podCIDRs}'`},
		{`it's`, `'it'\''s'`},
		{"中文 参数", "'中文 参数'"},
		{`$HOME`, `'$HOME'`},
		{"a;rm -rf /", "'a;rm -rf /'"},
	}
	for _, c := range cases {
		if got := ShellQuote(c.in); got != c.want {
			t.Errorf("ShellQuote(%q) = %s，期望 %s", c.in, got, c.want)
		}
	}
}

func TestShellCmd(t *testing.T) {
	got := ShellCmd([]string{"kubectl", "get", "node", "n1", "-o", `jsonpath={.spec.podCIDR}`})
	want := `kubectl get node n1 -o 'jsonpath={.spec.podCIDR}'`
	if got != want {
		t.Fatalf("ShellCmd = %s，期望 %s", got, want)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("abcdef", 3); got != "abc…（已截断）" {
		t.Fatalf("truncate = %q", got)
	}
	if got := truncate("ab", 3); got != "ab" {
		t.Fatalf("truncate 不该改动短串，得到 %q", got)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestControlMasterOnlyWhenControlDirSet：连接复用只在显式给出 ControlDir 时启用，
// 且 socket 路径落在该目录下（不写全局 ~/.ssh/config，不污染人工 ssh）。
func TestControlMasterOnlyWhenControlDirSet(t *testing.T) {
	path := fakeSSH(t, `for a in "$@"; do printf '%s\n' "$a"; done`)

	off := newTestClient(t, path)
	res, err := off.Run(context.Background(), "h1", "true")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "ControlMaster") {
		t.Fatalf("未设置 ControlDir 时不应启用复用，实际:\n%s", res.Stdout)
	}

	dir := filepath.Join(t.TempDir(), "ssh")
	on, err := New(Config{User: "root", Port: 22, SSHPath: path, ControlDir: dir,
		ConnectTimeout: 5 * time.Second, CommandTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	res, err = on.Run(context.Background(), "h1", "true")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ControlMaster=auto", "ControlPersist=60s", "ControlPath=" + filepath.Join(dir, "%C")} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("复用参数缺少 %q，实际:\n%s", want, res.Stdout)
		}
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("ControlDir 应被创建: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Fatalf("ControlDir 权限应为 0700，实际 %o", perm)
	}
}

// TestControlDirMustBeAbsolute：相对路径会随工作目录漂移，必须拒绝。
func TestControlDirMustBeAbsolute(t *testing.T) {
	path := fakeSSH(t, `true`)
	if _, err := New(Config{SSHPath: path, ControlDir: "relative/ssh"}); err == nil {
		t.Fatal("相对 ControlDir 应被拒绝")
	}
}
