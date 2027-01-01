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
			t.Errorf("%q should be classified as a usage error", msg)
		}
	}
	business := []string{
		"preflight failed (no changes made)",
		"--node <ip|name> is required",
		"cannot list nodes of cluster-b",
	}
	for _, msg := range business {
		if isUsageErr(errors.New(msg)) {
			t.Errorf("%q must not be classified as a usage error", msg)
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
		t.Fatalf("stdout should be valid JSON: %v\n%s", err, out.String())
	}
	if raw["schema"] != ReportSchema {
		t.Errorf("schema = %v, want %v", raw["schema"], ReportSchema)
	}
	if raw["kind"] != ReportKindStatus {
		t.Errorf("kind = %v, want %v", raw["kind"], ReportKindStatus)
	}
	if errOut.Len() != 0 {
		t.Errorf("writing to stdout must not write to stderr: %q", errOut.String())
	}
	if !quietForReport(reportStdout) {
		t.Error("--report - must suppress human-readable output")
	}
	// 报告占了 stdout 时，人读输出改走 stderr，而不是干脆沉默。
	if got := app.humanOut(reportStdout); got != app.ErrOut {
		t.Error("with --report -, human-readable output must go to stderr (progress must not disappear)")
	}
	if got := app.humanOut("/tmp/r.json"); got != app.Out {
		t.Error("when writing to a file, human-readable output stays on stdout")
	}
}

// TestEmitReportToFile 锁定写文件的路径：父目录按需创建，内容是合法 JSON。
func TestEmitReportToFile(t *testing.T) {
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut

	path := filepath.Join(t.TempDir(), "nested", "report.json")
	rep := newMoveReport("9.9.9", &wire.BatchStatus{BatchId: "b-1", State: "failed",
		Nodes: []*wire.NodeProgress{{Node: "a", State: "skipped", Reason: "circuit breaker"}}},
		[]*wire.NodeSkip{{Node: "b", Reason: "cooldown: this Node in the source cluster is still too new"}})
	app.emitReport(path, rep)

	if errOut.Len() != 0 {
		t.Fatalf("writing the report must not fail: %q", errOut.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the report file should exist: %v", err)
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
		t.Fatalf("the report file should be valid JSON: %v", err)
	}
	if raw.Kind != ReportKindMove {
		t.Errorf("kind = %v, want %v", raw.Kind, ReportKindMove)
	}
	if len(raw.Batches) != 1 || raw.Batches[0].Accepted != 0 {
		t.Errorf("skipped machines must not count toward accepted: %+v", raw.Batches)
	}
	// 受理阶段被跳过的（冷却/熔断）在批次里没有记录，必须靠 skipped 才有留痕。
	if len(raw.Batches) != 1 || len(raw.Batches[0].Skipped) != 1 || raw.Batches[0].Skipped[0].Node != "b" {
		t.Errorf("machines skipped at acceptance must stay in the report: %+v", raw.Batches)
	}
	if out.Len() != 0 {
		t.Errorf("writing a file must not touch stdout: %q", out.String())
	}
	if quietForReport(path) {
		t.Error("writing a file must not suppress human-readable output")
	}
}

// TestReportKeepsSucceededActionsFreeAndTimestampsSane 钉住报告里两个"看起来像细节"的坑。
//
// 真机来由（2026-11-14 一次 move 的报告）：成功动作的 reason 印出了编码后的 proto 结果字节
// （一屏乱码），updatedAt 印成 `0001-01-01T08:05:43+08:05`（零值 time.Time 的 Unix()）。
// 报告是给脚本与工单读的，"多印了两行"在这里是**不可读**，不是冗余。
func TestReportKeepsSucceededActionsFreeAndTimestampsSane(t *testing.T) {
	status := &wire.BatchStatus{BatchId: "b-1", State: "failed",
		Nodes: []*wire.NodeProgress{{Node: "a", State: "failed", Reason: "join failed",
			Actions: []*wire.ActionState{
				{Action: wire.Action_FACTS, State: "succeeded",
					Result: []byte("\n\x0fcn-a1\x12\x0fcn-a1"), UpdatedAtUnix: 1763000000},
				{Action: wire.Action_JOIN, State: "failed",
					Result: []byte("kubeadm join failed: exit status 1"), UpdatedAtUnix: 0},
			}}}}
	rep := newMoveReport("9.9.9", status, nil)
	raw := rep.Batches[0].Nodes[0].Actions

	if raw[0].Reason != "" {
		t.Errorf("a successful action must not carry a reason (that is result payload bytes, not for humans), got %q", raw[0].Reason)
	}
	if raw[0].UpdatedAt == "" {
		t.Error("an action that was persisted must carry updatedAt")
	}
	if raw[1].Reason != "kubeadm join failed: exit status 1" {
		t.Errorf("a failed action's reason must be the original cause text, got %q", raw[1].Reason)
	}
	if raw[1].UpdatedAt != "" {
		// 契约：未落盘则省略。零值时间戳在报告里必须消失，不是印成 0001 年。
		t.Errorf("an action with no persist time must not print updatedAt, got %q", raw[1].UpdatedAt)
	}
	// 整个报告里不允许出现零值时间的痕迹（那条 LMT 偏移只在 0001 年出现）。
	blob, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("serializing the report failed: %v", err)
	}
	if strings.Contains(string(blob), "0001-01-01") {
		t.Errorf("the report contains a zero timestamp: %s", blob)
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
		t.Fatalf("the no-op branch must produce no output: out=%q err=%q", out.String(), errOut.String())
	}
}

