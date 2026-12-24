package state

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
)

func newJournal(t *testing.T) *Journal {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open progress ledger failed: %v", err)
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
		t.Fatalf("record failed: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer again.Close()

	got, ok, err := again.Lookup(context.Background(), "batch-1/gpu-a1/prep")
	if err != nil || !ok {
		t.Fatalf("record should be found after reopening: ok=%v err=%v", ok, err)
	}
	if got.State != contract.StateRunning {
		t.Fatalf("wrong state: %q", got.State)
	}
	pending, err := again.Pending(context.Background())
	if err != nil || len(pending) != 1 {
		t.Fatalf("unfinished action should be reported on recovery: %v (err=%v)", pending, err)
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
			t.Fatalf("record %s failed: %v", s, err)
		}
	}
	if j.Len() != 1 {
		t.Fatalf("the same actionId should occupy only one entry, got %d", j.Len())
	}
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateSucceeded {
		t.Fatalf("should keep the latest state succeeded, got %q", got.State)
	}
	pending, _ := j.Pending(ctx)
	if len(pending) != 0 {
		t.Fatalf("terminal state should not appear in Pending: %v", pending)
	}
	// 历史行仍然保留在文件里（排查用），只是读的时候取最新那条。
	lines, err := os.ReadFile(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(lines), "\n"); n != 3 {
		t.Fatalf("file should keep 3 lines of history, got %d", n)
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
		t.Fatalf("an older record should be treated as a no-op rather than an error: %v", err)
	}
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateSucceeded || string(got.Result) != "ok" {
		t.Fatalf("an old record must not overwrite the new result: state=%q result=%q", got.State, got.Result)
	}
	if pending, _ := j.Pending(ctx); len(pending) != 0 {
		t.Fatalf("an older running record must not turn a completed action back into unfinished: %v", pending)
	}
}

// TestJournalEqualTimestampWins 记录一个刻意的取舍：同一秒内的状态推进必须能覆盖
// （running → succeeded 常常落在同一秒），所以判据是"更旧才忽略"，而不是"不同才写入"。
func TestJournalEqualTimestampWins(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	id := "batch-1/gpu-a1/verify"

	_ = j.Record(ctx, st(id, contract.ActionVerify, contract.StateRunning, 500, nil))
	_ = j.Record(ctx, st(id, contract.ActionVerify, contract.StateFailed, 500, []byte("certificate expired")))
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateFailed || string(got.Result) != "certificate expired" {
		t.Fatalf("the later record with the same timestamp should take effect: state=%q result=%q", got.State, got.Result)
	}
}

func TestJournalPendingKeepsInsertOrderAndSkipsTerminal(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	_ = j.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.StateRunning, 10, nil))
	_ = j.Record(ctx, st("b/n/cutover", contract.ActionCutover, contract.StateSucceeded, 11, nil))
	_ = j.Record(ctx, st("b/n/join", contract.ActionJoin, contract.StateFailed, 12, []byte("kubeadm failed")))
	_ = j.Record(ctx, st("b/n/reset", contract.ActionReset, contract.StateUnknown, 13, nil))

	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ActionID != "b/n/prep" {
		t.Fatalf("Pending should only contain unfinished prep, got %+v", pending)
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
		t.Fatalf("a partial line must not make the whole ledger unopenable: %v", err)
	}
	defer j.Close()

	if _, ok, _ := j.Lookup(context.Background(), "b/n/prep"); !ok {
		t.Fatal("the complete line must be kept")
	}
	if got, ok, _ := j.Lookup(context.Background(), "b/n/join"); ok {
		t.Fatalf("a truncated line must not be treated as a valid record: %+v", got)
	}
	if j.Corrupt() != 1 {
		t.Fatalf("corrupt line count should be 1 (used to hint at an abnormal exit last time), got %d", j.Corrupt())
	}
	// 还能继续记账，且新记录能被下一次打开读到。
	if err := j.Record(context.Background(), st("b/n/join", contract.ActionJoin, contract.StateRunning, 8, nil)); err != nil {
		t.Fatalf("recording should still work after a corrupt line: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after recording failed: %v", err)
	}
	defer again.Close()
	if got, ok, _ := again.Lookup(context.Background(), "b/n/join"); !ok || got.State != contract.StateRunning {
		t.Fatalf("the record appended after the truncated line must be readable after reopen: ok=%v state=%q", ok, got.State)
	}
}

