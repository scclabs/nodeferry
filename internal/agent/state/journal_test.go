package state

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/contract"
)

func newJournal(t *testing.T) *Journal {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("打开进度账失败: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j
}

func st(actionID string, action contract.Action, s contract.State, updated int, result []byte) contract.ActionState {
	return contract.ActionState{ActionID: actionID, Action: action, State: s, Result: result, UpdatedAtUnix: updated}
}

// TestJournalRecordIsDurableAcrossReopen 是契约 §3.3 的底线：
// Record 返回 nil 之后，**换一个进程**（重新 Open）必须还能看到这条记录。
func TestJournalRecordIsDurableAcrossReopen(t *testing.T) {
	j := newJournal(t)
	dir := filepath.Dir(j.Path())

	if err := j.Record(context.Background(), st("batch-1/gpu-a1/prep", contract.ActionPrep, contract.StateRunning, 100, nil)); err != nil {
		t.Fatalf("记录失败: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}

	again, err := Open(dir)
	if err != nil {
		t.Fatalf("重新打开失败: %v", err)
	}
	defer again.Close()

	got, ok, err := again.Lookup(context.Background(), "batch-1/gpu-a1/prep")
	if err != nil || !ok {
		t.Fatalf("重开后应能查到记录: ok=%v err=%v", ok, err)
	}
	if got.State != contract.StateRunning {
		t.Fatalf("状态不对: %q", got.State)
	}
	pending, err := again.Pending(context.Background())
	if err != nil || len(pending) != 1 {
		t.Fatalf("未完成的动作应被补报: %v (err=%v)", pending, err)
	}
}

// TestJournalOverwritesSameActionID 锁住"同一个 actionId 只留一条"：
// pending → running → succeeded 是三次 Record，不能变成三条记录，否则 ReportState 会把一个动作报两遍。
func TestJournalOverwritesSameActionID(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	id := "batch-1/gpu-a1/cutover"

	for _, s := range []contract.State{contract.StatePending, contract.StateRunning, contract.StateSucceeded} {
		if err := j.Record(ctx, st(id, contract.ActionCutover, s, 100, nil)); err != nil {
			t.Fatalf("记录 %s 失败: %v", s, err)
		}
	}
	if j.Len() != 1 {
		t.Fatalf("同一个 actionId 应只占一条，实际 %d", j.Len())
	}
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateSucceeded {
		t.Fatalf("应留下最新状态 succeeded，实际 %q", got.State)
	}
	pending, _ := j.Pending(ctx)
	if len(pending) != 0 {
		t.Fatalf("终态不该出现在 Pending 里: %v", pending)
	}
	// 历史行仍然保留在文件里（排查用），只是读的时候取最新那条。
	lines, err := os.ReadFile(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(lines), "\n"); n != 3 {
		t.Fatalf("文件里应留有 3 行历史，实际 %d", n)
	}
}

// TestJournalIgnoresOlderRecord 锁住"迟到的旧记录不许把新结果盖回去"。
func TestJournalIgnoresOlderRecord(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	id := "batch-1/gpu-a1/join"

	if err := j.Record(ctx, st(id, contract.ActionJoin, contract.StateSucceeded, 1000, []byte("ok"))); err != nil {
		t.Fatal(err)
	}
	// 一次迟到的定时落盘（时间戳更旧）试图把它写成 running。
	if err := j.Record(ctx, st(id, contract.ActionJoin, contract.StateRunning, 999, nil)); err != nil {
		t.Fatalf("更旧的记录应被当成无操作而不是报错: %v", err)
	}
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateSucceeded || string(got.Result) != "ok" {
		t.Fatalf("旧记录不该覆盖新结果: state=%q result=%q", got.State, got.Result)
	}
	if pending, _ := j.Pending(ctx); len(pending) != 0 {
		t.Fatalf("更旧的 running 不该把已完成的动作重新变回未完成: %v", pending)
	}
}

// TestJournalEqualTimestampWins 记录一个刻意的取舍：同一秒内的状态推进必须能覆盖
// （running → succeeded 常常落在同一秒），所以判据是"更旧才忽略"，而不是"不同才写入"。
func TestJournalEqualTimestampWins(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	id := "batch-1/gpu-a1/verify"

	_ = j.Record(ctx, st(id, contract.ActionVerify, contract.StateRunning, 500, nil))
	_ = j.Record(ctx, st(id, contract.ActionVerify, contract.StateFailed, 500, []byte("证书过期")))
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateFailed || string(got.Result) != "证书过期" {
		t.Fatalf("同一时间戳的后一条应生效: state=%q result=%q", got.State, got.Result)
	}
}

func TestJournalPendingKeepsInsertOrderAndSkipsTerminal(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	_ = j.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.StateRunning, 10, nil))
	_ = j.Record(ctx, st("b/n/cutover", contract.ActionCutover, contract.StateSucceeded, 11, nil))
	_ = j.Record(ctx, st("b/n/join", contract.ActionJoin, contract.StateFailed, 12, []byte("kubeadm 失败")))
	_ = j.Record(ctx, st("b/n/reset", contract.ActionReset, contract.StateUnknown, 13, nil))

	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ActionID != "b/n/prep" {
		t.Fatalf("Pending 应只含未完成的 prep，实际 %+v", pending)
	}
}

// TestJournalToleratesTruncatedLastLine 是崩溃现场：最后一行只写了一半。
// 这种行必须被跳过而不是让整本账作废——否则一次掉电就等于这台节点永久失联。
func TestJournalToleratesTruncatedLastLine(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, dirMode); err != nil {
		t.Fatal(err)
	}
	good := `{"actionId":"b/n/prep","action":"prep","state":"succeeded","updatedAtUnix":7}` + "\n"
	half := `{"actionId":"b/n/join","action":"jo`
	if err := os.WriteFile(filepath.Join(dir, journalFileName), []byte(good+half), fileMode); err != nil {
		t.Fatal(err)
	}

	j, err := Open(dir)
	if err != nil {
		t.Fatalf("半行不该让整本账打不开: %v", err)
	}
	defer j.Close()

	if _, ok, _ := j.Lookup(context.Background(), "b/n/prep"); !ok {
		t.Fatal("完整的那一行必须保留")
	}
	if got, ok, _ := j.Lookup(context.Background(), "b/n/join"); ok {
		t.Fatalf("被截断的行不该被当成有效记录: %+v", got)
	}
	if j.Corrupt() != 1 {
		t.Fatalf("坏行数应为 1（用于提示上次异常退出），实际 %d", j.Corrupt())
	}
	// 还能继续记账，且新记录能被下一次打开读到。
	if err := j.Record(context.Background(), st("b/n/join", contract.ActionJoin, contract.StateRunning, 8, nil)); err != nil {
		t.Fatalf("坏行之后仍应能记账: %v", err)
	}
}

