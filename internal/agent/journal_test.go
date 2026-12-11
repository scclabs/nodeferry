package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/agent/state"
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
			t.Fatalf("Record failed: %v", err)
		}
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("the same actionId should have only one record, got %d: %v", len(pending), pending)
	}
	if pending[0].State != contract.StateRunning {
		t.Fatalf("the last write's state should be running, got %s", pending[0].State)
	}

	if err := j.Record(ctx, contract.NewActionState("act-1", contract.ActionJoin, now).Succeeded([]byte("result"), now)); err != nil {
		t.Fatal(err)
	}
	pending, err = j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("a terminal state should not be listed as pending afterwards, got %v", pending)
	}
	stated, found, err := j.Lookup(ctx, "act-1")
	if err != nil || !found {
		t.Fatalf("lookup should find it (found=%v err=%v)", found, err)
	}
	if stated.State != contract.StateSucceeded {
		t.Fatalf("terminal state should be succeeded, got %s", stated.State)
	}
	if string(stated.Result) != "result" {
		t.Fatalf("result should be the last one written, got %q", stated.Result)
	}
}

func TestMemoryJournalPendingExcludesTerminal(t *testing.T) {
	ctx := context.Background()
	j := NewMemoryJournal()
	now := time.Now()

	mustRecord(t, j, contract.NewActionState("pending", contract.ActionReset, now))
	mustRecord(t, j, contract.NewActionState("running", contract.ActionReset, now).Running(now))
	mustRecord(t, j, contract.NewActionState("succeeded", contract.ActionReset, now).Succeeded([]byte{}, now))
	mustRecord(t, j, contract.NewActionState("failed", contract.ActionReset, now).Failed("boom", now))
	mustRecord(t, j, contract.NewActionState("unknown", contract.ActionReset, now).Unknown("connection lost", now))

	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending should contain only the pending and running entries, got %d: %v", len(pending), pending)
	}
	// 顺序稳定（按写入顺序）：上报顺序不该随 map 迭代顺序抖动。
	if pending[0].ActionID != "pending" || pending[1].ActionID != "running" {
		t.Fatalf("pending order should match write order, got %s, %s", pending[0].ActionID, pending[1].ActionID)
	}
	for _, want := range []string{"succeeded", "failed", "unknown"} {
		if _, found, _ := j.Lookup(ctx, want); !found {
			t.Fatalf("%s should still be in the journal (just not in Pending)", want)
		}
	}
}

func TestMemoryJournalLookupMissing(t *testing.T) {
	j := NewMemoryJournal()
	_, found, err := j.Lookup(context.Background(), "never recorded")
	if err != nil {
		t.Fatalf("looking up a nonexistent record should not error: %v", err)
	}
	if found {
		t.Fatal("a nonexistent actionId should not be found")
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
		t.Fatal("a record missing actionId must return an error")
	}
	pending, perr := j.Pending(context.Background())
	if perr != nil {
		t.Fatal(perr)
	}
	if len(pending) != 0 {
		t.Fatalf("a record that failed should not be journaled, got %d", len(pending))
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
	mustRecord(t, j, contract.NewActionState("act-1", contract.ActionReset, now).Succeeded([]byte("original"), now))

	stated, _, err := j.Lookup(ctx, "act-1")
	if err != nil {
		t.Fatal(err)
	}
	stated.Result[0] = 'X'
	again, _, err := j.Lookup(ctx, "act-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(again.Result) != "original" {
		t.Fatalf("modifying the copy by the caller should not affect the journal, got %q", again.Result)
	}

	pending := []contract.ActionState{contract.NewActionState("act-2", contract.ActionReset, now).Running(now)}
	mustRecord(t, j, pending[0])
	got, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got[0].ActionID = "modified"
	if _, found, _ := j.Lookup(ctx, "act-2"); !found {
		t.Fatal("modifying the copy returned by Pending should not affect the journal")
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

	mustRecord(t, j, contract.NewActionState("act-1", contract.ActionReset, now).Succeeded([]byte("new"), now))
	// 一条 UpdatedAtUnix 更旧的记录：文件版应当忽略它，内存版会覆盖。
	older := contract.NewActionState("act-1", contract.ActionReset, now.Add(-time.Hour)).Running(now.Add(-time.Hour))
	mustRecord(t, j, older)

	stated, _, err := j.Lookup(ctx, "act-1")
	if err != nil {
		t.Fatal(err)
	}
	if stated.State != contract.StateRunning {
		t.Fatalf("the in-memory version is last-write-wins (only the file version needs to ignore older writes); state is %s", stated.State)
	}
}

func reportIDs(list []contract.ActionState) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.ActionID)
	}
	return out
}

func mustRecord(t *testing.T, j Journal, st contract.ActionState) {
	t.Helper()
	if err := j.Record(context.Background(), st); err != nil {
		t.Fatalf("Record(%s) failed: %v", st.ActionID, err)
	}
}

// TestMemoryToReportMatchesFileJournal：同一组记录，内存版与文件版的 ToReport 输出逐条一致。
func TestMemoryToReportMatchesFileJournal(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryJournal()
	file, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	var records []contract.ActionState
	records = append(records,
		contract.NewActionState("b/n/join", contract.ActionJoin, time.Unix(10, 0)).Running(time.Unix(10, 0)),
		contract.NewActionState("b/n/prep", contract.ActionPrep, time.Unix(11, 0)),
		// 这三条的更新时间比所有成功 cutover 都新：若选择规则放宽成全部终态，它们会排在前面，用例就能抓住。
		contract.NewActionState("b/n/reset", contract.ActionReset, time.Unix(201, 0)).Succeeded([]byte("ok"), time.Unix(201, 0)),
		contract.NewActionState("b/n/cut-fail", contract.ActionCutover, time.Unix(200, 0)).Failed("boom", time.Unix(200, 0)),
		contract.NewActionState("b/n/cut-unknown", contract.ActionCutover, time.Unix(200, 0)).Unknown("?", time.Unix(200, 0)),
	)
	for n := 0; n < 10; n++ {
		id := fmt.Sprintf("b/n/cut-%02d", n)
		at := time.Unix(int64(100+(n*7)%10), 0)
		records = append(records,
			contract.NewActionState(id, contract.ActionCutover, at).Running(at),
			contract.NewActionState(id, contract.ActionCutover, at).Succeeded([]byte("ok"), at),
		)
	}
	for _, r := range records {
		mustRecord(t, mem, r)
		if err := file.Record(ctx, r); err != nil {
			t.Fatalf("file Record(%s/%s) failed: %v", r.ActionID, r.State, err)
		}
	}

	gotMem, err := mem.ToReport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotFile, err := file.ToReport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 2 条非终态 + 8 条最近的成功 cutover（ts 102..109）；失败/unknown/成功 reset 不报。
	want := "b/n/join,b/n/prep,b/n/cut-01,b/n/cut-02,b/n/cut-04,b/n/cut-05,b/n/cut-06,b/n/cut-07,b/n/cut-08,b/n/cut-09"
	if g := strings.Join(reportIDs(gotMem), ","); g != want {
		t.Fatalf("memory ToReport selected %q, want %q", g, want)
	}
	if !reflect.DeepEqual(gotMem, gotFile) {
		t.Fatalf("memory and file ToReport differ:\nmemory %+v\nfile   %+v", gotMem, gotFile)
	}
}
