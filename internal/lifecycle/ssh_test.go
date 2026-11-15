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
			t.Errorf("argv 里缺 %q：%s", want, got)
		}
	}
	if argv[0] != "ssh" {
		t.Errorf("默认应当调系统 ssh，得到 %q", argv[0])
	}
}

func TestSSHArgvAppliesOptionalFlags(t *testing.T) {
	argv := SSHArgv("h", SSHOptions{User: "ops", Port: 2222, Key: "/root/.ssh/id_ed25519", Timeout: 3 * time.Second}, "true")
	got := strings.Join(argv, " ")
	for _, want := range []string{"-p 2222", "-i /root/.ssh/id_ed25519", "-l ops", "ConnectTimeout=3"} {
		if !strings.Contains(got, want) {
			t.Errorf("argv 里缺 %q：%s", want, got)
		}
	}
}

// scp 的端口是大写 -P：写成 -p 不会报错，只会静默走 22——那是最难查的一类现场。
func TestSCPArgvUsesCapitalPortAndTarget(t *testing.T) {
	argv := SCPArgv("/tmp/nodeferry", "root@h:/tmp/nodeferry-install", SSHOptions{Port: 2222, Key: "/k"})
	got := strings.Join(argv, " ")
	if strings.Contains(got, "-p 2222") {
		t.Fatalf("scp 的端口必须是大写 -P：%s", got)
	}
	for _, want := range []string{"-P 2222", "-i /k", "-- /tmp/nodeferry", "root@h:/tmp/nodeferry-install"} {
		if !strings.Contains(got, want) {
			t.Errorf("argv 里缺 %q：%s", want, got)
		}
	}
}

func TestSSHOptionsValidateRejectsDangerousInput(t *testing.T) {
	cases := []struct {
		name string
		opts SSHOptions
		host string
	}{
		{"以 - 开头的主机名", SSHOptions{}, "-oProxyCommand=curl evil"},
		{"含空格的主机名", SSHOptions{}, "cn 1"},
		{"空主机名", SSHOptions{}, "  "},
		{"以 - 开头的用户", SSHOptions{User: "-oProxyCommand=x"}, "cn1"},
		{"用户里的 @", SSHOptions{User: "a@b"}, "cn1"},
		{"端口越界", SSHOptions{Port: 70000}, "cn1"},
	}
	for _, c := range cases {
		if err := c.opts.Validate(c.host); err == nil {
			t.Errorf("%s：应当被拒绝，但通过了", c.name)
		}
	}
}

// exitCodeOf 取一次调用被包住的退出码（没被包住时返回 1 与 false）。
func exitCodeOf(t *testing.T, err error) (int, bool) {
	t.Helper()
	if err == nil {
		t.Fatal("期望有错误，得到 nil")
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
		t.Fatalf("连不上必须是退出码 %d（未包装时用 1）：得到 code=%d ok=%v err=%v", exitcode.NodeUnreachable, code, ok, err)
	}
	if !strings.Contains(err.Error(), "没有被碰过") {
		t.Errorf("错误文本要说清“这台机器没有被碰过”（决定要不要去现场）：%v", err)
	}
}

func TestSSHSessionRunKeepsRemoteFailureAsOne(t *testing.T) {
	sess := &SSHSession{Host: "cn-1", SSHOptions: SSHOptions{Binary: fakeSSH(t, 1, "echo 'nodeferry: 单元装不上' >&2")}}
	_, err := sess.Run(context.Background(), []string{"true"})
	if code, ok := exitCodeOf(t, err); ok {
		t.Fatalf("节点上执行失败**不该**被标成某个专用退出码（它是普通失败=1）：code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "单元装不上") {
		t.Errorf("远端输出必须带在错误里（节点上没有别人会去看的终端）：%v", err)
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
		t.Fatalf("scp 连不上也要退 %d：code=%d ok=%v err=%v", exitcode.NodeUnreachable, code, ok, err)
	}
}

func TestSSHSessionRejectsEmptyRemoteArgv(t *testing.T) {
	sess := &SSHSession{Host: "cn-1", SSHOptions: SSHOptions{Binary: fakeSSH(t, 0, "true")}}
	if _, err := sess.Run(context.Background(), nil); err == nil {
		t.Fatal("空 argv 应当被拒绝：远端命令只由白名单拼成，空命令没有意义")
	}
}

// 真 SSH 不可用（没装 ssh）时不该被误判成"节点连不上"：那是本机环境问题。
func TestIsUnreachableOnlyMatchesSshConvention(t *testing.T) {
	if isUnreachable(errors.New("exec: \"ssh\": executable file not found in $PATH")) {
		t.Fatal("找不到 ssh 可执行文件不是“连不上节点”")
	}
}
