package schedule

import (
	"context"
	"errors"
	"time"
)

// ErrorLogger 是循环只用到的日志面。hub 的 logger 接口与 *slog.Logger 都满足它，
// 因此 schedule 不依赖具体的日志类型。
type ErrorLogger interface {
	Error(msg string, args ...any)
}

// errInterval 表示配置的评估周期非法（<= 0）。循环拒绝启动，不退化成忙等。
var errInterval = errors.New("schedule: evaluateInterval must be > 0")

// Source 是循环读取外部事实的唯一入口。hub 侧实现它；测试用 fake 实现。
//
// 循环不依赖 hub 包，因此可以独立测试。Source 的每个方法都必须是只读的：
// observe 模式下循环不做任何写 hub 的事。
type Source interface {
	// Facts 返回此刻 hub 视图里的节点事实（只读快照）。
	Facts() []NodeFact
	// Busy 报告 hub 此刻是否有批次在跑（只读）。
	Busy() bool
}

// LoopConfig 是循环的全部静态配置（来自 schedule 段，已校验）。
type LoopConfig struct {
	Interval     time.Duration // evaluateInterval
	Loc          *time.Location
	Window       Window
	Calendar     Calendar
	WorkName     string
	OffName      string
	Nodes        []string
	DecisionLog  string
	RetentionDay int
	Deadline     time.Duration // deadlineWait，相对边界的截止
	Boundary     func(now time.Time) time.Time
}

// Loop 按 Interval 周期评估，每次追加一行决策日志并清理过期行。observe 模式专用：
// 只读取 Source、只写日志，不发起搬动。
//
// 返回值：ctx 结束时返回 nil；其余错误（写日志失败）只记录，不中止循环——
// 一次写失败不应让调度整体停掉，下一个周期会重试。
func Loop(ctx context.Context, cfg LoopConfig, src Source, now func() time.Time, log ErrorLogger) error {
	if cfg.Interval <= 0 {
		return errInterval
	}
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	// 启动时立即评估一次，不等第一个周期。
	tick(cfg, src, now, log)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			tick(cfg, src, now, log)
		}
	}
}

// tick 做一次评估并落盘。全部错误只记录。
func tick(cfg LoopConfig, src Source, now func() time.Time, log ErrorLogger) {
	at := now()
	plan := Plan{
		Now:      at,
		Loc:      cfg.Loc,
		Window:   cfg.Window,
		Calendar: cfg.Calendar,
		WorkName: cfg.WorkName,
		OffName:  cfg.OffName,
		Nodes:    cfg.Nodes,
		Facts:    src.Facts(),
		Enabled:  true,
		Busy:     src.Busy(),
	}
	if cfg.Boundary != nil {
		plan.Deadline = Deadline(cfg.Boundary(at), cfg.Deadline)
	}
	res := Evaluate(plan)
	entry := NewEntry(at, res)
	if err := AppendEntry(cfg.DecisionLog, entry); err != nil {
		log.Error("schedule: append decision log failed", "err", err)
		return
	}
	if _, err := PruneEntries(cfg.DecisionLog, at, cfg.RetentionDay); err != nil {
		log.Error("schedule: prune decision log failed", "err", err)
	}
}
