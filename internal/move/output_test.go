package move

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestLogScriptOutputStripsANSIAndDropsBlankLines 锁住节点脚本输出的搬运规则。
//
// 背景：脚本 stdout 里既有 ANSI 控制码（节点上可能是旧副本、手改副本，或某个
// 第三方命令又带了颜色），也有 step() 打出的空行。原样透传的结果就是日志里
// 成片的 `msg="join: \x1b[32m..."` 和空消息 `msg="join: "`。
func TestLogScriptOutputStripsANSIAndDropsBlankLines(t *testing.T) {
	var buf bytes.Buffer
	s := &Session{Log: slog.New(slog.NewTextHandler(&buf, nil))}

	s.logScriptOutput("join", strings.Join([]string{
		"",
		"\x1b[1m== join 前置检查 ==\x1b[0m",
		"\x1b[32m[ OK ]\x1b[0m 无残留 kubelet.conf",
		"",
		"   ",
		"\x1b[0m",
	}, "\n"))

	out := buf.String()
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("日志里仍有 ANSI 控制码：%q", out)
	}
	if n := strings.Count(out, "msg="); n != 2 {
		t.Fatalf("应只写出 2 条非空消息，实际 %d 条：%q", n, out)
	}
	for _, want := range []string{"join: == join 前置检查 ==", "join: [ OK ] 无残留 kubelet.conf"} {
		if !strings.Contains(out, want) {
			t.Errorf("日志缺少 %q：%q", want, out)
		}
	}
}

// TestPlainText 保证放进错误信息的远端原文也被整理过（错误不经 slog 兜底，
// 直接由 cli 打印，所以这里必须自己清理）。
func TestPlainText(t *testing.T) {
	got := plainText("\n  \x1b[31m[ERROR]\x1b[0m kubelet 未运行  \n")
	if want := "[ERROR] kubelet 未运行"; got != want {
		t.Errorf("plainText = %q，期望 %q", got, want)
	}
}