func TestIsSkipErr(t *testing.T) {
	// 判据只有一条：错误必须被 skipf 包过（哨兵随旧执行链在 U5 删除——
	// 批次锁已经归 hub，客户端不再有"抢锁失败"这条路径）。
	if !isSkipErr(skipf(errors.New("whole batch rejected by readiness check"))) {
		t.Error("an error wrapped by skipf must count as a skip")
	}
	if !isSkipErr(skipf(fmt.Errorf("wrapping another error: %w", errors.New("x")))) {
		t.Error("a skipError wrapping another error must still count as a skip")
	}
	if isSkipErr(errors.New("connection timed out")) {
		t.Error("an ordinary failure must not be treated as a skip")
	}
	if isSkipErr(usagef("missing --to")) {
		t.Error("a usage error must not be treated as a skip")
	}
	// 反向：把普通错误包一层不改变判定（判定看的是 skipError 类型，不是错误文本）。
	if isSkipErr(fmt.Errorf("wrapping: %w", skipf(errors.New("x")))) != true {
		t.Error("a wrapped skipError must still count as a skip (errors.As unwraps it)")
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
	t.Fatal("move subcommand not found")
	return nil
}

// TestArgValidators 校验器必须返回 usageError（cobra 默认版本会被当成业务失败）。
func TestArgValidators(t *testing.T) {
	cmd := NewApp().NewRootCmd()
	var ue *usageError
	if err := noArgs(cmd, []string{"x"}); !errors.As(err, &ue) {
		t.Errorf("noArgs with extra arguments should return usageError, got %v", err)
	}
	if err := noArgs(cmd, nil); err != nil {
		t.Errorf("noArgs with no arguments should not fail, got %v", err)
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
		{"missing --to", []string{"move", "--from", "cluster-a", "--node", "1.2.3.4"}},
		{"no machine given", []string{"move", "--to", "cluster-b", "--from", "cluster-a"}},
		{"--node and --nodes both given", []string{"move", "--to", "cluster-b", "--from", "cluster-a", "--node", "1.2.3.4", "--nodes", "f.txt"}},
		{"negative concurrency", []string{"move", "--to", "cluster-b", "--from", "cluster-a", "--node", "1.2.3.4", "--concurrency", "-1"}},
		{"dispatch missing --to", []string{"hub", "dispatch", "--node", "1.2.3.4", "--action", "facts", "--from", "cluster-a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := NewApp().NewRootCmd()
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil {
				t.Fatal("should return an error")
			}
			var ue *usageError
			if !errors.As(err, &ue) && !isUsageErr(err) {
				t.Fatalf("should be a usage error (exit code 2), got %v", err)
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
		t.Fatal("this config cannot be parsed and should fail while reading the config")
	}
	if isUsageErr(err) {
		t.Fatalf("--from is optional and must not be a usage error: %v", err)
	}
	// `hub dispatch` 同一条规则。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"hub", "dispatch", "--node", "1.2.3.4", "--action", "facts", "--to", "cluster-b"})
	if err := root.Execute(); isUsageErr(err) {
		t.Fatalf("hub dispatch --from is also optional and must not be a usage error: %v", err)
	}
	// 而 --to 仍是必填：目标不是可推断的东西。
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--from", "cluster-a", "--node", "1.2.3.4"})
	if err := root.Execute(); !isUsageErr(err) {
		t.Fatalf("missing --to must still be a usage error, got %v", err)
	}
}

// TestExecuteUsageExitCode 端到端确认进程退出码（用法错误 2、成功 0）。
func TestExecuteUsageExitCode(t *testing.T) {
	if code := Execute(context.Background()); code != 0 {
		t.Fatalf("a call with no arguments should print help and return 0, got %d", code)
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
		{"hub", "cert", "renew"},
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
					t.Fatalf("%v should report a usage error (exit code 2), got %v", bad, err)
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
			t.Fatalf("%v should succeed, got %v", args, err)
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
		t.Fatalf("version command failed: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, gate.SupportedK8sRangeText()) {
		t.Fatalf("version output should contain the supported range %q, got:\n%s", gate.SupportedK8sRangeText(), got)
	}
	if !strings.Contains(got, gate.SupportedFormText) {
		t.Fatalf("version output should contain the supported form %q, got:\n%s", gate.SupportedFormText, got)
	}
}

// TestJoinCommandIsGone：节点归属由工具判定（有源 / 无源），不由用户选命令，
// 因此不应再有 join 子命令。这个测试阻止它以任何名字回来。
func TestJoinCommandIsGone(t *testing.T) {
	root := NewApp().NewRootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "join" {
			t.Fatal("there must be no join subcommand: source/no-source is decided by the tool from node identity, not chosen by the user")
		}
	}
}

// TestMoveHelpStatesTheSinglePath 锁住 move 的 help 说清了它的定位：
// **提交给 hub、只有一条通路**、单台也是一批（护栏照常生效）。
func TestMoveHelpStatesTheSinglePath(t *testing.T) {
	mv := findMoveCmd(t, NewApp().NewRootCmd())
	for _, want := range []string{"submitted to the hub", "a single node is also a batch", "Default pipeline", "Exit codes", "--detach", "--report"} {
		if !strings.Contains(mv.Long, want) {
			t.Errorf("move --help should contain %q, got:\n%s", want, mv.Long)
		}
	}
	// 旧入口不再出现：预检与"看起来像第二次判定"的开关。
	for _, gone := range []string{"--plan"} {
		if f := mv.Flags().Lookup(strings.TrimPrefix(gone, "--")); f != nil {
			t.Errorf("move must no longer have %s (the new form submits a batch; preflight uses status / hub dispatch --action facts)", gone)
		}
	}
}

// TestMoveHelpExamplesUseRealFlags 钉住 help 里的示例不是抄错的。
//
// 为什么值得一条测试：示例是纯文本，编译器管不着；写错一个标志名（或者照抄一个已经删掉的旧入口）
// 在评审时也未必看得出来，而它恰恰是人最常直接抄的那几行。这里把每条示例真的解析一遍：
// 子命令必须存在，示例里用到的每个 --flag 必须是那个子命令真有的（含继承来的全局标志）。
func TestMoveHelpExamplesUseRealFlags(t *testing.T) {
	root := NewApp().NewRootCmd()
	mv := findMoveCmd(t, root)

	_, after, ok := strings.Cut(mv.Long, "Examples:")
	if !ok {
		t.Fatalf("move --help should carry an Examples section:\n%s", mv.Long)
	}
	var lines []string
	for _, line := range strings.Split(after, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i] // 行尾注释里出现的 --flag 不算示例
		}
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) < 5 {
		t.Fatalf("the Examples section should cover the real usage forms, got %d line(s):\n%s", len(lines), after)
	}

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "nodeferry" {
			t.Errorf("example %q should start with nodeferry <subcommand> ...", line)
			continue
		}
		var sub *cobra.Command
		for _, c := range root.Commands() {
			if c.Name() == fields[1] {
				sub = c
				break
			}
		}
		if sub == nil {
			t.Errorf("example %q names a subcommand that does not exist: %s", line, fields[1])
			continue
		}
		for _, f := range fields[2:] {
			if !strings.HasPrefix(f, "--") {
				continue // 位置参数：IP / 集群名 / 文件名
			}
			name, _, _ := strings.Cut(strings.TrimPrefix(f, "--"), "=")
			if sub.Flags().Lookup(name) == nil && sub.InheritedFlags().Lookup(name) == nil {
				t.Errorf("example %q uses --%s, which %s does not have", line, name, sub.Name())
			}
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
			t.Fatal("there must be no rollback subcommand: undoing is just moving back again")
		case "resume":
			t.Fatal("there must be no resume subcommand: an idempotent rerun is the resume")
		case "list":
			t.Fatal("there must be no list subcommand: the tool keeps no state")
		}
	}
	// 顶层只留这几件事：巡检（audit）、注册表浏览（registry）、SSH 信任管理（ssh）
	// 都不该再是独立命令——判据在 hub 的决策拍里，信任是入网时的事。
	for _, c := range root.Commands() {
		switch c.Name() {
		case "audit", "registry", "ssh", "join":
			t.Fatalf("there must be no %s subcommand: nodeferry only moves nodes", c.Name())
		}
	}
	for _, flag := range []string{"job", "job-dir"} {
		if mv.Flags().Lookup(flag) != nil || mv.PersistentFlags().Lookup(flag) != nil {
			t.Fatalf("there must be no --%s: the tool keeps no state, so there is no job to specify", flag)
		}
	}
	// 本地不再有"绕过 hub 的开关"：批次锁、并发、冷却都在 hub 侧，move 只能收窄。
	for _, gone := range []string{"lock", "plan", "force", "reset", "allow-skew", "allow-runtime-drift"} {
		if mv.Flags().Lookup(gone) != nil {
			t.Fatalf("move must no longer have --%s: guardrails live on the hub side; a client switch that changes window width would mean no guardrails", gone)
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
// 这条不是凭空想的：2026-11-14 的真机验收（docs/archive/records/0.6.1-live.md）
// 在 `nodeferry move --help` 上直接看到了这个渲染，才回头补的这条测试。
func TestNoFlagUsageIsHijackedByBackticks(t *testing.T) {
	root := NewApp().NewRootCmd()
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if strings.ContainsRune(f.Usage, '`') {
				t.Errorf("%s --%s help contains a backtick: pflag treats the text inside backticks as a placeholder, "+
					"so the rendered type slot becomes a sentence. Remove the backticks. Usage text: %q",
					path, f.Name, f.Usage)
			}
		})
		for _, sub := range c.Commands() {
			walk(sub, path+" "+sub.Name())
		}
	}
	walk(root, "nodeferry")
}

// commandGroup 是一个只含子命令的命令组：path 是组本身，leaf 是它的一条合法子命令。
type commandGroup struct {
	name string
	path []string
	leaf []string
}

// allCommandGroups 列出根命令之外的全部命令组。TestCommandGroupsCoverTree 保证它与命令树一致，
// 新增组忘了登记会直接红。
var allCommandGroups = []commandGroup{
	{"ca", []string{"ca"}, []string{"ca", "init"}},
	{"agent", []string{"agent"}, []string{"agent", "run"}},
	{"hub", []string{"hub"}, []string{"hub", "serve"}},
	{"hub token", []string{"hub", "token"}, []string{"hub", "token", "list"}},
	{"hub cert", []string{"hub", "cert"}, []string{"hub", "cert", "renew"}},
	{"config", []string{"config"}, []string{"config", "check"}},
	{"service", []string{"service"}, []string{"service", "status"}},
	{"notify", []string{"notify"}, []string{"notify", "test"}},
	{"completion", []string{"completion"}, []string{"completion", "bash"}},
}

// runCLI 以 args 执行一次命令行（与 Execute 同一棵命令树），返回 stdout 与错误。
// args 必须是非 nil：cobra 对 nil 会回退到 os.Args。
func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut
	root := app.NewRootCmd()
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{}, args...))
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

