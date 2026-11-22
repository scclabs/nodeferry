package rolecfg

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/schedule"
)

// 时间窗调度的默认值。所有数值都是**配置项**，这里只是没写配置时的起点；
// 窗口 07:00–20:00 是当前暂用值（已决议：不写死，可配）。
const (
	DefaultScheduleTimezone     = "Asia/Shanghai"
	DefaultScheduleWindowStart  = "07:00"
	DefaultScheduleWindowEnd    = "20:00"
	DefaultScheduleInterval     = 60 * time.Second
	DefaultScheduleDeadlineWait = 15 * time.Minute // 边界后最晚完成时长（maas 硬截止 07:15）
	DefaultScheduleProtectLead  = 15 * time.Minute // 边界前开始拒绝新的人工批次
	DefaultScheduleLogRetention = 90               // 决策日志保留天数
)

// 调度模式。未知值拒绝，不做"看起来像 act 就当 act"的猜测。
const (
	ScheduleModeObserve = "observe"
	ScheduleModeAct     = "act"
)

// Schedule 是时间窗调度的配置段（草案 docs/proposals/nodeferry-time-window-scheduler-mvp.md §三）。
//
// 默认 enabled=false：上线前必须显式打开（提案 §三）。未启用时其余字段不做必填校验，
// 启用时才要求日历、节点清单与两个集群名都已给出。
type Schedule struct {
	Enabled bool `yaml:"enabled"`

	// Mode 决定启用后是否真正搬动：
	//   observe（默认）只评估并写决策日志，绝不发起搬动；
	//   act     评估并在需要时发起搬动。
	// 先 observe 运行一段时间、确认决策与预期一致后，才改为 act（研究底稿 §八）。
	Mode string `yaml:"mode"`

	// Timezone 是 IANA 时区名，由 Go 解析（取代旧版 shell 的 TZ 检查）。
	Timezone string `yaml:"timezone"`

	Window ScheduleWindow `yaml:"window"`

	// Calendar 是节假日/调休日历文件（必须含"# 覆盖至"）。
	Calendar string `yaml:"calendar"`

	// Nodes 是受控 GPU 节点清单：定时任务的范围由它决定，不由归属推导（研究底稿 §一）。
	Nodes string `yaml:"nodes"`

	// EvaluateInterval 是评估周期。与窗口互不依赖，改窗口不需要改触发点。
	EvaluateInterval Duration `yaml:"evaluateInterval"`

	// WorkCluster 是工作时段期望的集群（当前 maas）；OffCluster 是其余时段的集群（当前 mlops）。
	WorkCluster string `yaml:"workCluster"`
	OffCluster  string `yaml:"offCluster"`

	// DeadlineWait 是窗口边界之后，允许等待收敛的最长时长。超过即放弃本次，不补跑。
	DeadlineWait Duration `yaml:"deadlineWait"`
	// ProtectLead 是边界前多久开始拒绝新的人工批次（边界保护）。
	ProtectLead Duration `yaml:"protectLead"`

	// HoldFile 存在即冻结：所有评估返回 held，不执行任何搬动。
	HoldFile string `yaml:"holdFile"`

	// DecisionLog 是决策日志（每次评估一行，追加写）。
	DecisionLog string `yaml:"decisionLog"`
	// DecisionLogRetentionDays 是决策日志保留天数（研究底稿 §三：90 天，可配）。
	DecisionLogRetentionDays int `yaml:"decisionLogRetentionDays"`

	// NotifyCmd 是告警命令：hub 以 argv 形式 exec（不经 shell、无参数替换），
	// 事件信息以一行 JSON 从 stdin 传入。空 = 不告警。
	// 失败只记 hub 日志，不影响调度。同一事件连续出现只告警一次（状态翻转才再告）。
	NotifyCmd string `yaml:"notifyCmd"`
}

// ScheduleWindow 是每日工作时段，HH:MM 形式，按 Schedule.Timezone 解释。
type ScheduleWindow struct {
	Start string `yaml:"start"`
	End   string `yaml:"end"`
}

// DefaultSchedule 返回调度段的默认值（未启用）。
func DefaultSchedule() Schedule {
	return Schedule{
		Enabled:                  false,
		Mode:                     ScheduleModeObserve,
		Timezone:                 DefaultScheduleTimezone,
		Window:                   ScheduleWindow{Start: DefaultScheduleWindowStart, End: DefaultScheduleWindowEnd},
		EvaluateInterval:         Duration(DefaultScheduleInterval),
		DeadlineWait:             Duration(DefaultScheduleDeadlineWait),
		ProtectLead:              Duration(DefaultScheduleProtectLead),
		DecisionLogRetentionDays: DefaultScheduleLogRetention,
	}
}

// Location 解析配置的时区。时区名不可识别即返回错误（提案 §四：时区错误 → guard_failed）。
func (s Schedule) Location() (*time.Location, error) {
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return nil, fmt.Errorf("schedule.timezone %q cannot be loaded (use an IANA name such as Asia/Shanghai): %w", s.Timezone, err)
	}
	return loc, nil
}

