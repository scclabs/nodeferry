package schedule

import (
	"errors"
	"testing"
	"time"
)

var shanghai = mustLoc("Asia/Shanghai")

func mustLoc(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// fakeCal 是测试用日历：列出的日期是工作日，其余是非工作日（周末、节假日）；
// coverUntil 之后的查询返回 ErrCalendarExpired。
type fakeCal struct {
	workdays   map[string]bool
	coverUntil time.Time
}

func (c fakeCal) IsWorkday(day time.Time) (bool, error) {
	if day.After(c.coverUntil) {
		return false, ErrCalendarExpired
	}
	return c.workdays[day.Format("2006-01-02")], nil
}

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, shanghai)
	if err != nil {
		panic(err)
	}
	return t
}

var win = mustWindow("07:00", "20:00")

func mustWindow(s, e string) Window {
	w, err := NewWindow(s, e)
	if err != nil {
		panic(err)
	}
	return w
}

// 2026-11-19 是周四（工作日）；11-21 周六；11-22 周日。
// 2026-10-01 国庆假期：列为非工作日（即使是周四）。
// 2026-10-10 是调休补班（周六）：列为工作日。
func testCal() fakeCal {
	return fakeCal{
		workdays: map[string]bool{
			"2026-11-19": true, // 周四
			"2026-10-10": true, // 周六调休补班
		},
		coverUntil: at("2026-12-31 23:59"),
	}
}

func TestNewWindowParsesAndRejects(t *testing.T) {
	if w, err := NewWindow("07:00", "20:00"); err != nil || w.StartMin != 420 || w.EndMin != 1200 {
		t.Fatalf("07:00–20:00 should parse to 420/1200: %+v %v", w, err)
	}
	for _, bad := range [][2]string{
		{"7:00", "20:00"},  // 不补零
		{"25:00", "26:00"}, // 越界
		{"20:00", "07:00"}, // 跨午夜 / 倒序
		{"07:00", "07:00"}, // 空窗口
		{"07:0x", "20:00"}, // 非数字
	} {
		if _, err := NewWindow(bad[0], bad[1]); err == nil {
			t.Errorf("NewWindow(%q,%q) should be rejected", bad[0], bad[1])
		}
	}
}

// 提案 §八判据 1：窗口两端。07:00 整在内，20:00 整不在内。
func TestDesiredWindowBoundaries(t *testing.T) {
	cal := testCal()
	cases := map[string]Target{
		"2026-11-19 06:59": TargetOff,
		"2026-11-19 07:00": TargetWork,
		"2026-11-19 19:59": TargetWork,
		"2026-11-19 20:00": TargetOff,
	}
	for ts, want := range cases {
		got, err := Desired(at(ts), shanghai, win, cal)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", ts, err)
		}
		if got != want {
			t.Errorf("%s: got %s, want %s", ts, got, want)
		}
	}
}

// 周末、法定节假日：整天 off，即使落在窗口时段内。
func TestDesiredWeekendAndHolidayAreOff(t *testing.T) {
	cal := testCal()
	for _, ts := range []string{"2026-11-21 12:00", "2026-11-22 12:00", "2026-10-01 12:00"} {
		got, err := Desired(at(ts), shanghai, win, cal)
		if err != nil || got != TargetOff {
			t.Errorf("%s: want off on non-workday, got %s err=%v", ts, got, err)
		}
	}
}

// 调休补班：周六工作日，窗口内应为 work。
func TestDesiredMakeupWorkdayIsWork(t *testing.T) {
	got, err := Desired(at("2026-10-10 12:00"), shanghai, win, testCal())
	if err != nil || got != TargetWork {
		t.Fatalf("调休补班周六窗口内应为 work: got %s err=%v", got, err)
	}
}

// 日历过期：不得猜测，必须返回错误。
func TestDesiredCalendarExpiredIsAnError(t *testing.T) {
	cal := fakeCal{workdays: map[string]bool{}, coverUntil: at("2026-12-31 23:59")}
	_, err := Desired(at("2027-01-04 10:00"), shanghai, win, cal)
	if !errors.Is(err, ErrCalendarExpired) {
		t.Fatalf("expired calendar must surface ErrCalendarExpired, got %v", err)
	}
}

// 时区：同一绝对时刻，按配置时区判定。UTC 23:30 = 上海次日 07:30。
func TestDesiredUsesConfiguredTimezone(t *testing.T) {
	utc := time.Date(2026, 11, 18, 23, 30, 0, 0, time.UTC) // 上海 11-19 07:30，周四
	got, err := Desired(utc, shanghai, win, testCal())
	if err != nil || got != TargetWork {
		t.Fatalf("UTC 23:30 should be 上海 07:30 工作日 → work, got %s err=%v", got, err)
	}
	// 同一时刻若按 UTC 判定则是 23:30（非窗口），说明时区确实生效。
	if win.Contains(utc) {
		t.Fatal("window must be evaluated in the configured zone, not UTC")
	}
}

// 窗口可配置：改成 08:00–19:00 后，07:30 应为 off。窗口不写死。
func TestDesiredWindowIsConfigurable(t *testing.T) {
	w := mustWindow("08:00", "19:00")
	got, err := Desired(at("2026-11-19 07:30"), shanghai, w, testCal())
	if err != nil || got != TargetOff {
		t.Fatalf("with 08:00–19:00, 07:30 should be off: got %s err=%v", got, err)
	}
}

