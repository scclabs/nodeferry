package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// TestStripANSI 覆盖项目里真实出现过的控制码形态。
//
// 这些样例不是凭空造的：SGR（颜色/加粗）来自节点脚本，OSC 与两字节转义来自
// 终端类工具的输出。用户看到的"乱码"就是它们被当普通文本打进日志的样子。
func TestStripANSI(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain text returned as-is", "precheck passed, node is a live maas member", "precheck passed, node is a live maas member"},
		{"empty string", "", ""},
		{"green marker", "\x1b[32m[ OK ]\x1b[0m kubelet active", "[ OK ] kubelet active"},
		{"bold heading", "\x1b[1m== join pre-flight check ==\x1b[0m", "== join pre-flight check =="},
		{"multiple SGR in a row", "\x1b[32mPASS=10\x1b[0m  \x1b[33mWARN=1\x1b[0m", "PASS=10  WARN=1"},
		{"CSI with parameters", "\x1b[38;5;208morange\x1b[0m", "orange"},
		{"CSI with private parameters", "\x1b[>1;2cbody", "body"},
		{"cursor-move CSI", "a\x1b[2Kb", "ab"},
		{"OSC ending with BEL", "\x1b]0;title\x07body", "body"},
		{"OSC ending with ST", "\x1b]8;;http://example.com\x1b\\link", "link"},
		{"charset-switch escape", "\x1b(Bbody", "body"},
		{"stray ESC", "truncated\x1b", "truncated"},
		{"control codes only", "\x1b[0m", ""},
		{"control codes on a blank line", "  \x1b[1m\x1b[0m  ", "    "},
		{"control codes between text", "cleaned\x1b[36m[INFO]\x1b[0mleftover", "cleaned[INFO]leftover"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := StripANSI(c.in); got != c.want {
				t.Errorf("StripANSI(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// TestStripANSIIsIdempotent 保证重复清理不会破坏文本（日志链路上可能被清理两次）。
func TestStripANSIIsIdempotent(t *testing.T) {
	in := "\x1b[33m[WARN]\x1b[0m non-DaemonSet workload on the node"
	once := StripANSI(in)
	if twice := StripANSI(once); twice != once {
		t.Errorf("second cleanup changed the text: %q → %q", once, twice)
	}
}

// TestNewStripsANSIFromMessageAndAttrs 锁住兜底行为：
// 只要日志走 logging.New，msg 与字符串属性里的控制码都不会漏出去，
// 而数值等结构化字段必须原样保留（不能被当成字符串改坏）。
func TestNewStripsANSIFromMessageAndAttrs(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	l.Info("\x1b[1m== running kubeadm join ==\x1b[0m",
		"stdout", "\x1b[36m[INFO]\x1b[0m removed /etc/kubernetes/kubelet.conf",
		"count", 19)

	out := buf.String()
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("log still contains ANSI control codes: %q", out)
	}
	// text 格式里 msg 在最后且不加引号（见 textHandler 的注释）；属性仍按 logfmt 规则加引号。
	// 消息本身以 `==` 开头，所以渲染出来是 `msg===`：`msg=` 前缀之后就是原文，不做任何加工。
	for _, want := range []string{"msg=== running kubeadm join ==", "stdout=\"[INFO] removed /etc/kubernetes/kubelet.conf\"", "count=19"} {
		if !strings.Contains(out, want) {
			t.Errorf("log is missing %q: %q", want, out)
		}
	}
}

// TestNewJSONStripsANSI json 格式同样过一遍清理（结构化消费方也不该收到控制码）。
func TestNewJSONStripsANSI(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "json", slog.LevelInfo)
	l.Info("\x1b[32m[ OK ]\x1b[0m kubelet active", "step", "\x1b[1mpreflight\x1b[0m")

	if strings.ContainsRune(buf.String(), 0x1b) {
		t.Fatalf("JSON log still contains ANSI control codes: %q", buf.String())
	}
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("output is not valid JSON: %v (%q)", err, buf.String())
	}
	if rec["msg"] != "[ OK ] kubelet active" {
		t.Errorf("msg was not cleaned: %v", rec["msg"])
	}
	if rec["step"] != "preflight" {
		t.Errorf("string attribute was not cleaned: %v", rec["step"])
	}
}

// TestNewRespectsLevel 级别过滤不能被 ReplaceAttr 顺手改坏。
func TestNewRespectsLevel(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelWarn)
	l.Info("this should not appear")
	if buf.Len() != 0 {
		t.Errorf("a log below the level was written: %q", buf.String())
	}
	l.Warn("this should appear")
	if !strings.Contains(buf.String(), "this should appear") {
		t.Errorf("a log at or above the level was not written: %q", buf.String())
	}
}