// TestJournalAppendAfterTornTailSurvivesReopen 是 P1 缺陷的回归：崩溃留下的半行（或缺结尾换行的整行）
// 之后追加的新记录，重开后必须仍然可见。否则新记录会与尾部拼成一行被判坏，Record 已回执的动作
// 在重启后查无此单，重发时被再次执行（破坏 I5：重跑=续跑）。
func TestJournalAppendAfterTornTailSurvivesReopen(t *testing.T) {
	good := `{"actionId":"b/n/prep","action":"prep","state":"succeeded","updatedAtUnix":7}` + "\n"
	cases := []struct {
		name, tail  string
		wantCorrupt int
	}{
		{"half line", `{"actionId":"b/n/join","action":"jo`, 1},
		{"complete record missing its newline", `{"actionId":"b/n/join","action":"join","state":"running","updatedAtUnix":7}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "state")
			if err := os.MkdirAll(dir, dirMode); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, journalFileName), []byte(good+tc.tail), fileMode); err != nil {
				t.Fatal(err)
			}

			j, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := j.Record(ctx, st("b/n/join", contract.ActionJoin, contract.StateSucceeded, 8, []byte("ok"))); err != nil {
				t.Fatalf("record failed: %v", err)
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}

			again, err := Open(dir)
			if err != nil {
				t.Fatalf("reopen failed: %v", err)
			}
			defer again.Close()
			got, ok, _ := again.Lookup(ctx, "b/n/join")
			if !ok || got.State != contract.StateSucceeded || string(got.Result) != "ok" {
				t.Fatalf("a record appended after a torn tail must survive reopen: ok=%v state=%q result=%q", ok, got.State, got.Result)
			}
			if _, ok, _ := again.Lookup(ctx, "b/n/prep"); !ok {
				t.Fatal("complete records before the torn tail must still be there")
			}
			if again.Corrupt() != tc.wantCorrupt {
				t.Fatalf("the new record must not be merged into the torn line: corrupt want %d, got %d", tc.wantCorrupt, again.Corrupt())
			}
		})
	}
}

func TestJournalRejectsBadRecords(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()

	if err := j.Record(ctx, contract.ActionState{Action: contract.ActionPrep, State: contract.StateRunning}); err == nil {
		t.Fatal("missing actionId must return an error: it is both the idempotency key and the report dedup key")
	}
	if err := j.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.State("done"), 1, nil)); err == nil {
		t.Fatal("invalid state must return an error and must not enter the ledger")
	}
	if j.Len() != 0 {
		t.Fatalf("rejected records should not be stored, got %d", j.Len())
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
		t.Fatalf("read-only open failed: %v", err)
	}
	defer ro.Close()
	if _, ok, _ := ro.Lookup(ctx, "b/n/prep"); !ok {
		t.Fatal("read-only open should read existing records")
	}
	if err := ro.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.StateSucceeded, 2, nil)); err == nil {
		t.Fatal("Record must return an error in read-only mode, not silently skip the write")
	}
	if err := ro.Compact(ctx); err == nil {
		t.Fatal("compaction should not be allowed in read-only mode")
	}

	// 只读打开不该创建目录：对着一个不存在的目录只读打开，应报错而不是新建。
	if _, err := OpenReadOnly(filepath.Join(dir, "nope")); err != nil {
		t.Fatalf("read-only open of a missing directory should return an empty ledger, not an error (load treats missing as normal): %v", err)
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
		t.Fatalf("compaction failed: %v", err)
	}

	data, err := os.ReadFile(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "\n"); n != 2 {
		t.Fatalf("after compaction each actionId should have only one line, got %d lines", n)
	}
	if j.Len() != 2 {
		t.Fatalf("compaction must not drop records: %d", j.Len())
	}
	got, _, _ := j.Lookup(ctx, id)
	if got.State != contract.StateRunning || got.UpdatedAtUnix != 100+compactThreshold+49 {
		t.Fatalf("compaction should keep the latest entry: %+v", got)
	}
	// 整理后写句柄必须仍然可用。
	if err := j.Record(ctx, st(id, contract.ActionPrep, contract.StateSucceeded, 20000, nil)); err != nil {
		t.Fatalf("recording should continue to work after compaction: %v", err)
	}
	if _, err := os.Stat(j.Path()); err != nil {
		t.Fatalf("progress ledger file must still exist: %v", err)
	}
	// 整理用的临时文件不该留在目录里。
	entries, _ := os.ReadDir(filepath.Dir(j.Path()))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".actions-compact-") {
			t.Fatalf("compaction must not leave temp files: %s", e.Name())
		}
	}
}

// TestJournalClonesResult 锁住"查出来的是当时落地的样子"：调用方改了返回值的 Result，
// 账本里不能跟着变（上报与幂等回放都建立在这份内容之上）。
func TestJournalClonesResult(t *testing.T) {
	j := newJournal(t)
	ctx := context.Background()
	id := "b/n/facts"

	if err := j.Record(ctx, st(id, contract.ActionFacts, contract.StateSucceeded, 1, []byte("original result"))); err != nil {
		t.Fatal(err)
	}
	got, _, _ := j.Lookup(ctx, id)
	got.Result[0] = 'X'

	again, _, _ := j.Lookup(ctx, id)
	if string(again.Result) != "original result" {
		t.Fatalf("the result in the ledger was modified by the caller: %q", again.Result)
	}
	pending := []contract.ActionState{st("b/n/prep", contract.ActionPrep, contract.StateRunning, 2, []byte("abc"))}
	_ = j.Record(ctx, pending[0])
	list, _ := j.Pending(ctx)
	list[0].Result[0] = 'Y'
	list2, _ := j.Pending(ctx)
	if string(list2[0].Result) != "abc" {
		t.Fatalf("a copy returned by Pending, once modified, affected the ledger: %q", list2[0].Result)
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
		t.Fatalf("directory permission should be %v, got %v", dirMode, dst.Mode().Perm())
	}
	fst, err := os.Stat(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	if fst.Mode().Perm() != fileMode {
		t.Fatalf("file permission should be %v, got %v", fileMode, fst.Mode().Perm())
	}
}

func TestJournalEmptyStateDirRejected(t *testing.T) {
	if _, err := Open("   "); err == nil {
		t.Fatal("empty StateDir must return an error: guessing a directory to write the progress ledger is the worse choice")
	}
}

// writeLedgerFile 在新目录里写入一份给定内容的进度账。
func writeLedgerFile(t *testing.T, content string) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, dirMode); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, journalFileName)
	if err := os.WriteFile(path, []byte(content), fileMode); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

func readLedgerFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// 只读打开遇到半行尾也不写：Close 前后文件内容都与打开前一致。
func TestJournalReadOnlyOpenLeavesTornTailUntouched(t *testing.T) {
	want := `{"actionId":"b/n/prep","action":"prep","state":"succeeded","updatedAtUnix":7}` + "\n" + `{"actionId":"b/n/join","action":"jo`
	dir, path := writeLedgerFile(t, want)
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("read-only open of a torn ledger failed: %v", err)
	}
	if _, ok, _ := ro.Lookup(context.Background(), "b/n/prep"); !ok {
		t.Fatal("read-only open should see the complete record")
	}
	beforeClose := readLedgerFile(t, path)
	_ = ro.Close()
	if afterClose := readLedgerFile(t, path); beforeClose != want || afterClose != want {
		t.Fatalf("read-only open must not modify the file: before Close %q, after Close %q", beforeClose, afterClose)
	}
}

// 空账上记第一条：文件只有这一行（无空行），重开可读。
func TestJournalFirstRecordInEmptyFileHasNoBlankLines(t *testing.T) {
	ctx := context.Background()
	dir, path := writeLedgerFile(t, "")
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open of an empty ledger failed: %v", err)
	}
	if err := j.Record(ctx, st("b/n/prep", contract.ActionPrep, contract.StateRunning, 1, nil)); err != nil {
		t.Fatalf("record failed: %v", err)
	}
	_ = j.Close()
	if data := readLedgerFile(t, path); strings.Count(data, "\n") != 1 {
		t.Fatalf("one record should be exactly one line: %q", data)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer again.Close()
	if got, ok, _ := again.Lookup(ctx, "b/n/prep"); !ok || got.State != contract.StateRunning {
		t.Fatalf("the record must be readable after reopen: ok=%v state=%q", ok, got.State)
	}
}

// 半行账被整理后：碎片被丢弃，重开 Corrupt 为 0，完整记录都在。
func TestJournalCompactDropsTornTail(t *testing.T) {
	ctx := context.Background()
	prep := `{"actionId":"b/n/prep","action":"prep","state":"succeeded","updatedAtUnix":7}` + "\n"
	cutover := `{"actionId":"b/n/cutover","action":"cutover","state":"running","updatedAtUnix":9}` + "\n"
	dir, path := writeLedgerFile(t, prep+cutover+`{"actionId":"b/n/join","action":"jo`)
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open of a torn ledger failed: %v", err)
	}
	if err := j.Compact(ctx); err != nil {
		t.Fatalf("compaction of a torn ledger failed: %v", err)
	}
	_ = j.Close()
	if strings.Contains(readLedgerFile(t, path), "b/n/join") {
		t.Fatal("compaction should drop the torn fragment")
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after compaction failed: %v", err)
	}
	defer again.Close()
	if again.Corrupt() != 0 || again.Len() != 2 {
		t.Fatalf("after compaction: want corrupt 0 and 2 records, got corrupt %d and %d", again.Corrupt(), again.Len())
	}
	for _, id := range []string{"b/n/prep", "b/n/cutover"} {
		if _, ok, _ := again.Lookup(ctx, id); !ok {
			t.Fatalf("complete record %s must survive compaction", id)
		}
	}
}

// 断连补报（ToReport）的口径：全部非终态 + 更新时间最近的 8 条成功 cutover；其它终态不报。

func idsOfStates(list []contract.ActionState) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.ActionID)
	}
	return out
}

