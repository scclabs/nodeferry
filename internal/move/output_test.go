package move

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/logging"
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

// TestLogScriptOutputLevels 锁住"远端输出按行首标记定级别"这条规则。
//
// 背景：节点脚本用 [WARN]/[FAIL] 表达判定，kubeadm 用行首的 W/E 表达级别。此前一律按 INFO
// 搬进来，等于把"警告"和"通过"抹平——`--log-level warn` 一个警告都看不到，人只能肉眼找。
// 同时锁住两件事：成对引号原样保留（不再 `\\"`），以及含 WARN=/FAIL= 的汇总行不被误标。
func TestLogScriptOutputLevels(t *testing.T) {
	var buf bytes.Buffer
	s := &Session{Log: logging.New(&buf, "text", slog.LevelDebug)}

	klogInfo := `I1110 14:54:26.716091 1816834 remote_runtime.go:97] "Connecting to runtime service" endpoint="unix:///run/containerd/containerd.sock"`
	klogWarn := `W1110 14:54:26.716203 1816834 utils.go:227] The recommended value for "bindAddress" is "0.0.0.0"`
	s.logScriptOutput("节点自检", strings.Join([]string{
		"== 预检 ==",
		"[ OK ] 无残留 kubelet.conf",
		"[WARN] nft 规则为空",
		"[FAIL] kubelet 未运行",
		"[ERROR] 取不到 MASTER",
		"PASS=8  WARN=2  FAIL=0",
		klogInfo,
		klogWarn,
		`E1110 14:54:27.000000 1816834 kubelet.go:1] boom`,
	}, "\n"))

	out := buf.String()
	if strings.Contains(out, `\"`) {
		t.Fatalf("远端原文里的引号又被转义了：%q", out)
	}
	want := []struct{ level, text string }{
		{"level=INFO", "msg=节点自检: == 预检 =="},
		{"level=INFO", "msg=节点自检: [ OK ] 无残留 kubelet.conf"},
		{"level=WARN", "msg=节点自检: [WARN] nft 规则为空"},
		{"level=ERROR", "msg=节点自检: [FAIL] kubelet 未运行"},
		{"level=ERROR", "msg=节点自检: [ERROR] 取不到 MASTER"},
		// 汇总行含 `WARN=`/`FAIL=`，但行首不是标记——必须还是 INFO。
		{"level=INFO", "msg=节点自检: PASS=8  WARN=2  FAIL=0"},
		{"level=INFO", "msg=节点自检: " + klogInfo},
		{"level=WARN", "msg=节点自检: " + klogWarn},
		{"level=ERROR", "msg=节点自检: E1110 14:54:27.000000 1816834 kubelet.go:1] boom"},
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("应写出 %d 条日志，实际 %d 条：\n%s", len(want), len(lines), out)
	}
	for i, w := range want {
		if !strings.Contains(lines[i], w.level) || !strings.Contains(lines[i], w.text) {
			t.Errorf("第 %d 条应含 %s 与 %q：%q", i+1, w.level, w.text, lines[i])
		}
	}
}

// TestListPreview 锁住清单预览：不超过上限时原样，超出时给前几项 + 总数。
func TestListPreview(t *testing.T) {
	if got, want := listPreview([]string{"a", "b"}), "a, b"; got != want {
		t.Errorf("短清单应原样：%q，期望 %q", got, want)
	}
	short := []string{"1", "2", "3", "4", "5"}
	if got := listPreview(short); got != strings.Join(short, ", ") {
		t.Errorf("恰好 %d 项应原样：%q", len(short), got)
	}
	got := listPreview([]string{"1", "2", "3", "4", "5", "6", "7"})
	if !strings.HasPrefix(got, "1, 2, 3, 4, 5 …") || !strings.Contains(got, "共 7 个") {
		t.Errorf("超长清单应给前 %d 项 + 总数：%q", listPreviewMax, got)
	}
}

