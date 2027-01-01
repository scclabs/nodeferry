package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/notify"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 批次与单动作派发的运行态都在本文件：**全部只活在内存里**。
//
// 为什么不落盘（计划 §6）：节点是唯一事实源。hub 记的是"我下发了什么、谁回了什么"，
// 而"到底做了没有"由 agent 的本地进度账回答。落盘会让两处事实有机会互相否认，
// 而 hub 那份一定更旧。hub 重启后：批次没了 → 人重提交（actionId 变 → 节点按新幂等键
// 重新判断），agent 重连 → ReportState 把本地进度补回来（契约 §3.5）。

// Task 是一次单动作派发。
//
// 单动作是**最小**单位而不是特例：一台机器的整个批次也是由一串 Task 组成的，
// 因此"排障时只跑一个动作"与"跑完整流水线"走的是同一条代码路径（计划 §4 U4：
// 架构上永远只存在一个调度者，没有 --node 这种第二入口）。
type Task struct {
	BatchID   string
	MachineID string
	Name      string
	Action    contract.Action
	// Args 是已按 Action 解码的参数。切片1 由调用方给出（提交面把 payload 解出来），
	// 切片2 才由 hub 自己装配（现取运行时配置、发 bootstrap token、解析清单地址）。
	Args any
}

// TaskResult 是一次派发的结果。
type TaskResult struct {
	BatchID   string
	MachineID string
	Name      string
	Action    contract.Action
	State     contract.State
	Value     any
	Reason    string
	Started   time.Time
	Finished  time.Time
}

// Ok 报告这次派发是否成功落地。
func (r TaskResult) Ok() bool { return r.State == contract.StateSucceeded }

// DispatchTask 把单个动作送到某台机器并等回执。
//
// 它**不做就绪核对**（在线、名单、冷却、并发都是提交面的事，契约 §3.2）：那些判断
// 决定"这批要不要受理"，一旦受理，调度器只负责把既定的事做完。把两者混在一起，
// 就会出现"受理了但派发时又被某个护栏拦下"的二义状态。
//
// 唯一的例外是"取不到动作流"：这不是护栏，而是**受理时的就绪状况变了**
// （agent 掉线）。它返回 unknown 而不是 failed——hub 不知道节点动没动手，
// 而"不知道"与"失败"在报告里必须区分（契约 §3.5）。
// 注意返回值**必须是具名的**：下面的 defer 靠它把 Finished 写回调用方。
// 具名之前这里是 `return res` + `defer func(){ res.Finished = s.now() }()`，
// 而 defer 改动的是局部副本——返回值早就被复制走了。于是每个动作的 Finished
// 都是零值，报告里的 updatedAt 印成 `0001-01-01T08:05:43+08:05`
// （`time.Time{}.Unix()` = -62135596800 再按 Asia/Shanghai 的 LMT 格式化）。
func (s *Server) DispatchTask(ctx context.Context, t Task) (res TaskResult) {
	res = TaskResult{
		BatchID:   t.BatchID,
		MachineID: t.MachineID,
		Name:      t.Name,
		Action:    t.Action,
		Started:   s.now(),
	}
	defer func() { res.Finished = s.now() }()

	ch, ok := s.sessions.channel(t.MachineID)
	if !ok {
		res.State = contract.StateUnknown
		res.Reason = fmt.Sprintf("this agent has no usable action stream now (machine-id %s): the action was not delivered, so it cannot be determined whether the node acted", t.MachineID)
		return res
	}
	ch.SetBatchID(t.BatchID)
	s.log.Info("dispatching action", "batchId", t.BatchID, "machineId", t.MachineID, "action", t.Action)

	value, err := ch.Dispatch(ctx, contract.Node{Name: t.Name, MachineID: t.MachineID}, t.Action, t.Args)
	if err != nil {
		res.State, res.Reason = classifyDispatchError(err)
		s.log.Warn("action did not succeed", "batchId", t.BatchID, "machineId", t.MachineID, "action", t.Action,
			"state", res.State, "err", err)
		return res
	}
	res.State = contract.StateSucceeded
	res.Value = value
	// facts 回执里带回来的正是归属判据要的那几个量（见 nodefacts.Facts.Identity）：把它并进在线视图。
	// 这样 `status` / `nodes` 的归属跟着**节点的事实**走，而不是跟着连接走——顺带给出一个手动刷新开关：
	// `nodeferry hub dispatch --node <这台> --action facts`。合并按采集时刻单调，重放的历史回执
	// 不会把视图拉回去。
	s.absorbFactsIdentity(t.MachineID, value)
	// 验收的结论写在**结果里**（一组 CheckResult），不在“动作跑没跑成”上：agent 只报比对结论，
	// 判“这台到底算不算通过”是 hub 的事（契约 §2.5）。不判的话，一条 FAIL 的验收会让批次报成
	// “全部成功”、退出码 0，而现场那台机器其实没过关——真机第一次跑 verify 时，一条假 FAIL
	// 就这样被藏在了结果里（见 docs/archive/records/0.6.1-live.md）。
	if t.Action == contract.ActionVerify {
		if vr, ok := value.(contract.VerifyResult); ok {
			if failed := failedVerifyChecks(vr.Checks); len(failed) > 0 {
				res.State = contract.StateFailed
				res.Reason = "acceptance did not pass: " + strings.Join(failed, "; ")
			}
		}
	}
	s.log.Info("action completed", "batchId", t.BatchID, "machineId", t.MachineID, "action", t.Action,
		"state", res.State)
	return res
}

