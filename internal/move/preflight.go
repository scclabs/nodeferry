package move

import (
	"fmt"
	"strings"
)

// preflightFailed 统一预检失败的错误文案。
//
// 除了逐条列出问题，还要顺带回答一个一定会被问到的问题："是不是工具自己会装？"
// 不装。环境类前提（kubelet / containerd / runc / CNI 插件 / 内核参数 / 本地代理）
// nodeferry 一并不提供，它假设这台机器已经是计算节点形态（见 docs/runbook.md
// “新节点上线前的准备”与 docs/requirements.md §A–§D）。
func preflightFailed(problems []string) error {
	return fmt.Errorf("预检未通过（未做任何改动）:\n  - %s\n"+
		"（kubelet/containerd/runc/CNI 等组件不会由本工具安装："+
		"新节点上线前的准备清单见 docs/runbook.md 的“新节点上线前的准备”）",
		strings.Join(problems, "\n  - "))
}
