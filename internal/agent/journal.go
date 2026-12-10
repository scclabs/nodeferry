package agent

import (
	"context"
	"fmt"
	"sync"

	"github.com/scclabs/nodeferry/internal/contract"
)

// Journal 是本地动作进度：agent 每次动手前后都往这里写一条，重连后用 ReportState 上报。
//
// 为什么它必须是接口、而且现在就定死语义（文件版留到 P3）：
//   - 契约 §3.3/§3.5 要的是"**先落盘、后回执**"，而"落盘"在 P3 才换成真文件（`stateDir`）。
//     如果现在先用一个内存 map 直接写在 dispatcher 里，等换文件版时改的就是 dispatcher 的调用点，
//     而不是换一个实现——那正是最容易把顺序写反的地方；
//   - 上报给 hub 的必须是**本地真实记录**。内存里的乐观视图（"我觉得它成功了"）在进程崩掉之后
//     什么都不剩，而 hub 要据此判断"这台做到哪了"，所以"上报什么"和"我记了什么"必须同一个来源。
//     把 Journal 抽出来，"OptimisticJournal（只记不落盘）"这种实现会被显式地写出来并被 review 拦下。
//
// 【P3 的文件版必须守住的语义】
//  1. Record 是"这一条落地"的意思：返回 nil 就意味着这条已经**持久**了，回执才能发出去（§3.3）；
//  2. 同一个 ActionID 重复 Record 覆盖同一条记录（pending → running → succeeded 就是三次 Record），
//     不能变成两条；否则 ReportState 会把一个动作报两遍；
//  3. ActionID 相同但 UpdatedAtUnix 更旧的 Record 必须被忽略（或是无操作），
//     否则一次迟到的定时落盘会把新结果盖成旧状态；
//  4. Pending 只返回**还没到终态**的那些动作（contract.State.Terminal）——已经落地的结果靠
//     Lookup 幂等回放，不再重复上报（§3.3"重复到达只回上次结果"）。
//
// 【相对任务书多加的一个方法】Lookup：契约 §3.3 要求"已受理的 actionId 与其结果落本地进度文件，
// 重复到达只回上次结果、不重复执行"。这条要求 dispatcher 能按 actionId 查出上次结果；
// 只靠 Pending 做不到——动作一旦终态就不再出现在 Pending 里，重复下发会被当成新动作再执行一遍。
// 与其把"上次结果"塞进 dispatcher 的内存 map（那就又变成乐观视图了），不如把这次查询也交给 Journal。
type Journal interface {
	// Record 写一条进度。返回 nil 表示已经落地（磁盘版的语义是 fsync 过）。
	Record(ctx context.Context, st contract.ActionState) error
	// Pending 返回所有还没到终态的动作记录（仅 recover 使用；断连补报改用 ToReport）。
	Pending(ctx context.Context) ([]contract.ActionState, error)
	// ToReport 返回断连补报要上报的记录：全部非终态 + 更新时间最近的 contract.ReportCutoverCap 条成功的 cutover
	// （规则见 contract.SelectReportable）。它是 Pending 的超集，且不改变 Pending 的语义。
	ToReport(ctx context.Context) ([]contract.ActionState, error)
	// Lookup 按 actionId 查一条记录；没有就返回 false。用于重复下发的幂等回放。
	Lookup(ctx context.Context, actionID string) (contract.ActionState, bool, error)
}

// MemoryJournal 是只在内存里记账的实现。**只用于测试与 P3 之前的骨架**：
// 进程一退，记录就没了，因此它不能满足契约 §3.3 的"先落盘、后回执"。
//
// 它存在的意义不是"先用着"，而是把 Journal 的语义用最小代价钉住：
// 覆盖式写入、终态不重复上报、按 actionId 查回上次结果，这三条在它身上先跑通，
// P3 的文件版照同样的用例实现即可。
type MemoryJournal struct {
	mu sync.Mutex
	// order 保留插入顺序，让 Pending 的输出稳定（上报顺序不该随 map 迭代顺序抖动）。
	order  []string
	states map[string]contract.ActionState
}

// NewMemoryJournal 造一个空的进度账。
func NewMemoryJournal() *MemoryJournal {
	return &MemoryJournal{states: make(map[string]contract.ActionState)}
}

// Record 覆盖式写入一条进度（同一个 ActionID 只留最新一条）。
func (j *MemoryJournal) Record(_ context.Context, st contract.ActionState) error {
	if st.ActionID == "" {
		// 没有幂等键的记录进不了账：它既不能被上报（hub 对不上号），也不能被幂等回放。
		// 这里报错而不是静默丢弃，是因为调用方唯一可能的来源就是"外壳合法"的动作帧，
		// 真走到这里说明上游漏了校验，是编程错误。
		return fmt.Errorf("action progress is missing actionId: it is both the idempotency key and the report dedup key, so it cannot be recorded")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.states[st.ActionID]; !ok {
		j.order = append(j.order, st.ActionID)
	}
	j.states[st.ActionID] = st
	return nil
}

// Pending 返回还没到终态的记录。
//
// 终态（succeeded / failed / unknown）不在这里返回：它们的意义是"已经结束、不再自己变化"，
// 重连后按 §3.3 用 Lookup 幂等回放给重复下发，而不是当成"还没做完"去补报。
func (j *MemoryJournal) Pending(_ context.Context) ([]contract.ActionState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]contract.ActionState, 0, len(j.order))
	for _, id := range j.order {
		st := j.states[id]
		if st.State.Terminal() {
			continue
		}
		out = append(out, cloneState(st))
	}
	return out, nil
}

// ToReport 返回断连补报的记录（选择规则见 contract.SelectReportable）。
func (j *MemoryJournal) ToReport(_ context.Context) ([]contract.ActionState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	all := make([]contract.ActionState, 0, len(j.order))
	for _, id := range j.order {
		all = append(all, j.states[id])
	}
	return contract.SelectReportable(all, contract.ReportCutoverCap), nil
}

// Lookup 按 actionId 查一条记录。
func (j *MemoryJournal) Lookup(_ context.Context, actionID string) (contract.ActionState, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	st, ok := j.states[actionID]
	if !ok {
		return contract.ActionState{}, false, nil
	}
	return cloneState(st), true, nil
}

// cloneState 返回记录的副本。
//
// 为什么必须复制：Result 是 []byte，直接交出去之后调用方一改，账本里的"已落地结果"就跟着变了——
// 而我们所有断言与上报都建立在这份记录是**当时落地的样子**之上。
func cloneState(st contract.ActionState) contract.ActionState {
	if st.Result != nil {
		st.Result = append([]byte(nil), st.Result...)
	}
	return st
}
