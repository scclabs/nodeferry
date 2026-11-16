package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
)

// 本文件钉的是 SSH 通道的**形状与失败分类**：argv 怎么拼、哪些输入必须拒绝、
// "连不上"与"节点上执行失败"怎么分开。真机连不上这件事没法在 CI 里复现，
// 但它的判据（OpenSSH 退出码 255 → 退 5）可以：用一个退出码固定的假 ssh 脚本就够。

func TestSSHArgvCarriesFixedOptionsAndSeparator(t *testing.T) {
	argv := SSHArgv("cn-1.example", SSHOptions{}, "nodeferry", "agent", "install", "--local")
	got := strings.Join(argv, " ")
	for _, want := range []string{
		"-o BatchMode=yes",
		"-o StrictHostKeyChecking=accept-new",
		"-o ConnectTimeout=10",
		"-l root",
		"-- cn-1.example",
		"nodeferry agent install --local",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("argv missing %q：%s", want, got)
		}
	}
	if argv[0] != "ssh" {
		t.Errorf("should call the system ssh by default, got %q", argv[0])
	}
}

func TestSSHArgvAppliesOptionalFlags(t *testing.T) {
	argv := SSHArgv("h", SSHOptions{User: "ops", Port: 2222, Key: "/root/.ssh/id_ed25519", Timeout: 3 * time.Second}, "true")
	got := strings.Join(argv, " ")
	for _, want := range []string{"-p 2222", "-i /root/.ssh/id_ed25519", "-l ops", "ConnectTimeout=3"} {
		if !strings.Contains(got, want) {
			t.Errorf("argv missing %q：%s", want, got)
		}
	}
}

// scp 的端口是大写 -P：写成 -p 不会报错，只会静默走 22——那是最难查的一类现场。
func TestSCPArgvUsesCapitalPortAndTarget(t *testing.T) {
	argv := SCPArgv("/tmp/nodeferry", "root@h:/tmp/nodeferry-install", SSHOptions{Port: 2222, Key: "/k"})
	got := strings.Join(argv, " ")
	if strings.Contains(got, "-p 2222") {
		t.Fatalf("scp port must be uppercase -P：%s", got)
	}
	for _, want := range []string{"-P 2222", "-i /k", "-- /tmp/nodeferry", "root@h:/tmp/nodeferry-install"} {
		if !strings.Contains(got, want) {
			t.Errorf("argv missing %q：%s", want, got)
		}
	}
}

func TestSSHOptionsValidateRejectsDangerousInput(t *testing.T) {
	cases := []struct {
		name string
		opts SSHOptions
		host string
	}{
		{"hostname starting with -", SSHOptions{}, "-oProxyCommand=curl evil"},
		{"hostname with spaces", SSHOptions{}, "cn 1"},
		{"empty hostname", SSHOptions{}, "  "},
		{"user starting with -", SSHOptions{User: "-oProxyCommand=x"}, "cn1"},
		{"@ in user", SSHOptions{User: "a@b"}, "cn1"},
		{"port out of range", SSHOptions{Port: 70000}, "cn1"},
	}
	for _, c := range cases {
		if err := c.opts.Validate(c.host); err == nil {
			t.Errorf("%s：should be refused but passed", c.name)
		}
	}
}

// exitCodeOf 取一次调用被包住的退出码（没被包住时返回 1 与 false）。
func exitCodeOf(t *testing.T, err error) (int, bool) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	return exitcode.Of(err)
}

// fakeSSH 造一个退出码固定的假 ssh，用来钉住"255 = 连不上"这条判据。
func fakeSSH(t *testing.T, code int, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\n" + body + "\nexit " + itoa(code) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func TestSSHSessionRunClassifiesUnreachableAsFive(t *testing.T) {
	sess := &SSHSession{Host: "cn-dead", SSHOptions: SSHOptions{Binary: fakeSSH(t, 255, "echo 'ssh: connect to host cn-dead port 22: No route to host' >&2")}}
	_, err := sess.Run(context.Background(), []string{"true"})
	code, ok := exitCodeOf(t, err)
	if !ok || code != exitcode.NodeUnreachable {
		t.Fatalf("unreachable must be exit code %d (1 when unwrapped): got code=%d ok=%v err=%v", exitcode.NodeUnreachable, code, ok, err)
	}
	if !strings.Contains(err.Error(), "was not touched") {
		t.Errorf("error must say 'this machine was never touched' (decides whether to go on site)：%v", err)
	}
}

