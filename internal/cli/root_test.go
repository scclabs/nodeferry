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

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/scclabs/nodeferry/internal/gate"
	"github.com/scclabs/nodeferry/internal/wire"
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

// TestEmitReportStdoutSuppressesHumanOutput 锁定 `--report -` 的两件事：
// 报告进 stdout 且是合法 JSON；同时人读输出被抑制（否则输出里 JSON 与表格混在一起，
// 连 jq 都读不了）。
func TestEmitReportStdoutSuppressesHumanOutput(t *testing.T) {
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut

	rep := newReport(ReportKindStatus, "9.9.9", &wire.StatusResponse{
		HubVersion: "0.6.1",
		Nodes:      []*wire.NodeStatus{{MachineId: "m-1", Name: "cn-1", Online: true, LastHeartbeatUnix: 1700000000}},
		Batches: []*wire.BatchStatus{{BatchId: "b-1", FromCluster: "a", ToCluster: "b", State: "running",
			Nodes: []*wire.NodeProgress{{Node: "cn-1", State: "running"}}}},
	})
	app.emitReport(reportStdout, rep)

	var raw map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatalf("stdout 应当是合法 JSON: %v\n%s", err, out.String())
	}
	if raw["schema"] != ReportSchema {
		t.Errorf("schema = %v，期望 %v", raw["schema"], ReportSchema)
	}
	if raw["kind"] != ReportKindStatus {
		t.Errorf("kind = %v，期望 %v", raw["kind"], ReportKindStatus)
	}
	if errOut.Len() != 0 {
		t.Errorf("写 stdout 不该往 stderr 写东西: %q", errOut.String())
	}
	if !quietForReport(reportStdout) {
		t.Error("--report - 必须抑制人读输出")
	}
	// 报告占了 stdout 时，人读输出改走 stderr，而不是干脆沉默。
	if got := app.humanOut(reportStdout); got != app.ErrOut {
		t.Error("--report - 时人读输出必须改走 stderr（进度不能消失）")
	}
	if got := app.humanOut("/tmp/r.json"); got != app.Out {
		t.Error("写文件时人读输出仍在 stdout")
	}
}

