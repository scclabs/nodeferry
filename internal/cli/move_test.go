package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TestNodeInputRejectedBeforeConfigLoad：节点输入的错误必须发生在加载配置之前，
// 否则用户会看到"还没有配置任何集群"，而不是"你没给节点"。
func TestNodeInputRejectedBeforeConfigLoad(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"什么都没给", []string{"move", "--to", "cluster-b"}, "--node"},
		{"两种输入同时给", []string{"move", "--node", "192.0.2.54", "--nodes", "nodes.txt", "--to", "cluster-b"}, "二选一"},
		{"--node 给了两次", []string{"move", "--node", "192.0.2.54", "--node", "192.0.2.55", "--to", "cluster-b"}, "只能给一次"},
		{"--node 为空", []string{"move", "--node", "", "--to", "cluster-b"}, "不能为空"},
		{"列表文件不存在", []string{"move", "--nodes", "/nonexistent/nodes.txt", "--to", "cluster-b"}, "读取节点列表"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := NewApp().NewRootCmd()
			root.SetArgs(c.args)
			err := root.Execute()
			if err == nil {
				t.Fatal("应当报错")
			}
			if !isUsageErr(err) {
				t.Fatalf("应当是用法错误（退出码 2），实际 %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("报错应含 %q，实际 %v", c.want, err)
			}
			if strings.Contains(err.Error(), "还没有配置任何集群") {
				t.Fatalf("不该走到配置加载之后：%v", err)
			}
		})
	}
}

// TestStatusAlsoAcceptsNodeList：status 与 move 用同一套输入规则（单台剖面 / 多台汇总）。
func TestStatusAlsoAcceptsNodeList(t *testing.T) {
	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "status"})
	err := root.Execute()
	if err == nil || !isUsageErr(err) {
		t.Fatalf("status 不给节点应当是用法错误，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "nodes") {
		t.Fatalf("报错要提到 --nodes：%v", err)
	}
}

// TestNodesFileIsRead：列表文件的内容决定节点集合（空列表是用法错误，不静默当成"没有节点"而空跑）。
func TestNodesFileIsRead(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "nodes.txt")
	if err := os.WriteFile(list, []byte("# 本次批量\n192.0.2.54\n192.0.2.55\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--nodes", list, "--to", "cluster-b"})
	err := root.Execute()
	// 走到配置加载（没有配置 → 还没有配置任何集群）：说明列表被读进来了，报错不再是用法错误。
	if err == nil || isUsageErr(err) {
		t.Fatalf("读得到列表时应继续往下走（此处会因缺少配置而失败），实际 %v", err)
	}
	if !strings.Contains(err.Error(), "还没有配置任何集群") {
		t.Fatalf("期望走到配置检查，实际 %v", err)
	}

	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, []byte("\n# 全是注释\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root = NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--nodes", empty, "--to", "cluster-b"})
	if err := root.Execute(); err == nil || !isUsageErr(err) {
		t.Fatalf("空列表应当是用法错误，实际 %v", err)
	}
}

// TestDisplayWidthAlignment：表格靠显示宽度对齐（中文占 2 列），否则列会歪。
func TestDisplayWidthAlignment(t *testing.T) {
	if got := displayWidth("节点"); got != 4 {
		t.Fatalf("displayWidth(节点) = %d，期望 4", got)
	}
	if got := displayWidth("abc"); got != 3 {
		t.Fatalf("displayWidth(abc) = %d，期望 3", got)
	}
	if got := pad("节点", 6); got != "节点  " {
		t.Fatalf("pad(节点,6) = %q", got)
	}
	if got := truncate("abcdef", 3); got != "ab…" {
		t.Fatalf("truncate(abcdef,3) = %q", got)
	}
	if got := truncate("换行\n也被压成一行", 40); strings.Contains(got, "\n") {
		t.Fatalf("表格里的自由文本不能带换行: %q", got)
	}
	var buf bytes.Buffer
	writeTable(&buf, []string{"节点", "结果"}, [][]string{{"192.0.2.54", "成功"}, {"gpu-06", "失败"}})
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("表应有表头 + 2 行，实际:\n%s", buf.String())
	}
	// 第二列（结果）在两行数据里必须从同一列开始
	if strings.Index(lines[1], "成功") != strings.Index(lines[2], "失败") {
		t.Fatalf("列没有对齐:\n%s", buf.String())
	}
	if strings.HasSuffix(lines[1], " ") {
		t.Fatalf("行尾不该有多余空格: %q", lines[1])
	}
}