// absorbFactsIdentity 把 facts 回执里的身份并进在线视图（节点最近一次自报的事实就是真相）。
//
// 为什么放在 DispatchTask 里：所有动作的回执都经过这一个出口，而 facts 的结果里已经带着归属判据的
// 全部输入（nodefacts.Facts.Identity）。判据本身（contract.DeriveMembership）一个字都不改，
// 换的只是喂给它的输入有多新——这正是"刚搬完的机器显示旧集群"那个坑的另一半出口。
func (s *Server) absorbFactsIdentity(machineID string, value any) {
	facts, ok := value.(nodefacts.Facts)
	if !ok {
		return // not a facts receipt (other actions do not carry this fact); do nothing
	}
	if !s.sessions.updateIdentity(machineID, facts.Identity()) {
		return
	}
	s.log.Info("refreshed online-view identity from facts receipt", "machineId", machineID,
		"collectedAtUnix", facts.CollectedAt.Unix(), "ca", identity.Abbrev(facts.CAFingerprint))
}

// failedVerifyChecks 把“不通过的检查项”翻成给人看的一句话（名字 + 原因）。
//
// 只列不通过的：全通过时返回空，调用方不往 reason 里写东西（报告契约规定成功时省略 reason）。
func failedVerifyChecks(checks []contract.CheckResult) []string {
	var out []string
	for _, c := range checks {
		if c.OK {
			continue
		}
		detail := strings.TrimSpace(c.Detail)
		if detail == "" {
			detail = "no reason given"
		}
		out = append(out, c.Name+"（"+detail+"）")
	}
	return out
}

// classifyDispatchError 把派发错误翻成状态字。
//
// 三条去路，判据是"节点有没有可能已经动过手"：
//
//   - 动作执行了但失败（ActionFailedError）→ failed，原因原样带回去；
//   - 流断了 / 上下文被取消 → unknown：**不能**当失败，否则报告会把"没拿到结果"
//     写成"搬坏了"，而两者的运维动作完全不同；
//   - 其余（编码失败、参数类型不符）→ failed，因为这类错误在执行前就发生了。
func classifyDispatchError(err error) (contract.State, string) {
	var failed *contract.ActionFailedError
	switch {
	case errors.As(err, &failed):
		return contract.StateFailed, failed.Reason
	case errors.Is(err, contract.ErrChannelClosed),
		errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded):
		return contract.StateUnknown, fmt.Sprintf("action stream broke or the wait was cancelled while awaiting the receipt: result unknown; must not be treated as a failure, nor blindly re-sent (%v)", err)
	default:
		return contract.StateFailed, err.Error()
	}
}

