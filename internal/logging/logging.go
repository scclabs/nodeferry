// Package logging 收拢"文本进日志 / 进错误信息"这条边界上的唯一策略：把不可读的
// 终端控制码挡在输出之前。
//
// 为什么需要它：节点脚本、kubeadm、journalctl 的输出本来就带 ANSI 颜色码。它们在
// 真实 TTY 里是颜色，被逐行搬进日志后就成了 "\x1b[32m" 这样的乱码——一条 [ OK ]
// 前面糊四个转义序列，读起来比没有颜色更糟。所以约定是：
//
//   - 产生文本的地方（节点脚本）不再输出颜色；
//   - 消费远端文本的地方（日志、错误信息）统一过 StripANSI 兜底，
//     老节点上残留的旧脚本、第三方命令将来的着色都不会再污染日志。
//
// text 格式（`--log-format` 缺省即它）的约定：`time=… level=… 属性… msg=<原文到最后>`——
// **msg 放最后且不加引号**。slog 自带的 TextHandler 把 msg 放在第三位，凡是带空格的消息都要
// 加引号，消息里本来就有的 `"` 还会被转义成 `\"`；而本工具的消息大量抄自远端原文（kubeadm 的
// 输出里满是 `"Connecting to runtime service" endpoint="…"`），于是日志里出现成片的 `\"`。
// 详见 textHandler 的注释。
package logging

import (
	"context"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// esc 是 ANSI 转义序列的起始字节（ESC，0x1b）。
const esc = '\x1b'

// ansiPattern 覆盖常见的 ANSI 转义序列。按 ECMA-48 的结构写，而不是枚举几
// 个颜色码：中间字节（0x20–0x2F）与参数字节（0x30–0x3F）都可以出现，
// 只认 "\x1b[" + 数字 + 字母 会漏掉带私有参数、冒号参数的控制码。
//   - OSC：ESC ] … BEL 或 ST 结束（终端标题、超链接）；
//   - CSI：ESC [ 参数 中间字节 终止字节（颜色/加粗属于这一类，也是最常见的）；
//   - 其余转义：ESC 中间字节 终止字节（如 ESC ( B 字符集切换）；
//   - 兜底：落单的 ESC（序列被截断时，这个字节同样是不可读的乱码）。
//
// 用 \x1b 而不是字面 ESC 写，是为了让模式本身可读、可 grep。
var ansiPattern = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b\[[0-?]*[ -/]*[@-~]|\x1b[ -/]*[@-~]|\x1b`)

// StripANSI 删除 ANSI 转义序列，返回可读文本。
//
// 串里没有 ESC 时原样返回：这是绝大多数调用的情形（普通日志文本），
// 省掉一次正则扫描。
func StripANSI(s string) string {
	if !strings.ContainsRune(s, esc) {
		return s
	}
	return ansiPattern.ReplaceAllString(s, "")
}

// New 构造日志器：format=json 走 JSONHandler，其余走本项目自己的 text 处理器。
//
// 两种格式的差别不只是排版：
//   - text（给人看）：time/level/属性在前，msg 在最后且不加引号——远端原文里的 `"` 因此原样
//     保留，日志里不会再出现 `\"`；
//   - json（给日志系统）：msg 仍在原位，转义交给 JSON。那是机器格式，转义是它的本分。
//
// 两者共同的一条：消息与字符串属性先过 StripANSI。即便某个调用方忘了清理远端原文，
// 日志里也不会出现控制码；剥离只作用于字符串，时间、级别、数值等结构化字段不受影响。
func New(w io.Writer, format string, level slog.Level) *slog.Logger {
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
			Level:       level,
			ReplaceAttr: stripANSI,
		}))
	}
	return slog.New(newTextHandler(w, level))
}

// stripANSI 是 JSON 处理器的 ReplaceAttr：把字符串属性里的控制码去掉。
func stripANSI(_ []string, a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindString {
		a.Value = slog.StringValue(StripANSI(a.Value.String()))
	}
	return a
}

// timeFormat 与 slog 自带 TextHandler 一致（RFC3339 + 毫秒）。
// 刻意跟着它走：时间戳一改，按时间排序/对齐的既有习惯就全失效了，而这次要改的只是 msg 的位置。
const timeFormat = "2006-01-02T15:04:05.000Z07:00"

// msgSep 是属性与消息之间的分隔：`msg=` 之后的全部字节就是消息原文。
const msgSep = " msg="

