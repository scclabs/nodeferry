package schedule

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSource 只读、线程安全；Facts/Busy 可在测试中切换。
type fakeSource struct {
	mu    sync.Mutex
	facts []NodeFact
	busy  bool
	reads int
}

func (f *fakeSource) Facts() []NodeFact {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return append([]NodeFact(nil), f.facts...)
}

func (f *fakeSource) Busy() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busy
}

type quietLogger struct{}

func (quietLogger) Error(string, ...any) {}

func quietLog() ErrorLogger { return quietLogger{} }

func loopCfg(t *testing.T) LoopConfig {
	t.Helper()
	return LoopConfig{
		Interval:     10 * time.Millisecond,
		Loc:          mustLoc("Asia/Shanghai"),
		Window:       mustWindow("07:00", "20:00"),
		Calendar:     testCal(),
		WorkName:     "maas",
		OffName:      "mlops",
		Nodes:        []string{"n1", "n2"},
		DecisionLog:  filepath.Join(t.TempDir(), "decisions.jsonl"),
		RetentionDay: 90,
		Deadline:     15 * time.Minute,
	}
}

func fixedClock(s string) func() time.Time {
	ts := rfc(s)
	return func() time.Time { return ts }
}

// 启动即评估一次：没有等第一个周期，日志里就已经有一行。
func TestLoopEvaluatesImmediatelyOnStart(t *testing.T) {
	cfg := loopCfg(t)
	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T10:00:00+08:00"), quietLog()) }()
	time.Sleep(25 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("loop returned %v, want nil on ctx cancel", err)
	}
	lines := readLines(t, cfg.DecisionLog)
	if len(lines) < 1 {
		t.Fatal("no decision line written on start")
	}
	if !strings.Contains(lines[0], `"verdict":"converged"`) {
		t.Errorf("first line=%s, want converged (all in maas during work time)", lines[0])
	}
}

