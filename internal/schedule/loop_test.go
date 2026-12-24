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

// 状态翻转去重：guard_failed 连续多轮只告 1 次 → 恢复 converged（不告）→ 再次 guard_failed 必须再告第 2 次。
func TestLoopGuardFailedRealertsAfterRecovery(t *testing.T) {
	cfg := loopCfg(t)
	nt := &fakeNotifier{}
	cfg.Notifier = nt
	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}
	dedup := &Dedup{}

	// 2027-01-05 超出 testCal 覆盖期 → guard_failed，连续 4 轮只告 1 次。
	expired := fixedClock("2027-01-05T10:00:00+08:00")
	for i := 0; i < 4; i++ {
		tick(cfg, src, dedup, expired, quietLog())
	}
	if got := nt.snapshot(); len(got) != 1 || got[0].Verdict != string(VerdictGuardFailed) {
		t.Fatalf("after repeated guard_failed: events = %+v, want 1 guard_failed", got)
	}

	// 回到覆盖期内（2026-11-19 工作时段，节点已在 maas）→ converged，不告警。
	covered := fixedClock("2026-11-19T10:00:00+08:00")
	for i := 0; i < 2; i++ {
		tick(cfg, src, dedup, covered, quietLog())
	}
	if got := nt.snapshot(); len(got) != 1 {
		t.Fatalf("after converged recovery: events = %+v, want still 1", got)
	}

	// 再次进入 guard_failed → 状态翻转，必须再告第 2 次，且后续重复周期只告这一次。
	for i := 0; i < 3; i++ {
		tick(cfg, src, dedup, expired, quietLog())
	}
	got := nt.snapshot()
	if len(got) != 2 {
		t.Fatalf("after second guard_failed episode: got %d events (%+v), want 2", len(got), got)
	}
	if got[0].Verdict != string(VerdictGuardFailed) || got[1].Verdict != string(VerdictGuardFailed) {
		t.Fatalf("events = %+v, want two guard_failed", got)
	}
}

// act 模式跨两个时间窗边界：边界 1 moved → 中间 converged → 边界 2 moved，
// 两次 moved 都必须通知，且不产生多余通知。
func TestLoopActNotifiesMovedAcrossBoundaries(t *testing.T) {
	cfg := loopCfg(t)
	o := &orderRec{fired: map[string]bool{}}
	morning := rfc("2026-11-19T07:00:00+08:00")
	evening := rfc("2026-11-19T20:00:00+08:00")
	cfg.Boundary = func(now time.Time) time.Time {
		if !now.Before(evening) {
			return evening
		}
		return morning
	}
	cfg.BoundaryTarget = func(b time.Time) (Target, bool) {
		if b.Equal(morning) {
			return TargetWork, true
		}
		if b.Equal(evening) {
			return TargetOff, true
		}
		return "", false
	}
	cfg.ActWait = 15 * time.Minute
	cfg.Ledger = o
	cfg.Mover = o
	nt := &fakeNotifier{}
	cfg.Notifier = nt
	dedup := &Dedup{}

	// 边界 1（07:02）：节点在 mlops，应搬向 maas → moved #1。
	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}
	tick(cfg, src, dedup, fixedClock("2026-11-19T07:02:00+08:00"), quietLog())

	// 白天（10:00）：节点已全部在 maas → converged，不产生通知。
	src.mu.Lock()
	src.facts = []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}
	src.mu.Unlock()
	tick(cfg, src, dedup, fixedClock("2026-11-19T10:00:00+08:00"), quietLog())
	tick(cfg, src, dedup, fixedClock("2026-11-19T15:00:00+08:00"), quietLog())

	// 边界 2（20:02）：节点仍在 maas，应搬向 mlops → moved #2。
	tick(cfg, src, dedup, fixedClock("2026-11-19T20:02:00+08:00"), quietLog())

	// 晚上（20:10）：已迁回 mlops → converged，不产生多余通知。
	src.mu.Lock()
	src.facts = []NodeFact{
		{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "mlops", Membership: "assigned", Online: true},
	}
	src.mu.Unlock()
	tick(cfg, src, dedup, fixedClock("2026-11-19T20:10:00+08:00"), quietLog())

	got := nt.snapshot()
	if len(got) != 2 {
		t.Fatalf("events = %+v (len=%d), want exactly 2 moved notifications", got, len(got))
	}
	if got[0].Verdict != string(VerdictMoved) || !strings.Contains(got[0].Reason, "07:00") {
		t.Fatalf("event[0] = %+v, want moved for 07:00 boundary", got[0])
	}
	if got[1].Verdict != string(VerdictMoved) || !strings.Contains(got[1].Reason, "20:00") {
		t.Fatalf("event[1] = %+v, want moved for 20:00 boundary", got[1])
	}
}