// TestTimeoutFlagsAreVisibleAndConsistent：A5 的验收是"配置与旗标行为一致，--help 与实际一致"。
// 这里钉住三件事：三个超时旗标都在、默认值是真的、help 里写明了缺省取配置。
//
// 之所以要测 help 文案：先前 --ready-timeout 的默认值会在不写旗标时无条件压过配置，
// 而 help 只字未提配置——读 help 的人会以为"默认 5m"就是全部事实。
func TestTimeoutFlagsAreVisibleAndConsistent(t *testing.T) {
	root := NewApp().NewRootCmd()
	moveCmd, _, err := root.Find([]string{"move"})
	if err != nil {
		t.Fatal(err)
	}
	f := moveCmd.Flags()

	for _, name := range []string{"ready-timeout", "token-ttl", "step-timeout"} {
		if f.Lookup(name) == nil {
			t.Fatalf("缺少 --%s 旗标", name)
		}
	}
	// step-timeout 的默认值必须是 0：0 在这里是"不限"而非"没给"，
	// "没给"由 cobra 的 Changed 判定，不靠默认值。
	if got := f.Lookup("step-timeout").DefValue; got != "0s" {
		t.Errorf("--step-timeout 默认值 = %q，期望 0s", got)
	}

	var buf bytes.Buffer
	moveCmd.SetOut(&buf)
	moveCmd.SetErr(&buf)
	if err := moveCmd.Help(); err != nil {
		t.Fatal(err)
	}
	help := buf.String()
	for _, want := range []string{"step-timeout", "move.stepTimeout", "move.readyTimeout"} {
		if !strings.Contains(help, want) {
			t.Errorf("move --help 里应当出现 %q，否则读 help 的人不知道还有个配置在起作用\n%s", want, help)
		}
	}
}

// TestStepTimeoutRejectsGarbage：旗标值不合法时应当是用法错误（退出码 2），
// 而不是被当成 0 悄悄放过去——那会让"我明明设了超时"变成没超时。
func TestStepTimeoutRejectsGarbage(t *testing.T) {
	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--node", "192.0.2.54", "--to", "cluster-b", "--step-timeout", "abc"})
	err := root.Execute()
	if err == nil {
		t.Fatal("非法时长应当报错")
	}
	if !strings.Contains(err.Error(), "step-timeout") {
		t.Fatalf("报错应点名 --step-timeout，实际: %v", err)
	}
}

// TestResolveTimeoutsOnlyExplicitFlagsWin：超时的覆盖优先级只有一条规则——
// **命令行显式给过才压过配置**。这条规则此前是错的：旗标默认值（--ready-timeout 5m）
// 被无条件当成"用户给了值"，于是配置里的 move.readyTimeout 永远不生效。
//
// 判据必须是"有没给过"而不是"值是不是零"，因为 5m 非零、而 --step-timeout 的 0
// 又是一个有意义的值（不限）。
func TestResolveTimeoutsOnlyExplicitFlagsWin(t *testing.T) {
	const (
		flagReady = 5 * time.Minute
		flagTTL   = 24 * time.Hour
		flagStep  = 0
	)
	cases := []struct {
		name          string
		given         []string
		wantReady     time.Duration
		wantTTL       time.Duration
		wantStepIsNil bool
		wantStep      time.Duration
	}{
		{name: "一个都没给 → 全回落配置", wantReady: 0, wantTTL: 0, wantStepIsNil: true},
		{name: "只给 ready", given: []string{"ready-timeout"}, wantReady: flagReady, wantStepIsNil: true},
		{name: "只给 ttl", given: []string{"token-ttl"}, wantTTL: flagTTL, wantStepIsNil: true},
		{
			name:  "给了 step-timeout 0（明确不限，必须传出去而不是回落配置）",
			given: []string{"step-timeout"}, wantStepIsNil: false, wantStep: 0,
		},
		{
			name:      "三个都给",
			given:     []string{"ready-timeout", "token-ttl", "step-timeout"},
			wantReady: flagReady, wantTTL: flagTTL, wantStepIsNil: false, wantStep: flagStep,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			changed := func(name string) bool {
				for _, g := range c.given {
					if g == name {
						return true
					}
				}
				return false
			}
			ready, ttl, step := resolveTimeouts(changed, flagReady, flagTTL, flagStep)
			if ready != c.wantReady {
				t.Errorf("readyTimeout = %v，期望 %v", ready, c.wantReady)
			}
			if ttl != c.wantTTL {
				t.Errorf("tokenTTL = %v，期望 %v", ttl, c.wantTTL)
			}
			if c.wantStepIsNil {
				if step != nil {
					t.Errorf("stepTimeout 应为 nil（回落配置），实际 %v", *step)
				}
				return
			}
			if step == nil {
				t.Fatal("stepTimeout 不该为 nil：用户显式给过")
			}
			if *step != c.wantStep {
				t.Errorf("stepTimeout = %v，期望 %v", *step, c.wantStep)
			}
		})
	}
}

