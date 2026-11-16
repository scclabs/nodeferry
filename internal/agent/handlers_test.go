package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/agent/actions"
	"github.com/scclabs/nodeferry/internal/agent/state"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodeio"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// 本文件测「动作实现怎么接进动作流」这件事：适配层、齐全性检查、依赖默认值、文件版进度账。

// 编译期断言：两边的进度账实现都必须**不加适配地**满足 agent.Journal。
//
// 这条断言就是"接口定死了"的实际含义：文件版（internal/agent/state，另一个单元的实现）
// 与内存版（测试接缝）方法集一致，所以换实现时改的是 New 里的一行，不是调用点。
// 若哪天 state.Journal 的方法集变了，这里会先红——而不是等到运行时报"没有实现"。
var (
	_ Journal = (*state.Journal)(nil)
	_ Journal = (*MemoryJournal)(nil)
)

// TestNewActionHandlersCoversWhitelist 盯住契约白名单与实现表一一对应。
//
// 为什么写成"对着 contract.AllActions 数"而不是抄一份清单：抄一份的结果是
// 契约加了第七个动作、这里照样绿——而那时线上会在 hub 下发它的瞬间才发现。
func TestNewActionHandlersCoversWhitelist(t *testing.T) {
	handlers := NewActionHandlers(actions.Deps{Node: nodeio.New(t.TempDir()), Host: "node-a", ToolsDir: "/tmp/tools"})
	if missing := MissingActionHandlers(handlers); len(missing) > 0 {
		t.Fatalf("adapter is missing these actions: %v", missing)
	}
	if len(handlers) != len(contract.AllActions) {
		t.Fatalf("number of actions in the implementation table %d does not match the allowlist %d: an extra action is wired incorrectly",
			len(handlers), len(contract.AllActions))
	}
	for _, a := range contract.AllActions {
		if handlers[a] == nil {
			t.Fatalf("implementation for action %s is nil", a)
		}
	}
}

// TestMissingActionHandlersReportsGaps 验证"少接一个"能被点名报出来。
func TestMissingActionHandlersReportsGaps(t *testing.T) {
	full := NewActionHandlers(actions.Deps{})
	delete(full, contract.ActionVerify)
	missing := MissingActionHandlers(full)
	if len(missing) != 1 || missing[0] != contract.ActionVerify {
		t.Fatalf("only verify should be missing, got %v", missing)
	}
	if got := describeActions(missing); got != string(contract.ActionVerify) {
		t.Fatalf("action name in the error should be %s, got %q", contract.ActionVerify, got)
	}
}

// TestNewRejectsIncompleteActionHandlers 是"启动时就失败，而不是运行时才发现"的落点。
func TestNewRejectsIncompleteActionHandlers(t *testing.T) {
	base := func() Options {
		return Options{
			Config:            rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(rolecfg.DefaultHeartbeat)},
			MachineID:         testMachine,
			StateDir:          t.TempDir(),
			Actions:           NewActionHandlers(actions.Deps{}),
			RequireAllActions: true,
		}
	}
	if _, err := New(base()); err != nil {
		t.Fatalf("New should not fail when all six actions are present: %v", err)
	}

	opts := base()
	delete(opts.Actions, contract.ActionReset)
	if _, err := New(opts); err == nil {
		t.Fatal("New must fail at construction when an action is missing and RequireAllActions is enabled")
	} else if !strings.Contains(err.Error(), string(contract.ActionReset)) {
		t.Fatalf("error should name the missing action: %v", err)
	}

	// 关掉这个开关时允许不齐全：那是测试与灰度期的接缝（分发器仍会对未实现的动作回明确错误）。
	partial := base()
	partial.RequireAllActions = false
	delete(partial.Actions, contract.ActionReset)
	if _, err := New(partial); err != nil {
		t.Fatalf("New should not fail on missing actions when RequireAllActions is disabled: %v", err)
	}
}

// TestRequireAllActionsRejectsEmpty 是上面那条的极端情形：一个动作都没接。
func TestRequireAllActionsRejectsEmpty(t *testing.T) {
	_, err := New(Options{
		Config:            rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(rolecfg.DefaultHeartbeat)},
		MachineID:         testMachine,
		StateDir:          t.TempDir(),
		RequireAllActions: true,
	})
	if err == nil {
		t.Fatal("New must fail when no action is wired")
	}
	if !strings.Contains(err.Error(), string(contract.ActionFacts)) {
		t.Fatalf("error should name the actions starting from facts: %v", err)
	}
}

