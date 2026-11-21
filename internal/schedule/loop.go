package schedule

import (
	"context"
	"errors"
	"os"
	"strings"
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
// Mover 把一批搬动提交给 hub。只在 act 模式注入；observe 下为 nil，循环永不调用它。
//
// 返回的 error 表示"提交被拒绝或失败"（含批次锁冲突）。循环不重试：边界内只发一次，
// 失败留给人工（与"不补跑"一致）。
type Mover interface {
	Move(nodes []string, target Target) error
}

// Ledger 是"边界已发起"账本。只在 act 模式注入。
type Ledger interface {
	Has(boundary time.Time) (bool, error)
	Mark(boundary time.Time) error
}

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
	// HoldFile 存在即冻结：每次评估结论为 held，act 模式不发起任何搬动。
	HoldFile string

	// 以下字段只在 act 模式使用；Mover 为 nil 即 observe，行为与之前完全一致。
	Mover          Mover
	Ledger         Ledger
	BoundaryTarget func(boundary time.Time) (Target, bool) // 该边界的方向：窗口起点→work，终点→off；false=方向不明，不得发起
	ActWait        time.Duration                           // 边界后允许发起的时长（与 Deadline 相同含义）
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
	held, err := holdFileExists(cfg.HoldFile)
	if err != nil {
		// 探测失败只记录，不当作冻结：hold 文件被删的瞬间不该挡住调度。
		log.Error("schedule: check hold file failed", "err", err)
	}
	plan.Held = held
	res := Evaluate(plan)
	entry := NewEntry(at, res)
	if cfg.Mover != nil {
		entry.Act = actStep(cfg, at, res, log)
	}
	if err := AppendEntry(cfg.DecisionLog, entry); err != nil {
		log.Error("schedule: append decision log failed", "err", err)
		return
	}
	if _, err := PruneEntries(cfg.DecisionLog, at, cfg.RetentionDay); err != nil {
		log.Error("schedule: prune decision log failed", "err", err)
	}
}

// holdFileExists 报告 hold 文件是否存在。路径为空（未配置）时恒为 false。
// 文件不存在（含权限外的多数错误）都视为"未冻结"——hold 是运维主动放上去的开关，
// 消失即恢复；只有明确探测到它存在才冻结。
func holdFileExists(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// actStep 在 act 模式下决定并执行（至多一次）边界搬动，返回写入日志的说明。
//
// 顺序是"先记账、后提交"：提交途中崩溃，重启后也不会对同一边界重复发起。
// 代价是提交被拒绝（如批次锁冲突）时，本边界不再重试，由人工处理。
func actStep(cfg LoopConfig, at time.Time, res Result, log ErrorLogger) string {
	if cfg.Boundary == nil || cfg.BoundaryTarget == nil || cfg.Ledger == nil {
		return "act: loop misconfigured (boundary/ledger missing); not fired"
	}
	boundary := cfg.Boundary(at)
	fired, err := cfg.Ledger.Has(boundary)
	if err != nil {
		log.Error("schedule: read fired ledger failed", "err", err)
		return "act: fired ledger unreadable; not fired"
	}
	target, ok := cfg.BoundaryTarget(boundary)
	if !ok {
		// 方向不明（窗口与边界对不上）：不发起。宁可漏一次让人工补，不可猜方向。
		return "act: boundary does not match either window edge; direction unknown, not fired"
	}
	d := DecideAct(res, at, boundary, cfg.ActWait, target, fired)
	if !d.Fire {
		return "act: " + d.Reason
	}
	if err := cfg.Ledger.Mark(boundary); err != nil {
		log.Error("schedule: mark fired ledger failed; not fired", "err", err)
		return "act: ledger write failed; not fired"
	}
	if err := cfg.Mover.Move(d.Nodes, d.Target); err != nil {
		log.Error("schedule: move submission rejected", "err", err)
		return "act: submitted and rejected (" + err.Error() + "); boundary consumed, left for human"
	}
	return "act: submitted " + string(d.Target) + " for " + strings.Join(d.Nodes, ",")
}