// TestShouldUseBatchPathKeysOffInputForm：`--nodes` 给的列表哪怕只有一台，也必须走批量路径。
//
// 这条规则是修 bug 修出来的：批次锁只在批量路径里取，而原先按"节点个数==1"派发，
// 于是 `--nodes one.txt --lock /x.lock` 会走单台路径，**批次锁被静默忽略**——
// 两个并发的定时作业用单台列表时会同时开跑，与 `--lock`"取不到就跳过"的承诺不符。
// 单台路径（交互式、不取批次锁）的语义留给 `--node`。
func TestShouldUseBatchPathKeysOffInputForm(t *testing.T) {
	cases := []struct {
		name      string
		nodeCount int
		fromList  bool
		want      bool
	}{
		{"--node 单台 → 单台路径", 1, false, false},
		{"--nodes 列表里一台 → 批量路径（关键用例）", 1, true, true},
		{"--nodes 列表里多台 → 批量路径", 3, true, true},
		{"防御：--node 但解析出多台（不该发生）→ 批量路径", 2, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := shouldUseBatchPath(c.nodeCount, c.fromList); got != c.want {
				t.Errorf("shouldUseBatchPath(%d, %v) = %v，期望 %v", c.nodeCount, c.fromList, got, c.want)
			}
		})
	}
}

// TestFlagSurfaceMatchesEachCommand 钉住每个子命令**渲染出来**的旗标集合。
//
// 这条守的是"接受了却什么都不做的旗标"：`--lock` / `--force` / `--allow-skew` /
// `--allow-runtime-drift` 曾挂在持久标志上，于是 `move status` 也能写——但 status 只读，
// 它的健康清单只由"连不上控制面"与"落地验收不过"构成，这四个一个都不参与，
// 写了就是静默失效（与被修掉的 `--nodes` 单台锁失效同一类问题）。
//
// 断言渲染结果而不是 cobra 内部结构：继承来的持久标志只有 Execute/Help 之后才并进
// Flags()，而"用户能看到什么"才是这条契约的真正内容。
func TestFlagSurfaceMatchesEachCommand(t *testing.T) {
	moveExecOnly := []string{"--lock", "--force", "--allow-skew", "--allow-runtime-drift",
		"--to", "--plan", "--reset", "--ready-timeout", "--token-ttl", "--step-timeout"}
	statusUsable := []string{"--node", "--nodes", "--from", "--report"}

	moveFlags := helpFlagNames(t, "move")

	for _, name := range moveExecOnly {
		if !moveFlags[name] {
			t.Errorf("move --help 里应当有 %s（执行侧旗标不该丢）", name)
		}
	}
	for _, name := range statusUsable {
		if !moveFlags[name] {
			t.Errorf("move --help 里应当有 %s", name)
		}
	}

	statusFlags := helpFlagNames(t, "move", "status")
	for _, name := range moveExecOnly {
		if statusFlags[name] {
			t.Errorf("status --help 里不该有 %s：它只读，这个旗标在它身上没有任何消费者，写了也是静默失效", name)
		}
	}
	for _, name := range statusUsable {
		if !statusFlags[name] {
			t.Errorf("status --help 里应当有 %s", name)
		}
	}
}