// batchNode 是受理后**钉死**的一台机器（契约 §3.3：批次的清单条目在受理时就变成 machine-id，
// B 段不再解析）。
type batchNode struct {
	Entry     string // original manifest line (echoed in reports so people can compare against the list they wrote)
	MachineID string
	Name      string
}

// nodeProgress 是批次里一台机器的进度。
type nodeProgress struct {
	node     batchNode
	state    string // pending / running / done / failed / unknown / skipped
	reason   string
	actions  []contract.ActionState
	warnings []string
}

// batch 是一个批次的运行态。
type batch struct {
	spec       BatchSpec
	startedAt  time.Time
	finishedAt time.Time
	state      string // running / succeeded / failed
	progress   []nodeProgress

	// window 是**这个批次**的不可逆窗口宽度（许可池），宽度 = 受理时定下的并发数。
	// 为什么不做成 hub 级共享：批次锁已经保证同一时刻只有一个批次在跑，
	// 再加一个全局池就只是把同一个约束写两遍（两份一定会分叉）。
	window *semaphore

	// runtime 是本批次"现取目标集群运行时配置"的缓存（见 runtimeconfig.go；契约 §2.2 的粒度是
	// "每批次每个目标集群一次，批次内复用"）。懒建：这个批次根本不含 prep 时不必凭空多一个对象。
	// 它只是内存里的省事手段——丢了（进程重启/批次结束）只会导致下一次重新现取，不改变正确性。
	runtime *runtimeConfigCache

	// creds 是本批次的窗口凭据（引导 token）：懒签发、整批同一张、批次结束即删
	//（见 windowcreds.go）。挂在 batch 上而不是 hub 上，是因为**凭据的寿命就是批次的寿命**。
	creds *batchCreds

	// breaker 是本批次的 B 段熔断器（见 breaker.go）：连续 2 台在 cutover/join 失败
	// 即暂停放行新的节点进窗口，已在窗口内的照常收尾。
	breaker *breaker

	// done 在批次进入终态（finish 写完 state/finishedAt）后关闭，供定时搬运等后台观察者等待结果。
	done       chan struct{}
	doneClosed bool

	mu sync.Mutex
}

// BatchSpec 是受理后的批次：节点已解析为 machine-id，动作子序列已校验。
type BatchSpec struct {
	ID           string
	FromCluster  string
	ToCluster    string
	Nodes        []batchNode
	Actions      []contract.Action
	Concurrency  int
	ForceCooling bool
	// KeepSourceNode 为真时**不**清源集群里的旧登记（`--keep-source-node`）。
	//
	// 默认是清：搬完之后那条对象只剩僵尸身份，还挂着该节点的 DaemonSet 与镜像 Pod
	//（只在对象被删时才清理）。要留着它的人（例如想留一份"这台机器曾经在源集群里"的
	// 审计痕迹，或准备马上搬回去）显式打开这个开关，并接受"搬回去时要先手工删同名对象"。
	KeepSourceNode bool
	// AllowWorkloads 为真时，源节点上仍有业务负载（非 DaemonSet、未结束的 Pod）也放行搬走（`--allow-workloads`）。
	// 默认假：有负载的节点跳过并列出 Pod。定时调度永远不设它（见 submit.go 的拒绝）。
	AllowWorkloads bool
	// Trigger 与 Skipped 只进结束通知：谁发起的；受理时就按台跳过（冷却）而不在 Nodes 里的机器。
	Trigger string
	Skipped []notify.Node
}

