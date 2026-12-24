package hub

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/rolecfg"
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
func (s *Server) startSchedule(ctx context.Context) (<-chan struct{}, error) {
	cfg := s.cfg.Schedule
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.Mode != rolecfg.ScheduleModeObserve && cfg.Mode != rolecfg.ScheduleModeAct {
		return nil, fmt.Errorf("schedule.mode %q is not supported: use %q or %q", cfg.Mode, rolecfg.ScheduleModeObserve, rolecfg.ScheduleModeAct)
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

	// 告警两种模式都接：guard_failed / deadline_miss 与搬不搬动无关。
	// notifyCmd 为空时 newCmdNotifier 返回 nil，循环不告警。
	notifier := newCmdNotifier(cfg.NotifyCmd, s.log)

	lc := schedule.LoopConfig{
		Interval:     cfg.EvaluateInterval.Std(),
		Loc:          loc,
		Window:       win,
		Calendar:     cal,
		CalendarFile: cfg.Calendar,
		WorkName:     cfg.WorkCluster,
		OffName:      cfg.OffCluster,
		Nodes:        nodes,
		NodesFile:    cfg.Nodes,
		DecisionLog:  cfg.DecisionLog,
		RetentionDay: cfg.DecisionLogRetentionDays,
		Deadline:     cfg.DeadlineWait.Std(),
		Boundary:     windowBoundaries(loc, win),
		HoldFile:     cfg.HoldFile,
		ActWait:      cfg.DeadlineWait.Std(),
		Notifier:     notifier,
	}
	if cfg.Mode == rolecfg.ScheduleModeAct {
		// act：注入真实的搬动提交与账本。账本与决策日志同目录，重启后仍能记得已发起的边界。
		lc.Mover = scheduleMover{
			s:        s,
			ctx:      ctx,
			workName: cfg.WorkCluster,
			offName:  cfg.OffCluster,
			notifier: notifier,
		}
		lc.Ledger = schedule.NewFiredLedger(scheduleLedgerPath(cfg.DecisionLog))
		lc.BoundaryTarget = boundaryTargetOf(win)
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

// windowBoundaries 返回"最近已过去的边界"（窗口起点与终点都是边界）。
//
// 07:00–20:00 之间：当天 07:00（mlops→maas）；20:00 之后：当天 20:00（maas→mlops）；
// 00:00–07:00 之间：前一天 20:00。截止与 act 发起窗口都以它为基准。
// 注意：返回的是**下一个边界之前**最近的一个——保护期判定要的是"即将到来的边界"，
// 见 boundaryProtect（hub 侧对 submit 的保护期判定用它，不用本函数）。
func windowBoundaries(loc *time.Location, win schedule.Window) func(time.Time) time.Time {
	startH, startM := win.StartMin/60, win.StartMin%60
	endH, endM := win.EndMin/60, win.EndMin%60
	return func(now time.Time) time.Time {
		local := now.In(loc)
		day := func(d int, h, m int) time.Time {
			return time.Date(local.Year(), local.Month(), local.Day()+d, h, m, 0, 0, loc)
		}
		start := day(0, startH, startM)
		end := day(0, endH, endM)
		switch {
		case !local.Before(end):
			return end
		case !local.Before(start):
			return start
		default:
			return day(-1, endH, endM)
		}
	}
}

// boundaryProtect 判定"现在是否处于某个边界的保护期"，供提交面拒绝人工批次用。
//
// 保护期是边界前 protectLead 起、到该边界截止（Deadline = 边界 + deadlineWait）：
// 07:00 边界的保护期从 06:45 到 07:15（对 15m/15m 的默认值）。这段时间里人工批次若
// 抢走批次锁，定时任务会在整个截止窗口内反复 busy 直到 deadline_miss（研究底稿 §七）。
// 因此两侧都要查：**刚过去的**边界（发起后还在等收敛，截止窗口未走完）与
// **即将到来的**边界（提前量窗口）——只查下一个会把边界后的截止窗口漏掉。
// 日历不参与：保护期按窗口边界算，节假日窗口边界照样是边界（那天的 20:00 依然有
// maas→mlops 要跑；且日历过期会让这里退化成"查不到就不保护"，fail open 不可接受）。
//
// 返回空串表示不在保护期；非空为拒绝原因。
func (s *Server) boundaryProtect(ctx context.Context) string {
	cfg := s.cfg.Schedule
	if !cfg.Enabled {
		return ""
	}
	if isSchedulerCtx(ctx) {
		// 定时器自己的提交不受保护期拦截：保护期是给定时任务留批次锁的，
		// 把它自己也拦住就成了自我封锁。
		return ""
	}
	loc, err := cfg.Location()
	if err != nil {
		// Location 在配置加载与 startSchedule 都已校验过；到这里还失败属于
		// 不该发生的现场。不放行：调度启用着而保护期算不出来，宁可拒人工批次。
		return fmt.Sprintf("schedule enabled but timezone %q is invalid, manual batches refused during uncertainty: %v", cfg.Timezone, err)
	}
	win, err := cfg.WindowRange()
	if err != nil {
		return fmt.Sprintf("schedule enabled but window is invalid, manual batches refused during uncertainty: %v", err)
	}
	now := s.now()
	// 下一个边界：今天起点未到 → 今天起点；今天终点未到 → 今天终点；都过了 → 明天起点。
	// 上一个边界就是"把下一个回拨一格"：今天的起点还没到 → 昨天的终点；……；都过了 → 今天的终点。
	local := now.In(loc)
	day := func(d, mins int) time.Time {
		return time.Date(local.Year(), local.Month(), local.Day()+d, mins/60, mins%60, 0, 0, loc)
	}
	var next, prev time.Time
	switch {
	case local.Before(day(0, win.StartMin)):
		next, prev = day(0, win.StartMin), day(-1, win.EndMin)
	case local.Before(day(0, win.EndMin)):
		next, prev = day(0, win.EndMin), day(0, win.StartMin)
	default:
		next, prev = day(1, win.StartMin), day(0, win.EndMin)
	}
	for _, b := range []time.Time{prev, next} {
		if schedule.Protected(now, b, cfg.ProtectLead.Std(), cfg.DeadlineWait.Std()) {
			return fmt.Sprintf("schedule boundary protection: within %s before the %s boundary (deadline %s after it), manual batches are refused so the scheduler can take the batch lock; retry after %s",
				cfg.ProtectLead.Std(), b.Format("15:04"), cfg.DeadlineWait.Std(),
				schedule.Deadline(b, cfg.DeadlineWait.Std()).Format("15:04:05"))
		}
	}
	return ""
}

// boundaryTargetOf 给出某个边界的搬动方向：工作窗口起点（配置值，非写死）→ work，
// 终点 → off。边界必须是当天起点或终点之一；两者都不是（窗口被改、跨天）时
// 第二个返回值为 false，调用方必须拒绝发起——方向不明时搬动等于猜。
func boundaryTargetOf(win schedule.Window) func(boundary time.Time) (schedule.Target, bool) {
	return func(boundary time.Time) (schedule.Target, bool) {
		m := boundary.Hour()*60 + boundary.Minute()
		switch m {
		case win.StartMin:
			return schedule.TargetWork, true
		case win.EndMin:
			return schedule.TargetOff, true
		default:
			return "", false
		}
	}
}