// TestCommandGroupsCoverTree 防止漏网：命令树里每个只含子命令的组都必须登记在 allCommandGroups。
func TestCommandGroupsCoverTree(t *testing.T) {
	want := map[string]bool{}
	for _, g := range allCommandGroups {
		want[g.name] = true
	}
	got := map[string]bool{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.HasParent() && c.HasSubCommands() {
			got[strings.TrimPrefix(c.CommandPath(), "nodeferry ")] = true
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewApp().NewRootCmd())
	for name := range got {
		if !want[name] {
			t.Errorf("command group %q is not listed in allCommandGroups", name)
		}
	}
	for name := range want {
		if !got[name] {
			t.Errorf("allCommandGroups lists %q, which is not a command group in the tree", name)
		}
	}
}

// TestCommandGroupUnknownSubcommandIsUsageError 锁定：拼错的子命令是用法错误（退出码 2），
// 不得打印帮助后退 0——脚本会把拼错的命令当成成功。根命令同样适用。
func TestCommandGroupUnknownSubcommandIsUsageError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cases := append([]commandGroup{{name: "root"}}, allCommandGroups...)
	for _, g := range cases {
		args := append(append([]string{}, g.path...), "isue")
		_, err := runCLI(t, args...)
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s: unknown subcommand must be a usage error (exit 2), got %v", g.name, err)
			continue
		}
		if !strings.Contains(err.Error(), `unknown command "isue"`) {
			t.Errorf("%s: the error should name the unknown command: %v", g.name, err)
		}
	}
}