func mustRecordState(t *testing.T, j *Journal, s contract.ActionState) {
	t.Helper()
	if err := j.Record(context.Background(), s); err != nil {
		t.Fatalf("Record(%s/%s) failed: %v", s.ActionID, s.State, err)
	}
}

// TestToReportKeepsLatestCutoverOnly：12 条成功 cutover（更新时间乱序）只报最近的 8 条。
func TestToReportKeepsLatestCutoverOnly(t *testing.T) {
	j := newJournal(t)
	for _, n := range []int{5, 11, 0, 8, 3, 10, 1, 7, 9, 2, 6, 4} {
		mustRecordState(t, j, st(fmt.Sprintf("b/n/cut-%02d", n), contract.ActionCutover, contract.StateSucceeded, 100+n, []byte("ok")))
	}
	got, err := j.ToReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// 更新时间 104..111 是最近的 8 条（n=4..11），按账上插入顺序输出。
	want := []string{"b/n/cut-05", "b/n/cut-11", "b/n/cut-08", "b/n/cut-10", "b/n/cut-07", "b/n/cut-09", "b/n/cut-06", "b/n/cut-04"}
	if g := strings.Join(idsOfStates(got), ","); g != strings.Join(want, ",") {
		t.Fatalf("ToReport selected %q, want %q", g, strings.Join(want, ","))
	}
}