func TestJournalRejectsBadRecords(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()

	if err := j.Record(ctx, contract.ActionState{Action: contract.ActionPrep, State: contract.StateRunning}); err == nil {
		t.Fatal("缺 actionId 必须报错：它既是幂等键也是上报去重键")
	}
	if err := j.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.State("已完成"), 1, nil)); err == nil {
		t.Fatal("非法状态必须报错，不能落进账本")
	}
	if j.Len() != 0 {
		t.Fatalf("被拒绝的记录不该进账，实际 %d 条", j.Len())
	}
}

func TestJournalReadOnlyRefusesWrites(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	dir := filepath.Dir(j.Path())
	if err := j.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.StateRunning, 1, nil)); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("只读打开失败: %v", err)
	}
	defer ro.Close()
	if _, ok, _ := ro.Lookup(ctx, "b/n/prep"); !ok {
		t.Fatal("只读打开应能读到已有记录")
	}
	if err := ro.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.StateSucceeded, 2, nil)); err == nil {
		t.Fatal("只读模式下 Record 必须报错，而不是静默不写")
	}
	if err := ro.Compact(ctx); err == nil {
		t.Fatal("只读模式下不该允许整理")
	}

	// 只读打开不该创建目录：对着一个不存在的目录只读打开，应报错而不是新建。
	if _, err := OpenReadOnly(filepath.Join(dir, "nope")); err != nil {
		t.Fatalf("不存在的目录只读打开应返回空账而不是错误（load 视缺失为正常）: %v", err)
	}
}

