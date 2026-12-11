package payload

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// 锁住 Install 的落盘行为：内容与模式精确、同指纹不改写、不跟随预置的临时符号链接、失败不留临时文件。

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestInstallWritesExactContentWithMode(t *testing.T) {
	dir := t.TempDir()
	src, dest := filepath.Join(dir, "src"), filepath.Join(dir, "bin", "nodeferry")
	want := []byte("\x7fELF-fake\x00payload")
	writeFile(t, src, want)

	if changed, err := Install(src, dest); err != nil || !changed {
		t.Fatalf("Install = (%v, %v), want (true, nil)", changed, err)
	}
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, want) {
		t.Errorf("dest content differs from source: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("dest mode should be 0755, got %o", info.Mode().Perm())
	}
}

func TestInstallIsIdempotentWhenFingerprintMatches(t *testing.T) {
	dir := t.TempDir()
	src, dest := filepath.Join(dir, "src"), filepath.Join(dir, "bin", "nodeferry")
	writeFile(t, src, []byte("same-bytes"))
	if _, err := Install(src, dest); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}

	changed, err := Install(src, dest)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	// 幂等 = 不产生副作用：inode 不变（运行中的进程仍指向原文件）。
	if changed || !os.SameFile(before, after) {
		t.Errorf("identical content must not be rewritten: changed=%v", changed)
	}
}

func TestInstallDoesNotFollowPlantedTempSymlink(t *testing.T) {
	dir := t.TempDir()
	src, dest := filepath.Join(dir, "src"), filepath.Join(dir, "bin", "nodeferry")
	writeFile(t, src, []byte("new-binary"))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "victim")
	writeFile(t, victim, []byte("VICTIM"))
	// 攻击者在固定临时名上预置符号链接：修复前 O_TRUNC 会写穿它。
	if err := os.Symlink(victim, dest+".tmp"); err != nil {
		t.Fatal(err)
	}

	if _, err := Install(src, dest); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "VICTIM" {
		t.Errorf("victim was written through the planted symlink: %q", got)
	}
	if info, err := os.Lstat(dest); err != nil || !info.Mode().IsRegular() {
		t.Errorf("dest must be a regular file, not a symlink: %v", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "new-binary" {
		t.Errorf("dest content wrong: %q", got)
	}
}

func TestInstallLeavesNoTempFilesOnFailure(t *testing.T) {
	dir := t.TempDir()
	src, binDir := filepath.Join(dir, "src"), filepath.Join(dir, "bin")
	dest := filepath.Join(binDir, "nodeferry")
	writeFile(t, src, []byte("new"))
	writeFile(t, dest, []byte("old"))
	// 旧备份位置是非空目录：清理备份在临时文件已写好之后失败。
	writeFile(t, filepath.Join(dest+BackupSuffix, "blocker"), nil)

	if _, err := Install(src, dest); err == nil {
		t.Fatal("expected an error when the old backup cannot be cleared")
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"nodeferry", "nodeferry" + BackupSuffix}; !slices.Equal(names, want) {
		t.Errorf("leftover files in %s: got %v, want %v", binDir, names, want)
	}
}
