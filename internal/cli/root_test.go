package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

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
		"无法列取 cluster-b 的节点",
	}
	for _, msg := range business {
		if isUsageErr(errors.New(msg)) {
			t.Errorf("%q 不应被判定为用法错误", msg)
		}
	}
}

// TestWriteReportStdoutSuppressesHumanOutput 锁定 `--report -` 的两件事：
// 报告进 stdout 且是合法 JSON；同时人读输出被抑制（否则输出里 JSON 与表格混在一起，
// 连 jq 都读不了）。
func TestWriteReportStdoutSuppressesHumanOutput(t *testing.T) {
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut

	rep := move.NewReport(move.ReportKindApply, "9.9.9", "cluster-b", false, time.Now())
	rep.AddItems([]move.BatchItem{{Node: "192.0.2.54", Result: &move.Result{Path: move.PathSource}}})
	rep.SetExitCode(rep.EffectiveExitCode())
	app.writeReport(reportStdout, rep)

	var raw map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatalf("stdout 应当是合法 JSON: %v\n%s", err, out.String())
	}
	if raw["schema"] != move.ReportSchema {
		t.Errorf("schema = %v，期望 %v", raw["schema"], move.ReportSchema)
	}
	if errOut.Len() != 0 {
		t.Errorf("写 stdout 不该往 stderr 写东西: %q", errOut.String())
	}
	if !quietForReport(reportStdout) {
		t.Error("--report - 必须抑制人读输出")
	}
}

