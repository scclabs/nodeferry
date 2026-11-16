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
		t.Fatal("one failed node must not trip the breaker (the first may just be its own problem)")
	}
	// 第二台失败 → 触顶。
	b.recordB("node-b", false, now)
	ok, reason := b.allowWindow()
	if ok {
		t.Fatal("two consecutive failures must pause admitting new phase-B nodes")
	}
	for _, want := range []string{"2 consecutive", "node-a", "finish normally", "resubmit"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("the trip reason must give actionable information; missing %q: %q", want, reason)
		}
	}
}

func TestBreakerSuccessResets(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := newBreaker()
	b.recordB("node-a", false, now)
	b.recordB("node-b", false, now)
	if ok, _ := b.allowWindow(); ok {
		t.Fatal("should be tripped")
	}
	// 已在窗口内的节点后来成功了：说明前提恢复，继续暂停没有理由。
	b.recordB("node-c", true, now)
	if ok, _ := b.allowWindow(); !ok {
		t.Fatal("a phase-B success should reset the count and resume admission")
	}
	if n, tripped, _ := b.state(); n != 0 || tripped {
		t.Fatalf("state not reset: consecutive=%d tripped=%v", n, tripped)
	}
}

func TestBreakerReadOnlyFailuresDoNotCount(t *testing.T) {
	b := newBreaker()
	// facts/prep/verify 的失败与冷却跳过都不经过 recordB——本测试用"只调 allowWindow"
	// 表达：没有 B 段结果时，熔断器永远是放行的。
	for i := 0; i < 5; i++ {
		if ok, reason := b.allowWindow(); !ok {
			t.Fatalf("must not trip without phase-B failure records: %s", reason)
		}
	}
	if n, _, _ := b.state(); n != 0 {
		t.Fatalf("count should stay at 0: %d", n)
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
		t.Fatalf("the trigger should be the start of the failure sequence, got %q", by)
	}
	// 继续失败不该改写"什么时候、从谁开始"——那一对信息是事后定责的锚点。
	b.recordB("node-d", false, later)
	if _, _, by := b.state(); by != "node-a" {
		t.Fatalf("trigger was overwritten by later failures: %q", by)
	}
}

func TestDashIfEmptyShowsMissingEntry(t *testing.T) {
	if got := dashIfEmpty(""); got == "" {
		t.Fatal("an empty entry must be made visible, otherwise the report shows a blank that looks like missing data")
	}
	if got := dashIfEmpty("node-a"); got != "node-a" {
		t.Fatalf("non-empty entries must be returned unchanged: %q", got)
	}
}
