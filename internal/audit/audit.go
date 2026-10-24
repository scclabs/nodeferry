// Package audit 实现只读巡检。
//
// 架构（这是与 bash 版最大的结构差异）：
//
//	Collect  —— 唯一的 I/O 层：并发采集集群状态与节点事实，产出完整的 State；
//	Check    —— 纯函数：只读 State，不碰网络/文件系统，因此可以完全离线单测；
//	Render   —— 只负责呈现（text / json）与退出码。
//
// 这样"判据"与"取数"解耦：判据出错的概率被单测压住，取数出错会被显式记录到 State 的 *Err 字段，
// 而不是像 bash 那样让空变量悄悄流过比较。
package audit

import (
	"encoding/json"
	"fmt"
)

// Level 是结论级别。
type Level int

const (
	// LevelOK 表示检查通过。
	LevelOK Level = iota
	// LevelWarn 表示需要注意但不阻塞（如证书 30 天内到期）。
	LevelWarn
	// LevelFail 表示必须处理（会导致迁移失败或已存在错配）。
	LevelFail
)

func (l Level) String() string {
	switch l {
	case LevelOK:
		return "OK"
	case LevelWarn:
		return "WARN"
	case LevelFail:
		return "FAIL"
	default:
		return "UNKNOWN"
	}
}

// MarshalJSON 让 JSON 输出里是 "OK"/"WARN"/"FAIL"，便于监控直接消费。
func (l Level) MarshalJSON() ([]byte, error) { return json.Marshal(l.String()) }

// Finding 是一条巡检结论。
type Finding struct {
	Check   string         `json:"check"`
	Level   Level          `json:"level"`
	Target  string         `json:"target"`
	Message string         `json:"message"`
	Detail  map[string]any `json:"detail,omitempty"`
}

// Check 是一条巡检规则。实现必须是纯函数（只读 State）。
type Check interface {
	// ID 是稳定的机器可读标识（出现在 JSON 与文档里）。
	ID() string
	// Title 是中文标题。
	Title() string
	// Run 返回该规则的全部结论。
	Run(st *State) []Finding
}

// DefaultChecks 返回内置规则集，顺序即输出顺序。
func DefaultChecks() []Check {
	return []Check{
		RegistryCheck{},
		ClusterCACheck{},
		ClusterHealthCheck{},
		NodeCheck{},
		ControlPlaneHygieneCheck{},
		DualMembershipCheck{},
		LocalHygieneCheck{},
	}
}

// Summary 是汇总结论。
type Summary struct {
	OK   int `json:"ok"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
}

// Add 计入一条结论。
func (s *Summary) Add(l Level) {
	switch l {
	case LevelOK:
		s.OK++
	case LevelWarn:
		s.Warn++
	case LevelFail:
		s.Fail++
	}
}

// Report 是一次巡检的完整结果。
type Report struct {
	Findings []Finding `json:"findings"`
	Summary  Summary   `json:"summary"`
}

// RunChecks 顺序执行规则并汇总。
func RunChecks(st *State, checks []Check) Report {
	rep := Report{}
	for _, c := range checks {
		for _, f := range c.Run(st) {
			if f.Check == "" {
				f.Check = c.ID()
			}
			if f.Detail == nil {
				f.Detail = map[string]any{}
			}
			rep.Findings = append(rep.Findings, f)
			rep.Summary.Add(f.Level)
		}
	}
	return rep
}

// HasFailure 表示存在 FAIL（决定进程退出码）。
func (r Report) HasFailure() bool { return r.Summary.Fail > 0 }

// finding 构造结论的便捷函数。
func finding(check string, level Level, target, format string, args ...any) Finding {
	return Finding{Check: check, Level: level, Target: target, Message: fmt.Sprintf(format, args...)}
}
