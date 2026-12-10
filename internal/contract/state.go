package contract

import (
	"fmt"
	"sort"
	"time"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是「本地动作进度」的领域类型：agent 每次动手前后都往本地进度文件里写一条，
// 重连后用 ReportState 补报，hub 据此恢复视图（contract-identity-protocol.md §3.3/§3.5）。
//
// 为什么状态字要在 Go 里成类型：proto 侧它是 string（新增取值不该逼所有节点同时升级），
// 但**判据在 Go 侧**——非法取值一律拒绝，不猜成 pending，也不悄悄放过。
// 字段与 wire.ActionState 一一对应，由 convert_parity_test.go 钉住。

// State 是本地的动作状态字。
type State string

const (
	// StatePending 已受理、还没动手（幂等键已落盘，动没动过一目了然）。
	StatePending State = "pending"
	// StateRunning 正在执行。
	StateRunning State = "running"
	// StateSucceeded 执行完且成功。
	StateSucceeded State = "succeeded"
	// StateFailed 执行完但失败；原因在 Result 里（proto 只给了这一个放文本的字段）。
	StateFailed State = "failed"
	// StateUnknown 越过了不可逆点但结果未知：**不当成失败**，也不重发（§3.5）。
	StateUnknown State = "unknown"
)

// ParseState 解析状态字：只认上面五个取值。
func ParseState(s string) (State, error) {
	st := State(s)
	if !st.Valid() {
		return "", fmt.Errorf("unknown action state %q (only pending/running/succeeded/failed/unknown are accepted)", s)
	}
	return st, nil
}

// Valid 报告状态字是否在白名单里。
func (s State) Valid() bool {
	switch s {
	case StatePending, StateRunning, StateSucceeded, StateFailed, StateUnknown:
		return true
	default:
		return false
	}
}

// Terminal 报告这个状态是否已经落地、不会再自己变化。
//
// unknown 也算落地：它的意思是"结果未知且不再重试"，后续由 hub 对账收口，不是"等会儿再看"。
func (s State) Terminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateUnknown:
		return true
	default:
		return false
	}
}

// ActionState 是本地进度文件里的一条记录，也是 ReportState 上报的一行。
type ActionState struct {
	// ActionID 是幂等键：重复到达的同一个 ActionID 只回上次结果，不重复执行。
	ActionID string `json:"actionId"`
	Action   Action `json:"action"`
	State    State  `json:"state"`
	// Result 成功时是结果结构体的序列化体（protobuf）；failed 时是错误文本
	// （线格式里只有这一个字段能放文本，见 agent.proto 的 ActionState）。
	Result []byte `json:"result,omitempty"`
	// UpdatedAtUnix 是这一行落盘的时间（unix 秒）。领域侧用 int、线格式用 int64，
	// 与契约其余结构体一致（convert_parity_test.go 认这对映射）。
	UpdatedAtUnix int `json:"updatedAtUnix"`
}

// NewActionState 开一条 pending 记录：受理即落盘，动手前就已经有据可查。
func NewActionState(actionID string, a Action, now time.Time) ActionState {
	return ActionState{ActionID: actionID, Action: a, State: StatePending, UpdatedAtUnix: int(now.Unix())}
}

// Running 标记为"正在执行"。
func (s ActionState) Running(now time.Time) ActionState {
	s.State, s.Result, s.UpdatedAtUnix = StateRunning, nil, int(now.Unix())
	return s
}

// Succeeded 标记为成功并带上结果 payload。
func (s ActionState) Succeeded(result []byte, now time.Time) ActionState {
	s.State, s.Result, s.UpdatedAtUnix = StateSucceeded, result, int(now.Unix())
	return s
}

// Failed 标记为失败：原因写进 Result（线格式只有这一个字段放文本）。
func (s ActionState) Failed(reason string, now time.Time) ActionState {
	s.State, s.Result, s.UpdatedAtUnix = StateFailed, []byte(reason), int(now.Unix())
	return s
}

// Unknown 标记为"结果未知"：越过了不可逆点但没拿到确定结果。
func (s ActionState) Unknown(reason string, now time.Time) ActionState {
	s.State, s.Result, s.UpdatedAtUnix = StateUnknown, []byte(reason), int(now.Unix())
	return s
}

// FailureReason 把 failed/unknown 的 Result 读成人类可读的原因；成功时为 ""。
func (s ActionState) FailureReason() string {
	if s.State == StateFailed || s.State == StateUnknown {
		return string(s.Result)
	}
	return ""
}

