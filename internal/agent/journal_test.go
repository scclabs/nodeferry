package agent

import (
	"context"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
)

// 本文件钉住 Journal 的语义（journal.go 顶上那段注释的可执行版本）。
//
// 为什么在没有文件版实现（P3）时就先测：这些语义是 dispatcher 与 ReportState 的地基，
// 换实现时改的应该是实现，不是调用点与用例——用例先立起来，P3 才有"照同样的用例实现"这句话可依。

func TestMemoryJournalOverwritesByActionID(t *testing.T) {
	ctx := context.Background()
	j := NewMemoryJournal()
	now := time.Now()

	// pending → running → succeeded 是同一个动作的三次 Record，账本里必须只有一条。
	for _, st := range []contract.ActionState{
		contract.NewActionState("act-1", contract.ActionJoin, now),
		contract.NewActionState("act-1", contract.ActionJoin, now).Running(now),
	} {
		if err := j.Record(ctx, st); err != nil {
			t.Fatalf("Record 失败: %v", err)
		}
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("同一个 actionId 应当只有一条记录，实际 %d 条：%v", len(pending), pending)
	}
	if pending[0].State != contract.StateRunning {
		t.Fatalf("最后一次写入的状态应当是 running，实际 %s", pending[0].State)
	}

	if err := j.Record(ctx, contract.NewActionState("act-1", contract.ActionJoin, now).Succeeded([]byte("结果"), now)); err != nil {
		t.Fatal(err)
	}
	pending, err = j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("终态之后不该再列在未完成里，实际 %v", pending)
	}
	stated, found, err := j.Lookup(ctx, "act-1")
	if err != nil || !found {
		t.Fatalf("lookup 应当找得到（found=%v err=%v）", found, err)
	}
	if stated.State != contract.StateSucceeded {
		t.Fatalf("终态应当是 succeeded，实际 %s", stated.State)
	}
	if string(stated.Result) != "结果" {
		t.Fatalf("结果应当是最后写入的那份，实际 %q", stated.Result)
	}
}

func TestMemoryJournalPendingExcludesTerminal(t *testing.T) {
	ctx := context.Background()
	j := NewMemoryJournal()
	now := time.Now()

	mustRecord(t, j, contract.NewActionState("pending", contract.ActionReset, now))
	mustRecord(t, j, contract.NewActionState("running", contract.ActionReset, now).Running(now))
	mustRecord(t, j, contract.NewActionState("succeeded", contract.ActionReset, now).Succeeded([]byte{}, now))
	mustRecord(t, j, contract.NewActionState("failed", contract.ActionReset, now).Failed("炸了", now))
	mustRecord(t, j, contract.NewActionState("unknown", contract.ActionReset, now).Unknown("连接断了", now))

	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("未完成的应当只有 pending 与 running 两条，实际 %d 条：%v", len(pending), pending)
	}
	// 顺序稳定（按写入顺序）：上报顺序不该随 map 迭代顺序抖动。
	if pending[0].ActionID != "pending" || pending[1].ActionID != "running" {
		t.Fatalf("未完成记录的次序应当与写入次序一致，实际 %s, %s", pending[0].ActionID, pending[1].ActionID)
	}
	for _, want := range []string{"succeeded", "failed", "unknown"} {
		if _, found, _ := j.Lookup(ctx, want); !found {
			t.Fatalf("%s 应当仍在账本里（只是不在 Pending 里）", want)
		}
	}
}

func TestMemoryJournalLookupMissing(t *testing.T) {
	j := NewMemoryJournal()
	_, found, err := j.Lookup(context.Background(), "从来没记过")
	if err != nil {
		t.Fatalf("查一条不存在的记录不该报错: %v", err)
	}
	if found {
		t.Fatal("不存在的 actionId 不该被找到")
	}
}

// TestMemoryJournalRecordRequiresActionID 验证没有幂等键的记录进不了账。
//
// 为什么这里必须是错而不是"记一条匿名记录"：actionId 既是幂等键也是上报的去重键，
// 缺了它这条记录既不能回放也不能上报，留在账本里只会变成一份说不清的垃圾。
func TestMemoryJournalRecordRequiresActionID(t *testing.T) {
	j := NewMemoryJournal()
	err := j.Record(context.Background(), contract.ActionState{Action: contract.ActionReset, State: contract.StateRunning})
	if err == nil {
		t.Fatal("缺少 actionId 的记录必须报错")
	}
	pending, perr := j.Pending(context.Background())
	if perr != nil {
		t.Fatal(perr)
	}
	if len(pending) != 0 {
		t.Fatalf("报错的记录不该进账，实际 %d 条", len(pending))
	}
}

// TestMemoryJournalHandsOutCopies 验证账本交出去的是副本。
//
// 为什么必须复制：Result 是 []byte，直接交出去之后调用方一改，账本里的"已落地结果"就跟着变了，
// 而 ReportState 上报的必须是**当时落地的样子**（否则幂等回放会回一份被改过的结果）。
func TestMemoryJournalHandsOutCopies(t *testing.T) {
	ctx := context.Background()
	j := NewMemoryJournal()
	now := time.Now()
	mustRecord(t, j, contract.NewActionState("act-1", contract.ActionReset, now).Succeeded([]byte("原始"), now))

	stated, _, err := j.Lookup(ctx, "act-1")
	if err != nil {
		t.Fatal(err)
	}
	stated.Result[0] = 'X'
	again, _, err := j.Lookup(ctx, "act-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(again.Result) != "原始" {
		t.Fatalf("调用方改副本不该影响账本，实际 %q", again.Result)
	}

	pending := []contract.ActionState{contract.NewActionState("act-2", contract.ActionReset, now).Running(now)}
	mustRecord(t, j, pending[0])
	got, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got[0].ActionID = "被改了"
	if _, found, _ := j.Lookup(ctx, "act-2"); !found {
		t.Fatal("改 Pending 交出来的副本不该影响账本")
	}
}

// TestMemoryJournalLastWriteWins 记录内存版与文件版在"迟到写入"上的差别。
//
// journal.go 的接口注释要求**文件版**忽略 UpdatedAtUnix 更旧的写入（一次迟到的定时落盘
// 不能把新结果盖成旧状态）；内存版是"后写覆盖"的：它只被同一个 dispatcher 串行调用，
// 不存在并发的迟到写入。这条用例把差别写成断言，而不是留在注释里——
// P3 落地文件版时，这条用例是"必须换掉"的那个信号。
func TestMemoryJournalLastWriteWins(t *testing.T) {
	ctx := context.Background()
	j := NewMemoryJournal()
	now := time.Now()

	mustRecord(t, j, contract.NewActionState("act-1", contract.ActionReset, now).Succeeded([]byte("新"), now))
	// 一条 UpdatedAtUnix 更旧的记录：文件版应当忽略它，内存版会覆盖。
	older := contract.NewActionState("act-1", contract.ActionReset, now.Add(-time.Hour)).Running(now.Add(-time.Hour))
	mustRecord(t, j, older)

	stated, _, err := j.Lookup(ctx, "act-1")
	if err != nil {
		t.Fatal(err)
	}
	if stated.State != contract.StateRunning {
		t.Fatalf("内存版是后写覆盖（文件版才需要忽略更旧的写入），实际状态 %s", stated.State)
	}
}

func mustRecord(t *testing.T, j Journal, st contract.ActionState) {
	t.Helper()
	if err := j.Record(context.Background(), st); err != nil {
		t.Fatalf("Record(%s) 失败: %v", st.ActionID, err)
	}
}