// WindowRange 把配置的起止时刻解析为纯函数使用的窗口。
func (s Schedule) WindowRange() (schedule.Window, error) {
	return schedule.NewWindow(s.Window.Start, s.Window.End)
}

// validate 校验调度段。未启用时只校验"写了的值是否合法"，不要求必填项；
// 启用时额外要求日历、节点清单、决策日志、两个集群名都已给出，且集群名必须在注册表里。
func (s Schedule) validate(h Hub) error {
	var errs []error

	switch s.Mode {
	case ScheduleModeObserve, ScheduleModeAct:
	default:
		errs = append(errs, fmt.Errorf("schedule.mode %q must be %q or %q", s.Mode, ScheduleModeObserve, ScheduleModeAct))
	}

	if s.Timezone == "" {
		errs = append(errs, errors.New("schedule.timezone must not be empty"))
	} else if _, err := s.Location(); err != nil {
		errs = append(errs, err)
	}

	if _, err := s.WindowRange(); err != nil {
		errs = append(errs, err) // NewWindow 的错误已带 window.* 前缀，不再重复包装
	}

	if s.EvaluateInterval.Std() < time.Second {
		errs = append(errs, fmt.Errorf("schedule.evaluateInterval = %s is too small (at least 1s)", s.EvaluateInterval))
	}
	if s.DeadlineWait.Std() < 0 {
		errs = append(errs, fmt.Errorf("schedule.deadlineWait = %s must not be negative", s.DeadlineWait))
	}
	if s.ProtectLead.Std() < 0 {
		errs = append(errs, fmt.Errorf("schedule.protectLead = %s must not be negative", s.ProtectLead))
	}
	if s.DecisionLogRetentionDays < 1 {
		errs = append(errs, fmt.Errorf("schedule.decisionLogRetentionDays = %d must be at least 1", s.DecisionLogRetentionDays))
	}

	if s.WorkCluster != "" && s.WorkCluster == s.OffCluster {
		errs = append(errs, fmt.Errorf("schedule.workCluster and schedule.offCluster must differ (both are %q)", s.WorkCluster))
	}

	// 告警命令在启用时必须是"能被 root 安全 exec 的东西"：绝对路径、存在的普通文件、
	// 至少 owner 有执行位。参数不在这里——命令是固定的，事件内容走 stdin 的 JSON。
	if s.NotifyCmd != "" && s.Enabled {
		if !filepath.IsAbs(s.NotifyCmd) {
			errs = append(errs, fmt.Errorf("schedule.notifyCmd %q must be an absolute path (hub runs as root; no $PATH lookup)", s.NotifyCmd))
		} else if info, err := os.Stat(s.NotifyCmd); err != nil {
			errs = append(errs, fmt.Errorf("schedule.notifyCmd %q: %v", s.NotifyCmd, err))
		} else if info.IsDir() {
			errs = append(errs, fmt.Errorf("schedule.notifyCmd %q is a directory, not an executable", s.NotifyCmd))
		} else if info.Mode().Perm()&0o100 == 0 {
			errs = append(errs, fmt.Errorf("schedule.notifyCmd %q has no execute permission for the owner", s.NotifyCmd))
		}
	}

	if s.Enabled {
		errs = append(errs, s.validateEnabled(h)...)
	}
	return errors.Join(errs...)
}

// validateEnabled 只在启用时运行：所有依赖项都必须齐全，否则拒绝启动。
// 宁可启动失败，也不带着缺项的调度器静默运行（fail closed）。
func (s Schedule) validateEnabled(h Hub) []error {
	var errs []error
	need := func(field, v string) {
		if strings.TrimSpace(v) == "" {
			errs = append(errs, fmt.Errorf("schedule.%s is required when schedule.enabled is true", field))
		}
	}
	need("calendar", s.Calendar)
	need("nodes", s.Nodes)
	need("holdFile", s.HoldFile)
	need("decisionLog", s.DecisionLog)
	need("workCluster", s.WorkCluster)
	need("offCluster", s.OffCluster)

	// 两个集群必须在注册表里：否则调度会去搬到一个不存在的集群。
	for field, name := range map[string]string{"workCluster": s.WorkCluster, "offCluster": s.OffCluster} {
		if name == "" {
			continue
		}
		if _, ok := h.Cluster(name); !ok {
			errs = append(errs, fmt.Errorf("schedule.%s %q is not in clusters: the scheduler would move nodes to a cluster it cannot reach", field, name))
		}
	}
	return errs
}

// expandPaths 展开调度段里的路径（~ 与环境变量），日志里出现的必须是真实路径。
func (s *Schedule) expandPaths() {
	s.Calendar = Expand(s.Calendar)
	s.Nodes = Expand(s.Nodes)
	s.HoldFile = Expand(s.HoldFile)
	s.DecisionLog = Expand(s.DecisionLog)
}
