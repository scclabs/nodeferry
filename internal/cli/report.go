package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是**机器可读输出**的唯一事实源（契约：docs/contracts/contract-report.md）。
//
// 为什么它必须只有一个出口：读它的是告警与工单机器人，不是人。字段名一旦漂移，
// 它们会静默地读到空值而毫无提示——所以字段是**冻过的**，docscheck 会对着契约文档
// 逐字核对（代码里新增字段而契约没写 = CI 失败）。
//
// 为什么人读输出与它同源：`status`/`move` 打出来的表格与这份 JSON 来自同一个
// `wire.StatusResponse`。分开构造两套视图，迟早会出现"表格说成功、JSON 说未知"
// 这种没法照做的现场。
const (
	// ReportSchema 是报告格式的版本标识；字段语义变化时改它，不改字段名。
	ReportSchema = "nodeferry.report/v1"

	// ReportKindStatus 是查询类报告（`status --report`）。
	ReportKindStatus = "status"
	// ReportKindMove 是搬运类报告（`move --report`）：含本批次的最终逐台结论。
	ReportKindMove = "move"
	// ReportKindHubInit 是执行机初始化报告（`hub init --report`）。
	//
	// 生命周期命令族（hub init / agent install|doctor|upgrade|uninstall / service）都用
	// `operations[]` 描述"对哪台机器做了什么"；读报告的人必须忽略不认识的 kind
	// （契约 §1：新增 kind 不算破坏性变更）。
	ReportKindHubInit = "hub-init"
	// ReportKindAgentInstall 是节点安装报告（`agent install --report`）：每台一条 operations[]。
	ReportKindAgentInstall = "agent-install"
	// ReportKindAgentDoctor 是节点体检报告（`agent doctor --report`）：每台一条 operations[]，
	// 检查项进 steps[]（把“没查”记成 done 是这里最要防的一种谎）。
	ReportKindAgentDoctor = "agent-doctor"
	// ReportKindAgentUpgrade 是节点升级报告（`agent upgrade --report`）：每台一条 operations[]；
	// `backup` 字段在这里最重要——它是唯一的人工回滚点。
	ReportKindAgentUpgrade = "agent-upgrade"
	// ReportKindAgentUninstall 是节点卸载报告（`agent uninstall --report`）。
	ReportKindAgentUninstall = "agent-uninstall"
	// ReportKindService 是服务与日志报告（`service …--report`）：每台一条 operations[]。
	ReportKindService = "service"

	// 生命周期动作名（契约 contract-report.md §4 的 action 取值）。它们与 kind 不是一回事：
	// kind 说"这是哪一类报告"，action 说"对这台机器做了什么"——两个词表各管一件事，
	// 值都与契约逐字一致（拼错就等于把报告写给了一个不存在的动作）。
	ActionHubInit        = "hub-init"
	ActionInstall        = "install"
	ActionDoctor         = "doctor"
	ActionUpgrade        = "upgrade"
	ActionUninstall      = "uninstall"
	ActionServiceStatus  = "service-status"
	ActionServiceRestart = "service-restart"
	ActionServiceLogs    = "service-logs"

	// reportStdout 是 `--report` 的特殊取值：报告写 stdout（此时抑制人读输出）。
	reportStdout = "-"
)

// Report 是一次查询或一次搬运的机器可读快照。
type Report struct {
	Schema string `json:"schema"`
	// Kind 区分来源：status（只读查询）与 move（一次搬运）。
	Kind string `json:"kind"`
	// Version 是客户端版本（写报告的那个二进制）。
	Version string `json:"version"`
	// HubVersion 是 hub 自报的版本；连不上 hub 时报告根本不会产生。
	HubVersion string `json:"hubVersion"`
	// GeneratedAt 是生成时刻（RFC3339，本地时区）。
	GeneratedAt string `json:"generatedAt"`
	// Nodes 是 hub 的在线视图（心跳只证通道活着，不证节点健康）。
	Nodes []ReportNode `json:"nodes,omitempty"`
	// Batches 是批次运行态；move 报告里只有一个（本次这一批）。
	Batches []ReportBatch `json:"batches,omitempty"`
	// Operations 是生命周期命令族的逐台动作流水（hub init / agent … / service）；
	// 查询与搬运类报告没有它。字段契约见 docs/contracts/contract-report.md §4。
	Operations []ReportOperation `json:"operations,omitempty"`
}

