// Package schedule 是时间窗调度的纯函数部分。
//
// 它只回答三个问题，且输入全部显式给出，不读时钟、不读文件、不碰网络：
//
//   - Desired：某一时刻，节点"应该在哪个集群"（工作时段 → 工作集群，其余 → 非工作集群）；
//   - Decide：在守卫、期望与实际归属都已知的前提下，这一次评估的结论是什么；
//   - Deadline / Protected：边界之后最晚等到什么时刻，以及边界前后哪段时间拒绝新的人工批次。
//
// 为什么必须是纯函数：草案 docs/proposals/nodeferry-time-window-scheduler-mvp.md §二要求
// "Desired 可直接单测，也可回放历史时刻"。这里的每一条规则都能用固定时刻复现。
//
// 窗口、截止时长、保护期都是配置输入，**不写死**（窗口 07:00–20:00 只是当前取值）。
package schedule

import (
	"errors"
	"fmt"
	"time"
)

// Verdict 是一次评估的结论。枚举与提案 §四一致，日志只用这一组值。
//
// 另有 VerdictAct：表示"需要发起搬动"。它不是终态，搬动结束后调用方改记 moved / move_failed。
type Verdict string

const (
	VerdictDisabled     Verdict = "disabled"      // 调度未启用
	VerdictHeld         Verdict = "held"          // hold 冻结开关生效
	VerdictGuardFailed  Verdict = "guard_failed"  // 任一守卫不过（时区、日历、清单等）
	VerdictBusy         Verdict = "busy"          // 已有批次在跑（未超截止时不再细分）
	VerdictConverged    Verdict = "converged"     // 所有受控节点都已在期望集群
	VerdictAct          Verdict = "act"           // 需要发起搬动（非终态）
	VerdictMoved        Verdict = "moved"         // 搬动成功（由调用方记录）
	VerdictMoveFailed   Verdict = "move_failed"   // 搬动失败（由调用方记录）
	VerdictWaiting      Verdict = "waiting"       // 有漂移但 busy，或存在离线/未知节点且未超截止，等下一次评估
	VerdictDeadlineMiss Verdict = "deadline_miss" // 超过截止仍未收敛（有漂移且 busy，或存在离线节点），本次放弃
)

// Target 是一个期望集群方向。
type Target string

const (
	TargetWork Target = "work" // 工作时段的集群（当前 maas）
	TargetOff  Target = "off"  // 非工作时段的集群（当前 mlops）
)

// Window 是每日工作时段，按本地时刻（已换算到配置时区）比较。
// StartMin 与 EndMin 为当天的分钟数（0–1440），StartMin < EndMin。跨午夜不支持，直接拒绝。
type Window struct {
	StartMin int
	EndMin   int
}

// NewWindow 解析 "HH:MM" 形式的起止时刻。非法或 start >= end 返回错误。
func NewWindow(start, end string) (Window, error) {
	s, err := parseHM(start)
	if err != nil {
		return Window{}, fmt.Errorf("window.start: %w", err)
	}
	e, err := parseHM(end)
	if err != nil {
		return Window{}, fmt.Errorf("window.end: %w", err)
	}
	if s >= e {
		return Window{}, fmt.Errorf("window: start %q must be before end %q (cross-midnight windows are not supported)", start, end)
	}
	return Window{StartMin: s, EndMin: e}, nil
}

