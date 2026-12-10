package contract

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件钉住「本地动作进度」的两条口径：
//   - 状态字只有五个取值，非法取值一律拒绝（不猜成 pending）；
//   - 失败原因走 Result（线格式只有这一个放文本的字段），因此**失败时没有结果**，
//     谁都不能把失败原因当结果去反序列化。

func TestParseState(t *testing.T) {
	for _, st := range []State{StatePending, StateRunning, StateSucceeded, StateFailed, StateUnknown} {
		got, err := ParseState(string(st))
		if err != nil {
			t.Fatalf("state %q should be accepted: %v", st, err)
		}
		if got != st {
			t.Errorf("parsing %q gave %q", st, got)
		}
		if !st.Valid() {
			t.Errorf("state %q should be valid", st)
		}
	}

	for _, bad := range []string{"", "done", "PENDING", "ok"} {
		if _, err := ParseState(bad); err == nil {
			t.Errorf("state %q is invalid, should be rejected rather than guessed as pending", bad)
		}
	}
}

func TestStateTerminal(t *testing.T) {
	terminal := map[State]bool{
		StatePending:   false,
		StateRunning:   false,
		StateSucceeded: true,
		StateFailed:    true,
		// unknown 也算落地：它的意思是"结果未知且不再重试"，不是"等会儿再看"。
		StateUnknown: true,
	}
	for st, want := range terminal {
		if got := st.Terminal(); got != want {
			t.Errorf("state %q: Terminal() is %v, want %v", st, got, want)
		}
	}
}

func TestActionStateRoundTrip(t *testing.T) {
	now := time.Unix(1715000000, 0)

	want := []ActionState{
		NewActionState("batch-1/exec-01/facts", ActionFacts, now).Running(now).Succeeded([]byte{1, 2, 3}, now),
		NewActionState("batch-1/exec-01/prep", ActionPrep, now).Failed("containerd failed to start", now),
		NewActionState("batch-1/exec-01/cutover", ActionCutover, now).Unknown("disconnected after dispatch, result unknown", now),
	}

	ws, err := EncodeStates(want)
	if err != nil {
		t.Fatalf("progress upload failed: %v", err)
	}
	got, err := DecodeStates(ws)
	if err != nil {
		t.Fatalf("progress download failed: %v", err)
	}
	assertSame(t, "progress round trip", want, got)
}

func TestActionStateFailureIsNotAResult(t *testing.T) {
	now := time.Unix(1715000000, 0)
	failed := NewActionState("batch-1/exec-01/prep", ActionPrep, now).Failed("containerd failed to start", now)

	if got := failed.FailureReason(); got != "containerd failed to start" {
		t.Errorf("failure reason should read back unchanged, got %q", got)
	}
	if got := failed.ResultPayload(); got != nil {
		t.Errorf("no result payload should exist on failure, got %v — deserializing the failure reason as a result would only yield a confusing decoding error", got)
	}

	succeeded := NewActionState("batch-1/exec-01/prep", ActionPrep, now).Succeeded([]byte("payload"), now)
	if got := succeeded.FailureReason(); got != "" {
		t.Errorf("no failure reason should exist on success, got %q", got)
	}
	if got := string(succeeded.ResultPayload()); got != "payload" {
		t.Errorf("the result on success should be the payload, got %q", got)
	}
}

func TestDecodeStatesRejectsGarbage(t *testing.T) {
	cases := map[string][]*wire.ActionState{
		"unknown state string": {{ActionId: "batch-1/exec-01/prep", Action: wire.Action_PREP, State: "done"}},
		"unknown action":       {{ActionId: "batch-1/exec-01/prep", Action: wire.Action_UNSPECIFIED, State: "pending"}},
		"entire entry empty":   {nil},
	}
	for name, ws := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeStates(ws); err == nil {
				t.Fatal("invalid progress should be rejected as a whole, not skipped and continued")
			}
		})
	}

	if _, err := DecodeStates(nil); err != nil {
		t.Errorf("no progress is not an error: %v", err)
	}
}

func TestEncodeStatesReportsWhichRecordFailed(t *testing.T) {
	// 动作不在白名单时编码必须报错，并且说清是哪一条——批量上报里"第几条坏了"是排障唯一线索。
	bad := []ActionState{{ActionID: "batch-1/exec-01/", Action: Action("nonsense"), State: StatePending}}
	_, err := EncodeStates(bad)
	if err == nil {
		t.Fatal("should error when the action is invalid")
	}
	if !strings.Contains(err.Error(), "batch-1/exec-01/") {
		t.Errorf("the error should include the broken entry to aid diagnosis: %v", err)
	}
}