// TestNoFlagHelpIsHijackedByBackticks：pflag 会把 usage 里第一段反引号内容当成旗标的
// 取值占位，于是 `--report` 曾被渲染成 `--report -`（看起来像不收参数）。
// 这里既扫源码里的 usage 文本，也确认端到端渲染结果是 `--report string`。
func TestNoFlagHelpIsHijackedByBackticks(t *testing.T) {
	root := NewApp().NewRootCmd()
	var check func(c *cobra.Command)
	check = func(c *cobra.Command) {
		for _, set := range []*pflag.FlagSet{c.Flags(), c.PersistentFlags()} {
			set.VisitAll(func(f *pflag.Flag) {
				if strings.Contains(f.Usage, "`") {
					t.Errorf("%s --%s：usage 里不能有反引号（会把取值占位劫持成反引号里的内容）",
						c.CommandPath(), f.Name)
				}
			})
		}
		for _, sub := range c.Commands() {
			check(sub)
		}
	}
	check(root)

	var buf bytes.Buffer
	moveCmd, _, err := root.Find([]string{"move"})
	if err != nil {
		t.Fatal(err)
	}
	moveCmd.SetOut(&buf)
	moveCmd.SetErr(&buf)
	if err := moveCmd.Help(); err != nil {
		t.Fatal(err)
	}
	if out := buf.String(); !strings.Contains(out, "--report string") {
		t.Errorf("help 里 --report 应显示为 `--report string`；实际渲染：%s", grepLine(out, "--report"))
	}
}

// helpFlagNames 从渲染出的 help 里抓旗标名（只在 Flags/Global Flags 段内找，
// 免得把 Long 描述里以 `--xxx` 开头的散文行也算进来）。
func helpFlagNames(t *testing.T, path ...string) map[string]bool {
	t.Helper()
	root := NewApp().NewRootCmd()
	cmd, _, err := root.Find(path)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	if err := cmd.Help(); err != nil {
		t.Fatal(err)
	}
	out := buf.String()

	names := map[string]bool{}
	inFlags := false
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "Flags:"), strings.HasPrefix(line, "Global Flags:"):
			inFlags = true
			continue
		case line == "" || (!strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t")):
			inFlags = false
		}
		if !inFlags {
			continue
		}
		if m := flagLineRe.FindStringSubmatch(line); m != nil {
			names[m[1]] = true
		}
	}
	if len(names) == 0 {
		t.Fatalf("%v 的 help 里没抓到任何旗标，断言会假通过：\n%s", path, out)
	}
	return names
}

var flagLineRe = regexp.MustCompile(`^\s+(--[a-z][a-z-]*)`)

// grepLine 取含子串的第一行，用于把失败信息缩到一行。
func grepLine(s, sub string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			return l
		}
	}
	return "(未找到)"
}

// TestBatchLockOnlyOnBatchPath：批次锁只在批量路径里取。单台 --node 给了 --lock 不取锁，但必须
// **明说**——静默忽略会让人以为手动这一刻不会被定时作业插进来；报告字段 batchLockFile 也随之留空
// （契约 docs/ferry/contract.md：空 = 没取锁）。
func TestBatchLockOnlyOnBatchPath(t *testing.T) {
	cases := []struct {
		name       string
		batch      bool
		lockFile   string
		wantLock   string
		wantNotice bool
	}{
		{name: "批量路径取锁", batch: true, lockFile: "/var/lock/nodeferry.lock", wantLock: "/var/lock/nodeferry.lock"},
		{name: "批量路径没给锁", batch: true},
		{name: "单台路径给了锁：不取，且要提示", batch: false, lockFile: "/var/lock/nodeferry.lock", wantNotice: true},
		{name: "单台路径没给锁：连提示都不用", batch: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lock, notice := batchLock(c.batch, c.lockFile)
			if lock != c.wantLock {
				t.Errorf("要取的锁 = %q，期望 %q", lock, c.wantLock)
			}
			if (notice != "") != c.wantNotice {
				t.Fatalf("提示 = %q，期望有无 = %v", notice, c.wantNotice)
			}
			if notice != "" && !strings.Contains(notice, "--nodes") {
				t.Errorf("提示要说清走哪条路径才生效（--nodes）：%q", notice)
			}
		})
	}
}

