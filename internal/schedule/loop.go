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

// warnLogger 是可选的警告日志接口；hub 日志与 *slog.Logger 均满足它。
type warnLogger interface {
	Warn(msg string, args ...any)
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

// Notifier 把告警事件发出去（hub 侧实现为 exec notifyCmd；测试用 fake）。
//
// 失败只记日志，绝不让调度停下来——告警是尽力而为的旁路。
type Notifier interface {
	Notify(e Event)
}

type Source interface {
	// Facts 返回此刻 hub 视图里的节点事实（只读快照）。
	Facts() []NodeFact
	// Busy 报告 hub 此刻是否有批次在跑（只读）。
	Busy() bool
}

// LoopConfig 是循环的全部静态配置（来自 schedule 段，已校验）。
type LoopConfig struct {
	Interval time.Duration // evaluateInterval
	Loc      *time.Location
	Window   Window
	Calendar Calendar
	// CalendarFile 非空时，循环每轮按 (mtime, size) 自动热加载日历文件，无需重启 hub；
	// 为空时直接使用 Calendar 字段。
	CalendarFile string
	WorkName     string
	OffName      string
	Nodes        []string
	// NodesFile 非空时，循环每轮按 (mtime, size) 自动热加载节点清单文件，无需重启 hub；
	// 为空时直接使用 Nodes 字段。
	NodesFile    string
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

	// Notifier 为 nil 时不告警；去重在循环内部做（同一 verdict 连续出现只告一次）。
	Notifier Notifier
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
	// 去重状态与文件热加载器在循环的整个生命周期共享。
	dedup := &Dedup{}
	reloader := newFileReloader(cfg)
	calWarn := &calendarWarnState{}
	// 启动时立即评估一次，不等第一个周期。
	tickWithState(cfg, src, dedup, reloader, calWarn, now, log)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			tickWithState(cfg, src, dedup, reloader, calWarn, now, log)
		}
	}
}

// calendarWarnState 记录上一次发出日历临期预警的本地日期（YYYY-MM-DD），
// 保证同一天最多写一条 WARN，避免按评估周期（如 60s）刷屏。
type calendarWarnState struct {
	lastWarnDay string
}

func (s *calendarWarnState) check(cal Calendar, at time.Time, loc *time.Location, path string, log ErrorLogger) {
	if s == nil || log == nil {
		return
	}
	wl, ok := log.(warnLogger)
	if !ok {
		return
	}
	until, days, ok := CalendarDaysRemaining(cal, at, loc)
	if !ok || days < 0 || days > CalendarWarnDays {
		return
	}
	if loc == nil {
		loc = until.Location()
	}
	today := at.In(loc).Format("2006-01-02")
	if s.lastWarnDay == today {
		return
	}
	s.lastWarnDay = today
	wl.Warn("schedule: calendar expires soon",
		"coversUntil", until.In(loc).Format("2006-01-02"),
		"daysRemaining", days,
		"path", path)
}

// tick 做一次评估并落盘。全部错误只记录。
func tick(cfg LoopConfig, src Source, dedup *Dedup, now func() time.Time, log ErrorLogger) {
	tickWithState(cfg, src, dedup, newFileReloader(cfg), &calendarWarnState{}, now, log)
}

func tickWithReloader(cfg LoopConfig, src Source, dedup *Dedup, reloader *fileReloader, now func() time.Time, log ErrorLogger) {
	tickWithState(cfg, src, dedup, reloader, &calendarWarnState{}, now, log)
}

func tickWithState(cfg LoopConfig, src Source, dedup *Dedup, reloader *fileReloader, calWarn *calendarWarnState, now func() time.Time, log ErrorLogger) {
	at := now()
	cal, nodes, guardErr := reloader.resolve(log)
	if guardErr == nil {
		calWarn.check(cal, at, cfg.Loc, cfg.CalendarFile, log)
	}
	plan := Plan{
		Now:      at,
		Loc:      cfg.Loc,
		Window:   cfg.Window,
		Calendar: cal,
		WorkName: cfg.WorkName,
		OffName:  cfg.OffName,
		Nodes:    nodes,
		Facts:    src.Facts(),
		Enabled:  true,
		Busy:     src.Busy(),
		GuardErr: guardErr,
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
		entry.Act = actStep(cfg, at, res, &entry, log)
	}
	// 告警：评估级事件（guard_failed / deadline_miss）加 act 搬动结果（moved / move_failed）。
	// 同一 verdict 连续出现只告一次；安静周期通过 Observe 记录当前结论，
	// 使状态翻转后再次进入告警态时能重新告出。去重状态在循环的 ticks 之间共享。
	if cfg.Notifier != nil {
		events := eventsOf(res, entry, at)
		if len(events) == 0 {
			dedup.Observe(res.Verdict)
		} else {
			for _, e := range events {
				if dedup.ShouldFire(Verdict(e.Verdict)) {
					cfg.Notifier.Notify(e)
				}
			}
		}
	}
	if err := AppendEntry(cfg.DecisionLog, entry); err != nil {
		log.Error("schedule: append decision log failed", "err", err)
		return
	}
	if _, err := PruneEntries(cfg.DecisionLog, at, cfg.RetentionDay); err != nil {
		log.Error("schedule: prune decision log failed", "err", err)
	}
}

// eventsOf 收集本次评估要告的事件。act 的发起结果藏在 entry.Act 的文本里，
// 由 actStep 顺手记到 entry 上（见 actStep）——文本给人读，事件给告警命令读。
func eventsOf(res Result, entry Entry, at time.Time) []Event {
	var out []Event
	if e := NotifyFilter(res, at); e != nil {
		out = append(out, *e)
	}
	for _, e := range entry.Events {
		out = append(out, e)
	}
	return out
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

// actStep 在 act 模式下决定并执行（至多一次）边界搬动，返回写入日志的说明，
// 并把发起结果（moved / move_failed）作为事件记在 entry 上（entry 由调用方传入）。
//
// 顺序是"先记账、后提交"：提交途中崩溃，重启后也不会对同一边界重复发起。
// 代价是提交被拒绝（如批次锁冲突）时，本边界不再重试，由人工处理。
func actStep(cfg LoopConfig, at time.Time, res Result, entry *Entry, log ErrorLogger) string {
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
		entry.Events = append(entry.Events, NewEvent(at, VerdictMoveFailed,
			"boundary "+boundary.Format("15:04")+" move rejected: "+err.Error()+"; boundary consumed, left for human"))
		return "act: submitted and rejected (" + err.Error() + "); boundary consumed, left for human"
	}
	entry.Events = append(entry.Events, NewEvent(at, VerdictMoved,
		"boundary "+boundary.Format("15:04")+": submitted "+string(d.Target)+" for "+strings.Join(d.Nodes, ",")))
	return "act: submitted " + string(d.Target) + " for " + strings.Join(d.Nodes, ",")
}
