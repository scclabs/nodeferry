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
func TestReportFlagIsRegistered(t *testing.T) {
	mv := findMoveCmd(t, NewApp().NewRootCmd())
	f := mv.InheritedFlags().Lookup("report")
	if f == nil {
		f = mv.Flags().Lookup("report")
	}
	if f == nil {
		t.Fatal("move 应当有 --report 旗标")
	}
	if f.DefValue != "" {
		t.Fatalf("--report 默认值必须为空，实际 %q", f.DefValue)
	}
}

// TestIsSkipErr 锁定"跳过 → 退出码 3"的判定：它决定脚本/告警能不能把"没执行"
// 从失败里摘出来。判据是哨兵错误，不是错误文本。
//
// 这两条路径都要覆盖：命令层自己包出来的 skipError，以及万一某条路径忘了包、
// 直接把业务包的哨兵错误透出来的情况——后者绝不能退化成退出码 1。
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
func TestBatchLockFlagIsRegistered(t *testing.T) {
	mv := findMoveCmd(t, NewApp().NewRootCmd())
	f := mv.InheritedFlags().Lookup("lock")
	if f == nil {
		f = mv.Flags().Lookup("lock")
	}
	if f == nil {
		t.Fatal("move 应当有 --lock 批次锁旗标")
	}
	if f.DefValue != "" {
		t.Fatalf("--lock 默认值必须为空（表示不取锁），实际 %q", f.DefValue)
	}
}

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

// TestMoveRequiresTo 锁住两件事：漏写 --to 必须是**用法错误**（走 isUsageErr，退出码 2），
// 而不是加载配置、连上集群之后才回报的业务失败；同时 status 不该被 --to 连累（它只回答现状）。
func TestMoveRequiresTo(t *testing.T) {
	// 配置写在唯一位置（$HOME/.config/nodeferry/config.yaml）：这条命令要在"配置完全正常"的
	// 前提下报用法错误，而不是因为找不到配置才失败。
	writeHomeConfig(t, "logLevel: info\n"+anyClusterYAML)

	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--node", "1.2.3.4"})
	err := root.Execute()
	if err == nil {
		t.Fatal("漏写 --to 应当报错")
	}
	var ue *usageError
	if !errors.As(err, &ue) && !isUsageErr(err) {
		t.Fatalf("漏写 --to 应当是用法错误（退出码 2），实际 %v", err)
	}

	status, _, err := NewApp().NewRootCmd().Find([]string{"move", "status"})
	if err != nil {
		t.Fatal(err)
	}
	if status.Flags().Lookup("to") != nil || status.InheritedFlags().Lookup("to") != nil {
		t.Error("status 不应要求 --to")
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
	for _, want := range []string{"自动判定", "有源 5 步", "无源 5 步", "可选断言", "无状态、幂等", "只做验收"} {
		if !strings.Contains(mv.Long, want) {
			t.Errorf("move --help 里应含 %q，实际:\n%s", want, mv.Long)
		}
	}
}

// TestNoSecondMechanism 锁住"只有一套机制"：撤销是反向 move，续跑是重跑同一条命令，
// 观察现状用 status——不再有 rollback、resume、list 或 --job 这类第二套入口。
func TestNoSecondMechanism(t *testing.T) {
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
		switch c.Name() {
		case "rollback":
			t.Fatal("不应存在 rollback 子命令：撤销就是反向再 move 一次")
		case "resume":
			t.Fatal("不应存在 resume 子命令：幂等重跑就是续跑")
		case "list":
			t.Fatal("不应存在 list 子命令：工具不存状态")
		}
	}
	// 顶层只留 move 与 version：巡检（audit）、注册表浏览（registry）、SSH 信任管理（ssh）
	// 都不该再是独立命令——判据在 move 的门禁里，信任是执行机的事。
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
	if mv.Flags().Lookup("reset") == nil {
		t.Error("--reset 必须保留：它是唯一的显式强制开关")
	}
	if !strings.Contains(mv.Long, "反向再搬一次") {
		t.Errorf("move --help 应说清撤销方式是反向 move，实际:\n%s", mv.Long)
	}
	if !strings.Contains(mv.Long, "无状态、幂等") {
		t.Errorf("move --help 应说清它无状态、幂等，实际:\n%s", mv.Long)
	}
}