// ResultPayload 返回成功时的结果 payload；非成功状态返回 nil。
//
// 有它才不会把"失败原因文本"当成结果去反序列化——那会得到一条莫名其妙的解码错误。
func (s ActionState) ResultPayload() []byte {
	if s.State != StateSucceeded {
		return nil
	}
	return s.Result
}

func actionStateToWire(s ActionState) (*wire.ActionState, error) {
	wa, err := s.Action.wireAction()
	if err != nil {
		return nil, err
	}
	return &wire.ActionState{
		ActionId:      s.ActionID,
		Action:        wa,
		State:         string(s.State),
		Result:        s.Result,
		UpdatedAtUnix: int64(s.UpdatedAtUnix),
	}, nil
}

func actionStateFromWire(w *wire.ActionState) (ActionState, error) {
	if w == nil {
		return ActionState{}, fmt.Errorf("action progress record is empty")
	}
	a, err := actionFromWire(w.GetAction())
	if err != nil {
		return ActionState{}, err
	}
	st, err := ParseState(w.GetState())
	if err != nil {
		return ActionState{}, err
	}
	return ActionState{
		ActionID:      w.GetActionId(),
		Action:        a,
		State:         st,
		Result:        w.GetResult(),
		UpdatedAtUnix: int(w.GetUpdatedAtUnix()),
	}, nil
}

// EncodeStates 把本地进度搬上线格式（ReportState 用）。
func EncodeStates(states []ActionState) ([]*wire.ActionState, error) {
	if states == nil {
		return nil, nil
	}
	out := make([]*wire.ActionState, 0, len(states))
	for _, s := range states {
		ws, err := actionStateToWire(s)
		if err != nil {
			return nil, fmt.Errorf("progress %s/%s cannot be brought online: %w", s.ActionID, s.Action, err)
		}
		out = append(out, ws)
	}
	return out, nil
}

// DecodeStates 把上报的进度解回领域类型；任一条不合法就整体拒绝（不猜）。
func DecodeStates(ws []*wire.ActionState) ([]ActionState, error) {
	if ws == nil {
		return nil, nil
	}
	out := make([]ActionState, 0, len(ws))
	for i, w := range ws {
		s, err := actionStateFromWire(w)
		if err != nil {
			return nil, fmt.Errorf("progress entry #%d is unusable: %w", i+1, err)
		}
		out = append(out, s)
	}
	return out, nil
}

// ReportCutoverCap 是断连补报时最多补报的"成功的 cutover"条数（取更新时间最近的几条）。
//
// 为什么只补成功的 cutover、且有上限：hub 靠它识别"断连期间已完成的搬迁"，进而补删源端孤儿 Node（F-4）；
// 其它终态（reset/join/prep/verify 的结果，以及失败的 cutover）不补报：契约 §3.3.2 规定两侧终态不同时以节点为准并 Warn，
// 补报面越大，节点侧就越可能改写 hub 已作出的验收结论，所以只开 cutover 成功这一口。上限只为有界：最近的几条已足以覆盖断连窗口内的搬迁。
const ReportCutoverCap = 8

// SelectReportable 选出断连补报要上报的记录：全部非终态，加上更新时间最近的 maxCutover 条"成功的 cutover"。
// 其余终态一律不选。
//
// 选择规则是确定的：按 UpdatedAtUnix 降序，同一时间按 ActionID 升序，与输入顺序无关。
// 输出保持 all 中的相对顺序；返回的 Result 是副本，调用方改它不影响输入。maxCutover<=0 时只返回非终态。
func SelectReportable(all []ActionState, maxCutover int) []ActionState {
	var cands []int
	for i, s := range all {
		if s.Action == ActionCutover && s.State == StateSucceeded {
			cands = append(cands, i)
		}
	}
	sort.SliceStable(cands, func(a, b int) bool {
		x, y := all[cands[a]], all[cands[b]]
		if x.UpdatedAtUnix != y.UpdatedAtUnix {
			return x.UpdatedAtUnix > y.UpdatedAtUnix
		}
		return x.ActionID < y.ActionID
	})
	chosen := make(map[int]bool)
	for n := 0; n < len(cands) && n < maxCutover; n++ {
		chosen[cands[n]] = true
	}

	out := make([]ActionState, 0, len(all))
	for i, s := range all {
		if s.State.Terminal() && !chosen[i] {
			continue
		}
		if s.Result != nil {
			s.Result = append([]byte(nil), s.Result...)
		}
		out = append(out, s)
	}
	return out
}
