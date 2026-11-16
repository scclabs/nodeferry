package cli

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
)

// dispatch 是运维手上最常敲的那条命令，它的解析规则值得钉住：
// 逗号列表（含中文逗号、多余空格）、--action 与 --actions 互斥、
// 什么都不给 = hub 的默认流水线（而不是"什么都不跑"）。

func TestSplitListToleratesRealWorldInput(t *testing.T) {
	got := splitList(" 10.0.0.1，10.0.0.2 ,, node-a ,")
	want := []string{"10.0.0.1", "10.0.0.2", "node-a"}
	if len(got) != len(want) {
		t.Fatalf("splitList = %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("splitList[%d] = %q，期望 %q", i, got[i], want[i])
		}
	}
	if len(splitList("")) != 0 {
		t.Fatalf("空串应当解析成空列表: %v", splitList(""))
	}
}

func TestDispatchActions(t *testing.T) {
	// 1) 单动作。
	got, err := dispatchActions("join", "")
	if err != nil || len(got) != 1 || got[0] != contract.ActionJoin {
		t.Fatalf("单动作解析错: %v %v", got, err)
	}
	// 2) 序列，顺序必须原样保留（动作是有序的：窗口内只能向前）。
	got, err = dispatchActions("", "prep, cutover ,join,verify")
	if err != nil {
		t.Fatalf("序列解析失败: %v", err)
	}
	want := []contract.Action{contract.ActionPrep, contract.ActionCutover, contract.ActionJoin, contract.ActionVerify}
	if len(got) != len(want) {
		t.Fatalf("序列 = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("序列第 %d 个 = %v，期望 %v（顺序是信息）", i, got[i], want[i])
		}
	}
	// 3) 两个都不给 = 默认流水线（空列表交给 hub 展开）。
	if got, err = dispatchActions("", ""); err != nil || got != nil {
		t.Fatalf("默认应当是空列表（hub 展开成 prep/cutover/join/verify）: %v %v", got, err)
	}
	// 4) 同时给两个 → 用法错误（码 2）。
	if _, err = dispatchActions("facts", "facts,verify"); err == nil {
		t.Fatal("--action 与 --actions 同时给应当报用法错误")
	}
	// 5) 未知动作 → 用法错误。
	if _, err = dispatchActions("fly", ""); err == nil {
		t.Fatal("未知动作应当报用法错误")
	}
	// 6) 只给了逗号 → 用法错误（而不是"跑个空批次"）。
	if _, err = dispatchActions("", " , "); err == nil {
		t.Fatal("空序列应当报用法错误")
	}
}

func TestActionsTextOfSpellsOutDefault(t *testing.T) {
	// 默认流水线必须印出来：空白会让人以为自己漏写了动作。
	if got := actionsTextOf(nil); !strings.Contains(got, "default pipeline") {
		t.Fatalf("empty action list should print the default-pipeline note, got %q", got)
	}
	if got := actionsTextOf([]contract.Action{contract.ActionFacts, contract.ActionPrep}); got != "facts,prep" {
		t.Fatalf("actionsTextOf = %q", got)
	}
}