// act 模式跨两个时间窗边界连续失败：边界 1 move_failed → 中间安静评估周期（已 fired 的 act 或 converged）→
// 边界 2 move_failed，两次失败都必须告警。
func TestLoopActNotifiesMoveFailedAcrossBoundaries(t *testing.T) {
	morning := rfc("2026-11-19T07:00:00+08:00")
	evening := rfc("2026-11-19T20:00:00+08:00")

	cases := []struct {
		name              string
		convergeInBetween bool // false: 节点保持漂移，中间周期是已 fired 的 act；true: 中间恢复 converged
	}{
		{name: "intermediate_act_already_fired", convergeInBetween: false},
		{name: "intermediate_converged", convergeInBetween: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loopCfg(t)
			o := &orderRec{fired: map[string]bool{}, moveErr: errors.New("another batch is running")}
			cfg.Boundary = func(now time.Time) time.Time {
				if !now.Before(evening) {
					return evening
				}
				return morning
			}
			cfg.BoundaryTarget = func(b time.Time) (Target, bool) {
				if b.Equal(morning) {
					return TargetWork, true
				}
				if b.Equal(evening) {
					return TargetOff, true
				}
				return "", false
			}
			cfg.ActWait = 15 * time.Minute
			cfg.Ledger = o
			cfg.Mover = o
			nt := &fakeNotifier{}
			cfg.Notifier = nt
			dedup := &Dedup{}

			// 边界 1（07:02）：n1 漂移在 mlops，提交被拒 → move_failed #1。
			src := &fakeSource{facts: []NodeFact{
				{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true},
				{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
			}}
			tick(cfg, src, dedup, fixedClock("2026-11-19T07:02:00+08:00"), quietLog())

			// 中间评估周期（07:05）：已 fired 的 act 或人工恢复后的 converged，均不发新告警。
			if tc.convergeInBetween {
				src.mu.Lock()
				src.facts = []NodeFact{
					{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
					{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
				}
				src.mu.Unlock()
			}
			tick(cfg, src, dedup, fixedClock("2026-11-19T07:05:00+08:00"), quietLog())

			// 边界 2（20:02）：n2 在 maas（期望 mlops），再次提交被拒 → move_failed #2。
			tick(cfg, src, dedup, fixedClock("2026-11-19T20:02:00+08:00"), quietLog())
			// 边界 2 同窗口后续评估（20:05）：已 fired，不重复告警。
			tick(cfg, src, dedup, fixedClock("2026-11-19T20:05:00+08:00"), quietLog())

			got := nt.snapshot()
			if len(got) != 2 {
				t.Fatalf("events = %+v (len=%d), want exactly 2 move_failed notifications", got, len(got))
			}
			if got[0].Verdict != string(VerdictMoveFailed) || !strings.Contains(got[0].Reason, "07:00") {
				t.Fatalf("event[0] = %+v, want move_failed for 07:00 boundary", got[0])
			}
			if got[1].Verdict != string(VerdictMoveFailed) || !strings.Contains(got[1].Reason, "20:00") {
				t.Fatalf("event[1] = %+v, want move_failed for 20:00 boundary", got[1])
			}
		})
	}
}

// 部分离线不连坐：7 台在线漂移 + 1 台离线时，Mover.Move 只接收 7 台在线漂移节点，
// 离线节点被隔离在外，不导致整批被拒。
func TestLoopPartialOfflineMovesOnlyOnlineDriftedNodes(t *testing.T) {
	cfg := loopCfg(t)
	cfg.Nodes = []string{"n1", "n2", "n3", "n4", "n5", "n6", "n7", "n8"}
	boundary := rfc("2026-11-19T07:00:00+08:00")
	o := &orderRec{fired: map[string]bool{}}
	cfg.Boundary = func(time.Time) time.Time { return boundary }
	cfg.BoundaryTarget = func(time.Time) (Target, bool) { return TargetWork, true }
	cfg.ActWait = 15 * time.Minute
	cfg.Ledger = o
	cfg.Mover = o
	nt := &fakeNotifier{}
	cfg.Notifier = nt

	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n3", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n4", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n5", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n6", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n7", Cluster: "mlops", Membership: "assigned", Online: true},
		{Name: "n8", Cluster: "mlops", Membership: "assigned", Online: false},
	}}

	dedup := &Dedup{}
	tick(cfg, src, dedup, fixedClock("2026-11-19T07:02:00+08:00"), quietLog())

	o.mu.Lock()
	moved := append([][]string(nil), o.moved...)
	o.mu.Unlock()
	if len(moved) != 1 {
		t.Fatalf("move count=%d, want 1", len(moved))
	}
	want := []string{"n1", "n2", "n3", "n4", "n5", "n6", "n7"}
	if strings.Join(moved[0], ",") != strings.Join(want, ",") {
		t.Fatalf("moved nodes=%v, want %v (offline n8 must be excluded)", moved[0], want)
	}
	lines := readLines(t, cfg.DecisionLog)
	if len(lines) != 1 || !strings.Contains(lines[0], `"verdict":"act"`) || !strings.Contains(lines[0], `"verdict":"offline"`) {
		t.Fatalf("decision line=%v, want act with offline row for n8", lines)
	}
	events := nt.snapshot()
	if len(events) != 1 || events[0].Verdict != string(VerdictMoved) {
		t.Fatalf("events=%+v, want one moved event", events)
	}
	if strings.Contains(events[0].Reason, "n8") {
		t.Fatalf("moved event unexpectedly mentions offline node n8: %q", events[0].Reason)
	}
}

