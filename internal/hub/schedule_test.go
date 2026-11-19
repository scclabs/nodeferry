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

// act 模式尚未实现：必须拒绝启动，而不是静默降级成 observe。
func TestStartScheduleRejectsActMode(t *testing.T) {
	s := &Server{}
	s.cfg.Schedule.Enabled = true
	s.cfg.Schedule.Mode = "act"
	_, err := s.startSchedule(context.Background())
	if err == nil {
		t.Fatal("act mode accepted, want error (act is not implemented)")
	}
	if !strings.Contains(err.Error(), "not implemented") {
		t.Errorf("error=%v, want it to say act is not implemented", err)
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
