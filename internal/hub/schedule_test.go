package hub

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/schedule"
)

// 未启用：startSchedule 什么都不做，返回 nil done（调用方可无条件 select）。
func TestStartScheduleDisabledIsNoop(t *testing.T) {
	s := &Server{}
	s.cfg.Schedule.Enabled = false
	done, err := s.startSchedule(context.Background())
	if err != nil {
		t.Fatalf("disabled schedule returned error: %v", err)
	}
	if done != nil {
		t.Fatal("disabled schedule returned a done channel, want nil")
	}
}

// act 模式：配置不全（这里缺窗口）时拒绝启动，而不是静默降级或带病运行。
func TestStartScheduleActRequiresValidConfig(t *testing.T) {
	s := &Server{}
	s.cfg.Schedule.Enabled = true
	s.cfg.Schedule.Mode = "act"
	_, err := s.startSchedule(context.Background())
	if err == nil {
		t.Fatal("act with incomplete config accepted, want error")
	}
}

// 未知模式直接拒绝。
func TestStartScheduleRejectsUnknownMode(t *testing.T) {
	s := &Server{}
	s.cfg.Schedule.Enabled = true
	s.cfg.Schedule.Mode = "turbo"
	_, err := s.startSchedule(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unknown mode: err=%v, want 'not supported'", err)
	}
}

// 边界是当天 07:00（配置时区），与评估时刻无关：同一天任意时刻算出的边界相同。
func TestWindowStartBoundaryIsTodayStartNotNow(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	win, err := schedule.NewWindow("07:00", "20:00")
	if err != nil {
		t.Fatal(err)
	}
	b := windowStartBoundary(loc, win)
	want := time.Date(2026, 11, 19, 7, 0, 0, 0, loc)
	for _, now := range []time.Time{
		time.Date(2026, 11, 19, 7, 5, 0, 0, loc),
		time.Date(2026, 11, 19, 15, 0, 0, 0, loc),
		time.Date(2026, 11, 19, 23, 59, 0, 0, loc),
	} {
		if got := b(now); !got.Equal(want) {
			t.Errorf("boundary(%s)=%s, want %s", now, got, want)
		}
	}
}

// 边界按配置时区换算：UTC 时刻应落到同一天的本地 07:00。
func TestWindowStartBoundaryRespectsTimezone(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	win, _ := schedule.NewWindow("07:00", "20:00")
	utcNow := time.Date(2026, 11, 18, 23, 30, 0, 0, time.UTC) // 北京时间 11-19 07:30
	got := windowStartBoundary(loc, win)(utcNow)
	want := time.Date(2026, 11, 19, 7, 0, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("boundary=%s, want %s (local day must come from the configured timezone)", got, want)
	}
}

// 最近已过去的边界：07:00–20:00 之间是当天 07:00；20:00 之后是当天 20:00；
// 00:00–07:00 之间是前一天 20:00。两个边界都要被识别，否则 20:00 的 maas→mlops 无法发起。
func TestNearestPastBoundary(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	win, _ := schedule.NewWindow("07:00", "20:00")
	b := windowBoundaries(loc, win)
	cases := []struct {
		now, want string
	}{
		{"2026-11-20T07:02:00+08:00", "2026-11-20T07:00:00+08:00"},
		{"2026-11-20T15:00:00+08:00", "2026-11-20T07:00:00+08:00"},
		{"2026-11-20T20:01:00+08:00", "2026-11-20T20:00:00+08:00"},
		{"2026-11-20T23:30:00+08:00", "2026-11-20T20:00:00+08:00"},
		{"2026-11-21T03:00:00+08:00", "2026-11-20T20:00:00+08:00"},
	}
	for _, c := range cases {
		got := b(rfc(c.now))
		if !got.Equal(rfc(c.want)) {
			t.Errorf("boundary(%s)=%s, want %s", c.now, got.Format(time.RFC3339), c.want)
		}
	}
}

// 边界方向：07:00 边界 → work；20:00 边界 → off。
func TestBoundaryTargetByBoundaryTime(t *testing.T) {
	if boundaryTargetOf(rfc("2026-11-20T07:00:00+08:00")) != schedule.TargetWork {
		t.Fatal("07:00 boundary must target work (mlops->maas)")
	}
	if boundaryTargetOf(rfc("2026-11-20T20:00:00+08:00")) != schedule.TargetOff {
		t.Fatal("20:00 boundary must target off (maas->mlops)")
	}
}

// rfc 解析 RFC3339 时刻（测试辅助；schedule 包的同名辅助不跨包可见）。
func rfc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}