// TestMoveStatusExists 锁住唯一保留的观察入口：只读的 status。
func TestMoveStatusExists(t *testing.T) {
	root := NewApp().NewRootCmd()
	var status *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() != "move" {
			continue
		}
		for _, sub := range c.Commands() {
			if sub.Name() == "status" {
				status = sub
			}
		}
	}
	if status == nil {
		t.Fatal("move status 必须存在：没有台账之后，它是唯一的现状入口")
	}
	// --node/--from 是 move 的持久标志（status 继承），两种写法都应当能用。
	if status.Flags().Lookup("node") == nil && status.InheritedFlags().Lookup("node") == nil {
		t.Error("move status 应当接受 --node")
	}
	for _, want := range []string{"现算现报", "退出码"} {
		if !strings.Contains(status.Long, want) {
			t.Errorf("move status --help 里应含 %q，实际:\n%s", want, status.Long)
		}
	}
}

// TestFailureHints 锁定失败提示里的三条出路：重跑（幂等）、掉头（反向 move）、看现状。
// 有源时三条都给；无源（没有可回去的源集群）不给掉头。都用 IP——节点处于 limbo 时
// 按名字可能解析不了。
func TestFailureHints(t *testing.T) {
	src := failureHints(&move.Result{From: "cluster-a", To: "cluster-b", NodeName: "cn-1", NodeIP: "192.0.2.54"})
	joined := strings.Join(src, "\n")
	if !strings.Contains(joined, "重跑: nodeferry move --node 192.0.2.54 --to cluster-b") {
		t.Fatalf("应给出重跑命令，实际 %q", joined)
	}
	if !strings.Contains(joined, "掉头: nodeferry move --node 192.0.2.54 --to cluster-a") {
		t.Fatalf("有源时应给出反向 move，实际 %q", joined)
	}
	if !strings.Contains(joined, "status --node 192.0.2.54") {
		t.Fatalf("应指出看现状的命令，实际 %q", joined)
	}

	noSrc := strings.Join(failureHints(&move.Result{To: "cluster-a", NodeName: "cn-1", NodeIP: "10.0.0.9"}), "\n")
	if strings.Contains(noSrc, "掉头") {
		t.Fatalf("无源时没有可回去的源集群，不应给掉头提示，实际 %q", noSrc)
	}

	// 没有 IP 时退回名字，不能给出空节点标识。
	nameOnly := strings.Join(failureHints(&move.Result{To: "cluster-a", NodeName: "cn-1"}), "\n")
	if !strings.Contains(nameOnly, "--node cn-1") {
		t.Fatalf("没有 IP 时应退回节点名，实际 %q", nameOnly)
	}
}

// TestFailureHintsWhenOnlyVerifyFailed 锁定“搬迁已完成、只是验收没过”时的提示主语。
//
// 为什么值得单测：真机上出现过一次成功的搬迁被判失败，而失败提示里并列给出“掉头（撤销）”。
// 照那个提示做就是再开一次不可逆窗口，去回应一个出在自检自身的问题——所以这时必须说清
// “搬迁动作已完成、失败的只是只读的验收”，并给“掉头”加上前提。
func TestFailureHintsWhenOnlyVerifyFailed(t *testing.T) {
	res := &move.Result{
		Path: move.PathSource, From: "cluster-a", To: "cluster-b",
		NodeName: "cn-1", NodeIP: "192.0.2.54", FailedAt: "verify",
	}
	joined := strings.Join(failureHints(res), "\n")
	if !strings.Contains(joined, "搬迁动作已执行完毕") {
		t.Errorf("验收失败时应说明搬迁动作已完成，实际 %q", joined)
	}
	if !strings.Contains(joined, "（仅在确认这次搬迁本身有问题时才需要）") {
		t.Errorf("搬迁已完成时“掉头”必须带上前提，实际 %q", joined)
	}

	// 反过来：cutover 中途失败时不能说“搬迁已完成”，掉头也不需要加前提。
	mid := &move.Result{
		Path: move.PathSource, From: "cluster-a", To: "cluster-b",
		NodeName: "cn-1", NodeIP: "192.0.2.54", FailedAt: "cutover",
	}
	joined = strings.Join(failureHints(mid), "\n")
	if strings.Contains(joined, "搬迁动作已执行完毕") {
		t.Errorf("cutover 中途失败不能说搬迁已完成，实际 %q", joined)
	}
	if strings.Contains(joined, "（仅在确认这次搬迁本身有问题时才需要）") {
		t.Errorf("cutover 失败时“掉头”不需要加前提，实际 %q", joined)
	}
}
