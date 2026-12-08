package gate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// TestFailsOnHealthyNodeIsEmpty 锁住"通过时不返回任何东西"：agent 把空切片理解成"可以动手"，
// 一旦这里返回了 notes 之类的非硬失败内容，agent 会拒绝一个本该执行的动作。
func TestFailsOnHealthyNodeIsEmpty(t *testing.T) {
	if fails := Fails(healthyEnv(), "192.0.2.21", "v1.36.4"); len(fails) != 0 {
		t.Fatalf("a node with all prerequisites should have no hard failures, got: %v", fails)
	}
}

// TestFailsMatchesCheckOnBareNode 锁住"与 CLI 判定同源"：
// 裸机（只有操作系统与 IP）必须被拦下，且 Fails 的内容与逐行 fail 回调收到的完全一致——
// agent 的本地复核因此不可能与 hub 侧的判定分叉。
func TestFailsMatchesCheckOnBareNode(t *testing.T) {
	// 采集不到的事实是 -1 / 空 / false：SwapOn 用 -1 而不是 Go 零值 0，
	// 否则"swap 设备数为 0 = 已关闭"会假通过（采集层把缺失映射成 -1）。
	bare := nodefacts.Facts{DiskFreeMB: 40960, Env: nodefacts.EnvFacts{SwapOn: -1}}

	var viaCheck []string
	Check(bare, "", "v1.36.4", func(string, ...any) {}, func(format string, args ...any) {
		viaCheck = append(viaCheck, fmt.Sprintf(format, args...))
	})
	viaFails := Fails(bare, "", "v1.36.4")

	if len(viaFails) == 0 {
		t.Fatal("bare metal must be judged a hard failure")
	}
	if strings.Join(viaFails, "\n") != strings.Join(viaCheck, "\n") {
		t.Fatalf("hard failures from Fails and Check disagree:\nFails=%v\nCheck=%v", viaFails, viaCheck)
	}
	for i, line := range viaFails {
		if strings.TrimSpace(line) == "" {
			t.Fatalf("failure message #%d is empty: an empty message leaves the agent refusing without any explanation", i)
		}
	}
}
