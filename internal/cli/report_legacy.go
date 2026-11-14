package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/scclabs/nodeferry/internal/move"
)

// 本文件是**旧（SSH 执行端）报告出口**的临时居所。
//
// 它只被 `--report` 与 `root_test.go` 用着，本身与 SSH 无关（就是"把 *move.Report 写到
// 文件或 stdout"）。U4 把 move 命令换成"提交 + 看进度"之后，`move.Report` 这个类型还在
// internal/move 里（U5 才删），因此这段输出管道先原样搬到这里，等 U5 删 SSH 全链时
// 与新报告契约（docscheck 的 C 检查锚点）一起迁移。
//
// 为什么要单独一个文件而不是留在 move.go：move.go 现在是**薄客户端**，
// 里面出现 internal/move 的痕迹会让"move 不再直连节点"这句话读起来是假的。

const reportStdout = "-"

// writeReport 输出机器可读报告。
//
// 两条硬约束：
//   - **不改变退出码**。写失败只提示、不把一次成功的搬运翻成失败（假红灯），
//     否则告警会引导操作者去撤销一次本来就成功的搬迁。
//   - **只写这一个出口**。`-` 走 stdout，其余当路径（目录不存在时按 0700 建好）。
//
// 其余情况（--report 没给、没有结果可写）都是静默 no-op。
func (a *App) writeReport(spec string, rep *move.Report) {
	if spec == "" || rep == nil {
		return
	}
	if spec == reportStdout {
		if err := rep.WriteJSONTo(a.Out); err != nil {
			fmt.Fprintf(a.ErrOut, "写报告到 stdout 失败: %v\n", err)
		}
		return
	}
	if dir := filepath.Dir(spec); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintf(a.ErrOut, "创建报告目录 %s 失败: %v\n", dir, err)
			return
		}
	}
	f, err := os.Create(spec)
	if err != nil {
		fmt.Fprintf(a.ErrOut, "写报告 %s 失败: %v\n", spec, err)
		return
	}
	defer f.Close()
	if err := rep.WriteJSONTo(f); err != nil {
		fmt.Fprintf(a.ErrOut, "写报告 %s 失败: %v\n", spec, err)
	}
}

// quietForReport 报告写 stdout 时抑制人读输出（表格、汇总、提示）。
func quietForReport(spec string) bool { return spec == reportStdout }
