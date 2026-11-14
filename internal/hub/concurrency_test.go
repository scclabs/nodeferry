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
		{0, limit, "没写 = 取配置上限"},
		{-3, limit, "负数按没写处理（而不是当成 0 宽）"},
		{int32(limit), limit, "正好等于上限 = 放行"},
		{3, 3, "小于上限 = 收窄，照办"},
		{int32(limit + 50), limit, "大于上限 = 收到上限（调用方只能收窄）"},
	} {
		if got := s.resolveConcurrency(tc.req); got != tc.want {
			t.Errorf("resolveConcurrency(%d) = %d，期望 %d（%s）", tc.req, got, tc.want, tc.why)
		}
	}
}

func TestBatchWindowWidthFollowsRequest(t *testing.T) {
	f := newFixture(t)
	spec := BatchSpec{ID: "b-narrow", Nodes: []batchNode{{MachineID: testMachineID, Name: testName}}, Concurrency: 2}
	b, err := f.srv.batches.create(spec)
	if err != nil {
		t.Fatalf("登记批次失败: %v", err)
	}
	if got := b.window.width; got != 2 {
		t.Fatalf("窗口宽度 = %d，期望 2（受理时定下的并发数）", got)
	}
	// 宽度是**每批次**的：第二个批次有自己的池子（批次锁保证它们不会同时在跑）。
	spec2 := BatchSpec{ID: "b-wide", Nodes: spec.Nodes, Concurrency: 7}
	b2, err := f.srv.batches.create(spec2)
	if err != nil {
		t.Fatalf("登记第二个批次失败: %v", err)
	}
	if b2.window.width != 7 || b.window.width != 2 {
		t.Fatalf("两个批次的窗口应当各自独立：%d / %d", b.window.width, b2.window.width)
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
			t.Fatalf("%s 不该需要单动作许可", a)
		}
		if len(b.window.slots) != 0 || len(s.prepSem.slots) != 0 {
			t.Fatalf("%s 不该占任何许可：window=%d prep=%d", a, len(b.window.slots), len(s.prepSem.slots))
		}
		rel()
	}

	// prep 占"写入拍"（全局池），不占窗口。
	relPrep, ok := s.acquireActionSlot(ctx, b, contract.ActionPrep)
	if !ok {
		t.Fatal("prep 应当能取到写入拍许可")
	}
	if len(s.prepSem.slots) != 1 || len(b.window.slots) != 0 {
		t.Fatalf("prep 应当只占写入拍：prep=%d window=%d", len(s.prepSem.slots), len(b.window.slots))
	}
	relPrep()
	if len(s.prepSem.slots) != 0 {
		t.Fatal("归还后写入拍必须回到全空")
	}
}

func TestWindowSemaphoreWidthIsTheUnreversibleWindow(t *testing.T) {
	// 窗口许可是**跨动作**的：切在 cutover 之后就还回去，等于不可逆窗口同时开着的台数
	// 是并发数的两倍——这正是这道护栏要限住的东西。这里直接钉住信号量本身的行为
	// （谁在什么时候取/还，见 runNodePipeline）。
	ctx := context.Background()
	b := &batch{spec: BatchSpec{ID: "b-w", Concurrency: 2}, window: newSemaphore(2)}

	if !b.window.acquire(ctx) || !b.window.acquire(ctx) {
		t.Fatal("宽度 2 应当能连取两次")
	}
	if len(b.window.slots) != 2 {
		t.Fatalf("应当占满 2 个许可：%d", len(b.window.slots))
	}
	// 第三次取不到：用一个已经取消的 ctx 模拟"等许可等到被取消"。
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if b.window.acquire(cancelled) {
		t.Fatal("窗口取满后再取应当失败（取决于取消）")
	}
	b.window.release()
	if len(b.window.slots) != 1 {
		t.Fatalf("归还一个后应当剩 1 个：%d", len(b.window.slots))
	}
}

func TestSemaphoreZeroWidthDoesNotDeadlock(t *testing.T) {
	// 宽度 0 是最坏的一种配置错误：所有许可永远拿不到，批次静默卡死。
	// 兜底成 1，让"少并发"而不是"卡死"成为后果。
	sem := newSemaphore(0)
	if sem.width != 1 {
		t.Fatalf("宽度 0 应当兜底成 1，实际 %d", sem.width)
	}
	if !sem.acquire(context.Background()) {
		t.Fatal("兜底后应当能取到许可")
	}
	sem.release()
	if len(sem.slots) != 0 {
		t.Fatal("归还不配平")
	}
}
