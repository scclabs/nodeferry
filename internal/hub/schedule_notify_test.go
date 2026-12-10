package hub

import (
	"fmt"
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

// recordLog 记下 Error 的属性，用来断言写进日志的 output 内容。
type recordLog struct {
	silentLog
	attrs map[string]any
}

func (r *recordLog) Error(_ string, args ...any) {
	r.attrs = map[string]any{}
	for i := 0; i+1 < len(args); i += 2 {
		r.attrs[fmt.Sprint(args[i])] = args[i+1]
	}
}

// 通知命令输出超过 1 KiB 时日志里只留前 1 KiB，并标注总长；短输出原样保留。
func TestCmdNotifierCapsLoggedOutput(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.sh")
	if err := os.WriteFile(big, []byte("#!/bin/sh\nhead -c 5000 /dev/zero | tr '\\0' a\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := &recordLog{}
	newCmdNotifier(big, log).Notify(schedule.NewEvent(time.Now(), schedule.VerdictDeadlineMiss, "busy"))
	got, _ := log.attrs["output"].(string)
	if len(got) > 1024+len("\u2026(truncated, 5000 bytes total)") {
		t.Fatalf("logged output is %d bytes, want <= 1 KiB plus the marker", len(got))
	}
	if !strings.HasSuffix(got, "\u2026(truncated, 5000 bytes total)") {
		t.Fatalf("truncated output lacks the total-length marker: %q", got[len(got)-min(len(got), 80):])
	}

	short := filepath.Join(dir, "short.sh")
	if err := os.WriteFile(short, []byte("#!/bin/sh\necho short\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	log = &recordLog{}
	newCmdNotifier(short, log).Notify(schedule.NewEvent(time.Now(), schedule.VerdictDeadlineMiss, "busy"))
	if got, _ := log.attrs["output"].(string); got != "short\n" {
		t.Fatalf("short output = %q, want it verbatim", got)
	}
}

// 空命令 = 不告警（nil Notifier，循环侧直接跳过）。
func TestNewCmdNotifierEmptyIsNil(t *testing.T) {
	if n := newCmdNotifier("", silentLog{}); n != nil {
		t.Fatalf("empty notifyCmd returned %T, want nil", n)
	}
}