// defaultMaxFinishedBatches 是内存里保留的历史终态批次上限。
// 长驻 hub 持续运行定时调度与手工批次时，按登记顺序淘汰最老的已结束且无活跃 Watch 订阅者的批次，
// 防止内存随时间无界增长；running 批次永不淘汰。
const defaultMaxFinishedBatches = 200

// batches 是批次注册表（内存）。
type batches struct {
	mu          sync.Mutex
	byID        map[string]*batch
	order       []string
	maxFinished int

	now func() time.Time
	// subs 是 Watch 的订阅者：订阅键是批次 ID，空串表示"订阅所有批次"。
	subs   map[string]map[int]chan *wire.Event
	nextID int
}

func newBatches(now func() time.Time) *batches {
	return &batches{
		byID:        make(map[string]*batch),
		subs:        make(map[string]map[int]chan *wire.Event),
		now:         now,
		maxFinished: defaultMaxFinishedBatches,
	}
}

// create 登记一个新批次。ID 重复即拒绝：调用方给的 batch_id 若撞上在跑的批次，
// 说明有人在拿一个已用过的批次标识——那会让 actionId 撞车，进而让节点把上一次的
// 结果当成这一次的（幂等键重复使用最危险的后果）。
func (bs *batches) create(spec BatchSpec) (*batch, error) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if _, exists := bs.byID[spec.ID]; exists {
		return nil, fmt.Errorf("batch ID %s already exists (its runtime state is still in hub memory): use a different ID, or wait for it to finish; resubmitting the same batch ID causes actionId collisions", spec.ID)
	}
	b := &batch{
		spec:      spec,
		startedAt: bs.now(),
		state:     "running",
		window:    newSemaphore(spec.Concurrency),
		creds:     newBatchCreds(),
		breaker:   newBreaker(),
		done:      make(chan struct{}),
	}
	for _, n := range spec.Nodes {
		b.progress = append(b.progress, nodeProgress{node: n, state: "pending"})
	}
	bs.byID[spec.ID] = b
	bs.order = append(bs.order, spec.ID)
	bs.pruneFinishedLocked()
	return b, nil
}

func (bs *batches) get(id string) (*batch, bool) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b, ok := bs.byID[id]
	return b, ok
}

// list 返回全部批次的快照，按登记顺序（人按时间读）。
func (bs *batches) list() []*batch {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	out := make([]*batch, 0, len(bs.order))
	for _, id := range bs.order {
		if b, ok := bs.byID[id]; ok {
			out = append(out, b)
		}
	}
	return out
}

// running 报告此刻还有没有批次在跑（Watch 用它决定"全部批次终态了就收流"）。
func (bs *batches) running() bool {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	for _, b := range bs.byID {
		b.mu.Lock()
		running := b.state == "running"
		b.mu.Unlock()
		if running {
			return true
		}
	}
	return false
}

// subscribe 订阅事件。batchID 为空 = 订阅所有批次。
//
// 订阅者拿到的是**带缓冲**的通道：慢的观察者（终端卡住、忘了收）不能拖住调度——
// 满了就丢事件并留痕，"看进度"这件事失败不该影响节点上正在发生的事（契约 §5）。
func (bs *batches) subscribe(batchID string) (<-chan *wire.Event, func()) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	bs.nextID++
	id := bs.nextID
	ch := make(chan *wire.Event, 64)
	if bs.subs[batchID] == nil {
		bs.subs[batchID] = make(map[int]chan *wire.Event)
	}
	bs.subs[batchID][id] = ch
	cancel := func() {
		bs.mu.Lock()
		defer bs.mu.Unlock()
		if subs, ok := bs.subs[batchID]; ok {
			if c, ok := subs[id]; ok {
				delete(subs, id)
				close(c)
			}
			if len(subs) == 0 {
				delete(bs.subs, batchID)
			}
		}
		bs.pruneFinishedLocked()
	}
	return ch, cancel
}

// pruneFinished 在锁内执行一次终态批次定长淘汰。
func (bs *batches) pruneFinished() {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	bs.pruneFinishedLocked()
}

