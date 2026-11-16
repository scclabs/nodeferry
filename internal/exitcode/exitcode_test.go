package exitcode

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCodesAreFrozen(t *testing.T) {
	// 数值即契约：这一条测试的作用是"改数值会让谁红"。改契约可以，但必须是有意识的改动。
	want := map[string]int{
		"OK":              0,
		"Failure":         1,
		"Usage":           2,
		"NotRun":          3,
		"HubUnreachable":  4,
		"NodeUnreachable": 5,
	}
	got := map[string]int{
		"OK":              OK,
		"Failure":         Failure,
		"Usage":           Usage,
		"NotRun":          NotRun,
		"HubUnreachable":  HubUnreachable,
		"NodeUnreachable": NodeUnreachable,
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %d, contract freezes it at %d (changing the number breaks the contract)", name, got[name], w)
		}
	}

	// 0-5 必须连续且都有说明：新增码时最容易忘的就是漏写 Text。
	for code := OK; code <= NodeUnreachable; code++ {
		if !Known(code) {
			t.Errorf("exit code %d is not defined by the contract (Text returns empty)", code)
		}
		if Text(code) == "" {
			t.Errorf("exit code %d is missing a description", code)
		}
	}

	// 未定义的码必须老实说"不认识"，而不是编一句说明。
	for _, code := range []int{-1, 6, 42} {
		if Known(code) {
			t.Errorf("exit code %d is not defined by the contract, Known must not return true (description: %q)", code, Text(code))
		}
	}
}

func TestNotRunIsNotFailure(t *testing.T) {
	// 这条是契约里最要紧的区分：跳过与失败必须给出不同的码。
	if NotRun == Failure {
		t.Fatal("'not run' and 'real failure' must be two distinct codes, otherwise alerting cannot tell 'did not run' from 'ran and broke'")
	}
	if !strings.Contains(Text(NotRun), "not run") {
		t.Errorf("exit code 3 description should say \"not run\", got %q", Text(NotRun))
	}
	if !strings.Contains(Text(HubUnreachable), "hub") {
		t.Errorf("exit code 4 description should name the hub, got %q", Text(HubUnreachable))
	}
}

func TestWrapAndOf(t *testing.T) {
	base := errors.New("hub.sock: connect: connection refused")

	t.Run("with cause", func(t *testing.T) {
		err := Wrap(HubUnreachable, base)
		if code, ok := Of(err); !ok || code != HubUnreachable {
			t.Errorf("Of = (%d, %v), want (%d, true)", code, ok, HubUnreachable)
		}
		if !errors.Is(err, base) {
			t.Error("after wrapping, errors.Is must still find the original error: logs and checks depend on it")
		}
		if !strings.Contains(err.Error(), "connection refused") {
			t.Errorf("error text should keep the original cause, got %q", err.Error())
		}
	})

	t.Run("code only", func(t *testing.T) {
		err := Wrap(NotRun, nil)
		if code, ok := Of(err); !ok || code != NotRun {
			t.Errorf("Of = (%d, %v), want (%d, true)", code, ok, NotRun)
		}
		if err.Error() == "" {
			t.Error("even without an original error there must be readable text (the description comes from the contract table)")
		}
	})

	t.Run("multiple wraps return the innermost", func(t *testing.T) {
		err := fmt.Errorf("batch submit failed: %w", Wrap(HubUnreachable, base))
		if code, ok := Of(err); !ok || code != HubUnreachable {
			t.Errorf("Of = (%d, %v), want (%d, true)", code, ok, HubUnreachable)
		}
	})

	t.Run("unclassified errors default to failure", func(t *testing.T) {
		code, ok := Of(errors.New("some error"))
		if ok {
			t.Error("an error without a code must not report 'has code'")
		}
		if code != Failure {
			t.Errorf("default code = %d, want Failure(%d): an unclassified error must never be treated as success", code, Failure)
		}
	})
}

func TestWrapRejectsUnknownCode(t *testing.T) {
	// 退出码是契约，"随手写个 9"必须在开发阶段就炸出来，而不是让线上多出一个没人认识的码。
	defer func() {
		if recover() == nil {
			t.Error("Wrap with an undefined exit code should panic")
		}
	}()
	_ = Wrap(9, errors.New("x"))
}
