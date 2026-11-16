package logfile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func day(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
	if err != nil {
		panic(err)
	}
	return t
}

func names(t *testing.T, dir string) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, e := range entries {
		out[e.Name()] = true
	}
	return out
}

// 跨过午夜要切到新文件，旧文件保留原内容。
func TestRotatorSwitchesFileAtMidnight(t *testing.T) {
	dir := t.TempDir()
	clock := day("2026-11-20 23:59")
	r, err := open(dir, "hub", 14, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Write([]byte("day1\n")); err != nil {
		t.Fatal(err)
	}
	clock = day("2026-11-21 00:01")
	if _, err := r.Write([]byte("day2\n")); err != nil {
		t.Fatal(err)
	}
	got := names(t, dir)
	for _, want := range []string{"hub-2026-11-20.log", "hub-2026-11-21.log"} {
		if !got[want] {
			t.Errorf("%s should exist, got: %v", want, got)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "hub-2026-11-20.log"))
	if string(b) != "day1\n" {
		t.Errorf("old file content should be kept, got %q", b)
	}
}

// 运行日志权限 0600：里面可能有 kubeadm 原文。
func TestRotatorFileMode0600(t *testing.T) {
	dir := t.TempDir()
	r, err := open(dir, "agent", 14, func() time.Time { return day("2026-11-20 10:00") })
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	st, err := os.Stat(filepath.Join(dir, "agent-2026-11-20.log"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("permissions should be 0600, got %o", st.Mode().Perm())
	}
}

// 保留 14 天：早于截止日的 <role>-*.log 删掉；join 日志、归档目录、其他角色的文件一律不碰。
func TestPruneKeepsWindowAndOnlyTouchesOwnRole(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{
		"hub-2026-11-01.log",   // 过期 → 删
		"hub-2026-11-05.log",   // 过期 → 删
		"hub-2026-11-10.log",   // 窗口内 → 留
		"hub-2026-11-20.log",   // 当天 → 留
		"agent-2026-11-01.log", // 别的角色 → 不碰
		"kubeadm-join-1700000000.log",
		"notes.txt",
	} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, ArchiveDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Prune(dir, "hub", 14, day("2026-11-20 12:00")); err != nil {
		t.Fatal(err)
	}
	got := names(t, dir)
	for _, gone := range []string{"hub-2026-11-01.log", "hub-2026-11-05.log"} {
		if got[gone] {
			t.Errorf("%s should be cleaned up", gone)
		}
	}
	for _, keep := range []string{"hub-2026-11-10.log", "hub-2026-11-20.log", "agent-2026-11-01.log", "kubeadm-join-1700000000.log", "notes.txt", ArchiveDirName} {
		if !got[keep] {
			t.Errorf("%s should not be deleted", keep)
		}
	}
}

// 旧 join 日志整体移到 archive/，只移不删；目标同名时不覆盖；第二次调用幂等。
func TestMigrateJoinLogsArchivesWithoutDeleting(t *testing.T) {
	root := t.TempDir()
	oldDir := filepath.Join(root, "tools", "logs")
	logsDir := filepath.Join(root, "logs")
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "kubeadm-join-1.log"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := MigrateJoinLogs(oldDir, logsDir)
	if err != nil || n != 1 {
		t.Fatalf("should move 1 file, got n=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(logsDir, ArchiveDirName, "kubeadm-join-1.log")); err != nil {
		t.Fatalf("archived file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldDir, "kubeadm-join-1.log")); !os.IsNotExist(err) {
		t.Fatalf("original file should be moved away: %v", err)
	}

	// 同名冲突：保留两份，不覆盖已归档的。
	if err := os.WriteFile(filepath.Join(oldDir, "kubeadm-join-1.log"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := MigrateJoinLogs(oldDir, logsDir); err != nil || n != 1 {
		t.Fatalf("should still move on conflict: n=%d err=%v", n, err)
	}
	b, _ := os.ReadFile(filepath.Join(logsDir, ArchiveDirName, "kubeadm-join-1.log"))
	if string(b) != "old" {
		t.Fatalf("archived file must not be overwritten, got %q", b)
	}
	if _, err := os.Stat(filepath.Join(logsDir, ArchiveDirName, "old-kubeadm-join-1.log")); err != nil {
		t.Fatalf("conflicting file should be renamed and kept: %v", err)
	}

	// 幂等：旧目录已空，第二次不动任何东西。
	if n, err := MigrateJoinLogs(oldDir, logsDir); err != nil || n != 0 {
		t.Fatalf("second run should be a no-op: n=%d err=%v", n, err)
	}
}

// 旧目录不存在（全新安装）是正常情况，不报错。
func TestMigrateJoinLogsMissingOldDirIsNoop(t *testing.T) {
	root := t.TempDir()
	if n, err := MigrateJoinLogs(filepath.Join(root, "nope"), filepath.Join(root, "logs")); err != nil || n != 0 {
		t.Fatalf("nonexistent old directory should be a no-op: n=%d err=%v", n, err)
	}
}