// pruneFinishedLocked 在持有 bs.mu 的前提下淘汰多余的已结束历史批次。
//
// 锁序：调用方已持有 bs.mu，本函数按需加 b.mu 读状态（与 bs.running 同序，绝不反向加锁）。
// 规则：running 批次与仍有活跃 Watch 订阅者的批次绝不淘汰；从最老向最新清理，直到已结束批次数 <= maxFinished。
func (bs *batches) pruneFinishedLocked() {
	if bs.maxFinished <= 0 {
		return
	}
	isFinished := make([]bool, len(bs.order))
	finished := 0
	for i, id := range bs.order {
		b, ok := bs.byID[id]
		if !ok {
			continue
		}
		if !b.isRunning() {
			isFinished[i] = true
			finished++
		}
	}
	if finished <= bs.maxFinished {
		return
	}
	excess := finished - bs.maxFinished
	kept := make([]string, 0, len(bs.order))
	for i, id := range bs.order {
		if _, ok := bs.byID[id]; !ok {
			continue
		}
		if excess > 0 && isFinished[i] && len(bs.subs[id]) == 0 {
			delete(bs.byID, id)
			delete(bs.subs, id)
			excess--
			continue
		}
		kept = append(kept, id)
	}
	bs.order = kept
}

// publish 把一个事件推给所有相关订阅者。
//
// 发送必须与 cancel 的 close 互斥：发送在 bs.mu 内完成（非阻塞，不会卡住持锁者），
// 这样订阅者要么已被摘除、要么通道仍开着，不会出现 send on closed channel。
func (bs *batches) publish(ev *wire.Event) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	for _, subs := range []map[int]chan *wire.Event{bs.subs[""], bs.subs[ev.GetBatchId()]} {
		for _, c := range subs {
			select {
			case c <- ev:
			default:
				// 丢事件是**有意**的：事件只是展示，事实在 Status 里，重新查一次就有。
				// 反过来（阻塞）会让一个卡住的终端决定节点什么时候开始搬。
			}
		}
	}
}

// setNodeState 更新一台机器的状态并发事件。
func (b *batch) setNodeState(bs *batches, node batchNode, state, reason string) {
	b.mu.Lock()
	for i := range b.progress {
		if b.progress[i].node.MachineID == node.MachineID {
			b.progress[i].state = state
			b.progress[i].reason = reason
		}
	}
	b.mu.Unlock()
	bs.publish(&wire.Event{
		Unix:    bs.now().Unix(),
		BatchId: b.spec.ID,
		Node:    node.Name,
		State:   state,
		Message: reason,
	})
}

// setNodeWarnings 把决策拍的风险告知记进这台机器的进度（报告可见，不阻断）。
func (b *batch) setNodeWarnings(bs *batches, node batchNode, warnings []string) {
	b.mu.Lock()
	for i := range b.progress {
		if b.progress[i].node.MachineID == node.MachineID {
			b.progress[i].warnings = warnings
		}
	}
	b.mu.Unlock()
}

// startAction 在派发动作之前记入 running 状态并发事件，使 status --batch 能实时看到
// 正在执行的动作及其开始时刻（用于计算已耗时、排查卡住的动作）。
func (b *batch) startAction(bs *batches, node batchNode, action contract.Action, started time.Time) {
	cn := contract.Node{Name: node.Name, MachineID: node.MachineID}
	rec := contract.NewActionState(contract.ActionID(b.spec.ID, cn, action), action, started)
	b.mu.Lock()
	for i := range b.progress {
		if b.progress[i].node.MachineID == node.MachineID {
			replaced := false
			for j := range b.progress[i].actions {
				if b.progress[i].actions[j].ActionID == rec.ActionID {
					b.progress[i].actions[j] = rec
					replaced = true
					break
				}
			}
			if !replaced {
				b.progress[i].actions = append(b.progress[i].actions, rec)
			}
		}
	}
	b.mu.Unlock()
	bs.publish(&wire.Event{
		Unix:    started.Unix(),
		BatchId: b.spec.ID,
		Node:    node.Name,
		Action:  action.String(),
		State:   string(rec.State),
	})
}