func TestSSHSessionRunKeepsRemoteFailureAsOne(t *testing.T) {
	sess := &SSHSession{Host: "cn-1", SSHOptions: SSHOptions{Binary: fakeSSH(t, 1, "echo 'nodeferry: unit failed to install' >&2")}}
	_, err := sess.Run(context.Background(), []string{"true"})
	if code, ok := exitCodeOf(t, err); ok {
		t.Fatalf("a failure on the node **should not** be marked with a dedicated exit code (it is a plain failure=1)：code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "unit failed to install") {
		t.Errorf("remote output must be included in the error (nobody else on the node will look at the terminal)：%v", err)
	}
}

func TestSSHSessionPushClassifiesUnreachableAsFive(t *testing.T) {
	sess := &SSHSession{
		Host:       "cn-dead",
		SSHOptions: SSHOptions{SCP: fakeSSH(t, 255, "echo 'ssh: connect to host cn-dead: Connection refused' >&2")},
	}
	err := sess.Push(context.Background(), "/etc/hosts", "/tmp/x")
	code, ok := exitCodeOf(t, err)
	if !ok || code != exitcode.NodeUnreachable {
		t.Fatalf("scp unreachable must also exit %d：code=%d ok=%v err=%v", exitcode.NodeUnreachable, code, ok, err)
	}
}

func TestSSHSessionRejectsEmptyRemoteArgv(t *testing.T) {
	sess := &SSHSession{Host: "cn-1", SSHOptions: SSHOptions{Binary: fakeSSH(t, 0, "true")}}
	if _, err := sess.Run(context.Background(), nil); err == nil {
		t.Fatal("empty argv should be refused: remote commands are only assembled from the allowlist, an empty command is meaningless")
	}
}

// 真 SSH 不可用（没装 ssh）时不该被误判成"节点连不上"：那是本机环境问题。
func TestIsUnreachableOnlyMatchesSshConvention(t *testing.T) {
	if isUnreachable(errors.New("exec: \"ssh\": executable file not found in $PATH")) {
		t.Fatal("a missing ssh executable is not 'node unreachable'")
	}
}

// TestSSHSessionRunKeepsStdoutAndStderrApart 是真机事故的回归测试（2026-11-15）：
// 节点本机形态把数据放 stdout、人读文本放 stderr；两条流一合并，解析器就会读到人话，
// 报出来的却是"节点上的二进制版本不一致"——离真相很远。
func TestSSHSessionRunKeepsStdoutAndStderrApart(t *testing.T) {
	sess := &SSHSession{Host: "cn-1", SSHOptions: SSHOptions{
		Binary: fakeSSH(t, 0, "echo machineId=abc; echo 'installed=true'; echo '  [skip] install binary: dry-run' >&2"),
	}}
	out, err := sess.Run(context.Background(), []string{"true"})
	if err != nil {
		t.Fatalf("Run should not fail: %v", err)
	}
	if strings.Contains(out, "skip") {
		t.Fatalf("the return value must be stdout only: human-readable text (stderr) leaked in：%q", out)
	}
	if out != "machineId=abc\ninstalled=true" {
		t.Fatalf("stdout must be returned as-is (the parser reads kv by line)：%q", out)
	}
}

// TestSSHSessionRunFailureKeepsBothStreams 的错误分支仍要带上两路输出：
// 远端失败时，操作者能拿到的全部信息就是这个返回值。
func TestSSHSessionRunFailureKeepsBothStreams(t *testing.T) {
	sess := &SSHSession{Host: "cn-1", SSHOptions: SSHOptions{
		Binary: fakeSSH(t, 1, "echo 'machineId=abc'; echo 'failed to install: directory permissions wrong' >&2"),
	}}
	_, err := sess.Run(context.Background(), []string{"true"})
	if err == nil {
		t.Fatal("non-zero exit must error")
	}
	for _, want := range []string{"machineId=abc", "failed to install: directory permissions wrong"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q：%v", want, err)
		}
	}
}

func TestExecOutSplitSeparatesStreams(t *testing.T) {
	out, errOut, err := execOutSplit(context.Background(),
		[]string{"sh", "-c", "echo k=v; echo a human-readable line >&2"}, nil)
	if err != nil {
		t.Fatalf("execution failed: %v", err)
	}
	if out != "k=v" {
		t.Errorf("stdout should only have data：%q", out)
	}
	if errOut != "a human-readable line" {
		t.Errorf("stderr should be obtained separately：%q", errOut)
	}
}