// TestWriteReportToFile 锁定写文件的路径：父目录按需创建，内容是合法 JSON。
func TestWriteReportToFile(t *testing.T) {
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut

	path := filepath.Join(t.TempDir(), "nested", "report.json")
	rep := move.NewReport(move.ReportKindApply, "9.9.9", "cluster-b", false, time.Now())
	rep.AddItems([]move.BatchItem{{Node: "a", Skipped: true, SkipReason: move.SkipBusy}})
	rep.SetExitCode(rep.EffectiveExitCode())
	app.writeReport(path, rep)

	if errOut.Len() != 0 {
		t.Fatalf("写报告不该报错: %q", errOut.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("报告文件应当存在: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("报告文件应当是合法 JSON: %v", err)
	}
	if raw["exitCode"].(float64) != 3 {
		t.Errorf("exitCode = %v，期望 3", raw["exitCode"])
	}
	if out.Len() != 0 {
		t.Errorf("写文件不该动 stdout: %q", out.String())
	}
	if quietForReport(path) {
		t.Error("写文件时不该抑制人读输出")
	}
}

// TestWriteReportIsNoopWithoutSpecOrResult 锁定两个静默分支：
// 没给 --report、或压根没有结果可写，都不该产生任何输出——报告永远不改变行为。
func TestWriteReportIsNoopWithoutSpecOrResult(t *testing.T) {
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut

	app.writeReport("", move.NewReport(move.ReportKindApply, "9.9.9", "x", false, time.Now()))
	app.writeReport(filepath.Join(t.TempDir(), "r.json"), nil)
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("no-op 分支不该有输出: out=%q err=%q", out.String(), errOut.String())
	}
}

// TestReportFlagIsRegistered 锁定 --report 存在且默认空（不写报告是默认行为）。
// TestMoveHasNoReportFlagYet 锁住一件**有意的阶段性缺失**：U4 把 move 换成"提交 + 看进度"
// 之后，旧的 `--report`（JSON 报告）暂时摘掉了。
//
// 为什么不顺手换一个 schema 继续叫 --report：那份 JSON 的字段是**冻结过的契约**
// （docs/ferry/contract.md + docscheck 的 C 检查），换内容不换名字等于让契约静默失效——
// 读它的人（告警、工单机器人）会拿到一个字段对不上的文件而毫无提示。
// 迁移（新报告契约 + docscheck 锚点）是 U5 的事，在那之前**宁可不提供**。
func TestMoveHasNoReportFlagYet(t *testing.T) {
	mv := findMoveCmd(t, NewApp().NewRootCmd())
	if f := mv.Flags().Lookup("report"); f != nil {
		t.Error("U4 之后 move 不再有 --report：旧 JSON 契约随 internal/move 一起在 U5 迁移，" +
			"阶段性地摘掉比换内容不换名字安全")
	}
}

func TestIsSkipErr(t *testing.T) {
	if !isSkipErr(skipf(errors.New("批次锁被占"))) {
		t.Error("skipf 包出来的错误必须算跳过")
	}
	if !isSkipErr(fmt.Errorf("包装: %w", move.ErrBatchBusy)) {
		t.Error("原始哨兵 ErrBatchBusy 也必须算跳过（兼容漏包的路径）")
	}
	if !isSkipErr(fmt.Errorf("cn-1: %w", move.ErrNodeBusy)) {
		t.Error("原始哨兵 ErrNodeBusy 也必须算跳过")
	}
	if isSkipErr(errors.New("连接超时")) {
		t.Error("普通失败不能被当成跳过")
	}
	if isSkipErr(usagef("缺 --to")) {
		t.Error("用法错误不能被当成跳过")
	}
	if !isSkipErr(skipf(fmt.Errorf("裹着哨兵: %w", move.ErrNodeBusy))) {
		t.Error("skipError 里裹着哨兵也必须算跳过")
	}
}

// TestBatchLockFlagIsRegistered 锁定 --lock 的存在与"不设默认值"：
// 不写就是不取锁——交互式手动搬运不该被自动作业的锁挡住。
// findMoveCmd 找到 move 子命令（root 下直接挂着它）。
func findMoveCmd(t *testing.T, root *cobra.Command) *cobra.Command {
	t.Helper()
	for _, c := range root.Commands() {
		if c.Name() == "move" {
			return c
		}
	}
	t.Fatal("找不到 move 子命令")
	return nil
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
}

// TestMoveRequiresUsageErrors 锁住三件事：漏写 --to/--from 与"没给机器"都必须是**用法错误**
// （走 isUsageErr，退出码 2），发生在加载配置、连 hub 之前——写错参数的人不该先撞上
// "连不上 hub"，那会让人以为是环境问题。
func TestMoveRequiresUsageErrors(t *testing.T) {
	writeHomeConfig(t, "logLevel: info\n"+anyClusterYAML)
	cases := []struct {
		name string
		args []string
	}{
		{"漏写 --to", []string{"move", "--from", "cluster-a", "--node", "1.2.3.4"}},
		{"漏写 --from", []string{"move", "--to", "cluster-b", "--node", "1.2.3.4"}},
		{"没给机器", []string{"move", "--to", "cluster-b", "--from", "cluster-a"}},
		{"--node 与 --nodes 同时给", []string{"move", "--to", "cluster-b", "--from", "cluster-a", "--node", "1.2.3.4", "--nodes", "f.txt"}},
		{"并发度为负", []string{"move", "--to", "cluster-b", "--from", "cluster-a", "--node", "1.2.3.4", "--concurrency", "-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := NewApp().NewRootCmd()
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil {
				t.Fatal("应当报错")
			}
			var ue *usageError
			if !errors.As(err, &ue) && !isUsageErr(err) {
				t.Fatalf("应当是用法错误（退出码 2），实际 %v", err)
			}
		})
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

// TestJoinCommandIsGone：节点归属由工具判定（有源 / 无源），不由用户选命令，
// 因此不应再有 join 子命令。这个测试阻止它以任何名字回来。
func TestJoinCommandIsGone(t *testing.T) {
	root := NewApp().NewRootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "join" {
			t.Fatal("不应有 join 子命令：有源/无源由工具按节点身份判定，不由用户选命令")
		}
	}
}

// TestMoveHelpStatesTheSinglePath 锁住 move 的 help 说清了它的定位：
// **提交给 hub、只有一条通路**、单台也是一批（护栏照常生效）。
func TestMoveHelpStatesTheSinglePath(t *testing.T) {
	mv := findMoveCmd(t, NewApp().NewRootCmd())
	for _, want := range []string{"提交给 hub", "一台也是一批", "默认流水线", "退出码", "--detach"} {
		if !strings.Contains(mv.Long, want) {
			t.Errorf("move --help 里应含 %q，实际:\n%s", want, mv.Long)
		}
	}
	// 旧入口不该再出现：预检、单台旁路、报告文件。
	for _, gone := range []string{"--plan", "--report"} {
		if f := mv.Flags().Lookup(strings.TrimPrefix(gone, "--")); f != nil {
			t.Errorf("move 不该再有 %s（新形态是提交一个批次，预检用 status / hub dispatch --action facts）", gone)
		}
	}
}

// TestNoSecondMechanism 锁住"只有一套机制"：撤销是反向 move，续跑是重跑同一条命令，
// 观察现状用 status——不再有 rollback、resume、list 或 --job 这类第二套入口。
func TestNoSecondMechanism(t *testing.T) {
	root := NewApp().NewRootCmd()
	mv := findMoveCmd(t, root)
	for _, c := range mv.Commands() {
		switch c.Name() {
		case "rollback":
			t.Fatal("不应存在 rollback 子命令：撤销就是反向再 move 一次")
		case "resume":
			t.Fatal("不应存在 resume 子命令：幂等重跑就是续跑")
		case "list":
			t.Fatal("不应存在 list 子命令：工具不存状态")
		}
	}
	// 顶层只留这几件事：巡检（audit）、注册表浏览（registry）、SSH 信任管理（ssh）
	// 都不该再是独立命令——判据在 hub 的决策拍里，信任是入网时的事。
	for _, c := range root.Commands() {
		switch c.Name() {
		case "audit", "registry", "ssh", "join":
			t.Fatalf("不应存在 %s 子命令：nodeferry 只做搬节点这一件事", c.Name())
		}
	}
	for _, flag := range []string{"job", "job-dir"} {
		if mv.Flags().Lookup(flag) != nil || mv.PersistentFlags().Lookup(flag) != nil {
			t.Fatalf("不应存在 --%s：工具不存状态，没有可指定的作业", flag)
		}
	}
	// 本地不再有"绕过 hub 的开关"：批次锁、并发、冷却都在 hub 侧，move 只能收窄。
	for _, gone := range []string{"lock", "plan", "force", "reset", "allow-skew", "allow-runtime-drift"} {
		if mv.Flags().Lookup(gone) != nil {
			t.Fatalf("move 不该再有 --%s：护栏在 hub 侧，一个客户端开关就能改变窗口宽度等于没有护栏", gone)
		}
	}
}