// parseHM 只接受严格的 "HH:MM"（两位、补零、ASCII 数字）。
// 不用 fmt.Sscanf：它遇到 "07:0x" 会停在第一个不匹配处而不报错，把垃圾输入当成合法值。
func parseHM(v string) (int, error) {
	if len(v) != 5 || v[2] != ':' || !isDigit(v[0]) || !isDigit(v[1]) || !isDigit(v[3]) || !isDigit(v[4]) {
		return 0, fmt.Errorf("%q is not HH:MM", v)
	}
	h := int(v[0]-'0')*10 + int(v[1]-'0')
	m := int(v[3]-'0')*10 + int(v[4]-'0')
	if h > 23 || m > 59 {
		return 0, fmt.Errorf("%q out of range", v)
	}
	return h*60 + m, nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// Contains 判断 t（已在配置时区内）是否落在窗口内：左闭右开，即 07:00 在内，20:00 不在内。
func (w Window) Contains(t time.Time) bool {
	m := t.Hour()*60 + t.Minute()
	return m >= w.StartMin && m < w.EndMin
}

// Calendar 判定某日是否为工作日。输入的日期已在配置时区内。
//
// 它是接口而不是具体实现：真实的法定节假日与调休日历从文件读入（后续步骤），
// 这里只约定"可查询、且知道自己覆盖到哪天"。覆盖范围之外必须返回 ErrCalendarExpired，
// 不得猜测（提案 §四：日历过期 → guard_failed）。
type Calendar interface {
	IsWorkday(day time.Time) (bool, error)
}

// ErrCalendarExpired 表示查询的日期超出日历的"覆盖至"范围。
var ErrCalendarExpired = errors.New("calendar does not cover this date")

// Desired 计算某一时刻的期望方向。
//
// 规则：工作日且落在窗口内 → TargetWork；其余（含周末、节假日、窗口外） → TargetOff。
// 日历查询失败时返回错误，调用方必须按 guard_failed 处理，不得退化成某个默认方向。
func Desired(now time.Time, loc *time.Location, w Window, cal Calendar) (Target, error) {
	local := now.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	ok, err := cal.IsWorkday(day)
	if err != nil {
		return "", fmt.Errorf("calendar: %w", err)
	}
	if ok && w.Contains(local) {
		return TargetWork, nil
	}
	return TargetOff, nil
}

// Deadline 返回边界之后，本次允许的最晚完成时刻。
//
// boundary 是本次要收敛到的边界时刻（例如 07:00 或 20:00，已换算到配置时区）；
// wait 是允许的等待时长（来自配置）。超过该时刻仍未收敛即放弃，不补跑。
func Deadline(boundary time.Time, wait time.Duration) time.Time {
	return boundary.Add(wait)
}

// Protected 判断 now 是否处于"边界保护"期：从边界前 lead 开始，直到截止时刻为止，
// hub 不再受理新的人工批次，使定时任务在边界时刻能拿到批次锁。
//
// 保护期 = [boundary-lead, Deadline(boundary, wait))。两个时长都来自配置。
func Protected(now, boundary time.Time, lead, wait time.Duration) bool {
	start := boundary.Add(-lead)
	return !now.Before(start) && now.Before(Deadline(boundary, wait))
}

// Input 是一次评估的全部输入。Decide 不读取任何别的东西。
type Input struct {
	Enabled bool // schedule.enabled
	Held    bool // hold 文件存在

	// GuardErr 非 nil 表示某个守卫（时区、日历、清单、批次日志等）已经不过。
	GuardErr error

	Busy bool // hub 上有别的批次在跑

	// Drifted 表示至少有一个受控节点不在期望集群（且归属为 assigned，可搬）。
	Drifted bool

	// Incomplete 表示清单里有节点在视图中找不到。事实不全时不下结论：
	// 既不能说 converged（那是谎报），也不能基于残缺事实发起 act。
	Incomplete bool

	// Offline 表示至少有一个受控节点当前离线（Online == false）。
	// 离线节点会被隔离在本次搬运名单之外；若无在线漂移节点但存在离线节点，
	// 不能谎报 converged：窗口内返回 waiting，超过截止返回 deadline_miss。
	Offline bool

	// Now 与 Deadline 用于判定"有漂移且 busy，或无漂移但有离线节点时是否已超截止"。
	// Deadline 为零值表示无截止，此时永远是 waiting。
	Now      time.Time
	Deadline time.Time
}

// Decide 给出结论。守卫顺序与提案 §四一致：任一守卫不过即停止，不进入执行。
//
// Decide 不执行搬动，只返回"应当做什么"。搬动结束后的 moved / move_failed 由调用方记录。
func Decide(in Input) Verdict {
	switch {
	case !in.Enabled:
		return VerdictDisabled
	case in.Held:
		return VerdictHeld
	case in.GuardErr != nil:
		return VerdictGuardFailed
	}

	if in.Incomplete {
		return VerdictWaiting
	}

	if in.Drifted {
		if in.Busy {
			if !in.Deadline.IsZero() && !in.Now.Before(in.Deadline) {
				return VerdictDeadlineMiss
			}
			return VerdictWaiting
		}
		return VerdictAct
	}

	if in.Offline {
		if !in.Deadline.IsZero() && !in.Now.Before(in.Deadline) {
			return VerdictDeadlineMiss
		}
		return VerdictWaiting
	}

	return VerdictConverged
}