// ReportBatch 是一个批次的运行态。
type ReportBatch struct {
	BatchID string `json:"batchId"`
	From    string `json:"from"`
	To      string `json:"to"`
	// State 取值：running / succeeded / failed / skipped。
	State string `json:"state"`
	// Accepted 是受理的节点数（被就绪核对按台跳过的记在 Skipped）。
	Accepted int `json:"accepted"`
	// Skipped 是"受理了但这一批没轮到"的节点及原因（冷却/熔断）。
	Skipped []ReportSkip `json:"skipped,omitempty"`
	// Nodes 是逐台结果。
	Nodes []ReportNode `json:"nodes,omitempty"`
}

// ReportSkip 是受理阶段就被跳过的节点（发生在任何动作之前）。
type ReportSkip struct {
	Node   string `json:"node"`
	Reason string `json:"reason"`
}

// ReportNode 是一台机器的状态（在线视图与批次逐台结果共用）。
type ReportNode struct {
	Node      string `json:"node"`
	MachineID string `json:"machineId"`
	// State 取值（批次）：pending / running / done / failed / skipped / unknown；
	// 在线视图里为空（那里的判据是 online 与 lastHeartbeat）。
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Actions 是这台机器在本批次里逐个动作的状态。
	Actions []ReportAction `json:"actions,omitempty"`
	// Cluster 是这台机器**现在**属于哪套集群（展示词：集群名 / 搬家中 A→B / 未接入 /
	// 待人工确认 / 未知；hub 没上报身份摘要时为空）。
	// 它与 Membership 一起构成"这台算谁的"：只看 Cluster 会把"搬家中"误读成"还在源集群"。
	Cluster    string `json:"cluster,omitempty"`
	Membership string `json:"membership,omitempty"`
	// Movable 是 hub 对"现在能不能搬"的三态结论：yes / no / unknown（空 = 本次没判定）。
	// unknown 的意思是**判据读不到**，不是"不能搬"——别把它当 no 用。
	Movable       string `json:"movable,omitempty"`
	MovableReason string `json:"movableReason,omitempty"`
	// IdentityAt 是身份摘要的采集时刻（RFC3339，空 = 这台没上报摘要）。
	// 它是**快照**的时刻，不是健康状态：展示与告警都必须带上它。
	IdentityAt string `json:"identityAt,omitempty"`
	// Online 只表示"心跳新鲜、通道活着"，**不等于节点健康**。
	Online bool `json:"online"`
	// LastHeartbeat 是最后一次心跳的时刻（RFC3339；从没心跳过则为空）。
	LastHeartbeat string `json:"lastHeartbeat,omitempty"`
	AgentVersion  string `json:"agentVersion,omitempty"`
	Address       string `json:"address,omitempty"`
	// Warnings 是风险告知（GPU 等）：不阻断，但读报告的人必须看见。
	Warnings []string `json:"warnings,omitempty"`
}

// ReportAction 是一个动作在节点上的落地状态。
type ReportAction struct {
	Action string `json:"action"`
	State  string `json:"state"`
	// UpdatedAt 是节点落盘该状态的时间（RFC3339；未落盘则为空）。
	UpdatedAt string `json:"updatedAt,omitempty"`
	// Reason 是失败原因或跳过的理由（成功时为空）。
	Reason string `json:"reason,omitempty"`
}

