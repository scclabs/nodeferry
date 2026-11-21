package hub

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/rolecfg"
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

// 最近已过去的边界：07:00–20:00 之间是当天 07:00；20:00 之后是当天 20:00；
// 00:00–07:00 之间是前一天 20:00。两个边界都要被识别，否则 20:00 的 maas→mlops 无法发起。
// 边界按配置时区换算：UTC 时刻换算后仍落到本地边界（07:30 北京时间 → 当天 07:00）。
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
	// 边界按配置时区换算：UTC 23:30（=北京 07:30）算出的边界仍是北京当天 07:00，
	// 而不是按 UTC 日期取的边界。
	utcNow := time.Date(2026, 11, 18, 23, 30, 0, 0, time.UTC)
	if got := b(utcNow); !got.Equal(rfc("2026-11-19T07:00:00+08:00")) {
		t.Fatalf("boundary(UTC %s)=%s, want 2026-11-19T07:00:00+08:00 (local day from the configured timezone)", utcNow, got.Format(time.RFC3339))
	}
}

// 边界方向由窗口配置决定（不写死 7 点）：起点 → work，终点 → off，
// 两者都不是的边界（窗口被改、跨天）方向不明，不得发起。
func TestBoundaryTargetByBoundaryTime(t *testing.T) {
	win, err := schedule.NewWindow("07:00", "20:00")
	if err != nil {
		t.Fatal(err)
	}
	of := boundaryTargetOf(win)
	if tgt, ok := of(rfc("2026-11-20T07:00:00+08:00")); !ok || tgt != schedule.TargetWork {
		t.Fatalf("07:00 boundary -> %q,%v, want work (mlops->maas)", tgt, ok)
	}
	if tgt, ok := of(rfc("2026-11-20T20:00:00+08:00")); !ok || tgt != schedule.TargetOff {
		t.Fatalf("20:00 boundary -> %q,%v, want off (maas->mlops)", tgt, ok)
	}
	if _, ok := of(rfc("2026-11-20T12:00:00+08:00")); ok {
		t.Fatal("12:00 boundary is not a window edge, direction must be unknown")
	}
}

// 窗口起点改成 06:00（配置项，不写死）：06:00 边界必须判为 work 方向，
// 否则起点边界永远静默不发起（此前 boundaryTargetOf 写死 Hour()==7 的缺陷）。
func TestBoundaryTargetNonDefaultWindowStart(t *testing.T) {
	win, err := schedule.NewWindow("06:00", "20:00")
	if err != nil {
		t.Fatal(err)
	}
	of := boundaryTargetOf(win)
	if tgt, ok := of(rfc("2026-11-20T06:00:00+08:00")); !ok || tgt != schedule.TargetWork {
		t.Fatalf("06:00 boundary -> %q,%v, want work", tgt, ok)
	}
	if tgt, ok := of(rfc("2026-11-20T20:00:00+08:00")); !ok || tgt != schedule.TargetOff {
		t.Fatalf("20:00 boundary -> %q,%v, want off", tgt, ok)
	}
}

// 保护期判定：窗口两侧（前提前量、后截止窗）都拦人工批次，窗口中段放行。
// prev/next 双查是关键：只查下一个会把"刚过边界的截止窗口"漏掉（07:10 时
// next 已是 20:00，但 07:00 那批的截止 07:15 还没到，锁仍该留给调度器）。
func TestBoundaryProtect(t *testing.T) {
	protectedCfg := func() rolecfg.Schedule {
		return rolecfg.Schedule{
			Enabled:      true,
			Timezone:     "Asia/Shanghai",
			Window:       rolecfg.ScheduleWindow{Start: "07:00", End: "20:00"},
			ProtectLead:  rolecfg.Duration(15 * time.Minute),
			DeadlineWait: rolecfg.Duration(15 * time.Minute),
		}
	}
	at := func(s string) *Server {
		cfg := protectedCfg()
		ts := rfc(s)
		srv := &Server{now: func() time.Time { return ts }}
		srv.cfg.Schedule = cfg
		return srv
	}
	cases := []struct {
		now, want string // want: "protected" 或 ""（放行）
	}{
		{"2026-11-20T06:50:00+08:00", "protected"}, // 07:00 边界前提前量内
		{"2026-11-20T07:05:00+08:00", "protected"}, // 07:00 边界后截止窗内（prev 侧）
		{"2026-11-20T07:15:01+08:00", ""},          // 截止已过，窗口中段放行
		{"2026-11-20T12:00:00+08:00", ""},          // 窗口中段
		{"2026-11-20T19:50:00+08:00", "protected"}, // 20:00 边界前提前量内
		{"2026-11-20T20:10:00+08:00", "protected"}, // 20:00 边界后截止窗内
		{"2026-11-20T23:00:00+08:00", ""},          // 夜间：明天 07:00 的提前量未到
		{"2026-11-21T03:00:00+08:00", ""},          // 凌晨：昨 20:00 截止已过、今 07:00 提前量未到
		{"2026-11-21T06:45:00+08:00", "protected"}, // 次日 07:00 边界前提前量起点
	}
	for _, c := range cases {
		s := at(c.now)
		got := s.boundaryProtect(context.Background())
		if c.want == "protected" && got == "" {
			t.Errorf("boundaryProtect(%s) = \"\", want protection", c.now)
		}
		if c.want == "" && got != "" {
			t.Errorf("boundaryProtect(%s) = %q, want pass", c.now, got)
		}
	}

	// 未启用：恒放行，即使时刻落在默认窗口的保护期里。
	s := at("2026-11-20T06:50:00+08:00")
	s.cfg.Schedule.Enabled = false
	if got := s.boundaryProtect(context.Background()); got != "" {
		t.Errorf("disabled schedule rejected manual batch: %q", got)
	}

	// 调度器自己的提交：即使在保护期内也放行（否则自我封锁）。
	s = at("2026-11-20T06:50:00+08:00")
	if got := s.boundaryProtect(withScheduler(context.Background())); got != "" {
		t.Errorf("scheduler submission rejected inside protection: %q", got)
	}

	// 时区非法：fail closed，宁可拒人工批次也不带着算不出的保护期放行。
	s = at("2026-11-20T12:00:00+08:00")
	s.cfg.Schedule.Timezone = "Not/AZone"
	if got := s.boundaryProtect(context.Background()); got == "" {
		t.Error("invalid timezone passed, want refusal (fail closed)")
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