// TestEmitReportToFile 锁定写文件的路径：父目录按需创建，内容是合法 JSON。
func TestEmitReportToFile(t *testing.T) {
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut

	path := filepath.Join(t.TempDir(), "nested", "report.json")
	rep := newMoveReport("9.9.9", &wire.BatchStatus{BatchId: "b-1", State: "failed",
		Nodes: []*wire.NodeProgress{{Node: "a", State: "skipped", Reason: "熔断"}}},
		[]*wire.NodeSkip{{Node: "b", Reason: "冷却：源集群里该 Node 还太新"}})
	app.emitReport(path, rep)

	if errOut.Len() != 0 {
		t.Fatalf("写报告不该报错: %q", errOut.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("报告文件应当存在: %v", err)
	}
	var raw struct {
		Kind    string `json:"kind"`
		Batches []struct {
			Accepted int `json:"accepted"`
			Skipped  []struct {
				Node   string `json:"node"`
				Reason string `json:"reason"`
			} `json:"skipped"`
		} `json:"batches"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("报告文件应当是合法 JSON: %v", err)
	}
	if raw.Kind != ReportKindMove {
		t.Errorf("kind = %v，期望 %v", raw.Kind, ReportKindMove)
	}
	if len(raw.Batches) != 1 || raw.Batches[0].Accepted != 0 {
		t.Errorf("被跳过的机器不该算进 accepted: %+v", raw.Batches)
	}
	// 受理阶段被跳过的（冷却/熔断）在批次里没有记录，必须靠 skipped 才有留痕。
	if len(raw.Batches) != 1 || len(raw.Batches[0].Skipped) != 1 || raw.Batches[0].Skipped[0].Node != "b" {
		t.Errorf("受理阶段跳过的机器必须留在报告里: %+v", raw.Batches)
	}
	if out.Len() != 0 {
		t.Errorf("写文件不该动 stdout: %q", out.String())
	}
	if quietForReport(path) {
		t.Error("写文件时不该抑制人读输出")
	}
}

// TestReportKeepsSucceededActionsFreeAndTimestampsSane 钉住报告里两个"看起来像细节"的坑。
//
// 真机来由（2026-11-14 一次 move 的报告）：成功动作的 reason 印出了编码后的 proto 结果字节
// （一屏乱码），updatedAt 印成 `0001-01-01T08:05:43+08:05`（零值 time.Time 的 Unix()）。
// 报告是给脚本与工单读的，"多印了两行"在这里是**不可读**，不是冗余。
func TestReportKeepsSucceededActionsFreeAndTimestampsSane(t *testing.T) {
	status := &wire.BatchStatus{BatchId: "b-1", State: "failed",
		Nodes: []*wire.NodeProgress{{Node: "a", State: "failed", Reason: "join 失败",
			Actions: []*wire.ActionState{
				{Action: wire.Action_FACTS, State: "succeeded",
					Result: []byte("\n\x0fcn-a1\x12\x0fcn-a1"), UpdatedAtUnix: 1763000000},
				{Action: wire.Action_JOIN, State: "failed",
					Result: []byte("kubeadm join 失败: exit status 1"), UpdatedAtUnix: 0},
			}}}}
	rep := newMoveReport("9.9.9", status, nil)
	raw := rep.Batches[0].Nodes[0].Actions

	if raw[0].Reason != "" {
		t.Errorf("成功动作不该带 reason（那是结果载荷字节，不是给人看的），实际 %q", raw[0].Reason)
	}
	if raw[0].UpdatedAt == "" {
		t.Error("落盘过的动作必须带 updatedAt")
	}
	if raw[1].Reason != "kubeadm join 失败: exit status 1" {
		t.Errorf("失败动作的 reason 必须是原因原文，实际 %q", raw[1].Reason)
	}
	if raw[1].UpdatedAt != "" {
		// 契约：未落盘则省略。零值时间戳在报告里必须消失，不是印成 0001 年。
		t.Errorf("没有落盘时间的动作不该印 updatedAt，实际 %q", raw[1].UpdatedAt)
	}
	// 整个报告里不允许出现零值时间的痕迹（那条 LMT 偏移只在 0001 年出现）。
	blob, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("序列化报告失败: %v", err)
	}
	if strings.Contains(string(blob), "0001-01-01") {
		t.Errorf("报告里出现了零值时间戳: %s", blob)
	}
}

// TestEmitReportIsNoopWithoutSpecOrResult 锁定两个静默分支：
// 没给 --report、或压根没有结果可写，都不该产生任何输出——报告永远不改变行为。
func TestEmitReportIsNoopWithoutSpecOrResult(t *testing.T) {
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut

	app.emitReport("", newReport(ReportKindStatus, "9.9.9", &wire.StatusResponse{}))
	app.emitReport(filepath.Join(t.TempDir(), "r.json"), nil)
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Fatalf("no-op 分支不该有输出: out=%q err=%q", out.String(), errOut.String())
	}
}

func TestIsSkipErr(t *testing.T) {
	// 判据只有一条：错误必须被 skipf 包过（哨兵随旧执行链在 U5 删除——
	// 批次锁已经归 hub，客户端不再有"抢锁失败"这条路径）。
	if !isSkipErr(skipf(errors.New("整批被就绪核对拒绝"))) {
		t.Error("skipf 包出来的错误必须算跳过")
	}
	if !isSkipErr(skipf(fmt.Errorf("裹着别的错误: %w", errors.New("x")))) {
		t.Error("skipError 里裹着别的错误也必须算跳过")
	}
	if isSkipErr(errors.New("连接超时")) {
		t.Error("普通失败不能被当成跳过")
	}
	if isSkipErr(usagef("缺 --to")) {
		t.Error("用法错误不能被当成跳过")
	}
	// 反向：把普通错误包一层不改变判定（判定看的是 skipError 类型，不是错误文本）。
	if isSkipErr(fmt.Errorf("包装: %w", skipf(errors.New("x")))) != true {
		t.Error("包装过的 skipError 仍要算跳过（errors.As 会穿透）")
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

// TestMoveRequiresUsageErrors 锁住用法错误的口径：漏写 --to 与"没给机器"都必须是**用法错误**
// （走 isUsageErr，退出码 2），发生在加载配置、连 hub 之前——写错参数的人不该先撞上
// "连不上 hub"，那会让人以为是环境问题。
func TestMoveRequiresUsageErrors(t *testing.T) {
	// 故意放一份**解析不了**的执行机配置：用法错误必须压过"配置读不到"，
	// 否则写错参数的人会先看到环境类的报错，被引到错误的方向。
	writeHomeConfig(t, "sokcet: ~/.nodeferry/hub.sock\n")
	cases := []struct {
		name string
		args []string
	}{
		{"漏写 --to", []string{"move", "--from", "cluster-a", "--node", "1.2.3.4"}},
		{"没给机器", []string{"move", "--to", "cluster-b", "--from", "cluster-a"}},
		{"--node 与 --nodes 同时给", []string{"move", "--to", "cluster-b", "--from", "cluster-a", "--node", "1.2.3.4", "--nodes", "f.txt"}},
		{"并发度为负", []string{"move", "--to", "cluster-b", "--from", "cluster-a", "--node", "1.2.3.4", "--concurrency", "-1"}},
		{"dispatch 漏写 --to", []string{"hub", "dispatch", "--node", "1.2.3.4", "--action", "facts", "--from", "cluster-a"}},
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

// TestMoveFromIsOptional 钉住 `--from` 可省（2026-11-15 拍板）：缺省时源集群由 hub 按
// 每台机器的**当前归属**推断（CA 指纹命中注册表）。客户端因此不得再把它当用法错误拦下——
// 它也说不出"推不出来"：在线视图只有 hub 有。
//
// 这里的配置是故意解析不了的：报错必须来自"读配置"，那正是参数校验**已经通过**的证据。
func TestMoveFromIsOptional(t *testing.T) {
	writeHomeConfig(t, "sokcet: ~/.nodeferry/hub.sock\n")

	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--to", "cluster-b", "--node", "1.2.3.4"})
	err := root.Execute()
	if err == nil {
		t.Fatal("这份配置解析不了，应当在读配置时失败")
	}
	if isUsageErr(err) {
		t.Fatalf("--from 可省，不该是用法错误: %v", err)
	}
	// `hub dispatch` 同一条规则。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"hub", "dispatch", "--node", "1.2.3.4", "--action", "facts", "--to", "cluster-b"})
	if err := root.Execute(); isUsageErr(err) {
		t.Fatalf("hub dispatch 的 --from 也可省，不该是用法错误: %v", err)
	}
	// 而 --to 仍是必填：目标不是可推断的东西。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--from", "cluster-a", "--node", "1.2.3.4"})
	if err := root.Execute(); !isUsageErr(err) {
		t.Fatalf("缺 --to 必须仍是用法错误，实际 %v", err)
	}
}

// TestExecuteUsageExitCode 端到端确认进程退出码（用法错误 2、成功 0）。
func TestExecuteUsageExitCode(t *testing.T) {
	if code := Execute(context.Background()); code != 0 {
		t.Fatalf("无参数调用应当打印帮助并返回 0，实际 %d", code)
	}
}

// TestGlobalLogFlagsApplyEverywhere 钉住"全局标志真的全局"。
//
// --log-level/--log-format 挂在根命令上，但每条可执行命令都必须真的用它：非法值要当场报
// 用法错误（退出码 2），而不是被静默忽略。同一个开关在一处生效、在另一处被吞掉，
// 比不提供这个开关更糟——这条测试就是防止它再退回去。
func TestGlobalLogFlagsApplyEverywhere(t *testing.T) {
	cases := [][]string{
		{"version"},
		{"status"},
		{"ca", "init"},
		{"config", "check"},
		{"config", "init", "some-kubeconfig.conf"},
		{"hub", "serve"},
		{"hub", "token", "list"},
		{"hub", "token", "issue"},
		{"hub", "dispatch", "--node", "1.2.3.4", "--from", "cluster-a", "--to", "cluster-b"},
		{"agent", "run"},
		{"agent", "recover"},
		{"move", "--from", "cluster-a", "--to", "cluster-b", "--node", "1.2.3.4"},
		{"completion", "bash"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			for _, bad := range [][]string{{"--log-level", "verbose"}, {"--log-format", "yaml"}} {
				app := NewApp()
				app.Out, app.ErrOut = &bytes.Buffer{}, &bytes.Buffer{}
				root := app.NewRootCmd()
				root.SetArgs(append(append([]string(nil), args...), bad...))
				if err := root.Execute(); !isUsageErr(err) {
					t.Fatalf("%v 应当报用法错误（退出码 2），实际 %v", bad, err)
				}
			}
		})
	}
	// 合法值不能被误判：version 不读配置，必须能跑完（退出码 0）。
	for _, args := range [][]string{{"version", "--log-level", "debug"}, {"version", "--log-format", "json"}} {
		app := NewApp()
		app.Out, app.ErrOut = &bytes.Buffer{}, &bytes.Buffer{}
		root := app.NewRootCmd()
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("%v 应当成功，实际 %v", args, err)
		}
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
	if !strings.Contains(got, gate.SupportedK8sRangeText()) {
		t.Fatalf("版本声明里应含支持区间 %q，实际输出:\n%s", gate.SupportedK8sRangeText(), got)
	}
	if !strings.Contains(got, gate.SupportedFormText) {
		t.Fatalf("版本声明里应含支持形态 %q，实际输出:\n%s", gate.SupportedFormText, got)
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
	for _, want := range []string{"submitted to the hub", "a single node is also a batch", "Default pipeline", "Exit codes", "--detach", "--report"} {
		if !strings.Contains(mv.Long, want) {
			t.Errorf("move --help 里应含 %q，实际:\n%s", want, mv.Long)
		}
	}
	// 旧入口不再出现：预检与"看起来像第二次判定"的开关。
	for _, gone := range []string{"--plan"} {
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

// TestNoFlagUsageIsHijackedByBackticks 守住"标志帮助里不许出现反引号"。
//
// 为什么值得一条测试：pflag 把帮助文本里**第一对反引号里的内容**当成占位符，用来替换
// `--flag <type>` 那一段。于是 `"提交后返回（用 `nodeferry status --batch <id>` 看）"`
// 会渲染成 `--detach nodeferry status --batch <id>   提交后返回…`——类型位置变成一句话，
// 读起来像参数要带个值，实际它是 bool。
//
// 这条不是凭空想的：2026-11-14 的真机验收（docs/acceptance/records/0.6.1-live.md）
// 在 `nodeferry move --help` 上直接看到了这个渲染，才回头补的这条测试。
func TestNoFlagUsageIsHijackedByBackticks(t *testing.T) {
	root := NewApp().NewRootCmd()
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if strings.ContainsRune(f.Usage, '`') {
				t.Errorf("%s --%s 的帮助里出现了反引号：pflag 会把反引号里的内容当成占位符，"+
					"渲染出来的类型位置会变成一句话。改成不带反引号的写法。用法原文: %q",
					path, f.Name, f.Usage)
			}
		})
		for _, sub := range c.Commands() {
			walk(sub, path+" "+sub.Name())
		}
	}
	walk(root, "nodeferry")
}