// TestLogFullListGoesToDebug 超长清单不会丢：截断部分以 debug 全量写出；短清单不重复刷。
func TestLogFullListGoesToDebug(t *testing.T) {
	var buf bytes.Buffer
	s := &Session{Log: logging.New(&buf, "text", slog.LevelDebug)}

	s.logFullList("清单", []string{"a"})
	if buf.Len() != 0 {
		t.Errorf("短清单不该再写一条：%q", buf.String())
	}

	s.logFullList("清单", []string{"a", "b", "c", "d", "e", "f"})
	out := buf.String()
	for _, want := range []string{"level=DEBUG", `count=6`, `items="a, b, c, d, e, f"`} {
		if !strings.Contains(out, want) {
			t.Errorf("日志缺少 %q：%q", want, out)
		}
	}
}

// TestLogScriptOutputDemotesJournalLines 锁住"journal 原文只进 debug"这条规则。
//
// 背景：节点脚本 verify 把 `journalctl -u kubelet | tail -10` 当作"近期错误"的证据打印，
// 而 kubelet/klog 会在自己的 `err="…"` 字段里带上 Go 风格转义（`desc = \"transport: …\"`）。
// 那些反斜杠是**原文自带的**，不是本工具加的；就地解码等于改写第三方日志，所以默认只留一行
// 提示（含行数与怎么看），原文降到 debug——证据一行不丢，默认不再铺一屏带转义的第三方原文。
func TestLogScriptOutputDemotesJournalLines(t *testing.T) {
	const header = "[WARN] 近期错误（kubelet 本次启动 45s 之后，已过滤正常噪声）:"
	const journal = `Nov 10 14:55:21 g0008 kubelet[1817170]: E1110 14:55:21.824798 1817170 generic.go:312] "GenericPLEG: Unable to retrieve pods" err="rpc error: code = Unavailable desc = connection error: desc = \"transport: Error while dialing: dial unix /var/run/containerd/containerd.sock: connect: connection refused\""`

	var info bytes.Buffer
	s := &Session{Log: logging.New(&info, "text", slog.LevelInfo)}
	s.logScriptOutput("节点自检", strings.Join([]string{header, journal, journal}, "\n"))

	out := info.String()
	if strings.Contains(out, `\"`) {
		t.Fatalf("默认输出里不该出现 journal 原文及其转义：%q", out)
	}
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, header) {
		t.Errorf("脚本自己的 WARN 标记必须照旧输出：%q", out)
	}
	for _, want := range []string{"2 行 journal 原文", "--log-level debug"} {
		if !strings.Contains(out, want) {
			t.Errorf("提示应包含 %q：%q", want, out)
		}
	}

	var dbg bytes.Buffer
	d := &Session{Log: logging.New(&dbg, "text", slog.LevelDebug)}
	d.logScriptOutput("节点自检", strings.Join([]string{header, journal}, "\n"))
	if !strings.Contains(dbg.String(), journal) {
		t.Errorf("debug 里必须能看到原文：%q", dbg.String())
	}
}

// TestJournalLineOnlyMatchesJournalctlShortFormat 只认 journalctl 短格式，
// 不误伤 kubeadm 自己打到 stdout 的 `I/W/E1110 …` 行（那是命令输出本身，仍在默认级别显示）。
func TestJournalLineOnlyMatchesJournalctlShortFormat(t *testing.T) {
	hit := []string{
		"Nov 10 14:55:21 g0008 kubelet[1817170]: E1110 14:55:21.824798 1817170 generic.go:312] boom",
		"Nov  1 09:00:00 node-1 containerd: starting",
		"Jan 31 23:59:59 h sshd[1]: Accepted publickey",
	}
	for _, line := range hit {
		if !journalLine.MatchString(line) {
			t.Errorf("应识别为 journal 原文：%q", line)
		}
	}
	miss := []string{
		`I1110 14:54:26.716091 1816834 remote_runtime.go:97] "Connecting to runtime service"`,
		"[ OK ] kubelet active",
		"PASS=8  WARN=3  FAIL=0",
		"== 汇总 ==",
		"Nov 10 14:55:21 g0008 kubelet 未加标签也不带冒号",
	}
	for _, line := range miss {
		if journalLine.MatchString(line) {
			t.Errorf("不该被当成 journal 原文：%q", line)
		}
	}
}