// TestTextKeepsQuotesInMessage 是这个 text 格式存在的理由的回归用例：
// 远端原文里的成对引号必须原样保留，日志里不得再出现 `\"`。
func TestTextKeepsQuotesInMessage(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	line := `I1110 14:54:26.716091 remote_runtime.go:97] "Connecting to runtime service" endpoint="unix:///run/containerd/containerd.sock"`
	l.Info(line)

	out := buf.String()
	if strings.Contains(out, `\"`) {
		t.Fatalf("quotes in the message were escaped: %q", out)
	}
	if !strings.HasSuffix(out, "msg="+line+"\n") {
		t.Errorf("msg should end as-is (no quotes, no escaping): %q", out)
	}
}

// TestTextMsgIsLastSoAttrsStayParseable 锁住字段顺序：属性在前（可解析），msg 在最后（免引号）。
func TestTextMsgIsLastSoAttrsStayParseable(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	l.Warn("non-DaemonSet workload on the node, --force allows it", "pods", "ns/a, ns/b", "count", 2)

	out := buf.String()
	// 属性值带空格 → 必须加引号，否则 `pods=` 的值会被截成第一个词。
	if !strings.Contains(out, `pods="ns/a, ns/b"`) {
		t.Errorf("attribute value with spaces should be quoted: %q", out)
	}
	if !strings.Contains(out, "count=2") {
		t.Errorf("numeric attribute should be written as-is: %q", out)
	}
	if i, j := strings.Index(out, "pods="), strings.Index(out, " msg="); i < 0 || j < 0 || i > j {
		t.Errorf("msg must come after all attributes: %q", out)
	}
}

// TestTextMessageStaysOnOneLine 消息里的换行转义成 \n：一条记录占一行不能破。
func TestTextMessageStaysOnOneLine(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelError)
	l.Error("failure summary\n  [FAIL] A\n  [FAIL] B")

	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("should occupy exactly one line: %q", out)
	}
	if !strings.Contains(out, `msg=failure summary\n  [FAIL] A\n  [FAIL] B`) {
		t.Errorf("newlines should be escaped: %q", out)
	}
}

// TestTextWithAttrsAndGroup 锁住 slog.Handler 的组合语义：
// 进组**之前**加的属性不带组前缀，进组之后加的才带——两种顺序都不能串位。
func TestTextWithAttrsAndGroup(t *testing.T) {
	var buf bytes.Buffer
	base := slog.New(newTextHandler(&buf, slog.LevelInfo))
	base.With("host", "10.0.0.1").WithGroup("gpu").With("count", 8).Info("ok")

	out := buf.String()
	for _, want := range []string{"host=10.0.0.1", "gpu.count=8", "msg=ok"} {
		if !strings.Contains(out, want) {
			t.Errorf("log is missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "gpu.host=") {
		t.Errorf("attributes added before entering a group must not carry the group prefix: %q", out)
	}
}

// TestTextEscapesControlCharsInMessage 消息体里的其它控制字符（不止换行）必须转义成可见形式：
// 原样输出的 \t、\x00、DEL、C1 控制码、U+2028/2029 会污染终端或被日志解析器当成行/段分隔。
// ANSI 序列沿用既有策略整段剥离（见 TestNewStripsANSIFromMessageAndAttrs），不转义成可见形式。
func TestTextEscapesControlCharsInMessage(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	l.Info("a\tb\x00c\x7fd\u0085e\u2028f\u2029g\x1b[31mred\x1b[0m\rh\nz")

	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("should occupy exactly one line: %q", out)
	}
	want := `msg=a\tb\x00c\x7fd\u0085e\u2028f\u2029gred\rh\nz` + "\n"
	if !strings.HasSuffix(out, want) {
		t.Errorf("control characters in msg not escaped:\n got %q\nwant suffix %q", out, want)
	}
}

// TestTextPlainMessageBytesUnchanged 普通可打印 ASCII 与中文的消息逐字节不变（转义只动控制字符）。
func TestTextPlainMessageBytesUnchanged(t *testing.T) {
	for _, msg := range []string{
		`kubeadm join: "Connecting to runtime service" endpoint="unix:///run/containerd/containerd.sock"`,
		"节点 cn-192-168-3-54 已入网，等待 kubelet 就绪 (30s) [OK] 100% ✓",
		"a=b, c/d; e:f ~!@#$%^&*()_+-={}[]|<>?,.",
	} {
		var buf bytes.Buffer
		New(&buf, "text", slog.LevelInfo).Info(msg)
		if want := msgSep + msg + "\n"; !strings.HasSuffix(buf.String(), want) {
			t.Errorf("plain message changed:\n got %q\nwant suffix %q", buf.String(), want)
		}
	}
}

// TestTextEmptyMessage 空消息渲染成结尾的 `msg=`，不写 `msg=""`。
func TestTextEmptyMessage(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	l.Info("")
	if !strings.HasSuffix(buf.String(), "msg=\n") {
		t.Errorf("an empty message should render as msg=: %q", buf.String())
	}
}
