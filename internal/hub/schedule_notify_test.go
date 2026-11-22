package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/schedule"
)

// 静默 logger：告警失败的日志不在测试输出里刷屏。
type silentLog struct{}

func (silentLog) Debug(string, ...any) {}
func (silentLog) Info(string, ...any)  {}
func (silentLog) Warn(string, ...any)  {}
func (silentLog) Error(string, ...any) {}

// 告警命令收到的是一行 JSON（time/verdict/reason），从 stdin 读。
func TestCmdNotifierPassesEventOnStdin(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "got.json")
	script := filepath.Join(dir, "notify.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > "+out+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	n := newCmdNotifier(script, silentLog{})
	n.Notify(schedule.NewEvent(time.Date(2026, 11, 20, 7, 2, 0, 0, time.UTC), schedule.VerdictGuardFailed, "calendar expired"))
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("notify command never wrote: %v", err)
	}
	if !strings.Contains(string(data), `"verdict":"guard_failed"`) ||
		!strings.Contains(string(data), `"reason":"calendar expired"`) {
		t.Fatalf("stdin payload = %s, want the event JSON", data)
	}
}

// 命令失败（非零退出）：只记日志，不 panic、不阻塞。
func TestCmdNotifierSurvivesCommandFailure(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fail.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	n := newCmdNotifier(script, silentLog{})
	n.Notify(schedule.NewEvent(time.Now(), schedule.VerdictDeadlineMiss, "busy"))
}

// 命令卡死：5 秒超时 + WaitDelay 后放行（告警是旁路，不许拖住调度循环）。
// 验证的是上界（约 2×5s 内返回），不是精确时刻：CommandContext 先杀子进程，
// WaitDelay 再兜底孙进程占着的管道。
func TestCmdNotifierTimesOut(t *testing.T) {
	if testing.Short() {
		t.Skip("sleeps against a real 5s timeout")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "hang.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	n := newCmdNotifier(script, silentLog{})
	start := time.Now()
	n.Notify(schedule.NewEvent(time.Now(), schedule.VerdictDeadlineMiss, "busy"))
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("hung notify command blocked for %s; the 5s timeout + WaitDelay did not fire", elapsed)
	}
}

// 空命令 = 不告警（nil Notifier，循环侧直接跳过）。
func TestNewCmdNotifierEmptyIsNil(t *testing.T) {
	if n := newCmdNotifier("", silentLog{}); n != nil {
		t.Fatalf("empty notifyCmd returned %T, want nil", n)
	}
}