// TestNewUsesFileJournalByDefault 验证默认进度账是**文件版**（契约 §3.3 要的是真落盘）。
//
// 断言方式：New 之后往账里写一条，然后**另开一个** state.Journal 读同一个目录。
// 只有真落盘才能被另一份视图看到——内存版在这里必然失败。
func TestNewUsesFileJournalByDefault(t *testing.T) {
	dir := t.TempDir()
	ag, err := New(Options{
		Config:    rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(rolecfg.DefaultHeartbeat)},
		MachineID: testMachine,
		StateDir:  dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ag.Journal().(*state.Journal); !ok {
		t.Fatalf("default progress journal should be the file-backed one (*state.Journal), got %T", ag.Journal())
	}
	rec := contract.NewActionState("batch-1/gpu-a1/prep", contract.ActionPrep, time.Now()).Running(time.Now())
	if err := ag.Journal().Record(context.Background(), rec); err != nil {
		t.Fatalf("record progress: %v", err)
	}
	other, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	got, ok, err := other.Lookup(context.Background(), rec.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.State != contract.StateRunning {
		t.Fatalf("another view should see the just-persisted running record, got ok=%v state=%v", ok, got.State)
	}
}

// TestNewCreatesStateDirOnFreshNode 验证新节点（目录还不存在）也能起来并落账。
//
// 为什么单列：生产上 StateDir 常常是 `/var/lib/nodeferry` 这种**第一次运行才出现**的路径。
// 如果它要求目录预先存在，症状会是"agent 启动成功、第一个动作失败"，而且看起来像动作的问题。
func TestNewCreatesStateDirOnFreshNode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not", "there", "yet")
	ag, err := New(Options{
		Config:    rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(rolecfg.DefaultHeartbeat)},
		MachineID: testMachine,
		StateDir:  dir,
	})
	if err != nil {
		t.Fatalf("New should create StateDir when it does not exist: %v", err)
	}
	now := time.Now()
	rec := contract.NewActionState("batch-1/gpu-a1/prep", contract.ActionPrep, now).Running(now)
	if err := ag.Journal().Record(context.Background(), rec); err != nil {
		t.Fatalf("first journal write in the new directory failed: %v", err)
	}
	other, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, ok, err := other.Lookup(context.Background(), rec.ActionID); err != nil || !ok {
		t.Fatalf("the journal entry should be readable in the new directory (ok=%v err=%v)", ok, err)
	}
}

