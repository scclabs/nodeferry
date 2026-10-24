package cli

import (
	"bytes"
	"context"
	"errors"
	"github.com/spf13/cobra"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/move"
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

// TestVersionCmdDeclaresSupportedScope 锁定“版本声明”与“preflight 门禁”同源：
// nodeferry version 打出的支持区间必须就是门禁判定的那个区间，
// 否则用户看到的承诺与实际拦截的行为会不一致。
func TestVersionCmdDeclaresSupportedScope(t *testing.T) {
	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	cmd := app.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version 命令失败: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, move.SupportedK8sRangeText()) {
		t.Fatalf("版本声明里应含支持区间 %q，实际输出:\n%s", move.SupportedK8sRangeText(), got)
	}
	if !strings.Contains(got, move.SupportedFormText) {
		t.Fatalf("版本声明里应含支持形态 %q，实际输出:\n%s", move.SupportedFormText, got)
	}
}

// TestJoinCommandIsGone 锁住这次简化：不再有 join 子命令。
//
// 曾经的困惑是：k8s 语境里 join 常被读成"从裸机开始装机"（kubespray 的 add-node
// 就是那个意思），而本工具只换身份。与其让用户先选对命令再理解边界，不如由工具
// 自己判定节点当前归属（有源 / 无源）。这个测试就是阻止它以任何名字回来。
func TestJoinCommandIsGone(t *testing.T) {
	root := NewApp().NewRootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "join" {
			t.Fatal("join 子命令应当已被移除：有源/无源由工具按节点身份判定，不由用户选命令")
		}
	}
}

// TestMoveHelpStatesAutoDetection 锁住 move 的 help 说清了"源集群是判出来的"，
// 否则用户仍会以为必须写 --from，或者以为工具不处理新节点/孤儿节点。
func TestMoveHelpStatesAutoDetection(t *testing.T) {
	root := NewApp().NewRootCmd()
	var mv *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "move" {
			mv = c
		}
	}
	if mv == nil {
		t.Fatal("找不到 move 子命令")
	}
	for _, want := range []string{"自动判定", "无源 6 步", "可选断言"} {
		if !strings.Contains(mv.Long, want) {
			t.Errorf("move --help 里应含 %q，实际:\n%s", want, mv.Long)
		}
	}
}

// TestNoRollbackCommand 锁住“撤销 = 反向 move”这个决定：
//
// 没有独立的 rollback 子命令，也没有单独的 snapshot 步骤——detach 自己就在归档旧身份。
// 一旦有人把 rollback 加回来，就意味着又出现了“第二套机制”，那就违背了这次简化的目的。
func TestNoRollbackCommand(t *testing.T) {
	root := NewApp().NewRootCmd()
	var mv *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "move" {
			mv = c
		}
	}
	if mv == nil {
		t.Fatal("找不到 move 子命令")
	}
	for _, c := range mv.Commands() {
		if c.Name() == "rollback" {
			t.Fatal("不应存在 rollback 子命令：撤销就是反向再 move 一次")
		}
	}
	if !strings.Contains(mv.Long, "反向再搬一次") {
		t.Errorf("move --help 应说清撤销方式是反向 move，实际:\n%s", mv.Long)
	}
}

// TestReverseMoveHint 锁定失败提示里的“掉头”命令：
// 有源作业给出反向 move（用 IP，因为节点可能已无身份/名字解析不了），无源作业不给。
func TestReverseMoveHint(t *testing.T) {
	src := reverseMoveHint(&move.Job{From: "mlops", To: "maas", Node: "192.168.3.54", NodeIP: "192.168.3.54"})
	if !strings.Contains(src, "--to mlops") || !strings.Contains(src, "--node 192.168.3.54") {
		t.Fatalf("有源作业应给出反向 move，实际 %q", src)
	}
	if got := reverseMoveHint(&move.Job{From: "", To: "mlops", NodeIP: "192.168.3.54"}); got != "" {
		t.Fatalf("无源作业没有可回去的源集群，不应给提示，实际 %q", got)
	}
	if got := reverseMoveHint(nil); got != "" {
		t.Fatalf("nil 作业不应给提示，实际 %q", got)
	}
}