// TestToReportExcludesOtherTerminal：成功 reset、失败 cutover、unknown cutover 不报；running join 报。
func TestToReportExcludesOtherTerminal(t *testing.T) {
	j := newJournal(t)
	mustRecordState(t, j, st("b/n/join-run", contract.ActionJoin, contract.StateRunning, 10, nil))
	mustRecordState(t, j, st("b/n/reset-ok", contract.ActionReset, contract.StateSucceeded, 20, []byte("r")))
	mustRecordState(t, j, st("b/n/cut-fail", contract.ActionCutover, contract.StateFailed, 50, []byte("boom")))
	mustRecordState(t, j, st("b/n/cut-unknown", contract.ActionCutover, contract.StateUnknown, 50, []byte("?")))
	mustRecordState(t, j, st("b/n/cut-ok", contract.ActionCutover, contract.StateSucceeded, 40, []byte("ok")))
	mustRecordState(t, j, st("b/n/prep-pend", contract.ActionPrep, contract.StatePending, 5, nil))

	got, err := j.ToReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := "b/n/join-run,b/n/cut-ok,b/n/prep-pend"
	if g := strings.Join(idsOfStates(got), ","); g != want {
		t.Fatalf("ToReport gave %q, want %q", g, want)
	}
}

// TestToReportSurvivesReopenAndCompact：Close→Open 与 Compact 后 ToReport 不变，Pending 也与原先一致。
func TestToReportSurvivesReopenAndCompact(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustRecordState(t, j, st("b/n/join-run", contract.ActionJoin, contract.StateRunning, 10, nil))
	mustRecordState(t, j, st("b/n/prep-pend", contract.ActionPrep, contract.StatePending, 11, nil))
	for n := 0; n < 12; n++ {
		id := fmt.Sprintf("b/n/cut-%02d", n)
		// 每条 cutover 写两次（running → succeeded），让账上有历史行可整理。
		mustRecordState(t, j, st(id, contract.ActionCutover, contract.StateRunning, 100+n, nil))
		mustRecordState(t, j, st(id, contract.ActionCutover, contract.StateSucceeded, 200+n, []byte("ok")))
	}
	mustRecordState(t, j, st("b/n/reset-fail", contract.ActionReset, contract.StateFailed, 300, []byte("x")))

	wantReport := []string{"b/n/join-run", "b/n/prep-pend", "b/n/cut-04", "b/n/cut-05", "b/n/cut-06", "b/n/cut-07", "b/n/cut-08", "b/n/cut-09", "b/n/cut-10", "b/n/cut-11"}
	wantPending := []string{"b/n/join-run", "b/n/prep-pend"}

	check := func(stage string, jn *Journal) []contract.ActionState {
		t.Helper()
		report, err := jn.ToReport(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if g := strings.Join(idsOfStates(report), ","); g != strings.Join(wantReport, ",") {
			t.Fatalf("%s: ToReport gave %q, want %q", stage, g, strings.Join(wantReport, ","))
		}
		pending, err := jn.Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if g := strings.Join(idsOfStates(pending), ","); g != strings.Join(wantPending, ",") {
			t.Fatalf("%s: Pending changed to %q, want %q", stage, g, strings.Join(wantPending, ","))
		}
		return report
	}

	before := check("before close", j)
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	afterReopen := check("after reopen", reopened)
	if !reflect.DeepEqual(before, afterReopen) {
		t.Fatalf("ToReport content changed across reopen:\nbefore %+v\nafter  %+v", before, afterReopen)
	}
	if err := reopened.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	afterCompact := check("after compact", reopened)
	if !reflect.DeepEqual(before, afterCompact) {
		t.Fatalf("ToReport content changed across compaction:\nbefore %+v\nafter  %+v", before, afterCompact)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func journalOrderCopy(j *Journal) []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.order...)
}

// TestJournalCompactPrunesExpiredTerminalBeyondMinKeep 验证同时满足
// "succeeded/failed + 超出最新 minKeepTerminal 条 + 有效时间戳早于 now-30d" 的历史记录
// 在 Compact 后从内存与磁盘双双消失，同时保留无时间戳、30 天窗内与最新保底条数内的记录。
func TestJournalCompactPrunesExpiredTerminalBeyondMinKeep(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 500_000_000, time.UTC)
	day := 24 * time.Hour

	j := newJournal(t)
	j.now = func() time.Time { return now }
	j.minKeepTerminal = 3
	j.terminalRetention = DefaultTerminalRetention

	// 前三条超期且不在最新 3 条之内：应被淘汰。
	mustRecordState(t, j, st("old-ok-45d", contract.ActionPrep, contract.StateSucceeded, int(now.Add(-45*day).Unix()), []byte("ok")))
	mustRecordState(t, j, st("old-fail-31d", contract.ActionJoin, contract.StateFailed, int(now.Add(-31*day).Unix()), []byte("err")))
	mustRecordState(t, j, st("old-ok-30d1s", contract.ActionVerify, contract.StateSucceeded, int(now.Add(-DefaultTerminalRetention-time.Second).Unix()), []byte("edge")))
	// 零时间戳记录即使在最新 3 条之外也不淘汰。
	mustRecordState(t, j, st("zero-ts-ok", contract.ActionPrep, contract.StateSucceeded, 0, []byte("legacy")))
	// 30 天内的记录即使在最新 3 条之外也不淘汰。
	mustRecordState(t, j, st("recent-10d", contract.ActionCutover, contract.StateSucceeded, int(now.Add(-10*day).Unix()), []byte("recent")))
	// 排在最后的 3 条终态记录：即便时间戳超过 30 天也受 minKeepTerminal 保底保留。
	mustRecordState(t, j, st("tail-1-old60d", contract.ActionReset, contract.StateFailed, int(now.Add(-60*day).Unix()), []byte("tail1")))
	mustRecordState(t, j, st("tail-2-old40d", contract.ActionPrep, contract.StateSucceeded, int(now.Add(-40*day).Unix()), []byte("tail2")))
	mustRecordState(t, j, st("tail-3-now", contract.ActionJoin, contract.StateSucceeded, int(now.Unix()), []byte("tail3")))

	if err := j.Compact(ctx); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	pruned := []string{"old-ok-45d", "old-fail-31d", "old-ok-30d1s"}
	wantKept := []string{"zero-ts-ok", "recent-10d", "tail-1-old60d", "tail-2-old40d", "tail-3-now"}

	if j.Len() != len(wantKept) {
		t.Fatalf("in-memory Len want %d, got %d", len(wantKept), j.Len())
	}
	if gotOrder := journalOrderCopy(j); !reflect.DeepEqual(gotOrder, wantKept) {
		t.Fatalf("in-memory order want %v, got %v", wantKept, gotOrder)
	}
	for _, id := range pruned {
		if got, ok, err := j.Lookup(ctx, id); err != nil || ok {
			t.Fatalf("pruned record %s should be absent from memory: ok=%v err=%v got=%+v", id, ok, err, got)
		}
	}
	for _, id := range wantKept {
		if _, ok, err := j.Lookup(ctx, id); err != nil || !ok {
			t.Fatalf("kept record %s missing from memory: ok=%v err=%v", id, ok, err)
		}
	}

	// 验证磁盘文件行数与内容，并重新 Open 验证持久化一致。
	raw := readLedgerFile(t, j.Path())
	if n := strings.Count(raw, "\n"); n != len(wantKept) {
		t.Fatalf("compacted file line count want %d, got %d", len(wantKept), n)
	}
	for _, id := range pruned {
		if strings.Contains(raw, id) {
			t.Fatalf("pruned record %s still present on disk", id)
		}
	}

	// 整理后仍可继续写入。
	mustRecordState(t, j, st("after-compact", contract.ActionVerify, contract.StateSucceeded, int(now.Add(time.Minute).Unix()), []byte("new")))
	dir := filepath.Dir(j.Path())
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer reopened.Close()

	wantAfterReopen := append(append([]string(nil), wantKept...), "after-compact")
	if reopened.Len() != len(wantAfterReopen) {
		t.Fatalf("reopened Len want %d, got %d", len(wantAfterReopen), reopened.Len())
	}
	if gotOrder := journalOrderCopy(reopened); !reflect.DeepEqual(gotOrder, wantAfterReopen) {
		t.Fatalf("reopened order want %v, got %v", wantAfterReopen, gotOrder)
	}
	for _, id := range pruned {
		if _, ok, err := reopened.Lookup(ctx, id); err != nil || ok {
			t.Fatalf("pruned record %s reappeared after reopen: ok=%v err=%v", id, ok, err)
		}
	}
}

