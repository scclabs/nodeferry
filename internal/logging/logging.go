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
package logging

import (
	"io"
	"log/slog"
	"regexp"
	"strings"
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

// New 构造日志器：format=json 走 JSONHandler，其余走 TextHandler。
//
// 与直接调 slog 的差别只有一条：消息与字符串属性先过 StripANSI。
// 这样即便某个调用方忘了清理远端原文，日志里也不会再出现控制码；
// 剥离只作用于字符串，时间、级别、数值等结构化字段不受影响。
func New(w io.Writer, format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Value.Kind() == slog.KindString {
				a.Value = slog.StringValue(StripANSI(a.Value.String()))
			}
			return a
		},
	}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
