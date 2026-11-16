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
			t.Errorf("%s = %d，契约冻结为 %d（改数值等于毁约）", name, got[name], w)
		}
	}

	// 0-5 必须连续且都有说明：新增码时最容易忘的就是漏写 Text。
	for code := OK; code <= NodeUnreachable; code++ {
		if !Known(code) {
			t.Errorf("退出码 %d 没有被契约定义（Text 返回空）", code)
		}
		if Text(code) == "" {
			t.Errorf("退出码 %d 缺一句说明", code)
		}
	}

	// 未定义的码必须老实说"不认识"，而不是编一句说明。
	for _, code := range []int{-1, 6, 42} {
		if Known(code) {
			t.Errorf("退出码 %d 未被契约定义，Known 不该返回 true（说明：%q）", code, Text(code))
		}
	}
}

func TestNotRunIsNotFailure(t *testing.T) {
	// 这条是契约里最要紧的区分：跳过与失败必须给出不同的码。
	if NotRun == Failure {
		t.Fatal("「未执行」与「真实失败」必须是两个码：否则告警侧分不出'没跑'与'跑坏了'")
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

	t.Run("带原因", func(t *testing.T) {
		err := Wrap(HubUnreachable, base)
		if code, ok := Of(err); !ok || code != HubUnreachable {
			t.Errorf("Of = (%d, %v)，期望 (%d, true)", code, ok, HubUnreachable)
		}
		if !errors.Is(err, base) {
			t.Error("包裹后必须仍能用 errors.Is 找到原错误：日志与判断都要靠它")
		}
		if !strings.Contains(err.Error(), "connection refused") {
			t.Errorf("错误文本应当保留原始原因，实际 %q", err.Error())
		}
	})

	t.Run("只有码", func(t *testing.T) {
		err := Wrap(NotRun, nil)
		if code, ok := Of(err); !ok || code != NotRun {
			t.Errorf("Of = (%d, %v)，期望 (%d, true)", code, ok, NotRun)
		}
		if err.Error() == "" {
			t.Error("没有原始错误时也必须有可读文本（说明来自契约表）")
		}
	})

	t.Run("多层包裹取最内层", func(t *testing.T) {
		err := fmt.Errorf("批次提交失败: %w", Wrap(HubUnreachable, base))
		if code, ok := Of(err); !ok || code != HubUnreachable {
			t.Errorf("Of = (%d, %v)，期望 (%d, true)", code, ok, HubUnreachable)
		}
	})

	t.Run("没分类的错误默认是失败", func(t *testing.T) {
		code, ok := Of(errors.New("随便一个错误"))
		if ok {
			t.Error("没打过码的错误不该报告'有码'")
		}
		if code != Failure {
			t.Errorf("默认码 = %d，期望 Failure(%d)：分类不出来时绝不能当成成功", code, Failure)
		}
	})
}

func TestWrapRejectsUnknownCode(t *testing.T) {
	// 退出码是契约，"随手写个 9"必须在开发阶段就炸出来，而不是让线上多出一个没人认识的码。
	defer func() {
		if recover() == nil {
			t.Error("用未定义的退出码 Wrap 时应当 panic")
		}
	}()
	_ = Wrap(9, errors.New("x"))
}