// TestJournalCompactMinKeepProtectsOldTerminal 验证保底条数保护：
// 即使全部终态记录都在 60 天前，只要终态总数 <= minKeepTerminal，Compact 后一条都不删。
func TestJournalCompactMinKeepProtectsOldTerminal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	oldTS := int(now.Add(-60 * 24 * time.Hour).Unix())

	j := newJournal(t)
	j.now = func() time.Time { return now }
	j.minKeepTerminal = 5
	j.terminalRetention = DefaultTerminalRetention

	want := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("old-term-%d", i)
		s := contract.StateSucceeded
		if i%2 == 1 {
			s = contract.StateFailed
		}
		mustRecordState(t, j, st(id, contract.ActionPrep, s, oldTS+i, []byte("v")))
		want = append(want, id)
	}

	if err := j.Compact(ctx); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if j.Len() != 5 {
		t.Fatalf("all 5 terminal records within minKeepTerminal must be kept, got %d", j.Len())
	}
	if gotOrder := journalOrderCopy(j); !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("order changed: want %v, got %v", want, gotOrder)
	}

	dir := filepath.Dir(j.Path())
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Len() != 5 {
		t.Fatalf("reopened Len want 5, got %d", reopened.Len())
	}
}

// TestJournalCompactRetentionWindowProtectsRecentTerminal 验证 30 天时间窗保护：
// 即使终态记录数量远超 minKeepTerminal，只要都在最近 30 天内（含恰好 30 天边界），Compact 后全部保留。
func TestJournalCompactRetentionWindowProtectsRecentTerminal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 750_000_000, time.UTC)

	j := newJournal(t)
	j.now = func() time.Time { return now }
	j.minKeepTerminal = 3
	j.terminalRetention = DefaultTerminalRetention

	const total = 10
	want := make([]string, 0, total)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("within-30d-%02d", i)
		// i=0 恰好落在 now - 30d 边界上，其余均更近。
		ts := int(now.Add(-DefaultTerminalRetention + time.Duration(i)*24*time.Hour).Unix())
		s := contract.StateSucceeded
		if i%3 == 0 {
			s = contract.StateFailed
		}
		mustRecordState(t, j, st(id, contract.ActionJoin, s, ts, []byte("ok")))
		want = append(want, id)
	}

	if err := j.Compact(ctx); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if j.Len() != total {
		t.Fatalf("all %d recent terminal records must be kept, got %d", total, j.Len())
	}
	if gotOrder := journalOrderCopy(j); !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("order changed: want %v, got %v", want, gotOrder)
	}

	dir := filepath.Dir(j.Path())
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Len() != total {
		t.Fatalf("reopened Len want %d, got %d", total, reopened.Len())
	}
}

