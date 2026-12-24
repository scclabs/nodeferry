package schedule

import (
	"errors"
	"time"
)

// NodeFact 是评估一台节点所需的最小事实，由 hub 的 Status 视图映射而来。
//
// 只保留评估要用的字段：名字、当前所在集群、成员状态、是否在线。
// 不保存任何进度——节点状态以节点为准，每次评估重新读取（研究底稿 §六）。
type NodeFact struct {
	Name       string // 节点名（与 nodes.txt 对齐）
	Cluster    string // 当前所属集群；空表示未归属
	Membership string // assigned / incomplete / unassigned / unconfirmed / migrating / unknown
	Online     bool
}

// Row 是一台节点的一条决策，写入决策日志。
type Row struct {
	Node    string  `json:"node"`
	Current string  `json:"current"`
	Target  Target  `json:"target"`
	Verdict Verdict `json:"verdict"`
	Reason  string  `json:"reason"`
}

// Result 是一次评估的全部结论。
type Result struct {
	Desired Target // 本次期望方向（窗口与日历决定）
	Verdict Verdict
	Rows    []Row
	// Reason 是结论级别的原因说明：guard_failed 时是守卫错误本身
	// （日历过期、时区非法……），告警据此可行动。其余结论为空。
	Reason string
}

// Plan 是 Evaluate 的全部输入（纯数据，无 IO）。
type Plan struct {
	Now      time.Time
	Loc      *time.Location
	Window   Window
	Calendar Calendar
	WorkName string // 期望在工作时段所属的集群（如 maas）
	OffName  string // 期望在其余时段所属的集群（如 mlops）
	Nodes    []string
	Facts    []NodeFact // hub 视图快照；按 Name 匹配 Nodes
	Enabled  bool
	Held     bool
	Busy     bool
	GuardErr error // 任一守卫（时区/清单等）已经不过
	Deadline time.Time
}

// Evaluate 给出一次评估的结论与每台节点的决策。纯函数：不读时钟、不写文件、不发起搬动。
//
// 规则（与提案 §四一致）：
//   - 期望集群 = Desired(now)：工作时段 → WorkName，否则 → OffName。
//   - 清单里的节点在视图中找不到：记为 unknown（不猜，不当作已收敛）。
//   - 离线节点（!Online）：记为 offline，隔离在本次搬运名单之外，不计入漂移也不计为已收敛。
//   - 只有在线且 membership == assigned 的节点才可搬；其余状态记为 skipped，
//     不计入漂移（它们无法安全搬动，不能让"搬不动"的机器把整体判成 act）。
//   - 漂移 = 至少一台在线可搬节点当前不在期望集群。
//   - 结论交给 Decide。
func Evaluate(p Plan) Result {
	guard := p.GuardErr
	var desired Target
	if p.Calendar != nil {
		var err error
		desired, err = Desired(p.Now, p.Loc, p.Window, p.Calendar)
		if guard == nil && err != nil {
			guard = err
		}
	} else if guard == nil {
		guard = errors.New("calendar is nil")
	}
	wantCluster := p.OffName
	if desired == TargetWork {
		wantCluster = p.WorkName
	}

	byName := make(map[string]NodeFact, len(p.Facts))
	for _, f := range p.Facts {
		byName[f.Name] = f
	}

	res := Result{Desired: desired}
	if guard != nil {
		res.Reason = guard.Error()
	}
	drifted := false
	incomplete := false
	offline := false
	for _, name := range p.Nodes {
		f, ok := byName[name]
		row := Row{Node: name, Target: desired}
		switch {
		case !ok:
			incomplete = true
			row.Verdict = "unknown"
			row.Reason = "node not in hub view: not judged as converged, not moved"
		case !f.Online:
			offline = true
			row.Current = f.Cluster
			row.Verdict = "offline"
			row.Reason = "node is offline: excluded from move until it reconnects"
		case f.Membership != "assigned":
			row.Current = f.Cluster
			row.Verdict = "skipped"
			row.Reason = "membership " + f.Membership + ": not movable, handled by a person"
		case f.Cluster == wantCluster:
			row.Current = f.Cluster
			row.Verdict = "in_place"
			row.Reason = "already in " + wantCluster
		default:
			row.Current = f.Cluster
			row.Verdict = "drift"
			row.Reason = "in " + f.Cluster + ", want " + wantCluster
			drifted = true
		}
		res.Rows = append(res.Rows, row)
	}

	res.Verdict = Decide(Input{
		Enabled:    p.Enabled,
		Held:       p.Held,
		GuardErr:   guard,
		Busy:       p.Busy,
		Drifted:    drifted,
		Incomplete: incomplete,
		Offline:    offline,
		Now:        p.Now,
		Deadline:   p.Deadline,
	})
	return res
}
