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
		{"纯文本原样返回", "预检通过 节点是 maas 的活成员", "预检通过 节点是 maas 的活成员"},
		{"空串", "", ""},
		{"绿色标记", "\x1b[32m[ OK ]\x1b[0m kubelet active", "[ OK ] kubelet active"},
		{"加粗标题", "\x1b[1m== join 前置检查 ==\x1b[0m", "== join 前置检查 =="},
		{"多个 SGR 连写", "\x1b[32mPASS=10\x1b[0m  \x1b[33mWARN=1\x1b[0m", "PASS=10  WARN=1"},
		{"带参数的 CSI", "\x1b[38;5;208m橙色\x1b[0m", "橙色"},
		{"带私有参数的 CSI", "\x1b[>1;2c正文", "正文"},
		{"光标移动 CSI", "a\x1b[2Kb", "ab"},
		{"OSC 以 BEL 结束", "\x1b]0;title\x07正文", "正文"},
		{"OSC 以 ST 结束", "\x1b]8;;http://example.com\x1b\\链接", "链接"},
		{"字符集切换转义", "\x1b(B正文", "正文"},
		{"落单的 ESC", "截断的\x1b序列", "截断的序列"},
		{"只有控制码", "\x1b[0m", ""},
		{"空行上的控制码", "  \x1b[1m\x1b[0m  ", "    "},
		{"控制码夹在中文之间", "已清理\x1b[36m[INFO]\x1b[0m残留", "已清理[INFO]残留"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := StripANSI(c.in); got != c.want {
				t.Errorf("StripANSI(%q) = %q，期望 %q", c.in, got, c.want)
			}
		})
	}
}

// TestStripANSIIsIdempotent 保证重复清理不会破坏文本（日志链路上可能被清理两次）。
func TestStripANSIIsIdempotent(t *testing.T) {
	in := "\x1b[33m[WARN]\x1b[0m 节点上有非 DaemonSet 负载"
	once := StripANSI(in)
	if twice := StripANSI(once); twice != once {
		t.Errorf("二次清理改变了文本：%q → %q", once, twice)
	}
}

// TestNewStripsANSIFromMessageAndAttrs 锁住兜底行为：
// 只要日志走 logging.New，msg 与字符串属性里的控制码都不会漏出去，
// 而数值等结构化字段必须原样保留（不能被当成字符串改坏）。
func TestNewStripsANSIFromMessageAndAttrs(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	l.Info("\x1b[1m== 执行 kubeadm join ==\x1b[0m",
		"stdout", "\x1b[36m[INFO]\x1b[0m 已删除 /etc/kubernetes/kubelet.conf",
		"count", 19)

	out := buf.String()
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("日志里仍有 ANSI 控制码: %q", out)
	}
	// text 格式里 msg 在最后且不加引号（见 textHandler 的注释）；属性仍按 logfmt 规则加引号。
	// 消息本身以 `==` 开头，所以渲染出来是 `msg===`：`msg=` 前缀之后就是原文，不做任何加工。
	for _, want := range []string{"msg=== 执行 kubeadm join ==", "stdout=\"[INFO] 已删除 /etc/kubernetes/kubelet.conf\"", "count=19"} {
		if !strings.Contains(out, want) {
			t.Errorf("日志缺少 %q：%q", want, out)
		}
	}
}

// TestNewJSONStripsANSI json 格式同样过一遍清理（结构化消费方也不该收到控制码）。
func TestNewJSONStripsANSI(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "json", slog.LevelInfo)
	l.Info("\x1b[32m[ OK ]\x1b[0m kubelet active", "step", "\x1b[1mpreflight\x1b[0m")

	if strings.ContainsRune(buf.String(), 0x1b) {
		t.Fatalf("JSON 日志里仍有 ANSI 控制码: %q", buf.String())
	}
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("输出不是合法 JSON: %v（%q）", err, buf.String())
	}
	if rec["msg"] != "[ OK ] kubelet active" {
		t.Errorf("msg 未被清理: %v", rec["msg"])
	}
	if rec["step"] != "preflight" {
		t.Errorf("字符串属性未被清理: %v", rec["step"])
	}
}

// TestNewRespectsLevel 级别过滤不能被 ReplaceAttr 顺手改坏。
func TestNewRespectsLevel(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelWarn)
	l.Info("这条不该出现")
	if buf.Len() != 0 {
		t.Errorf("低于级别的日志被写出了：%q", buf.String())
	}
	l.Warn("这条该出现")
	if !strings.Contains(buf.String(), "这条该出现") {
		t.Errorf("符合级别的日志没写出：%q", buf.String())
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
		t.Fatalf("消息里的引号被转义了：%q", out)
	}
	if !strings.HasSuffix(out, "msg="+line+"\n") {
		t.Errorf("msg 应原样收尾（不加引号、不转义）：%q", out)
	}
}

// TestTextMsgIsLastSoAttrsStayParseable 锁住字段顺序：属性在前（可解析），msg 在最后（免引号）。
func TestTextMsgIsLastSoAttrsStayParseable(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	l.Warn("节点上有非 DaemonSet 负载，--force 放行", "pods", "ns/a, ns/b", "count", 2)

	out := buf.String()
	// 属性值带空格 → 必须加引号，否则 `pods=` 的值会被截成第一个词。
	if !strings.Contains(out, `pods="ns/a, ns/b"`) {
		t.Errorf("属性值带空格时应加引号：%q", out)
	}
	if !strings.Contains(out, "count=2") {
		t.Errorf("数值属性应原样写出：%q", out)
	}
	if i, j := strings.Index(out, "pods="), strings.Index(out, " msg="); i < 0 || j < 0 || i > j {
		t.Errorf("msg 必须在所有属性之后：%q", out)
	}
}

// TestTextMessageStaysOnOneLine 消息里的换行转义成 \n：一条记录占一行不能破。
func TestTextMessageStaysOnOneLine(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelError)
	l.Error("失败摘要\n  [FAIL] A\n  [FAIL] B")

	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("应恰好占一行：%q", out)
	}
	if !strings.Contains(out, `msg=失败摘要\n  [FAIL] A\n  [FAIL] B`) {
		t.Errorf("换行应转义：%q", out)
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
			t.Errorf("日志缺少 %q：%q", want, out)
		}
	}
	if strings.Contains(out, "gpu.host=") {
		t.Errorf("进组之前加的属性不该带组前缀：%q", out)
	}
}

// TestTextEmptyMessage 空消息渲染成结尾的 `msg=`，不写 `msg=""`。
func TestTextEmptyMessage(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "text", slog.LevelInfo)
	l.Info("")
	if !strings.HasSuffix(buf.String(), "msg=\n") {
		t.Errorf("空消息应渲染成 msg=：%q", buf.String())
	}
}