// TestInjectedMemoryJournalIsNotClosed 验证注入的账不会被 agent 关掉。
//
// 为什么在意：测试与 `agent recover` 可能共用一份账；Run 退出时把调用方的账关掉，
// 会让"跑完一次 Run 再读账"这种用法随机失败。
func TestInjectedMemoryJournalIsNotClosed(t *testing.T) {
	j := NewMemoryJournal()
	ag, err := New(Options{
		Config:    rolecfg.Agent{Hub: testHubAddr, Heartbeat: rolecfg.Duration(rolecfg.DefaultHeartbeat)},
		MachineID: testMachine,
		StateDir:  t.TempDir(),
		Journal:   j,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ag.Journal() != Journal(j) {
		t.Fatal("the injected journal should be used as-is")
	}
	// 注入的账没有 Close 方法也不该出问题（closeJournal 按可选接口处理）。
	closeJournal(j)
	now := time.Now()
	if err := j.Record(context.Background(), contract.NewActionState("a/b/prep", contract.ActionPrep, now).Running(now)); err != nil {
		t.Fatalf("in-memory journal should remain usable after closeJournal: %v", err)
	}
}

// TestFactsThroughDispatcher 是适配层的端到端小样：把真实的 facts 实现接进分发器，
// 走一遍「解参数 → 调用 → 编码结果」这条路。
//
// 只挑 facts 的原因：其余五个动作都会改节点（写文件、跑命令），在适配层的单测里
// 没必要真的去改——它们的参数类型检查由下面的 wrong-args 用例覆盖。
func TestFactsThroughDispatcher(t *testing.T) {
	root := t.TempDir()
	handlers := NewActionHandlers(actions.Deps{
		Node:     nodeio.New(root),
		Host:     "node-a",
		ToolsDir: filepath.Join(root, "tools"),
	})
	journal := NewMemoryJournal()
	disp, err := NewDispatcher(journal, handlers)
	if err != nil {
		t.Fatal(err)
	}
	const actionID = "batch-1/facts"
	payload, err := disp.RunAction(context.Background(), contract.Envelope{
		ActionID: actionID,
		Action:   contract.ActionFacts,
	})
	if err != nil {
		t.Fatalf("facts should execute successfully through the adapter: %v", err)
	}
	if len(payload) == 0 {
		t.Fatal("facts must return a decodable fact set (0 bytes means nothing was reported)")
	}
	facts, err := contract.DecodeResult(contract.ActionFacts, payload)
	if err != nil {
		t.Fatalf("the facts result should be decodable by the contract layer: %v", err)
	}
	if facts == nil {
		t.Fatal("decoded facts are nil")
	}
	// 同时确认这条成功是**落了账**的：回执的依据是本地进度，不是"函数返回了"。
	stated, found, err := journal.Lookup(context.Background(), actionID)
	if err != nil {
		t.Fatal(err)
	}
	if !found || stated.State != contract.StateSucceeded {
		t.Fatalf("after facts runs, the progress journal should hold a succeeded record, got found=%v state=%v", found, stated.State)
	}
}

// TestHandlersRejectWrongArgType 验证参数类型不对时给的是**清朗的错误**，不是 panic。
//
// 这条路径真实存在：Dispatcher 用 contract.DecodeArgs 解出的是各动作自己的 Args 类型，
// 若哪天白名单与实现表串了行，错误必须指向"哪个动作拿到了什么类型"。
func TestHandlersRejectWrongArgType(t *testing.T) {
	handlers := NewActionHandlers(actions.Deps{Node: nodeio.New(t.TempDir())})
	cases := []struct {
		action contract.Action
		args   any
		word   string
	}{
		{contract.ActionPrep, contract.JoinArgs{}, "prep argument type"},
		{contract.ActionJoin, contract.ResetArgs{}, "join argument type"},
		{contract.ActionCutover, contract.VerifyArgs{}, "cutover argument type"},
		{contract.ActionVerify, contract.PrepArgs{}, "verify argument type"},
		{contract.ActionReset, contract.CutoverArgs{}, "reset argument type"},
	}
	for _, tc := range cases {
		_, err := handlers[tc.action](context.Background(), tc.args)
		if err == nil {
			t.Fatalf("%s must fail when given %T", tc.action, tc.args)
		}
		if !strings.Contains(err.Error(), tc.word) {
			t.Fatalf("error should say which action and what type it received, got: %v", err)
		}
	}
}

// TestActionDepsResolveDefaults 验证依赖默认值：真实节点 / 本机 hostname / 默认工作目录。
func TestActionDepsResolveDefaults(t *testing.T) {
	deps, err := ActionDeps{}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if deps.Node == nil || deps.Node.Root != "" {
		t.Fatalf("production default should be a real node (empty Root), got %+v", deps.Node)
	}
	wantHost, _ := os.Hostname()
	if deps.Host != wantHost {
		t.Fatalf("Host default should be the local hostname %q, got %q", wantHost, deps.Host)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".nodeferry", "tools"); deps.ToolsDir != want {
		t.Fatalf("ToolsDir default should expand to %q, got %q", want, deps.ToolsDir)
	}
}

// TestExpandToolsDir 覆盖 `~` 展开的边界。
func TestExpandToolsDir(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in   string
		want string
	}{
		{"/opt/nodeferry/tools", "/opt/nodeferry/tools"}, // absolute path kept as-is: no lookup
		{"~", home},
		{"~/x", filepath.Join(home, "x")},
		{"~/.nodeferry/tools", filepath.Join(home, ".nodeferry", "tools")},
		{"/tmp/~backup", "/tmp/~backup"}, // a ~ in the middle is not a home directory; do not guess
		{"~user/x", "~user/x"},           // do not expand another user's home directory
	}
	for _, tc := range cases {
		got, err := ExpandToolsDir(tc.in)
		if err != nil {
			t.Fatalf("ExpandToolsDir(%q) error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ExpandToolsDir(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := ExpandToolsDir("   "); err == nil {
		t.Fatal("a blank working directory must be an error, not silently become the current directory")
	}
}