// ReportOperation 是**一次生命周期动作落在某台机器上**的记录。
//
// 为什么与 batches/nodes 分开：那两处描述的是"搬运"（业务面），而这里是"装与养"
// （生命周期面）。混进 nodes 会让读了半年 move 报告的脚本突然多出语义不同的条目。
type ReportOperation struct {
	// Target 是被操作的那台机器（hub init 是执行机自己；agent/service 是目标节点）。
	Target string `json:"target"`
	// MachineID 是节点侧的身份（执行机上的 hub init 没有它，为空）。
	MachineID string `json:"machineId,omitempty"`
	// Action 取值见下面那组 Action* 常量（契约 contract-report.md §4 的 action 词表）：
	// hub-init / install / doctor / upgrade / uninstall / service-*。它与 kind 不是同一个词表。
	Action string `json:"action"`
	// Result 取值：done / failed / skipped（skipped = 未执行，与"失败"严格分开）。
	Result  string `json:"result"`
	Changed bool   `json:"changed"`
	// Reason 说明为什么是这个结果；失败与跳过必须写清。
	Reason string `json:"reason,omitempty"`
	// StartedAt / FinishedAt 是这一步动作的开始与结束时刻（RFC3339，本地时区）。
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	// Operator 是发起者（user@host）：事后要能回答"这次是谁动的"。
	Operator string `json:"operator,omitempty"`
	// Backup 是被替换掉的旧二进制的备份路径（升级/重装时才有）。
	Backup string `json:"backup,omitempty"`
	// Steps 是本次实际跑到的步骤（name / state / reason），排障用。
	Steps []ReportStep `json:"steps,omitempty"`
}

// ReportStep 是 operations[].steps 里的一步。
type ReportStep struct {
	Name  string `json:"name"`
	State string `json:"state"`
	// Reason 说明这一步为什么是这个结果。
	Reason string `json:"reason,omitempty"`
}