func TestDeadlineAndProtectedWithConfiguredDurations(t *testing.T) {
	boundary := at("2026-11-19 07:00")
	lead, wait := 15*time.Minute, 15*time.Minute

	if d := Deadline(boundary, wait); !d.Equal(at("2026-11-19 07:15")) {
		t.Fatalf("deadline should be 07:15, got %s", d)
	}
	cases := map[string]bool{
		"2026-11-19 06:44": false, // 保护期前一分钟
		"2026-11-19 06:45": true,  // 保护期起点
		"2026-11-19 07:00": true,
		"2026-11-19 07:14": true,
		"2026-11-19 07:15": false, // 截止时刻起不再保护（左闭右开）
	}
	for ts, want := range cases {
		if got := Protected(at(ts), boundary, lead, wait); got != want {
			t.Errorf("Protected(%s) = %v, want %v", ts, got, want)
		}
	}
}

// 守卫优先级：任一守卫不过即停止，哪怕有漂移且空闲。
func TestDecideGuardsStopFirst(t *testing.T) {
	cases := []struct {
		name string
		in   Input
		want Verdict
	}{
		{"disabled", Input{Enabled: false, Drifted: true}, VerdictDisabled},
		{"held", Input{Enabled: true, Held: true, Drifted: true}, VerdictHeld},
		{"guard failed", Input{Enabled: true, GuardErr: errors.New("calendar"), Drifted: true}, VerdictGuardFailed},
		{"held beats guard", Input{Enabled: true, Held: true, GuardErr: errors.New("x"), Drifted: true}, VerdictHeld},
		{"disabled beats held", Input{Enabled: false, Held: true}, VerdictDisabled},
	}
	for _, c := range cases {
		if got := Decide(c.in); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestDecideConvergedWhenNoDrift(t *testing.T) {
	if got := Decide(Input{Enabled: true}); got != VerdictConverged {
		t.Fatalf("no drift should be converged, got %s", got)
	}
}

func TestDecideActWhenDriftedAndIdle(t *testing.T) {
	if got := Decide(Input{Enabled: true, Drifted: true}); got != VerdictAct {
		t.Fatalf("drift + idle should act, got %s", got)
	}
}

// busy 的截止行为：未超截止 → waiting；超截止 → deadline_miss。不排队、不抢占。
func TestDecideBusyWaitsThenMissesDeadline(t *testing.T) {
	deadline := at("2026-11-19 07:15")
	before := Input{Enabled: true, Drifted: true, Busy: true, Now: at("2026-11-19 07:10"), Deadline: deadline}
	if got := Decide(before); got != VerdictWaiting {
		t.Fatalf("busy before deadline should wait, got %s", got)
	}
	// 恰好在截止时刻：视为已超截止（与 Protected 的左闭右开保持一致：07:15 不再允许）。
	atDeadline := before
	atDeadline.Now = deadline
	if got := Decide(atDeadline); got != VerdictDeadlineMiss {
		t.Fatalf("busy at deadline should miss, got %s", got)
	}
	after := before
	after.Now = at("2026-11-19 07:20")
	if got := Decide(after); got != VerdictDeadlineMiss {
		t.Fatalf("busy after deadline should miss, got %s", got)
	}
}

// 没有漂移时，即使 busy 也应是 converged：收敛与批次占用无关。
func TestDecideConvergedEvenIfBusy(t *testing.T) {
	in := Input{Enabled: true, Busy: true, Drifted: false, Now: at("2026-11-19 07:20"), Deadline: at("2026-11-19 07:15")}
	if got := Decide(in); got != VerdictConverged {
		t.Fatalf("no drift must be converged regardless of busy, got %s", got)
	}
}

// 零值 Deadline 表示无截止：busy 只能是 waiting，不能误报 deadline_miss。
func TestDecideZeroDeadlineNeverMisses(t *testing.T) {
	in := Input{Enabled: true, Drifted: true, Busy: true, Now: at("2026-11-19 09:00")}
	if got := Decide(in); got != VerdictWaiting {
		t.Fatalf("zero deadline should never miss, got %s", got)
	}
}

// 离线节点判定：
//   - 同时存在在线漂移节点且不忙 → act（只搬在线漂移节点，离线节点由 Evaluate 隔离）；
//   - 无在线漂移但存在离线节点 → 不得返回 converged；未超截止或无截止为 waiting，超截止为 deadline_miss。
func TestDecideOfflineBehavior(t *testing.T) {
	deadline := at("2026-11-19 07:15")
	if got := Decide(Input{Enabled: true, Drifted: true, Offline: true, Now: at("2026-11-19 07:05"), Deadline: deadline}); got != VerdictAct {
		t.Fatalf("drifted+offline+idle should act, got %s", got)
	}
	if got := Decide(Input{Enabled: true, Drifted: false, Offline: true, Now: at("2026-11-19 07:05"), Deadline: deadline}); got != VerdictWaiting {
		t.Fatalf("offline before deadline should wait, got %s", got)
	}
	if got := Decide(Input{Enabled: true, Drifted: false, Offline: true, Now: deadline, Deadline: deadline}); got != VerdictDeadlineMiss {
		t.Fatalf("offline at deadline should miss, got %s", got)
	}
	if got := Decide(Input{Enabled: true, Drifted: false, Offline: true, Now: at("2026-11-19 09:00")}); got != VerdictWaiting {
		t.Fatalf("offline with zero deadline should wait, got %s", got)
	}
}
