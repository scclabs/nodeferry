package schedule

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tmpLog(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "sub", "decisions.jsonl")
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// 追加写：每次一行，目录自动创建，已有行不被覆盖。
func TestAppendEntryAppendsOneLinePerCall(t *testing.T) {
	path := tmpLog(t)
	now := rfc("2026-11-19T10:00:00+08:00")
	for i := 0; i < 3; i++ {
		e := NewEntry(now, Result{Desired: TargetWork, Verdict: VerdictAct})
		if err := AppendEntry(path, e); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(readLines(t, path)); got != 3 {
		t.Fatalf("lines=%d, want 3", got)
	}
}

// 每行都是独立可解析的 JSON，字段齐全。
func TestAppendEntryWritesParseableFields(t *testing.T) {
	path := tmpLog(t)
	now := rfc("2026-11-19T10:00:00+08:00")
	r := Result{
		Desired: TargetWork,
		Verdict: VerdictAct,
		Rows:    []Row{{Node: "n4", Current: "mlops", Target: TargetWork, Verdict: "drift", Reason: "in mlops, want maas"}},
	}
	if err := AppendEntry(path, NewEntry(now, r)); err != nil {
		t.Fatal(err)
	}
	line := readLines(t, path)[0]
	for _, want := range []string{`"time":"2026-11-19T10:00:00+08:00"`, `"desired":"work"`, `"verdict":"act"`, `"node":"n4"`, `"verdict":"drift"`} {
		if !strings.Contains(line, want) {
			t.Errorf("line missing %s: %s", want, line)
		}
	}
}

// 文件权限收紧为 0600（决策日志不对其他用户可读）。
func TestAppendEntryFileMode(t *testing.T) {
	path := tmpLog(t)
	if err := AppendEntry(path, NewEntry(rfc("2026-11-19T10:00:00+08:00"), Result{})); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Errorf("mode=%o, want 600", mode)
	}
}

// 清理：删掉早于保留期的行，保留期内的行原样保留。
func TestPruneRemovesOnlyExpiredLines(t *testing.T) {
	path := tmpLog(t)
	now := rfc("2026-11-19T10:00:00+08:00")
	old := NewEntry(rfc("2026-08-01T10:00:00+08:00"), Result{Verdict: VerdictAct}) // 110 天前
	fresh := NewEntry(rfc("2026-11-01T10:00:00+08:00"), Result{Verdict: VerdictConverged})
	for _, e := range []Entry{old, fresh} {
		if err := AppendEntry(path, e); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := PruneEntries(path, now, 90)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed=%d, want 1", removed)
	}
	lines := readLines(t, path)
	if len(lines) != 1 || !strings.Contains(lines[0], `"verdict":"converged"`) {
		t.Fatalf("remaining lines=%v, want only the fresh converged line", lines)
	}
}

// 保留期边界：恰好 90 天前的那一刻不删（只删严格早于 cutoff 的行）。
func TestPruneBoundaryKeepsExactCutoff(t *testing.T) {
	path := tmpLog(t)
	now := rfc("2026-11-19T10:00:00+08:00")
	cut := now.AddDate(0, 0, -90) // 2026-08-21T10:00:00+08:00
	if err := AppendEntry(path, NewEntry(cut, Result{Verdict: VerdictAct})); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneEntries(path, now, 90)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 || len(readLines(t, path)) != 1 {
		t.Fatalf("exact-cutoff line was pruned (removed=%d)", removed)
	}
}

// 保留期非法（<1）直接拒绝，不能把 0 理解成"全删"。
func TestPruneRejectsNonPositiveRetention(t *testing.T) {
	path := tmpLog(t)
	if err := AppendEntry(path, NewEntry(rfc("2026-11-19T10:00:00+08:00"), Result{})); err != nil {
		t.Fatal(err)
	}
	for _, days := range []int{0, -1} {
		if _, err := PruneEntries(path, rfc("2026-11-19T10:00:00+08:00"), days); err == nil {
			t.Errorf("retention=%d accepted, want error", days)
		}
	}
	if len(readLines(t, path)) != 1 {
		t.Fatal("rejected prune must not change the file")
	}
}

// 遇到无法解析的行：整体拒绝清理，文件保持原样（不静默丢数据）。
func TestPruneRefusesCorruptLineAndLeavesFileUntouched(t *testing.T) {
	path := tmpLog(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	orig := "{\"time\":\"2026-08-01T10:00:00+08:00\",\"verdict\":\"act\"}\nnot-json\n"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PruneEntries(path, rfc("2026-11-19T10:00:00+08:00"), 90); err == nil {
		t.Fatal("corrupt line accepted, want error")
	}
	data, _ := os.ReadFile(path)
	if string(data) != orig {
		t.Fatalf("file changed on refused prune:\n%s", data)
	}
}

// 时间字段无法解析：同样拒绝。
func TestPruneRefusesBadTimestamp(t *testing.T) {
	path := tmpLog(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\"time\":\"yesterday\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PruneEntries(path, rfc("2026-11-19T10:00:00+08:00"), 90); err == nil {
		t.Fatal("bad timestamp accepted, want error")
	}
}

// 文件不存在：视为无需清理，不报错。
func TestPruneMissingFileIsNoop(t *testing.T) {
	removed, err := PruneEntries(tmpLog(t), time.Now(), 90)
	if err != nil || removed != 0 {
		t.Fatalf("removed=%d err=%v, want 0 nil", removed, err)
	}
}

// 清理后没有残留临时文件。
func TestPruneLeavesNoTempFile(t *testing.T) {
	path := tmpLog(t)
	if err := AppendEntry(path, NewEntry(rfc("2026-08-01T10:00:00+08:00"), Result{})); err != nil {
		t.Fatal(err)
	}
	if _, err := PruneEntries(path, rfc("2026-11-19T10:00:00+08:00"), 90); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind: %v", err)
	}
}
