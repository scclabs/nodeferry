package cli

import (
	"strings"
)

// displayWidth 估算字符串在终端里占多少列：CJK 与全角字符占 2 列，其余占 1 列。
//
// 自己算而不引依赖：只用来对齐输出表，宁可近似也不必为它增加一个第三方库。
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		switch {
		case r >= 0x1100 && (r <= 0x115f || // 韩文字母
			r == 0x2329 || r == 0x232a ||
			(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) || // CJK 部首 ~ 彝文
			(r >= 0xac00 && r <= 0xd7a3) || // 韩文音节
			(r >= 0xf900 && r <= 0xfaff) || // CJK 兼容表意
			(r >= 0xfe30 && r <= 0xfe6f) || // CJK 兼容形式
			(r >= 0xff00 && r <= 0xff60) || // 全角 ASCII
			(r >= 0xffe0 && r <= 0xffe6) ||
			(r >= 0x20000 && r <= 0x3fffd)):
			w += 2
		default:
			w++
		}
	}
	return w
}

// pad 把 s 右侧补空格到 width 列（按显示宽度算）。
func pad(s string, width int) string {
	if n := width - displayWidth(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}

// truncate 按显示宽度截断，超长时以 "…" 结尾（用于表格里自由文本的最后一列）。
func truncate(s string, width int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " ")
	if displayWidth(s) <= width {
		return s
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		w := displayWidth(string(r))
		if used+w > width-1 { // 给 "…" 留一列
			break
		}
		b.WriteRune(r)
		used += w
	}
	return b.String() + "…"
}

// writeTable 打印一张按列对齐的表：最后一列是自由文本，不参与对齐。
func writeTable(out interface{ Write([]byte) (int, error) }, headers []string, rows [][]string) {
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = displayWidth(h)
	}
	for _, row := range rows {
		for i := 0; i < len(row) && i < len(widths); i++ {
			if w := displayWidth(row[i]); w > widths[i] {
				widths[i] = w
			}
		}
	}
	writeRow := func(cells []string) {
		var line strings.Builder
		for i, c := range cells {
			if i == len(cells)-1 {
				line.WriteString(c) // 最后一列不补空格，避免行尾空白
				break
			}
			line.WriteString(pad(c, widths[i]+2))
		}
		_, _ = out.Write([]byte(strings.TrimRight(line.String(), " ") + "\n"))
	}
	writeRow(headers)
	for _, row := range rows {
		writeRow(row)
	}
}