// newReport 从 hub 的回答造一份报告。
//
// 空响应也要造出合法报告（schema/kind/时间都在）：读报告的人先看 schema，
// 一份"文件存在但空"的 JSON 会让告警脚本报解析错，而不是报"没有批次"。
func newReport(kind, clientVersion string, resp *wire.StatusResponse) *Report {
	rep := &Report{
		Schema:      ReportSchema,
		Kind:        kind,
		Version:     clientVersion,
		HubVersion:  resp.GetHubVersion(),
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	for _, n := range resp.GetNodes() {
		rep.Nodes = append(rep.Nodes, ReportNode{
			Node:          n.GetName(),
			MachineID:     n.GetMachineId(),
			Cluster:       clusterText(n),
			Membership:    n.GetMembership(),
			Movable:       n.GetMovable(),
			MovableReason: n.GetMovableReason(),
			IdentityAt:    unixRFC3339(n.GetIdentityAtUnix()),
			Online:        n.GetOnline(),
			LastHeartbeat: unixRFC3339(n.GetLastHeartbeatUnix()),
			AgentVersion:  n.GetAgentVersion(),
			Address:       n.GetAddress(),
		})
	}
	for _, b := range resp.GetBatches() {
		rb := ReportBatch{
			BatchID: b.GetBatchId(),
			From:    b.GetFromCluster(),
			To:      b.GetToCluster(),
			State:   b.GetState(),
		}
		for _, n := range b.GetNodes() {
			rb.Nodes = append(rb.Nodes, reportNodeOf(n))
			if n.GetState() != "skipped" {
				rb.Accepted++
			}
		}
		rep.Batches = append(rep.Batches, rb)
	}
	return rep
}

// newMoveReport 造一份搬运报告：本次这一批 + 受理阶段的按台跳过。
//
// 为什么把"受理时被跳过的"也写进去：报告要能单独回答"我这批机器都怎么样了"，
// 而冷却/熔断跳过的那几台在批次逐台结果里根本没有记录（它们从未进入批次）。
func newMoveReport(clientVersion string, b *wire.BatchStatus, skips []*wire.NodeSkip) *Report {
	rep := &Report{
		Schema:      ReportSchema,
		Kind:        ReportKindMove,
		Version:     clientVersion,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	rb := ReportBatch{
		BatchID: b.GetBatchId(),
		From:    b.GetFromCluster(),
		To:      b.GetToCluster(),
		State:   b.GetState(),
		Skipped: skipReasonOf(skips),
	}
	for _, n := range b.GetNodes() {
		rb.Nodes = append(rb.Nodes, reportNodeOf(n))
		if n.GetState() != "skipped" {
			rb.Accepted++
		}
	}
	rep.Batches = []ReportBatch{rb}
	return rep
}

// reportNodeOf 把 hub 的逐台进度翻成报告里的一台。
func reportNodeOf(n *wire.NodeProgress) ReportNode {
	out := ReportNode{
		Node:      n.GetNode(),
		MachineID: n.GetMachineId(),
		State:     n.GetState(),
		Reason:    n.GetReason(),
		Warnings:  n.GetWarnings(),
	}
	for _, a := range n.GetActions() {
		// 成功时**不写 reason**（契约 §2.1）：成败看 state，reason 是给人照做的那句话。
		// 成功动作的 Result 里装的是编码后的结果载荷（proto 字节），照着印出来就是
		// 一屏看不懂的乱码——真机 2026-11-14 的报告里就混着这样一段。
		var reason string
		if a.GetState() != "succeeded" {
			reason = string(a.GetResult())
		}
		out.Actions = append(out.Actions, ReportAction{
			Action:    actionNameOf(a.GetAction()),
			State:     a.GetState(),
			UpdatedAt: unixRFC3339(a.GetUpdatedAtUnix()),
			Reason:    reason,
		})
	}
	return out
}

// skipReasonOf 把受理阶段的按台跳过收进报告。
func skipReasonOf(skips []*wire.NodeSkip) []ReportSkip {
	out := make([]ReportSkip, 0, len(skips))
	for _, sk := range skips {
		out = append(out, ReportSkip{Node: sk.GetNode(), Reason: sk.GetReason()})
	}
	return out
}

// actionNameOf 把协议里的动作枚举翻成人读的动作名。
//
// 报告里印的是**契约里的名字**（`contract.Action`），不是枚举数字：读报告的是脚本与工单，
// 而契约名是唯一跨版本稳定的那个（枚举号属于协议细节，改名时不会跟着变）。
func actionNameOf(wa wire.Action) string {
	if a, err := contract.ActionFromWire(wa); err == nil {
		return string(a)
	}
	return wa.String()
}

// unixRFC3339 把 unix 秒转成 RFC3339；0 表示"没有这个时间"，留空而不是印 1970。
func unixRFC3339(sec int64) string {
	// 非正数一律当"没有这个时间"：契约说未落盘就省略。零值 time.Time 的 Unix()
	// 是 -62135596800，漏出去会印成 `0001-01-01T08:05:43+08:05`（真机上出现过）。
	if sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).Format(time.RFC3339)
}

// WriteJSONTo 把报告写成 JSON（缩进两格：报告要能被人直接看，也要能被 jq 读）。
func (r *Report) WriteJSONTo(w interface{ Write([]byte) (int, error) }) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// emitReport 输出机器可读报告。
//
// 两条硬约束（与旧报告出口一致，理由是它们出过事）：
//   - **不改变退出码**。写失败只提示、不把一次成功的搬运翻成失败（假红灯），
//     否则告警会引导操作者去撤销一次本来就成功的搬迁。
//   - **只写这一个出口**。`-` 走 stdout，其余当路径（目录不存在时按 0700 建好）。
//
// 其余情况（--report 没给、压根没有结果可写）都是静默 no-op。
func (a *App) emitReport(spec string, rep *Report) {
	if spec == "" || rep == nil {
		return
	}
	if spec == reportStdout {
		if err := rep.WriteJSONTo(a.Out); err != nil {
			fmt.Fprintf(a.ErrOut, "failed to write report to stdout: %v\n", err)
		}
		return
	}
	if dir := filepath.Dir(spec); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintf(a.ErrOut, "failed to create report directory %s: %v\n", dir, err)
			return
		}
	}
	f, err := os.Create(spec)
	if err != nil {
		fmt.Fprintf(a.ErrOut, "failed to write report %s: %v\n", spec, err)
		return
	}
	defer func() { _ = f.Close() }()
	if err := rep.WriteJSONTo(f); err != nil {
		fmt.Fprintf(a.ErrOut, "failed to write report %s: %v\n", spec, err)
	}
}

// quietForReport 报告写 stdout 时抑制人读输出（表格、汇总、提示）。
func quietForReport(spec string) bool { return spec == reportStdout }

// humanOut 返回人读输出该去哪：报告占了 stdout 时，人读输出改走 stderr。
//
// 为什么不干脆沉默：一次搬运要跑十几分钟，`--report -` 让人对着毫无输出的终端等，
// 分不清"在搬"还是"卡住了"。进度进 stderr、报告进 stdout 也是 Unix 的常规分工：
// 管道拿走结果，人看着进度。
func (a *App) humanOut(reportSpec string) io.Writer {
	if quietForReport(reportSpec) {
		return a.ErrOut
	}
	return a.Out
}
