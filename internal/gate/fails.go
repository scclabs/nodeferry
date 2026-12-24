package gate

import (
	"fmt"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// Fails 只返回**硬失败**的文案（形态偏离的 notes 与逐行 ok 都被丢弃）。
//
// 为什么要有这个入口：agent 在执行 cutover 这类不可逆动作之前，要用同一份纯函数在本机
// 再复核一次（动作契约 §1），但它只需要一个结论——"能不能动手"，并把失败原文交给 hub。
// 判定与 CLI 逐行打印的那份完全同源（都走 Check），因此不存在"两套门禁慢慢漂移"的空间。
//
// 返回空切片表示本机复核通过；**不要**把它当"没有输出就是成功"的日志函数用：
// 正式报告仍应走 Check 的 ok/fail，逐项可见。
func Fails(f nodefacts.Facts, srcAPIHost, targetVersion string) []string {
	var fails []string
	Check(f, srcAPIHost, targetVersion, func(string, ...any) {}, func(format string, args ...any) {
		fails = append(fails, fmt.Sprintf(format, args...))
	})
	return fails
}

// PrePrepFails 只返回含 prep 动作批次在决策拍必须拦下的硬前提失败文案。
// 与 PrePrepCheck 同源，仅豁免 prep 能够自动修复的 5 类配置项；
// prep 完成后仍须以全量 Fails 复核，未收敛则不允许进入不可逆窗口。
func PrePrepFails(f nodefacts.Facts, srcAPIHost, targetVersion string) []string {
	var fails []string
	PrePrepCheck(f, srcAPIHost, targetVersion, func(string, ...any) {}, func(format string, args ...any) {
		fails = append(fails, fmt.Sprintf(format, args...))
	})
	return fails
}