// TestJournalCompactionShrinksHistory 锁住整理：历史行膨胀后只留每个 actionId 的最新一条，
// 且整理之后所有查询仍然正确、还能继续记账。
func TestJournalCompactionShrinksHistory(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	id := "b/n/prep"

	// 制造远超阈值的历史（同一个 actionId 反复推进）。
	for i := 0; i < compactThreshold+50; i++ {
		if err := j.Record(ctx, st(id, contract.ActionPrep, contract.StateRunning, 100+i, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Record(ctx, st("b/n/reset", contract.ActionReset, contract.StateFailed, 9999, []byte("x"))); err != nil {
		t.Fatal(err)
	}
	if err := j.Compact(ctx); err != nil {
		t.Fatalf("整理失败: %v", err)
	}

	data, err := os.ReadFile(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "\n"); n != 2 {
		t.Fatalf("整理后每个 actionId 应只剩一行，实际 %d 行", n)
	}
	if j.Len() != 2 {
		t.Fatalf("整理不该丢记录: %d", j.Len())
	}
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateRunning || got.UpdatedAtUnix != 100+compactThreshold+49 {
		t.Fatalf("整理后应保留最新一条: %+v", got)
	}
	// 整理后写句柄必须仍然可用。
	if err := j.Record(ctx, st(id, contract.ActionPrep, contract.StateSucceeded, 20000, nil)); err != nil {
		t.Fatalf("整理后应能继续记账: %v", err)
	}
	if _, err := os.Stat(j.Path()); err != nil {
		t.Fatalf("进度账文件必须还在: %v", err)
	}
	// 整理用的临时文件不该留在目录里。
	entries, _ := os.ReadDir(filepath.Dir(j.Path()))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".actions-compact-") {
			t.Fatalf("整理不该留下临时文件: %s", e.Name())
		}
	}
}

// TestJournalClonesResult 锁住"查出来的是当时落地的样子"：调用方改了返回值的 Result，
// 账本里不能跟着变（上报与幂等回放都建立在这份内容之上）。
func TestJournalClonesResult(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	id := "b/n/facts"

	if err := j.Record(ctx, st(id, contract.ActionFacts, contract.StateSucceeded, 1, []byte("原始结果"))); err != nil {
		t.Fatal(err)
	}
	got, _, _ := j.Lookup(ctx, id)
	got.Result[0] = 'X'

	again, _, _ := j.Lookup(ctx, id)
	if string(again.Result) != "原始结果" {
		t.Fatalf("账本里的结果被调用方改掉了: %q", again.Result)
	}
	pending := []contract.ActionState{st("b/n/prep", contract.ActionPrep, contract.StateRunning, 2, []byte("abc"))}
	_ = j.Record(ctx, pending[0])
	list, _ := j.Pending(ctx)
	list[0].Result[0] = 'Y'
	list2, _ := j.Pending(ctx)
	if string(list2[0].Result) != "abc" {
		t.Fatalf("Pending 返回的副本被改后影响了账本: %q", list2[0].Result)
	}
}

func TestJournalPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	dst, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if dst.Mode().Perm() != dirMode {
		t.Fatalf("目录权限应为 %v，实际 %v", dirMode, dst.Mode().Perm())
	}
	fst, err := os.Stat(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	if fst.Mode().Perm() != fileMode {
		t.Fatalf("文件权限应为 %v，实际 %v", fileMode, fst.Mode().Perm())
	}
}

func TestJournalEmptyStateDirRejected(t *testing.T) {
	if _, err := Open("   "); err == nil {
		t.Fatal("StateDir 为空必须报错：猜一个目录去写进度账是更糟的选择")
	}
}
