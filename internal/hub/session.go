package hub

import (
	"sort"
	"sync"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// session 是一台节点在 hub 内存里的**在线视图**条目。
//
// 它只回答"这台机器此刻连着没有"，不回答"这台机器健不健康"：心跳只证明通道活着，
// 健康与否要看 facts 与集群 API（契约 contract-identity-protocol.md §3.2）。
// 把这两件事混在一起，`status` 就会把"离线"和"坏掉"说成同一句话。
type session struct {
	machineID string
	// name 是预登记名单里给人看的名字（未登记时为空——准入会先拒绝，所以生产路径里
	// 能走到这里的都已经登记过；保留空值是为了测试与排障时不让视图崩掉）。
	name         string
	addr         string
	agentVersion string

	connectedAt   time.Time
	lastHeartbeat time.Time

	// channel 是这台 agent 的动作流（`ActionChannel` 建立后才有）。
	//
	// 为什么视图里要存它：连接是 agent 常驻建立的，而"派发"发生在任意时刻，
	// 因此"往哪条流写"必须能从在线视图里取到。一个会话最多一条流——同一条连路上
	// 两条 `ActionChannel` 会让 hub 有两个读者，回执被谁取走就成了运气。
	channel *contract.GRPCChannel

	// reported 是 agent 最近一次 `ReportState` 报上来的本地进度（重连即报，契约 §3.5）。
	// 切片1 只把它记下来供 `status` 透出；按它对账（补删孤儿记录等）属于切片2。
	reported []contract.ActionState

	// identity 是这台 agent 在 Hello 里自报的**身份摘要**（节点实际信任谁、代理指向哪）。
	//
	// 它为什么存在这里：hub 要回答"这台现在算谁的"，只能靠节点自报 + 执行机上的注册表；
	// 而节点事实在批次结束时就随内存丢掉了（节点才是事实源）。摘要只回答归属，
	// 不回答健康——所以它**不参与**就绪核对，只喂视图（见 contract/membership.go）。
	identity nodefacts.Identity
}

// sessions 是在线视图：machine-id → 会话。
//
// 全部状态在内存里，因为**节点才是事实源**（计划 §6）：hub 重启后 agent 会重新
// Hello 并在下一次 ReportState 里补报进度，"这份内存丢了会怎样"的答案是"重连即恢复"。
type sessions struct {
	mu           sync.Mutex
	byID         map[string]*session
	now          func() time.Time
	offlineAfter time.Duration
}

func newSessions(now func() time.Time, offlineAfter time.Duration) *sessions {
	return &sessions{byID: make(map[string]*session), now: now, offlineAfter: offlineAfter}
}

// hello 记录/刷新一次连接。返回本次的会话（新建或复用的同一个对象）。
//
// 重连必须**换一个新会话对象**：旧对象上可能还挂着上一个连接的 channel 指针，
// 复用它会让派发写进一条已经死掉的流（写失败还好，写成功但对面是旧连接才是灾难）。
//
// id 是本次 Hello 里自报的身份摘要（老 agent 会是零值 = 没上报）；它随会话一起被替换，
// 因为重连时报的就是最新的一份。
func (s *sessions) hello(machineID, name, addr, agentVersion string, id nodefacts.Identity) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sess := &session{
		machineID:     machineID,
		name:          name,
		addr:          addr,
		agentVersion:  agentVersion,
		connectedAt:   now,
		lastHeartbeat: now,
		identity:      id,
	}
	s.byID[machineID] = sess
	return sess
}

// updateIdentity 用一份**更新的**身份摘要覆盖会话里的那一份，并回答"是不是采纳了"。
//
// 为什么需要它（R1：节点最近一次自报的事实就是真相）：身份会在**会话中途**被改写——
// cutover 清掉旧集群身份、join 装上目标集群身份、reset 清场——而 Hello 只在连接建立时报一次。
// 一条常驻连接可以跨越很多次搬运，只靠 Hello 会让归属停在搬之前（真机 2026-11-15：搬完的机器在
// `status`/`nodes` 里仍属于旧集群，冷却判据因此没有输入，可迁移还被判成"是"）。
//
// 为什么按 CollectedAt **单调**合并：上报的路有三条（Hello / ReportIdentity / facts 回执），
// 乱序与重试都会把旧摘要送到——"旧摘要盖新摘要"正是这次要修的病，所以只在严格更新时覆盖。
// 采集时刻就是合并依据：没带时刻的摘要没有可比性，一律不覆盖已有快照
// （宁可留旧的，也不把归属抹成未知，更不让一份"没有时刻"的摘要成为新的基准）。
func (s *sessions) updateIdentity(machineID string, id nodefacts.Identity) bool {
	if !id.HasCollectedAt() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[machineID]
	if !ok {
		return false
	}
	if sess.identity.HasCollectedAt() && !id.CollectedAt.After(sess.identity.CollectedAt) {
		return false
	}
	sess.identity = id
	return true
}

