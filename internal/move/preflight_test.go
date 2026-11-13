package move

import (
	"strings"
	"testing"
)

// TestPreflightFailedTellsComponentsAreNotInstalled 锁住这条提示。
// 用户最常问的就是“裸机能不能直接用”，所以“本工具不装组件 + 去哪儿看准备清单”
// 必须出现在失败信息里，而不是只出现在文档里。
func TestPreflightFailedTellsComponentsAreNotInstalled(t *testing.T) {
	msg := preflightFailed([]string{"缺少 CNI 插件 cilium-cni", "containerd 未运行"}).Error()
	for _, want := range []string{
		"预检未通过（未做任何改动）",
		"缺少 CNI 插件 cilium-cni",
		"containerd 未运行",
		"不会由本工具安装",
		"docs/runbook.md",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("预检失败信息里应含 %q，实际:\n%s", want, msg)
		}
	}
}
