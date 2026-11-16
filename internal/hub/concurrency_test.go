package hub

import (
	"context"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
)

// 并发只在一处定义（许可池），因此测试也只需要盯两件事：
// **宽度是谁定的**、以及**许可是不是成对取还的**。后者错了不会立刻报错，
// 而是过一阵变成"批次跑着跑着不动了"——所以它必须有测试。

func TestResolveConcurrencyOnlyNarrows(t *testing.T) {
	f := newFixture(t)
	s := f.srv
	limit := s.cfg.Limits.CutoverConcurrency

	for _, tc := range []struct {
		req  int32
		want int
		why  string
	}{
		{0, limit, "unset = use the configured cap"},
		{-3, limit, "negative treated as unset (not as width 0)"},
		{int32(limit), limit, "exactly the cap = allowed"},
		{3, 3, "below the cap = narrowed, honored"},
		{int32(limit + 50), limit, "above the cap = clamped to the cap (callers can only narrow)"},
	} {
		if got := s.resolveConcurrency(tc.req); got != tc.want {
			t.Errorf("resolveConcurrency(%d) = %d, expected %d (%s)", tc.req, got, tc.want, tc.why)
		}
	}
}

func TestBatchWindowWidthFollowsRequest(t *testing.T) {
	f := newFixture(t)
	spec := BatchSpec{ID: "b-narrow", Nodes: []batchNode{{MachineID: testMachineID, Name: testName}}, Concurrency: 2}
	b, err := f.srv.batches.create(spec)
	if err != nil {
		t.Fatalf("failed to register batch: %v", err)
	}
	if got := b.window.width; got != 2 {
		t.Fatalf("window width = %d, expected 2 (concurrency fixed at acceptance)", got)
	}
	// 宽度是**每批次**的：第二个批次有自己的池子（批次锁保证它们不会同时在跑）。
	spec2 := BatchSpec{ID: "b-wide", Nodes: spec.Nodes, Concurrency: 7}
	b2, err := f.srv.batches.create(spec2)
	if err != nil {
		t.Fatalf("failed to register second batch: %v", err)
	}
	if b2.window.width != 7 || b.window.width != 2 {
		t.Fatalf("two batches' windows must be independent: %d / %d", b.window.width, b2.window.width)
	}
}

func TestActionSlotPairingAndWidths(t *testing.T) {
	f := newFixture(t)
	s := f.srv
	ctx := context.Background()
	b := &batch{spec: BatchSpec{ID: "b-1", Concurrency: 2}, window: newSemaphore(2)}

	// 单动作许可：只有 prep 需要（写入拍）。其余动作（含 cutover/join）在这里一律不取——
	// 窗口许可是**跨动作**持有的，见下一个测试。
	for _, a := range []contract.Action{contract.ActionFacts, contract.ActionVerify,
		contract.ActionJoin, contract.ActionCutover, contract.ActionReset} {
		rel, ok := s.acquireActionSlot(ctx, b, a)
		if !ok {
			t.Fatalf("%s must not need a single-action permit", a)
		}
		if len(b.window.slots) != 0 || len(s.prepSem.slots) != 0 {
			t.Fatalf("%s must not hold any permit: window=%d prep=%d", a, len(b.window.slots), len(s.prepSem.slots))
		}
		rel()
	}

	// prep 占"写入拍"（全局池），不占窗口。
	relPrep, ok := s.acquireActionSlot(ctx, b, contract.ActionPrep)
	if !ok {
		t.Fatal("prep should be able to acquire the write-phase permit")
	}
	if len(s.prepSem.slots) != 1 || len(b.window.slots) != 0 {
		t.Fatalf("prep should only hold the write-phase permit: prep=%d window=%d", len(s.prepSem.slots), len(b.window.slots))
	}
	relPrep()
	if len(s.prepSem.slots) != 0 {
		t.Fatal("after release the write-phase permits must return to fully free")
	}
}

func TestWindowSemaphoreWidthIsTheUnreversibleWindow(t *testing.T) {
	// 窗口许可是**跨动作**的：切在 cutover 之后就还回去，等于不可逆窗口同时开着的台数
	// 是并发数的两倍——这正是这道护栏要限住的东西。这里直接钉住信号量本身的行为
	// （谁在什么时候取/还，见 runNodePipeline）。
	ctx := context.Background()
	b := &batch{spec: BatchSpec{ID: "b-w", Concurrency: 2}, window: newSemaphore(2)}

	if !b.window.acquire(ctx) || !b.window.acquire(ctx) {
		t.Fatal("width 2 should allow two consecutive acquisitions")
	}
	if len(b.window.slots) != 2 {
		t.Fatalf("should fill 2 permits: %d", len(b.window.slots))
	}
	// 第三次取不到：用一个已经取消的 ctx 模拟"等许可等到被取消"。
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if b.window.acquire(cancelled) {
		t.Fatal("acquiring after the window is full should fail (depends on cancellation)")
	}
	b.window.release()
	if len(b.window.slots) != 1 {
		t.Fatalf("after releasing one, 1 should remain: %d", len(b.window.slots))
	}
}

func TestSemaphoreZeroWidthDoesNotDeadlock(t *testing.T) {
	// 宽度 0 是最坏的一种配置错误：所有许可永远拿不到，批次静默卡死。
	// 兜底成 1，让"少并发"而不是"卡死"成为后果。
	sem := newSemaphore(0)
	if sem.width != 1 {
		t.Fatalf("width 0 should fall back to 1, got %d", sem.width)
	}
	if !sem.acquire(context.Background()) {
		t.Fatal("after fallback a permit should be acquirable")
	}
	sem.release()
	if len(sem.slots) != 0 {
		t.Fatal("release is unbalanced")
	}
}