// 周期性：间隔内多次评估，每次一行。
func TestLoopWritesOneLinePerTick(t *testing.T) {
	cfg := loopCfg(t)
	src := &fakeSource{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T10:00:00+08:00"), quietLog()) }()
	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done
	if n := len(readLines(t, cfg.DecisionLog)); n < 3 {
		t.Fatalf("lines=%d, want >= 3 over 60ms at 10ms interval", n)
	}
}

// Busy 从 Source 读取并影响结论：有漂移且忙、未到截止 → waiting。
func TestLoopReadsBusyFromSource(t *testing.T) {
	cfg := loopCfg(t)
	cfg.Boundary = func(time.Time) time.Time { return rfc("2026-11-19T07:00:00+08:00") }
	src := &fakeSource{
		busy:  true,
		facts: []NodeFact{{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true}, {Name: "n2", Cluster: "maas", Membership: "assigned", Online: true}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T07:05:00+08:00"), quietLog()) }()
	time.Sleep(15 * time.Millisecond)
	cancel()
	<-done
	lines := readLines(t, cfg.DecisionLog)
	if len(lines) == 0 || !strings.Contains(lines[0], `"verdict":"waiting"`) {
		t.Fatalf("first line=%v, want waiting (drift + busy before deadline)", lines)
	}
}

// 只读契约：循环只读取 Source，不做任何写。这里用 Facts 的调用计数间接验证它确实在读。
func TestLoopOnlyReadsSource(t *testing.T) {
	cfg := loopCfg(t)
	src := &fakeSource{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T10:00:00+08:00"), quietLog()) }()
	time.Sleep(15 * time.Millisecond)
	cancel()
	<-done
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.reads == 0 {
		t.Fatal("source never read")
	}
}

// 非法周期：拒绝启动，不进入忙等。
func TestLoopRejectsNonPositiveInterval(t *testing.T) {
	cfg := loopCfg(t)
	cfg.Interval = 0
	err := Loop(context.Background(), cfg, &fakeSource{}, fixedClock("2026-11-19T10:00:00+08:00"), quietLog())
	if err == nil {
		t.Fatal("zero interval accepted, want error")
	}
}

// 日志写失败只记录，不中止循环：把日志路径指向一个无法写入的位置（目录），循环应照常结束于 ctx。
func TestLoopSurvivesDecisionLogWriteFailure(t *testing.T) {
	cfg := loopCfg(t)
	// 让 DecisionLog 指向一个已存在的目录，AppendEntry 必然失败
	cfg.DecisionLog = t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, &fakeSource{}, fixedClock("2026-11-19T10:00:00+08:00"), quietLog()) }()
	time.Sleep(25 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("write failure stopped the loop: %v", err)
	}
}

// hold 文件存在：每次评估结论为 held，act 模式下即使有漂移也不发起搬动。
func TestLoopHeldWhenHoldFileExists(t *testing.T) {
	cfg := loopCfg(t)
	cfg.HoldFile = filepath.Join(t.TempDir(), "hold")
	if err := os.WriteFile(cfg.HoldFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	o := &orderRec{fired: map[string]bool{}}
	cfg.Boundary = func(time.Time) time.Time { return rfc("2026-11-19T07:00:00+08:00") }
	cfg.BoundaryTarget = func(time.Time) (Target, bool) { return TargetWork, true }
	cfg.ActWait = 15 * time.Minute
	cfg.Ledger = o
	cfg.Mover = o
	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true}, // 漂移
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T07:02:00+08:00"), quietLog()) }()
	time.Sleep(25 * time.Millisecond)
	cancel()
	<-done
	lines := readLines(t, cfg.DecisionLog)
	if len(lines) == 0 || !strings.Contains(lines[0], `"verdict":"held"`) {
		t.Fatalf("first line=%v, want held", lines)
	}
	if len(o.moved) != 0 {
		t.Fatalf("held loop moved nodes: %v", o.moved)
	}
}

// hold 文件删除后：下一次评估恢复（held 只在文件存在时生效）。
func TestHoldFileExistsSemantics(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "hold")
	if held, err := holdFileExists(""); held || err != nil {
		t.Fatalf("empty path -> %v,%v, want false,nil", held, err)
	}
	if held, err := holdFileExists(p); held || err != nil {
		t.Fatalf("missing file -> %v,%v, want false,nil", held, err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if held, err := holdFileExists(p); !held || err != nil {
		t.Fatalf("existing file -> %v,%v, want true,nil", held, err)
	}
	// 目录也算"存在"：hold 是存在性开关，不校验类型（touch 出来的就是普通文件）。
	if held, err := holdFileExists(dir); !held || err != nil {
		t.Fatalf("directory -> %v,%v, want true,nil (existence is the switch)", held, err)
	}
}

// fakeNotifier 记录收到的事件（线程安全：Notify 在循环 goroutine 里被调）。
type fakeNotifier struct {
	mu     sync.Mutex
	events []Event
}

func (f *fakeNotifier) Notify(e Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *fakeNotifier) snapshot() []Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Event(nil), f.events...)
}

// 循环告警 + 去重：guard_failed 在多个周期里只告一次；
// 不告的结论（converged）不产生事件。
func TestLoopNotifiesOncePerVerdict(t *testing.T) {
	cfg := loopCfg(t)
	// 日历过期制造 guard_failed：评估时刻晚于覆盖至（2026-12-31）。
	cfg.Calendar = fakeCal{workdays: map[string]bool{}, coverUntil: at("2026-12-31 23:59")}
	nt := &fakeNotifier{}
	cfg.Notifier = nt
	src := &fakeSource{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// 时刻定在覆盖期之外：2027 年。
	ts := time.Date(2027, 1, 5, 10, 0, 0, 0, mustLoc("Asia/Shanghai"))
	go func() { done <- Loop(ctx, cfg, src, func() time.Time { return ts }, quietLog()) }()
	time.Sleep(35 * time.Millisecond)
	cancel()
	<-done
	events := nt.snapshot()
	if len(events) == 0 {
		t.Fatal("guard_failed never notified")
	}
	if len(events) > 1 {
		t.Fatalf("guard_failed notified %d times over multiple ticks, want 1 (dedup)", len(events))
	}
	if events[0].Verdict != string(VerdictGuardFailed) {
		t.Fatalf("event verdict = %q, want guard_failed", events[0].Verdict)
	}
}

// act 发起被拒：move_failed 事件告出（边界已消耗，人工要接手）。
func TestLoopNotifiesMoveFailed(t *testing.T) {
	cfg := loopCfg(t)
	o := &orderRec{fired: map[string]bool{}, moveErr: errors.New("another batch is running")}
	cfg.Boundary = func(time.Time) time.Time { return rfc("2026-11-19T07:00:00+08:00") }
	cfg.BoundaryTarget = func(time.Time) (Target, bool) { return TargetWork, true }
	cfg.ActWait = 15 * time.Minute
	cfg.Ledger = o
	cfg.Mover = o
	nt := &fakeNotifier{}
	cfg.Notifier = nt
	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true}, // 漂移
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T07:02:00+08:00"), quietLog()) }()
	time.Sleep(25 * time.Millisecond)
	cancel()
	<-done
	events := nt.snapshot()
	if len(events) == 0 || events[0].Verdict != string(VerdictMoveFailed) {
		t.Fatalf("events = %+v, want one move_failed", events)
	}
	if !strings.Contains(events[0].Reason, "another batch is running") {
		t.Fatalf("reason = %q, want the rejection cause inside", events[0].Reason)
	}
}

// act 发起成功：moved 事件告出。
func TestLoopNotifiesMoved(t *testing.T) {
	cfg := loopCfg(t)
	o := &orderRec{fired: map[string]bool{}}
	cfg.Boundary = func(time.Time) time.Time { return rfc("2026-11-19T07:00:00+08:00") }
	cfg.BoundaryTarget = func(time.Time) (Target, bool) { return TargetWork, true }
	cfg.ActWait = 15 * time.Minute
	cfg.Ledger = o
	cfg.Mover = o
	nt := &fakeNotifier{}
	cfg.Notifier = nt
	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true}, // 漂移
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T07:02:00+08:00"), quietLog()) }()
	time.Sleep(25 * time.Millisecond)
	cancel()
	<-done
	events := nt.snapshot()
	if len(events) != 1 || events[0].Verdict != string(VerdictMoved) {
		t.Fatalf("events = %+v, want exactly one moved", events)
	}
	if !strings.Contains(events[0].Reason, "n1") {
		t.Fatalf("reason = %q, want the moved node inside", events[0].Reason)
	}
}