// recordAction 把一次动作结果记进批次进度并发事件。
func (b *batch) recordAction(bs *batches, res TaskResult) {
	node := contract.Node{Name: res.Name, MachineID: res.MachineID}
	rec := contract.NewActionState(contract.ActionID(res.BatchID, node, res.Action), res.Action, res.Started)
	switch res.State {
	case contract.StateSucceeded:
		payload, err := contract.EncodeResult(res.Action, res.Value)
		if err != nil {
			// 结果已经拿回来了，只是压不回线格式。这时**不能**记 failed：那会把
			// "做成了"报成"做坏了"。记 unknown 并带上编码错误（问题在 hub 这侧）。
			rec = rec.Unknown("action succeeded but the result cannot be encoded: "+err.Error(), res.Finished)
		} else {
			rec = rec.Succeeded(payload, res.Finished)
		}
	case contract.StateUnknown:
		rec = rec.Unknown(res.Reason, res.Finished)
	default:
		rec = rec.Failed(res.Reason, res.Finished)
	}
	b.mu.Lock()
	for i := range b.progress {
		if b.progress[i].node.MachineID == res.MachineID {
			replaced := false
			for j := range b.progress[i].actions {
				if b.progress[i].actions[j].ActionID == rec.ActionID {
					b.progress[i].actions[j] = rec
					replaced = true
					break
				}
			}
			if !replaced {
				b.progress[i].actions = append(b.progress[i].actions, rec)
			}
		}
	}
	b.mu.Unlock()
	bs.publish(&wire.Event{
		Unix:    bs.now().Unix(),
		BatchId: b.spec.ID,
		Node:    res.Name,
		Action:  res.Action.String(),
		State:   string(rec.State),
		Message: rec.FailureReason(),
	})
}

// finish 把批次置为终态并发事件。
func (b *batch) finish(bs *batches, state string) {
	b.mu.Lock()
	b.state = state
	b.finishedAt = bs.now()
	if b.done != nil && !b.doneClosed {
		b.doneClosed = true
		close(b.done)
	}
	b.mu.Unlock()
	bs.publish(&wire.Event{
		Unix:    bs.now().Unix(),
		BatchId: b.spec.ID,
		State:   state,
		Message: "batch finished",
	})
	bs.pruneFinished()
}

// snapshot 生成提交面要的批次快照。
func (b *batch) snapshot() *wire.BatchStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := &wire.BatchStatus{
		BatchId:     b.spec.ID,
		FromCluster: b.spec.FromCluster,
		ToCluster:   b.spec.ToCluster,
		State:       b.state,
		StartedUnix: b.startedAt.Unix(),
	}
	for _, p := range b.progress {
		np := &wire.NodeProgress{
			Node:      p.node.Entry,
			MachineId: p.node.MachineID,
			State:     p.state,
			Reason:    p.reason,
			Warnings:  p.warnings,
		}
		if len(p.actions) > 0 {
			ws, err := contract.EncodeStates(p.actions)
			if err != nil {
				// 进度记录都是 hub 自己刚构造的，编码失败意味着本包与契约脱节。
				// Status 只是观察面，不该因此整体失败——但要让人看见这条不可读。
				np.Reason = fmt.Sprintf("%s [hub cannot convert progress back to wire format: %v]", np.Reason, err)
			} else {
				np.Actions = ws
			}
		}
		out.Nodes = append(out.Nodes, np)
	}
	return out
}

// nodeByMachineID 在批次进度里找这台机器（补报对账后的补删要用它）。
func (b *batch) nodeByMachineID(machineID string) (batchNode, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.progress {
		if p.node.MachineID == machineID {
			return p.node, true
		}
	}
	return batchNode{}, false
}