// onlineIdentity 取这台机器**在线**会话里的身份摘要；没有会话或心跳已过期时 ok=false。
//
// 断连补删要用它：补报的历史 cutover 能不能删源集群的登记，取决于机器**现在**算谁的，
// 而现在的答案只在这条会话里（Hello 报的，或之后 ReportIdentity / facts 回执刷新过的）。
func (s *sessions) onlineIdentity(machineID string) (nodefacts.Identity, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[machineID]
	if !ok || s.now().Sub(sess.lastHeartbeat) > s.offlineAfter {
		return nodefacts.Identity{}, false
	}
	return sess.identity, true
}

// heartbeat 记一次心跳。返回 false 表示这台机器不在视图里（会话已因重连被替换）。
func (s *sessions) heartbeat(machineID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[machineID]
	if !ok {
		return false
	}
	sess.lastHeartbeat = s.now()
	return true
}

// attachChannel 挂上动作流。已有流时返回 false——不替换、也不并存。
func (s *sessions) attachChannel(machineID string, ch *contract.GRPCChannel) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[machineID]
	if !ok || sess.channel != nil {
		return false
	}
	sess.channel = ch
	return true
}

// detachChannel 摘掉动作流。只有仍是当前那条时才摘——否则会把新连接的流误摘掉。
func (s *sessions) detachChannel(machineID string, ch *contract.GRPCChannel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.byID[machineID]; ok && sess.channel == ch {
		sess.channel = nil
	}
}

// channel 取这台机器当前的动作流。
func (s *sessions) channel(machineID string) (*contract.GRPCChannel, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[machineID]
	if !ok || sess.channel == nil {
		return nil, false
	}
	return sess.channel, true
}

// setReported 覆盖这台机器上报的本地进度（agent 每次报的是全量，契约 §3.5）。
func (s *sessions) setReported(machineID string, states []contract.ActionState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[machineID]
	if !ok {
		return false
	}
	sess.reported = states
	return true
}

// NodeView 是给 `status` 与就绪核对看的一份快照。
//
// 刻意是**值快照**而不是会话指针：调用方（提交面的 Status、就绪核对）会把它序列化、
// 排序、比较，拿指针等于把 hub 的内部状态借出去，之后每一次读写都要重新想并发。
type NodeView struct {
	MachineID     string
	Name          string
	Addr          string
	AgentVersion  string
	Online        bool
	LastHeartbeat time.Time
	// HasChannel 报告这条连接上有没有建立动作流：没有流 = 在线但发不了动作，
	// 就绪核对必须把它当"不能下发"（否则派发会在取流那一步才失败）。
	HasChannel bool
	States     []contract.ActionState
	// Identity 是节点自报的身份摘要；CollectedAt 为零表示这台没上报过。
	Identity nodefacts.Identity
}

// views 返回全部节点的快照，按 machine-id 排序（输出稳定，便于人比对与测试断言）。
func (s *sessions) views() []NodeView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]NodeView, 0, len(s.byID))
	now := s.now()
	for _, sess := range s.byID {
		out = append(out, NodeView{
			MachineID:     sess.machineID,
			Name:          sess.name,
			Addr:          sess.addr,
			AgentVersion:  sess.agentVersion,
			Online:        now.Sub(sess.lastHeartbeat) <= s.offlineAfter,
			LastHeartbeat: sess.lastHeartbeat,
			HasChannel:    sess.channel != nil,
			States:        append([]contract.ActionState(nil), sess.reported...),
			Identity:      sess.identity,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MachineID < out[j].MachineID })
	return out
}

// view 取一台机器的快照。
func (s *sessions) view(machineID string) (NodeView, bool) {
	for _, v := range s.views() {
		if v.MachineID == machineID {
			return v, true
		}
	}
	return NodeView{}, false
}
