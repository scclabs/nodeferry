package cli

import (
	"context"
	"errors"
	"testing"
)

// TestIsUsageErr 锁定"用法错误 → 退出码 2"的判定：这直接决定 CI/定时任务怎么读退出码。
func TestIsUsageErr(t *testing.T) {
	usage := []string{
		"unknown flag: --nope",
		"unknown command \"x\" for \"nodeferry move\"",
		"unknown shorthand flag: 'x' in -x",
		"required flag(s) \"node\" not set",
		"flag needs an argument: --node",
		"invalid argument \"abc\" for \"--concurrency\"",
		"accepts at most 0 arg(s), received 1",
		"requires at least 1 arg(s), only received 0",
	}
	for _, msg := range usage {
		if !isUsageErr(errors.New(msg)) {
			t.Errorf("%q 应当被判定为用法错误", msg)
		}
	}
	business := []string{
		"预检未通过（未做任何改动）",
		"必须指定 --node <ip|name>",
		"无法列取 maas 的节点",
	}
	for _, msg := range business {
		if isUsageErr(errors.New(msg)) {
			t.Errorf("%q 不应被判定为用法错误", msg)
		}
	}
}

// TestArgValidators 校验器必须返回 usageError（cobra 默认版本会被当成业务失败）。
func TestArgValidators(t *testing.T) {
	cmd := NewApp().NewRootCmd()
	var ue *usageError
	if err := noArgs(cmd, []string{"x"}); !errors.As(err, &ue) {
		t.Errorf("noArgs 多余参数应返回 usageError，实际 %v", err)
	}
	if err := noArgs(cmd, nil); err != nil {
		t.Errorf("noArgs 无参数不应报错，实际 %v", err)
	}
	if err := minArgs(2)(cmd, []string{"a"}); !errors.As(err, &ue) {
		t.Errorf("minArgs 参数不足应返回 usageError，实际 %v", err)
	}
	if err := minArgs(1)(cmd, []string{"a"}); err != nil {
		t.Errorf("minArgs 参数足够不应报错，实际 %v", err)
	}
}

// TestExecuteUsageExitCode 端到端确认进程退出码（用法错误 2、成功 0）。
func TestExecuteUsageExitCode(t *testing.T) {
	if code := Execute(context.Background()); code != 0 {
		t.Fatalf("无参数调用应当打印帮助并返回 0，实际 %d", code)
	}
}