// 断连补报的选择口径：全部非终态 + 更新时间最近的 k 条「成功的 cutover」；其它终态一律不报。
func TestSelectReportable(t *testing.T) {
	cut := func(id string, s State, updated int) ActionState {
		return ActionState{ActionID: id, Action: ActionCutover, State: s, UpdatedAtUnix: updated}
	}
	other := func(id string, a Action, s State, updated int) ActionState {
		return ActionState{ActionID: id, Action: a, State: s, UpdatedAtUnix: updated}
	}

	var mixed []ActionState
	mixed = append(mixed, other("pend", ActionPrep, StatePending, 1), other("run-join", ActionJoin, StateRunning, 2))
	// 12 条成功 cutover，更新时间乱序。
	for i, u := range []int{1105, 1100, 1111, 1102, 1108, 1101, 1110, 1103, 1107, 1104, 1109, 1106} {
		mixed = append(mixed, cut(fmt.Sprintf("cut-%02d", i), StateSucceeded, u))
	}
	mixed = append(mixed,
		other("ok-reset", ActionReset, StateSucceeded, 1200),
		other("ok-join", ActionJoin, StateSucceeded, 1201),
		other("ok-prep", ActionPrep, StateSucceeded, 1202),
		other("ok-verify", ActionVerify, StateSucceeded, 1203),
		cut("fail-cut", StateFailed, 1300),
		cut("unknown-cut", StateUnknown, 1301),
		other("fail-reset", ActionReset, StateFailed, 1302),
		cut("run-cut", StateRunning, 1303),
	)

	// 同一更新时间：按 ActionID 升序截断，与输入顺序无关。
	var ties []ActionState
	for _, n := range []int{9, 0, 5, 2, 7, 1, 8, 3, 6, 4} {
		ties = append(ties, cut(fmt.Sprintf("t-%02d", n), StateSucceeded, 500))
	}

	cases := []struct {
		name string
		in   []ActionState
		k    int
		want []string
	}{
		{"空输入返回空", nil, 8, nil},
		{"混合输入 k=8：非终态全留，只留最近 8 条成功 cutover，其它终态全部剔除", mixed, 8,
			[]string{"pend", "run-join", "cut-00", "cut-02", "cut-04", "cut-06", "cut-08", "cut-09", "cut-10", "cut-11", "run-cut"}},
		{"k=0 只剩非终态", mixed, 0, []string{"pend", "run-join", "run-cut"}},
		{"成功 cutover 不足 k 条则全部保留", []ActionState{cut("a", StateSucceeded, 5), cut("b", StateSucceeded, 7), cut("c", StateFailed, 9)}, 8,
			[]string{"a", "b"}},
		{"同一更新时间按 ActionID 升序截断", ties, 8,
			[]string{"t-00", "t-05", "t-02", "t-07", "t-01", "t-03", "t-06", "t-04"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectReportable(tc.in, tc.k)
			if g, w := strings.Join(actionIDs(got), ","), strings.Join(tc.want, ","); g != w {
				t.Fatalf("selected %q, want %q", g, w)
			}
		})
	}
}

// 截断必须只依赖记录本身：逆序输入选出的集合不变（上报顺序可以不同，但不能选错人）。
func TestSelectReportableIsOrderIndependent(t *testing.T) {
	var in []ActionState
	for i := 0; i < 10; i++ {
		in = append(in, ActionState{ActionID: fmt.Sprintf("c-%02d", i), Action: ActionCutover, State: StateSucceeded, UpdatedAtUnix: 500})
	}
	rev := make([]ActionState, len(in))
	for i := range in {
		rev[len(in)-1-i] = in[i]
	}
	if g, w := strings.Join(sortedIDs(SelectReportable(rev, 8)), ","), strings.Join(sortedIDs(SelectReportable(in, 8)), ","); g != w {
		t.Fatalf("reversed input selected %q, original selected %q", g, w)
	}
}

// 返回的 Result 必须是副本：调用方改了它，输入（即日志里的记录）不能跟着变。
func TestSelectReportableCopiesResult(t *testing.T) {
	in := []ActionState{{ActionID: "a", Action: ActionCutover, State: StateSucceeded, Result: []byte("x"), UpdatedAtUnix: 5}}
	out := SelectReportable(in, 8)
	out[0].Result[0] = 'y'
	if string(in[0].Result) != "x" {
		t.Fatalf("input record was changed through the selected copy: %q", in[0].Result)
	}
}

func actionIDs(list []ActionState) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.ActionID)
	}
	return out
}

func sortedIDs(list []ActionState) []string {
	ids := actionIDs(list)
	for i := range ids {
		for j := i + 1; j < len(ids); j++ {
			if ids[j] < ids[i] {
				ids[i], ids[j] = ids[j], ids[i]
			}
		}
	}
	return ids
}
