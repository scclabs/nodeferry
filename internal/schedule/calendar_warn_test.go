package schedule

import (
	"strings"
	"testing"
	"time"
)

type spyWarnLogger struct {
	warns  int
	last   string
	errors int
}

func (l *spyWarnLogger) Error(msg string, args ...any) { l.errors++ }
func (l *spyWarnLogger) Warn(msg string, args ...any) {
	l.warns++
	l.last = msg
}

func TestCalendarDaysRemainingAndDailyWarn(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	cal, err := ParseCalendar(strings.NewReader("# 覆盖至 2026-12-31\n"), loc)
	if err != nil {
		t.Fatalf("ParseCalendar: %v", err)
	}

	// 剩余 31 天：不告警。
	t31 := time.Date(2026, 11, 30, 10, 0, 0, 0, loc)
	_, days, ok := CalendarDaysRemaining(cal, t31, loc)
	if !ok || days != 31 {
		t.Fatalf("days = %d (ok=%v), want 31", days, ok)
	}
	state := &calendarWarnState{}
	log := &spyWarnLogger{}
	state.check(cal, t31, loc, "/tmp/cal.tsv", log)
	if log.warns != 0 {
		t.Fatalf("expected 0 warns at 31 days remaining, got %d", log.warns)
	}

	// 剩余 30 天：当天告警一次，同一天后续周期不重复刷屏。
	t30a := time.Date(2026, 12, 1, 8, 0, 0, 0, loc)
	t30b := time.Date(2026, 12, 1, 18, 0, 0, 0, loc)
	state.check(cal, t30a, loc, "/tmp/cal.tsv", log)
	state.check(cal, t30b, loc, "/tmp/cal.tsv", log)
	if log.warns != 1 {
		t.Fatalf("expected 1 warn on same day, got %d", log.warns)
	}

	// 跨天（最后一天，days=0）：再告警一次。
	t0 := time.Date(2026, 12, 31, 9, 0, 0, 0, loc)
	state.check(cal, t0, loc, "/tmp/cal.tsv", log)
	if log.warns != 2 {
		t.Fatalf("expected 2 warns after crossing day to last valid day, got %d", log.warns)
	}

	// 已过期（days=-1）：由 guard_failed 接管，不再发临期预警。
	tExpired := time.Date(2027, 1, 1, 9, 0, 0, 0, loc)
	state.check(cal, tExpired, loc, "/tmp/cal.tsv", log)
	if log.warns != 2 {
		t.Fatalf("expected no expiring warn after expiry, got %d", log.warns)
	}
}
