package schedule

import (
	"os"
	"path/filepath"
	"testing"
)

// 账本缺失视为"从未发起"，不报错。
func TestLedgerMissingFileMeansNotFired(t *testing.T) {
	l := NewFiredLedger(filepath.Join(t.TempDir(), "fired.log"))
	ok, err := l.Has(rfc("2026-11-20T07:00:00+08:00"))
	if err != nil || ok {
		t.Fatalf("Has on missing file = %v, %v; want false, nil", ok, err)
	}
}

// Mark 之后 Has 为真，且只对该边界为真。
func TestLedgerMarkThenHas(t *testing.T) {
	l := NewFiredLedger(filepath.Join(t.TempDir(), "fired.log"))
	b := rfc("2026-11-20T07:00:00+08:00")
	if err := l.Mark(b); err != nil {
		t.Fatal(err)
	}
	if ok, _ := l.Has(b); !ok {
		t.Fatal("marked boundary not found")
	}
	if ok, _ := l.Has(rfc("2026-11-20T20:00:00+08:00")); ok {
		t.Fatal("unmarked boundary reported as fired")
	}
}

// 标记跨进程持久：新实例读同一文件仍能看到（模拟 hub 重启）。
func TestLedgerSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fired.log")
	b := rfc("2026-11-20T07:00:00+08:00")
	if err := NewFiredLedger(path).Mark(b); err != nil {
		t.Fatal(err)
	}
	if ok, _ := NewFiredLedger(path).Has(b); !ok {
		t.Fatal("boundary forgotten after restart: would re-fire")
	}
}

// 文件权限 0600。
func TestLedgerFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fired.log")
	if err := NewFiredLedger(path).Mark(rfc("2026-11-20T07:00:00+08:00")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%v, want 0600", fi.Mode().Perm())
	}
}