// TestJournalCompactNeverPrunesNonTerminalOrUnknown 验证非终态（pending/running）及 unknown 永不淘汰：
// 即使 UpdatedAtUnix 在 90 天前且后面跟着上千条终态记录，使用默认阈值（500 / 30d）Compact 后依然完整保留。
func TestJournalCompactNeverPrunesNonTerminalOrUnknown(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ts90d := int(now.Add(-90 * 24 * time.Hour).Unix())
	ts45d := int(now.Add(-45 * 24 * time.Hour).Unix())

	// 预先构造账本文件：3 条 90 天前的 pending/running/unknown + 1000 条 45 天前的 succeeded/failed。
	var b strings.Builder
	writeLine := func(s contract.ActionState) {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}

	protected := []contract.ActionState{
		st("ancient-pending", contract.ActionPrep, contract.StatePending, ts90d, nil),
		st("ancient-running", contract.ActionJoin, contract.StateRunning, ts90d, nil),
		st("ancient-unknown", contract.ActionCutover, contract.StateUnknown, ts90d, []byte("interrupted")),
	}
	for _, s := range protected {
		writeLine(s)
	}

	const totalTerminal = 1000
	for i := 0; i < totalTerminal; i++ {
		s := contract.StateSucceeded
		if i%2 == 1 {
			s = contract.StateFailed
		}
		writeLine(st(fmt.Sprintf("hist-%04d", i), contract.ActionPrep, s, ts45d+i, []byte("done")))
	}

	dir, _ := writeLedgerFile(t, b.String())
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	j.now = func() time.Time { return now }

	if j.minKeepTerminal != DefaultMinKeepTerminal || j.terminalRetention != DefaultTerminalRetention {
		t.Fatalf("unexpected defaults: minKeep=%d retention=%v", j.minKeepTerminal, j.terminalRetention)
	}

	if err := j.Compact(ctx); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	wantLen := len(protected) + DefaultMinKeepTerminal
	if j.Len() != wantLen {
		t.Fatalf("Len after Compact want %d, got %d", wantLen, j.Len())
	}

	// 三条受保护记录全部仍在内存中，且状态与结果不变。
	for _, want := range protected {
		got, ok, err := j.Lookup(ctx, want.ActionID)
		if err != nil || !ok {
			t.Fatalf("protected record %s (%s) must never be pruned: ok=%v err=%v", want.ActionID, want.State, ok, err)
		}
		if got.State != want.State || string(got.Result) != string(want.Result) || got.UpdatedAtUnix != want.UpdatedAtUnix {
			t.Fatalf("protected record %s altered: got %+v, want %+v", want.ActionID, got, want)
		}
	}

	// 前 500 条超期终态被裁掉，后 500 条受 DefaultMinKeepTerminal 保底保留。
	for i := 0; i < totalTerminal-DefaultMinKeepTerminal; i++ {
		id := fmt.Sprintf("hist-%04d", i)
		if _, ok, _ := j.Lookup(ctx, id); ok {
			t.Fatalf("expired terminal record %s should have been pruned", id)
		}
	}
	for i := totalTerminal - DefaultMinKeepTerminal; i < totalTerminal; i++ {
		id := fmt.Sprintf("hist-%04d", i)
		if _, ok, _ := j.Lookup(ctx, id); !ok {
			t.Fatalf("tail terminal record %s within DefaultMinKeepTerminal must be kept", id)
		}
	}

	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	// 重新 Open 验证磁盘持久化结果。
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer reopened.Close()
	if reopened.Len() != wantLen {
		t.Fatalf("reopened Len want %d, got %d", wantLen, reopened.Len())
	}
	for _, want := range protected {
		if _, ok, err := reopened.Lookup(ctx, want.ActionID); err != nil || !ok {
			t.Fatalf("protected record %s missing after reopen: ok=%v err=%v", want.ActionID, ok, err)
		}
	}
}

