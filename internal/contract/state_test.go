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
			t.Fatalf("状态 %q 应当被接受: %v", st, err)
		}
		if got != st {
			t.Errorf("解析 %q 得到 %q", st, got)
		}
		if !st.Valid() {
			t.Errorf("状态 %q 应当是合法的", st)
		}
	}

	for _, bad := range []string{"", "done", "PENDING", "ok"} {
		if _, err := ParseState(bad); err == nil {
			t.Errorf("状态 %q 不合法，应当被拒绝而不是猜成 pending", bad)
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
			t.Errorf("状态 %q 的 Terminal() 是 %v，期望 %v", st, got, want)
		}
	}
}

func TestActionStateRoundTrip(t *testing.T) {
	now := time.Unix(1715000000, 0)

	want := []ActionState{
		NewActionState("batch-1/exec-01/facts", ActionFacts, now).Running(now).Succeeded([]byte{1, 2, 3}, now),
		NewActionState("batch-1/exec-01/prep", ActionPrep, now).Failed("containerd 起不来", now),
		NewActionState("batch-1/exec-01/cutover", ActionCutover, now).Unknown("下发之后断连，结果未知", now),
	}

	ws, err := EncodeStates(want)
	if err != nil {
		t.Fatalf("进度上线失败: %v", err)
	}
	got, err := DecodeStates(ws)
	if err != nil {
		t.Fatalf("进度下线失败: %v", err)
	}
	assertSame(t, "进度往返", want, got)
}

func TestActionStateFailureIsNotAResult(t *testing.T) {
	now := time.Unix(1715000000, 0)
	failed := NewActionState("batch-1/exec-01/prep", ActionPrep, now).Failed("containerd 起不来", now)

	if got := failed.FailureReason(); got != "containerd 起不来" {
		t.Errorf("失败原因应当原样读回，实际 %q", got)
	}
	if got := failed.ResultPayload(); got != nil {
		t.Errorf("失败时不该有结果 payload，实际 %v——把失败原因当结果去反序列化只会得到一条莫名其妙的解码错误", got)
	}

	succeeded := NewActionState("batch-1/exec-01/prep", ActionPrep, now).Succeeded([]byte("payload"), now)
	if got := succeeded.FailureReason(); got != "" {
		t.Errorf("成功时不该有失败原因，实际 %q", got)
	}
	if got := string(succeeded.ResultPayload()); got != "payload" {
		t.Errorf("成功时的结果应当是 payload，实际 %q", got)
	}
}

func TestDecodeStatesRejectsGarbage(t *testing.T) {
	cases := map[string][]*wire.ActionState{
		"状态字不认识": {{ActionId: "batch-1/exec-01/prep", Action: wire.Action_PREP, State: "done"}},
		"动作不认识":  {{ActionId: "batch-1/exec-01/prep", Action: wire.Action_UNSPECIFIED, State: "pending"}},
		"整条为空":   {nil},
	}
	for name, ws := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeStates(ws); err == nil {
				t.Fatal("不合法的进度应当整体拒绝，而不是跳过它继续")
			}
		})
	}

	if _, err := DecodeStates(nil); err != nil {
		t.Errorf("没有进度不是错误: %v", err)
	}
}

func TestEncodeStatesReportsWhichRecordFailed(t *testing.T) {
	// 动作不在白名单时编码必须报错，并且说清是哪一条——批量上报里"第几条坏了"是排障唯一线索。
	bad := []ActionState{{ActionID: "batch-1/exec-01/", Action: Action("nonsense"), State: StatePending}}
	_, err := EncodeStates(bad)
	if err == nil {
		t.Fatal("动作不合法时应当报错")
	}
	if !strings.Contains(err.Error(), "batch-1/exec-01/") {
		t.Errorf("错误信息里应当带上坏掉的那一条，便于定位：%v", err)
	}
}