// 全离线不空耗 .fired 且重连可补搬：边界窗口刚开时唯一漂移节点离线，
// 评估结论为 waiting、不调 Mover.Move、不写账本；窗口内节点重连后下一轮立即搬运并记账。
func TestLoopAllDriftedOfflineDoesNotWasteFiredAndRecoversOnReconnect(t *testing.T) {
	cfg := loopCfg(t)
	boundary := rfc("2026-11-19T07:00:00+08:00")
	ledger := NewFiredLedger(filepath.Join(t.TempDir(), "decisions.fired"))
	o := &orderRec{fired: map[string]bool{}}
	cfg.Boundary = func(time.Time) time.Time { return boundary }
	cfg.BoundaryTarget = func(time.Time) (Target, bool) { return TargetWork, true }
	cfg.ActWait = 15 * time.Minute
	cfg.Ledger = ledger
	cfg.Mover = o
	nt := &fakeNotifier{}
	cfg.Notifier = nt
	dedup := &Dedup{}

	// 07:01：n1 已在位，唯一漂移节点 n2 离线 → waiting，不搬、不写 .fired。
	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "mlops", Membership: "assigned", Online: false},
	}}
	tick(cfg, src, dedup, fixedClock("2026-11-19T07:01:00+08:00"), quietLog())

	fired, err := ledger.Has(boundary)
	if err != nil {
		t.Fatal(err)
	}
	if fired {
		t.Fatal("ledger was marked while the only drifted node was offline")
	}
	if len(o.moved) != 0 {
		t.Fatalf("moved=%v while node was offline, want none", o.moved)
	}
	if lines := readLines(t, cfg.DecisionLog); len(lines) != 1 || !strings.Contains(lines[0], `"verdict":"waiting"`) {
		t.Fatalf("first tick line=%v, want waiting", lines)
	}

	// 07:05（仍在 ActWait 15m 内）：n2 重连上线 → 下一轮立即触发 Mover.Move 并写 .fired。
	src.mu.Lock()
	src.facts = []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "mlops", Membership: "assigned", Online: true},
	}
	src.mu.Unlock()
	tick(cfg, src, dedup, fixedClock("2026-11-19T07:05:00+08:00"), quietLog())

	fired, err = ledger.Has(boundary)
	if err != nil {
		t.Fatal(err)
	}
	if !fired {
		t.Fatal("ledger was not marked after reconnected node moved")
	}
	if len(o.moved) != 1 || len(o.moved[0]) != 1 || o.moved[0][0] != "n2" {
		t.Fatalf("moved=%v, want [[n2]]", o.moved)
	}
	events := nt.snapshot()
	if len(events) != 1 || events[0].Verdict != string(VerdictMoved) {
		t.Fatalf("events=%+v, want one moved event after reconnect", events)
	}
}

// 离线持续到超截止报 deadline_miss：在线节点均已 in_place，但有 1 台受控节点一直离线；
// 窗口内保持 waiting（不谎报 converged），超截止后翻转为 deadline_miss 并触发一次告警。
func TestLoopOfflinePastDeadlineReportsDeadlineMissOnce(t *testing.T) {
	cfg := loopCfg(t)
	boundary := rfc("2026-11-19T07:00:00+08:00")
	cfg.Boundary = func(time.Time) time.Time { return boundary }
	cfg.Deadline = 15 * time.Minute
	nt := &fakeNotifier{}
	cfg.Notifier = nt
	dedup := &Dedup{}

	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: false},
	}}

	// 窗口内（07:05）：waiting，不告警，不得谎报 converged。
	tick(cfg, src, dedup, fixedClock("2026-11-19T07:05:00+08:00"), quietLog())
	lines := readLines(t, cfg.DecisionLog)
	if len(lines) != 1 || !strings.Contains(lines[0], `"verdict":"waiting"`) {
		t.Fatalf("before deadline line=%v, want waiting", lines)
	}
	if got := nt.snapshot(); len(got) != 0 {
		t.Fatalf("unexpected notification before deadline: %+v", got)
	}

	// 超过截止（07:15、07:16）：翻转为 deadline_miss，连续周期去重只告一次。
	tick(cfg, src, dedup, fixedClock("2026-11-19T07:15:00+08:00"), quietLog())
	tick(cfg, src, dedup, fixedClock("2026-11-19T07:16:00+08:00"), quietLog())

	lines = readLines(t, cfg.DecisionLog)
	if len(lines) != 3 || !strings.Contains(lines[1], `"verdict":"deadline_miss"`) || !strings.Contains(lines[2], `"verdict":"deadline_miss"`) {
		t.Fatalf("after deadline lines=%v, want deadline_miss", lines)
	}
	events := nt.snapshot()
	if len(events) != 1 || events[0].Verdict != string(VerdictDeadlineMiss) {
		t.Fatalf("events=%+v, want exactly one deadline_miss notification", events)
	}
}