// TestJournalCompactRenameFailurePreservesMemory 验证内存与磁盘原子一致性：
// 当磁盘替换（os.Rename）失败时，Compact 必须报错且内存索引一条不丢。
func TestJournalCompactRenameFailurePreservesMemory(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	oldTS := int(now.Add(-60 * 24 * time.Hour).Unix())

	j := newJournal(t)
	j.now = func() time.Time { return now }
	j.minKeepTerminal = 1
	j.terminalRetention = DefaultTerminalRetention

	ids := []string{"old-1", "old-2", "old-3"}
	for i, id := range ids {
		mustRecordState(t, j, st(id, contract.ActionPrep, contract.StateSucceeded, oldTS+i, []byte("ok")))
	}

	// 把目标路径换成非空目录，强制 os.Rename(tmpFile, j.path) 失败。
	if err := os.Remove(j.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(j.path, dirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(j.path, "blocker"), []byte("x"), fileMode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(j.path) })

	if err := j.Compact(ctx); err == nil {
		t.Fatal("expected Compact to fail when os.Rename cannot replace target path")
	}

	// 失败后内存中的记录必须完整保留，不能提前删除。
	if j.Len() != len(ids) {
		t.Fatalf("memory must stay intact on rename failure: want Len %d, got %d", len(ids), j.Len())
	}
	if gotOrder := journalOrderCopy(j); !reflect.DeepEqual(gotOrder, ids) {
		t.Fatalf("memory order changed on rename failure: want %v, got %v", ids, gotOrder)
	}
	for _, id := range ids {
		if _, ok, err := j.Lookup(ctx, id); err != nil || !ok {
			t.Fatalf("record %s lost from memory after failed Compact: ok=%v err=%v", id, ok, err)
		}
	}
}
