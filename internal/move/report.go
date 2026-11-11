package move

import (
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// 机器可读报告（A2）。
//
// 设计要点（详见 docs/ferry/dev-plan.md §3.1 与 A2/A3 的验收项）：
//
//   - **纯输出物，不落工具状态**。报告是"这一次运行的事实快照"，写完就与工具无关；
//     它不参与下一次决策，因此不违反"无状态"。删掉它，下次运行的行为一字不变。
//   - **schema 版本随字段语义变**。`schema` 字段先给消费方一个明确的判据；
//     字段只增不改语义，改语义就换版本号——上层协调器（ferryctl）据此决定怎么解析。
//   - **"没执行"必须能与"失败"区分**。跳过走 `outcome=skipped` + `skipReason`，
//     绝不混进 `failed`：合并会让成功率分母与熔断计数同时出错（见 skipReason 的注释）。
//   - **limbo 显式表达**。`migrationDone` 把"失败发生在破坏性步骤之后"（搬迁动作其实
//     已经走完，只剩验收）与"搬了一半"分开——这是人判断该重跑还是该反向搬的关键。

// ReportSchema 是报告格式的版本号。字段语义变更时递增（字段只增不改语义）。
const ReportSchema = "nodeferry.report/v1"

// 报告种类。
const (
	// ReportKindApply：真实执行（含 `--plan` 的计划，靠 item.plan 区分）。
	ReportKindApply = "apply"
	// ReportKindStatus：只读现状查询（`move status`），用 nodes 而不是 items。
	ReportKindStatus = "status"
)

// 单台节点的结果分类。四个值互斥且穷尽。
const (
	// OutcomeOK：执行完毕且验收通过；"已在目标集群、只做验收"也算 ok。
	OutcomeOK = "ok"
	// OutcomeFailed：执行中失败。需要人跟进。
	OutcomeFailed = "failed"
	// OutcomeSkipped：**根本没开始**，节点与执行前完全一样。不是失败。
	OutcomeSkipped = "skipped"
	// OutcomePlanned：`--plan` 下的预检结论，零副作用。
	OutcomePlanned = "planned"
)

// Report 是一次运行的完整结果。
type Report struct {
	Schema    string    `json:"schema"`
	Tool      string    `json:"tool"`
	Version   string    `json:"version"`
	Kind      string    `json:"kind"`
	StartedAt time.Time `json:"startedAt"`
	// ElapsedMS 是**本次实际总耗时**（startedAt 到收尾的真实流逝），不是逐台耗时之和。
	ElapsedMS int64  `json:"elapsedMs"`
	To        string `json:"to,omitempty"`
	Plan      bool   `json:"plan"`
	// ExitCode 与进程退出码同源（0 成功 / 1 失败 / 3 跳过）。
	// 放进报告是为了让只拿到文件（比如 cron 重定向）的消费方也能判定结果。
	ExitCode int `json:"exitCode"`
	// Concurrency 是本次实际用的并发度（同时处于不可逆窗口的机器数上限）。
	// 写进报告是为了事后能解释"为什么那天 N 台一起坏"；单台路径与 status 缺省。
	Concurrency int `json:"concurrency,omitempty"`
	// BatchLockFile 是本次使用的批次锁路径；空表示没取锁。
	BatchLockFile string      `json:"batchLockFile,omitempty"`
	Summary       Summary     `json:"summary"`
	Items         []Item      `json:"items,omitempty"`
	Nodes         []NodeEntry `json:"nodes,omitempty"`
}

// Summary 是逐项结果的汇总。成功率为消费方自行计算（分母是否含跳过由它决定）。
type Summary struct {
	Total     int   `json:"total"`
	OK        int   `json:"ok"`
	Failed    int   `json:"failed"`
	Skipped   int   `json:"skipped"`
	Planned   int   `json:"planned"`
	ElapsedMS int64 `json:"elapsedMs"`
}

// Item 是一台节点的结果。
type Item struct {
	Node string `json:"node"`
	// NodeIP 是判定出的节点地址；未判定出来时为空。
	NodeIP string `json:"nodeIP,omitempty"`
	// Path 是这次走哪条路（source / no-source / verify-only）；没走到判定则为空。
	Path    string `json:"path,omitempty"`
	Outcome string `json:"outcome"`
	// SkipReason 只在 outcome=skipped 时有值：busy / batch_locked / interrupted。
	SkipReason string `json:"skipReason,omitempty"`
	// Plan 标记这一项是预检结论而非真实执行（`--plan`）。
	Plan bool `json:"plan"`
	// MigrationDone 表示失败发生在所有破坏性步骤之后——搬迁动作已走完，只剩验收。
	// 这是判断"该重跑验收还是该反向搬"的关键，因此必须显式给出。
	MigrationDone bool   `json:"migrationDone"`
	FailedAt      string `json:"failedAt,omitempty"`
	Error         string `json:"error,omitempty"`
	ElapsedMS     int64  `json:"elapsedMs"`
}

// NodeEntry 是只读现状查询（`move status`）里一台节点的事实。
//
// 事实分两层，刻意分开：
//   - 结构化字段（Cluster 到 GPUDevices）：给脚本与上层协调器消费，属**冻结契约**
//     （字段语义见 docs/ferry/contract.md，只增不改）。
//   - Health / Notes：给人读的字符串，措辞随时可改，**不是契约**。
//
// 为什么不整个塞进 nodefacts.Facts：那会把 nodefacts 的内部字段名变成对外契约，
// 以后改个字段名就是破坏性变更。这里只摘消费方真正要用的稳定子集，
// 代价是维护一张映射表——映射点也只有一个（EntryFrom）。
//
// **Error 非空表示采集失败**：那时其余事实字段一律缺省，消费方不得把缺省读成
// false/0——"没采到"与"采到了、值就是 false"是两件事。因此事实字段全部 omitempty。
// 缺省的 bool/int 一律按 false/0 解释（如 hasLocalProxy 缺省 = 这台机器不需要代理）。
type NodeEntry struct {
	Node        string `json:"node"`
	NodeIP      string `json:"nodeIP,omitempty"`
	CollectedAt string `json:"collectedAt,omitempty"`

	// 归属：这台节点现在算哪个集群的。
	Cluster     string `json:"cluster,omitempty"`
	ClusterKind string `json:"clusterKind,omitempty"`
	// CAFingerprint 是节点实际信任的 CA（公钥 sha256）。归属判定靠它，
	// 排障时也靠它分辨"节点连的是哪个集群"。
	CAFingerprint string `json:"caFingerprint,omitempty"`

	// 身份完整度：ClusterKind 只说"像不像成员"，这几个字段说"缺哪一块"。
	KubeletState         string `json:"kubeletState,omitempty"`
	KubeletConf          bool   `json:"kubeletConf,omitempty"`
	BootstrapKubeletConf bool   `json:"bootstrapKubeletConf,omitempty"`
	ClientCertCN         string `json:"clientCertCN,omitempty"`
	// CertDaysLeft 为负表示已过期；证书不存在时该值为 0 且 ClientCertCN 为空。
	CertDaysLeft int `json:"certDaysLeft,omitempty"`

	// 代理：HasLocalProxy 说"这台机器该不该有本地代理"，ProxyUpstreams 说"实际指向哪"。
	// 两者必须一起看——控制面的 upstream 为空是正常的（不需要代理），
	// 计算节点的为空才是故障。
	HasLocalProxy  bool     `json:"hasLocalProxy,omitempty"`
	ProxyUpstreams []string `json:"proxyUpstreams,omitempty"`
	KubeletServer  string   `json:"kubeletServer,omitempty"`

	// 版本与资源。
	KubeletVersion    string `json:"kubeletVersion,omitempty"`
	ContainerdVersion string `json:"containerdVersion,omitempty"`
	// GPUDevices 是宿主上 /dev/nvidia* 的个数；0 表示无 GPU（普通节点属正常）。
	GPUDevices int `json:"gpuDevices,omitempty"`

	Health []string `json:"health,omitempty"`
	Notes  []string `json:"notes,omitempty"`
	Error  string   `json:"error,omitempty"`
}

// NewReport 造一份带公共头的报告。
func NewReport(kind, version, to string, plan bool, started time.Time) *Report {
	return &Report{
		Schema:    ReportSchema,
		Tool:      "nodeferry",
		Version:   version,
		Kind:      kind,
		StartedAt: started,
		To:        to,
		Plan:      plan,
	}
}

// SetExitCode 记录与进程退出码同源的结果码（0 成功 / 1 失败 / 3 跳过）。
func (r *Report) SetExitCode(code int) { r.ExitCode = code }

// AddItems 把批量结果逐台折算成报告项，并刷新汇总。
func (r *Report) AddItems(items []BatchItem) {
	for _, it := range items {
		r.Items = append(r.Items, itemFrom(it))
	}
	r.finish()
}

// AddItem 把单台结果折算成报告项，并刷新汇总。
func (r *Report) AddItem(node string, res *Result, err error, elapsed time.Duration) {
	r.Items = append(r.Items, itemFrom(BatchItem{Node: node, Result: res, Err: err, Elapsed: elapsed}))
	r.finish()
}

// AddNodes 把只读现状折算成报告项，并刷新汇总。
func (r *Report) AddNodes(nodes []NodeStatus) {
	for _, st := range nodes {
		r.Nodes = append(r.Nodes, EntryFrom(st))
	}
	r.finish()
}

// AddNodeError 记录一台连判定都没走到的节点（例如采集失败）。
func (r *Report) AddNodeError(node string, err error) {
	r.Nodes = append(r.Nodes, NodeErrorEntry(node, err))
	r.finish()
}

// EntryFrom 把一台节点的现状折算成报告项。"状态 → 报告"只有一个折算点，
// 因此它也是结构化字段（契约）的唯一来源。
func EntryFrom(st NodeStatus) NodeEntry {
	f := st.Facts
	e := NodeEntry{
		Node:   st.NodeName,
		NodeIP: st.NodeIP,

		Cluster:       st.Cluster,
		ClusterKind:   st.ClusterKind,
		CAFingerprint: f.CAFingerprint,

		KubeletState:         f.KubeletState,
		KubeletConf:          f.KubeletConf,
		BootstrapKubeletConf: f.BootstrapKubeletConf,
		ClientCertCN:         f.ClientCertCN,
		CertDaysLeft:         f.CertDaysLeft,

		HasLocalProxy:  usesLocalProxy(f),
		ProxyUpstreams: f.ProxyUpstreams,
		KubeletServer:  f.KubeletServer,

		KubeletVersion:    f.KubeletVersion,
		ContainerdVersion: f.ContainerdVersion,
		GPUDevices:        f.GPU.Devices,

		Health: st.Health,
		Notes:  st.Notes,
	}
	// 零值时间会格式化成 0001-01-01T00:00:00Z——那不是"采集于某时刻"，是噪音。
	if !st.CollectedAt.IsZero() {
		e.CollectedAt = st.CollectedAt.Format(time.RFC3339)
	}
	return e
}

// NodeErrorEntry 是采集失败时的占位项：**必须留痕**，否则报告里"少了一台"看不出来。
func NodeErrorEntry(node string, err error) NodeEntry {
	entry := NodeEntry{Node: node}
	if err != nil {
		entry.Error = err.Error()
	}
	return entry
}

// itemFrom 是"结果 → 报告项"的唯一折算点，保证单台与批量两条路径的输出一致。
func itemFrom(it BatchItem) Item {
	out := Item{
		Node:      it.Node,
		Plan:      it.Result != nil && it.Result.Planned,
		ElapsedMS: it.Elapsed.Milliseconds(),
	}
	if it.Result != nil {
		out.Path = string(it.Result.Path)
		out.NodeIP = it.Result.NodeIP
		out.FailedAt = it.Result.FailedAt
		out.MigrationDone = it.Result.MigrationDone()
	}
	switch {
	case it.Skipped:
		// 没执行：跳过原因原样给出，绝不折算成失败。
		out.Outcome = OutcomeSkipped
		out.SkipReason = string(it.SkipReason)
	case it.Err != nil:
		out.Outcome = OutcomeFailed
		out.Error = it.Err.Error()
	case out.Plan:
		out.Outcome = OutcomePlanned
	default:
		out.Outcome = OutcomeOK
	}
	return out
}

// finish 重算汇总与总耗时。汇总由 items/nodes 派生，不单独维护计数。
func (r *Report) finish() {
	s := Summary{}
	for _, it := range r.Items {
		s.Total++
		switch it.Outcome {
		case OutcomeOK:
			s.OK++
		case OutcomeFailed:
			s.Failed++
		case OutcomeSkipped:
			s.Skipped++
		case OutcomePlanned:
			s.Planned++
		}
	}
	for range r.Nodes {
		s.Total++
	}
	// elapsedMs 是**本次实际总耗时**（StartedAt 到收尾的真实流逝），不是逐台耗时之和：
	// 串行时二者碰巧相等，并发之后差 N 倍，而契约与消费方要的始终是"这次作业花了多久"。
	// 逐台耗时仍旧在 items[].elapsedMs 与结果表的"耗时"列里，没有丢。
	if r.StartedAt.IsZero() {
		// 兜底：没有起点就算不出流逝（直接构造 Report 的调用方），退回逐台求和。
		for _, it := range r.Items {
			s.ElapsedMS += it.ElapsedMS
		}
	} else {
		s.ElapsedMS = time.Since(r.StartedAt).Milliseconds()
	}
	r.Summary = s
	r.ElapsedMS = s.ElapsedMS
}

// EffectiveExitCode 按报告内容推导退出码，与进程退出码的契约一致：
// 有失败退 1（失败优先于跳过），只有跳过退 3，否则退 0。
//
// 它是"报告自洽"的保证：只拿到报告的消费方不必再理解命令行的细节。
func (r *Report) EffectiveExitCode() int {
	switch {
	case r.Summary.Failed > 0:
		return 1
	case r.Summary.Skipped > 0:
		return 3
	default:
		return 0
	}
}

// WriteJSONTo 把报告写成 JSON。缩进便于人直接看，消费方用 jq 也好读。
//
// 刻意不叫 WriteTo：那是 io.WriterTo 的方法名，签名不同会造成误用。
func (r *Report) WriteJSONTo(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return fmt.Errorf("写出报告失败: %w", err)
	}
	return nil
}