// textHandler 是本项目自己的 text 格式处理器：属性在前、msg 在最后且**不加引号**。
//
// 为什么不用 slog.TextHandler：它把 msg 放在第三位，于是凡是带空格的消息都要加引号，
// 消息里本来就有的 `"` 还会被转义成 `\"`。而本工具的消息大量来自远端原文——kubeadm 的输出里
// 满是 `"Connecting to runtime service" endpoint="unix:///…"` 这种成对的引号——于是日志里
// 出现成片的 `\"`：既难看，又让"把命令行原样贴回去"变成要手工去转义。
// 把 msg 放到最后，它就不需要引号：`msg=` 之后的所有字节就是消息本身。
// 属性仍按 logfmt 规则加引号并转义（它们在前，必须能被解析出来）。
type textHandler struct {
	mu    *sync.Mutex // WithAttrs/WithGroup 返回的副本共用同一把锁
	w     io.Writer
	level slog.Level
	attrs []slog.Attr
	group string // 组前缀，形如 `a.b.`
}

func newTextHandler(w io.Writer, level slog.Level) *textHandler {
	return &textHandler{mu: new(sync.Mutex), w: w, level: level}
}

func (h *textHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *textHandler) WithAttrs(as []slog.Attr) slog.Handler {
	if len(as) == 0 {
		return h
	}
	next := *h
	// 组前缀在此刻固化进键名（与 slog 自带处理器一致）：否则"先进组、后加属性"与
	// "先加属性、后进组"会互相串位——先加的属性会被后进的组连累着加上前缀。
	next.attrs = append(append([]slog.Attr(nil), h.attrs...), withPrefix(h.group, as)...)
	return &next
}

func (h *textHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.group += name + "."
	return &next
}

// withPrefix 给一组属性加上当前组前缀（形如 `gpu.`）：前缀在这里固化进键名，
// 之后 Handle 就不必再区分"属性是进组之前加的还是之后加的"。前缀为空时原样返回。
func withPrefix(prefix string, as []slog.Attr) []slog.Attr {
	if prefix == "" {
		return as
	}
	out := make([]slog.Attr, len(as))
	for i, a := range as {
		a.Key = prefix + a.Key
		out[i] = a
	}
	return out
}

// Handle 组装一整条记录：`time=… level=… 属性… msg=原文` + 换行。
//
// 一次 Write 写完整条：并发下逐段写会让两条记录互相咬进对方的行里。
func (h *textHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString("time=")
	b.WriteString(r.Time.Format(timeFormat))
	b.WriteString(" level=")
	b.WriteString(r.Level.String())
	for _, a := range h.attrs {
		h.appendAttrAt(&b, "", a) // 前缀已在 WithAttrs 里固化进键名
	}
	r.Attrs(func(a slog.Attr) bool {
		h.appendAttrAt(&b, h.group, a)
		return true
	})
	b.WriteString(msgSep)
	b.WriteString(escapeMsg(r.Message))
	b.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

// appendAttrAt 写一个属性（含组）：` 前缀键=值`；空属性跳过。
func (h *textHandler) appendAttrAt(b *strings.Builder, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		for _, ga := range a.Value.Group() {
			h.appendAttrAt(b, prefix+a.Key+".", ga)
		}
		return
	}
	b.WriteByte(' ')
	b.WriteString(prefix + a.Key)
	b.WriteByte('=')
	b.WriteString(quoteAttrValue(a.Value))
}

// quoteAttrValue 按 logfmt 规则渲染属性值：需要时才加引号并转义（msg 不走这里）。
func quoteAttrValue(v slog.Value) string {
	s := StripANSI(v.String())
	if !needsQuoting(s) {
		return s
	}
	return strconv.Quote(s)
}

// needsQuoting 判断属性值是否必须加引号：空串、含空格/等号/引号/反斜杠、或含不可打印
// 字符时必须——不加就会被解析成别的字段。
func needsQuoting(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		if r == ' ' || r == '=' || r == '"' || r == '\\' || !unicode.IsPrint(r) {
			return true
		}
	}
	return false
}

// escapeMsg 剥掉消息里的 ANSI 序列，其余控制字符（含 DEL、C1、U+2028/U+2029）用 strconv 的
// 可见转义（与属性值同一套规则：`\t`、`\n`、`\x00`、`\u2028`…）。一条记录占一行是日志的基本前提；
// 不转义的控制字符会在终端里生效，或被日志解析器当成分隔符（日志注入）。
//
// 引号刻意**不**转义：那正是这个 text 格式存在的理由（见 textHandler 的注释）。
func escapeMsg(s string) string {
	s = StripANSI(s)
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '\u2028' || r == '\u2029' {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1]) // 去掉 strconv 给的单引号
		} else {
			b.WriteString(s[i : i+size]) // 原字节照抄（含非法 UTF-8）
		}
		i += size
	}
	return b.String()
}