// TestCommandGroupBareInvocationShowsHelp 锁定现状：无参数调用组只打印帮助、退出码 0，
// 与带不带非法全局标志无关，也与配置是否可读无关（组本身不触发子命令的前置校验）。
func TestCommandGroupBareInvocationShowsHelp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeRoleFile(t, filepath.Join(home, ".nodeferry", "nodeferry.yaml"), "listen: [\n") // 配置坏了也不影响看帮助
	cases := append([]commandGroup{{name: "root"}}, allCommandGroups...)
	for _, g := range cases {
		for _, extra := range [][]string{nil, {"--log-level", "verbose"}} {
			args := append(append([]string{}, g.path...), extra...)
			out, err := runCLI(t, args...)
			if err != nil {
				t.Errorf("%s %q: a bare group must print help and exit 0, got %v", g.name, extra, err)
			}
			if !strings.Contains(out, "Usage:") {
				t.Errorf("%s %q: a bare group must print the usage text:\n%s", g.name, extra, out)
			}
		}
	}
}

// TestCommandGroupHelpExitsZero 锁定现状：组的 --help 与合法子命令的 --help 都退出码 0。
func TestCommandGroupHelpExitsZero(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, g := range allCommandGroups {
		for _, path := range [][]string{g.path, g.leaf} {
			args := append(append([]string{}, path...), "--help")
			out, err := runCLI(t, args...)
			if err != nil {
				t.Errorf("%v: --help must exit 0, got %v", args, err)
			}
			if !strings.Contains(out, "Usage:") {
				t.Errorf("%v: --help must print the usage text:\n%s", args, out)
			}
		}
	}
}