// TestConcurrencyOnlyOnBatchPath：并发度只在批量路径生效。单台 --node 给了 --concurrency 必须
// **明说本次没生效**——静默忽略会让人以为那台是按并发搬的（“我设了 4，怎么还是串行”）。
func TestConcurrencyOnlyOnBatchPath(t *testing.T) {
	cases := []struct {
		name       string
		batch      bool
		changed    bool
		wantNotice bool
	}{
		{name: "批量路径：生效，不提示", batch: true, changed: true},
		{name: "批量路径没给：不提示", batch: true},
		{name: "单台路径给了：不生效，要提示", batch: false, changed: true, wantNotice: true},
		{name: "单台路径没给：连提示都不用", batch: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			notice := batchConcurrencyNotice(c.batch, c.changed)
			if (notice != "") != c.wantNotice {
				t.Fatalf("提示 = %q，期望有无 = %v", notice, c.wantNotice)
			}
			if notice != "" && !strings.Contains(notice, "--node") {
				t.Errorf("提示要说清这是单台路径（--node）：%q", notice)
			}
		})
	}
}

// TestConcurrencyRangeIsUsageError：并发度超限必须是**用法错误**（退 2），不是钳值。
// 静默钳到上限会让人以为"我设的 1000 生效了"，而这个数字正是最坏情况下同时处于窗口的机器数；
// 而且它必须发生在连集群之前——手里根本没集群的人也应该立刻看到用法报错。
func TestConcurrencyRangeIsUsageError(t *testing.T) {
	list := filepath.Join(t.TempDir(), "nodes.txt")
	if err := os.WriteFile(list, []byte("192.0.2.54\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 非法值与超限值都必须被拒。上限从常量派生，跟着 config.MaxConcurrency 走，
	// 免得改上限时这里悄悄失配（16→100 那次就是这样漏掉的）。
	for _, v := range []string{"0", "-1", strconv.Itoa(config.MaxConcurrency + 1), strconv.Itoa(config.MaxConcurrency * 10)} {
		t.Run(v, func(t *testing.T) {
			root := NewApp().NewRootCmd()
			root.SetArgs([]string{"move", "--nodes", list, "--to", "cluster-b", "--concurrency=" + v})
			err := root.Execute()
			if err == nil || !isUsageErr(err) {
				t.Fatalf("--concurrency=%s 应当是用法错误（退 2），实际 %v", v, err)
			}
			if !strings.Contains(err.Error(), "--concurrency") {
				t.Fatalf("报错要指名 --concurrency 并给出合法区间，实际 %v", err)
			}
			if strings.Contains(err.Error(), "还没有配置任何集群") {
				t.Fatalf("应当发生在加载配置之前：%v", err)
			}
		})
	}
}

// TestConcurrencyUpperBoundIsAccepted：上限本身必须合法。
// 上面那个用例只证明"超限被拒"，若把校验写成 `>=` 它照样通过——所以边界要单独钉一次。
func TestConcurrencyUpperBoundIsAccepted(t *testing.T) {
	list := filepath.Join(t.TempDir(), "nodes.txt")
	if err := os.WriteFile(list, []byte("192.0.2.54\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"move", "--nodes", list, "--to", "cluster-b", "--concurrency=" + strconv.Itoa(config.MaxConcurrency)})
	err := root.Execute()
	// 这里没配集群，注定会失败——但必须是"没配集群"那类，不能是用法错误。
	if err != nil && isUsageErr(err) {
		t.Fatalf("--concurrency=%d 是上限本身，不该判成用法错误：%v", config.MaxConcurrency, err)
	}
}
