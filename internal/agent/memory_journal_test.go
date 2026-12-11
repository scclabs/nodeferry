package agent

import (
	"context"
	"fmt"
	"sync"

	"github.com/scclabs/nodeferry/internal/contract"
)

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
