package hub

import (
	"strings"
	"testing"
	"time"
)

// 熔断的口径最容易写错的地方是"什么算失败、什么算清零"：
// 只读动作（facts/verify）与 prep 的失败**不进计数**，跳过（冷却）也**不清零**，
// 只有 B 段成功才清零。这几条要在测试里钉死，否则一次抖动会掐死整批。

func TestBreakerOnlyCountsConsecutiveWindowFailures(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := newBreaker()

	// 一台失败还不到阈值。
	b.recordB("node-a", false, now)
	if ok, _ := b.allowWindow(); !ok {
		t.Fatal("只失败 1 台不该熔断（第一台可能只是它自己的问题）")
	}
	// 第二台失败 → 触顶。
	b.recordB("node-b", false, now)
	ok, reason := b.allowWindow()
	if ok {
		t.Fatal("连续 2 台失败必须暂停放行新的 B 段")
	}
	for _, want := range []string{"连续 2 台", "node-a", "正常收尾", "重新提交"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("熔断原因必须给出可照做的信息，缺少 %q: %q", want, reason)
		}
	}
}

func TestBreakerSuccessResets(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := newBreaker()
	b.recordB("node-a", false, now)
	b.recordB("node-b", false, now)
	if ok, _ := b.allowWindow(); ok {
		t.Fatal("应当已熔断")
	}
	// 已在窗口内的节点后来成功了：说明前提恢复，继续暂停没有理由。
	b.recordB("node-c", true, now)
	if ok, _ := b.allowWindow(); !ok {
		t.Fatal("B 段成功应当清零计数并恢复放行")
	}
	if n, tripped, _ := b.state(); n != 0 || tripped {
		t.Fatalf("状态未清零: consecutive=%d tripped=%v", n, tripped)
	}
}

func TestBreakerReadOnlyFailuresDoNotCount(t *testing.T) {
	b := newBreaker()
	// facts/prep/verify 的失败与冷却跳过都不经过 recordB——本测试用"只调 allowWindow"
	// 表达：没有 B 段结果时，熔断器永远是放行的。
	for i := 0; i < 5; i++ {
		if ok, reason := b.allowWindow(); !ok {
			t.Fatalf("没有 B 段失败记录时不该熔断: %s", reason)
		}
	}
	if n, _, _ := b.state(); n != 0 {
		t.Fatalf("计数应当保持 0: %d", n)
	}
}

func TestBreakerTripTimeRecordedOnce(t *testing.T) {
	first := time.Unix(1700000000, 0)
	later := first.Add(10 * time.Minute)
	b := newBreaker()
	b.recordB("node-a", false, first)
	b.recordB("node-b", false, first)
	_, _, by := b.state()
	if by != "node-a" {
		t.Fatalf("触发者应当是失败序列的起点，得到 %q", by)
	}
	// 继续失败不该改写"什么时候、从谁开始"——那一对信息是事后定责的锚点。
	b.recordB("node-d", false, later)
	if _, _, by := b.state(); by != "node-a" {
		t.Fatalf("触发者被后续失败改写了: %q", by)
	}
}

func TestDashIfEmptyShowsMissingEntry(t *testing.T) {
	if got := dashIfEmpty(""); got == "" {
		t.Fatal("空条目必须显形，否则报告里会出现一段空白让人以为漏了数据")
	}
	if got := dashIfEmpty("node-a"); got != "node-a" {
		t.Fatalf("非空条目原样返回: %q", got)
	}
}
