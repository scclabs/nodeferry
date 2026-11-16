package contract

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// timeComparer 让时间只按"瞬间"比较，并把零值与 nil 时间戳视作同一件事——
// 这正是 convert_facts.go 里两条时间约定的可执行形式（零值不下线、解码转 UTC）。
var timeComparer = cmp.Comparer(func(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return a.IsZero() && b.IsZero()
	}
	return a.Equal(b)
})

func assertSame(t *testing.T, what string, want, got any) {
	t.Helper()
	// 只比字段与瞬间：空切片与 nil 在样本里不出现（样本是满字段的），所以不需要 EquateEmpty。
	if diff := cmp.Diff(want, got, timeComparer); diff != "" {
		t.Errorf("%s mismatch (want → got):\n%s", what, diff)
	}
}

// TestCodecRoundTrip 是编解码的往返测试：每个动作的参数与结果都要"变字节能回来、且一个字段都不差"。
func TestCodecRoundTrip(t *testing.T) {
	for _, a := range AllActions {
		t.Run(string(a), func(t *testing.T) {
			args := sampleArgs(a)
			payload, err := EncodeArgs(a, args)
			if err != nil {
				t.Fatalf("argument encoding failed: %v", err)
			}
			gotArgs, err := DecodeArgs(a, payload)
			if err != nil {
				t.Fatalf("argument decoding failed: %v", err)
			}
			assertSame(t, "arguments", args, gotArgs)

			res := sampleResult(a)
			payload, err = EncodeResult(a, res)
			if err != nil {
				t.Fatalf("result encoding failed: %v", err)
			}
			gotRes, err := DecodeResult(a, payload)
			if err != nil {
				t.Fatalf("result decoding failed: %v", err)
			}
			assertSame(t, "result", res, gotRes)
		})
	}
}

// TestCodecRejectsTypeMismatch 断言"不匹配就报错"：宽容在这里等于把结果记到别的动作名下。
func TestCodecRejectsTypeMismatch(t *testing.T) {
	if _, err := EncodeArgs(ActionPrep, ResetArgs{}); err == nil {
		t.Error("prep accepted reset's arguments, should error")
	}
	if _, err := EncodeResult(ActionReset, PrepResult{}); err == nil {
		t.Error("reset accepted prep's result, should error")
	}
	if _, err := EncodeArgs("bogus", FactsArgs{}); err == nil {
		t.Error("unknown action's arguments were accepted, should error")
	}
	if _, err := DecodeResult("bogus", nil); err == nil {
		t.Error("unknown action's result was decoded, should error")
	}

	_, err := EncodeArgs(ActionPrep, ResetArgs{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "prep") {
		t.Errorf("the error should include the action name to aid diagnosis: %v", err)
	}
}

// TestZeroResultTypes 断言每个动作都有零值结果，且类型与样本一致（替身与"未配置结果"的分支都用它）。
func TestZeroResultTypes(t *testing.T) {
	for _, a := range AllActions {
		z := ZeroResult(a)
		if z == nil {
			t.Fatalf("action %s has no zero-value result", a)
		}
		if want := reflect.TypeOf(sampleResult(a)); reflect.TypeOf(z) != want {
			t.Errorf("action %s: zero-value type is %T, want %v", a, z, want)
		}
	}
	if ZeroResult("bogus") != nil {
		t.Error("unknown action should have no zero-value result")
	}
}
