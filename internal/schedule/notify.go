package schedule

import (
	"encoding/json"
	"sync"
	"time"
)

// Event 是一次告警事件，序列化为一行 JSON 从 stdin 传给告警命令。
//
// 只放"可行动"的字段：出了什么事（Verdict）、为什么（Reason）、什么时候（Time）。
// VerdictMoved / VerdictMoveFailed 由 act 接线补充 Reason（发起的节点与方向、或被拒原因）。
type Event struct {
	Time    string `json:"time"`    // RFC3339，评估时刻
	Verdict string `json:"verdict"` // moved / move_failed / deadline_miss / guard_failed
	Reason  string `json:"reason"`  // 人能据此行动的说明
}

// NewEvent 构造一个事件（时间格式统一在这里收口）。
func NewEvent(at time.Time, verdict Verdict, reason string) Event {
	return Event{Time: at.Format(time.RFC3339), Verdict: string(verdict), Reason: reason}
}

// Dedup 决定"这次事件要不要真的告出去"。
//
// 规则（提案 §五"失败不自动重试风暴"）：同一 verdict 连续出现只告一次，
// verdict 变了（状态翻转）才再告。例如 guard_failed 连续 50 个周期只告第一次；
// 中途恢复 converged（不告），再 guard_failed 时会再告——那是新的一次故障。
//
// "告警中"的记忆不需要持久化：hub 重启丢掉它是可接受的（重启本身是运维事件，
// 多告一次比漏告安全）。
type Dedup struct {
	mu       sync.Mutex
	lastFire Verdict
}

// ShouldFire 报告该 verdict 是否应当告出。首次（零值 "" != 任何 verdict）恒告。
func (d *Dedup) ShouldFire(v Verdict) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastFire == v {
		return false
	}
	d.lastFire = v
	return true
}

// Observe 记录一次不触发告警的评估结论（如 converged / waiting / held / act），
// 使去重器感知状态已翻转离开上一次告警的 verdict；后续再次进入告警态时会重新告出。
func (d *Dedup) Observe(v Verdict) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastFire = v
}

// NotifyFilter 从一次评估结果推导要告的事件（不含 act 搬动结果——那由 actStep 补）。
// 返回 nil 表示本次评估无事可告（converged / waiting / disabled / held 都不告）。
func NotifyFilter(res Result, at time.Time) *Event {
	switch res.Verdict {
	case VerdictGuardFailed:
		// 日历过期、时区错……调度已经停摆，必须有人修配置。Reason 是守卫错误本身。
		e := NewEvent(at, res.Verdict, "guards failed: "+res.Reason)
		return &e
	case VerdictDeadlineMiss:
		// 整个截止窗口都被占用或受控节点持续离线：本次收敛放弃，人工介入排查。
		reason := "drifted nodes stayed busy through the deadline; this boundary is abandoned"
		if hasOfflineWithoutDrift(res.Rows) {
			reason = "offline managed nodes stayed unreachable through the deadline; this boundary is abandoned"
		}
		e := NewEvent(at, res.Verdict, reason)
		return &e
	default:
		return nil
	}
}

func hasOfflineWithoutDrift(rows []Row) bool {
	hasOffline := false
	for _, row := range rows {
		if row.Verdict == "drift" {
			return false
		}
		if row.Verdict == "offline" {
			hasOffline = true
		}
	}
	return hasOffline
}

// MarshalEvent 序化事件为一行 JSON（告警命令的 stdin 载荷）。
func MarshalEvent(e Event) ([]byte, error) {
	return json.Marshal(e)
}
