package contract

import (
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
