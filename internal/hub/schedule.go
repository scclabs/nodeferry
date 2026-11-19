package hub

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/schedule"
)

// scheduleSource 把 hub 的实时视图适配为 schedule.Source（只读）。
//
// 归属与 Status 同源：用 contract.DeriveMembership，避免调度与 status 对同一台机器
// 得出两个不同的集群。Busy 取批次运行表，与 Status 的批次视图同源。
type scheduleSource struct {
	s *Server
}

// Facts 返回当前节点事实快照。
func (src scheduleSource) Facts() []schedule.NodeFact {
	views := src.s.sessions.views()
	out := make([]schedule.NodeFact, 0, len(views))
	for _, v := range views {
		m := contract.DeriveMembership(v.Identity, src.s.reg)
		out = append(out, schedule.NodeFact{
			Name:       v.Name,
			Cluster:    m.Cluster,
			Membership: string(m.State),
			Online:     v.Online,
		})
	}
	return out
}

// Busy 报告 hub 此刻是否有批次在跑。observe 只读这个结论，不占用批次锁。
func (src scheduleSource) Busy() bool {
	return src.s.batches.running()
}

// startSchedule 在 schedule.enabled 为 true 时启动评估循环，返回的 done 在循环退出后关闭。
//
// 关闭（未启用）时直接返回 nil done，调用方可以无条件 select 它。
// 模式只允许 observe：act 尚未实现，这里拒绝启动而不是静默降级成 observe。
func (s *Server) startSchedule(ctx context.Context) (<-chan struct{}, error) {
	cfg := s.cfg.Schedule
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.Mode != "observe" {
		return nil, fmt.Errorf("schedule.mode %q is not implemented yet: only %q can run", cfg.Mode, "observe")
	}
	loc, err := cfg.Location()
	if err != nil {
		return nil, err
	}
	win, err := cfg.WindowRange()
	if err != nil {
		return nil, err
	}
	calFile, err := os.Open(cfg.Calendar)
	if err != nil {
		return nil, fmt.Errorf("schedule.calendar: %w", err)
	}
	cal, err := schedule.ParseCalendar(calFile, loc)
	_ = calFile.Close()
	if err != nil {
		return nil, fmt.Errorf("schedule.calendar: %w", err)
	}
	listFile, err := os.Open(cfg.Nodes)
	if err != nil {
		return nil, fmt.Errorf("schedule.nodes: %w", err)
	}
	nodes, err := schedule.ParseNodeList(listFile)
	_ = listFile.Close()
	if err != nil {
		return nil, fmt.Errorf("schedule.nodes: %w", err)
	}

	lc := schedule.LoopConfig{
		Interval:     cfg.EvaluateInterval.Std(),
		Loc:          loc,
		Window:       win,
		Calendar:     cal,
		WorkName:     cfg.WorkCluster,
		OffName:      cfg.OffCluster,
		Nodes:        nodes,
		DecisionLog:  cfg.DecisionLog,
		RetentionDay: cfg.DecisionLogRetentionDays,
		Deadline:     cfg.DeadlineWait.Std(),
		Boundary:     windowStartBoundary(loc, win),
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := schedule.Loop(ctx, lc, scheduleSource{s: s}, time.Now, s.log); err != nil {
			s.log.Error("schedule loop stopped", "err", err)
		}
	}()
	s.log.Info("schedule loop started", "mode", cfg.Mode, "interval", cfg.EvaluateInterval.Std(), "nodes", len(nodes))
	return done, nil
}

// windowStartBoundary 返回"当天工作时段起点"的计算函数（配置时区下的 HH:MM）。
//
// 边界决定截止：Deadline = 边界 + deadlineWait。这里必须是当天的起点，而不是 now 本身，
// 否则截止会随评估时刻漂移，永远等不到"超过截止"。
func windowStartBoundary(loc *time.Location, win schedule.Window) func(time.Time) time.Time {
	return func(now time.Time) time.Time {
		local := now.In(loc)
		h, m := win.StartMin/60, win.StartMin%60
		return time.Date(local.Year(), local.Month(), local.Day(), h, m, 0, 0, loc)
	}
}
