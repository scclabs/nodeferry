package schedule

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFileAt 原子写入文件并显式设置递增 mtime，避免极快连续写入落入同一文件系统时间刻度
// 或在并发读取时暴露半截内容。
func writeFileAt(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func lastEntry(t *testing.T, logPath string) Entry {
	t.Helper()
	lines := readLines(t, logPath)
	if len(lines) == 0 {
		t.Fatal("decision log is empty")
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &e); err != nil {
		t.Fatalf("unmarshal last entry: %v (%s)", err, lines[len(lines)-1])
	}
	return e
}

// 未变更的文件复用内存缓存不重复解析；文件更新后按 (mtime, size) 自动重载。
func TestFileReloaderCachesUnchangedAndReloadsOnChange(t *testing.T) {
	dir := t.TempDir()
	calPath := filepath.Join(dir, "calendar.txt")
	nodesPath := filepath.Join(dir, "nodes.txt")
	t0 := time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC)

	writeFileAt(t, calPath, "# 覆盖至 2026-12-31\n", t0)
	writeFileAt(t, nodesPath, "n1\nn2\n", t0)

	cfg := loopCfg(t)
	cfg.Calendar = nil
	cfg.Nodes = nil
	cfg.CalendarFile = calPath
	cfg.NodesFile = nodesPath

	r := newFileReloader(cfg)
	cal1, nodes1, err := r.resolve(quietLog())
	if err != nil || cal1 == nil || len(nodes1) != 2 {
		t.Fatalf("first resolve = (%v, %v, %v), want valid cal and 2 nodes", cal1, nodes1, err)
	}
	if r.calLoads != 1 || r.nodesLoads != 1 {
		t.Fatalf("loads=(%d,%d), want (1,1)", r.calLoads, r.nodesLoads)
	}

	// 文件未变化：再次 resolve 命中缓存，不重新读盘解析。
	cal2, nodes2, err := r.resolve(quietLog())
	if err != nil || cal2 != cal1 || len(nodes2) != 2 {
		t.Fatalf("cached resolve = (%v, %v, %v)", cal2, nodes2, err)
	}
	if r.calLoads != 1 || r.nodesLoads != 1 {
		t.Fatalf("unchanged files were reloaded: loads=(%d,%d)", r.calLoads, r.nodesLoads)
	}

	// 修改两个文件后：触发重新解析并更新缓存。
	t1 := t0.Add(2 * time.Second)
	writeFileAt(t, calPath, "# 覆盖至 2027-12-31\n", t1)
	writeFileAt(t, nodesPath, "n1\nn2\nn3\n", t1)

	cal3, nodes3, err := r.resolve(quietLog())
	if err != nil || cal3 == nil || len(nodes3) != 3 || nodes3[2] != "n3" {
		t.Fatalf("reloaded resolve = (%v, %v, %v), want 3 nodes", cal3, nodes3, err)
	}
	if r.calLoads != 2 || r.nodesLoads != 2 {
		t.Fatalf("loads after change=(%d,%d), want (2,2)", r.calLoads, r.nodesLoads)
	}
}

// 运行中途热更新日历（延长 coveredUntil、把工作日改为 holiday）和节点清单（增删受控节点），
// 无需重启 Loop，下一轮 tick 立即按新文件内容评估。
func TestLoopHotReloadsCalendarAndNodesWithoutRestart(t *testing.T) {
	dir := t.TempDir()
	calPath := filepath.Join(dir, "calendar.txt")
	nodesPath := filepath.Join(dir, "nodes.txt")
	baseTime := time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC)

	writeFileAt(t, calPath, "# 覆盖至 2026-12-31\n", baseTime)
	writeFileAt(t, nodesPath, "n1\nn2\n", baseTime)

	cfg := loopCfg(t)
	cfg.Calendar = nil
	cfg.Nodes = nil
	cfg.CalendarFile = calPath
	cfg.NodesFile = nodesPath
	nt := &fakeNotifier{}
	cfg.Notifier = nt

	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n3", Cluster: "mlops", Membership: "assigned", Online: true},
	}}

	dedup := &Dedup{}
	reloader := newFileReloader(cfg)

	// 1) 2027-01-05 超出初始日历覆盖期（2026-12-31）→ guard_failed 并告警。
	tickWithReloader(cfg, src, dedup, reloader, fixedClock("2027-01-05T10:00:00+08:00"), quietLog())
	if e := lastEntry(t, cfg.DecisionLog); e.Verdict != VerdictGuardFailed {
		t.Fatalf("expired calendar verdict=%s, want guard_failed", e.Verdict)
	}

	// 2) 热更新日历延长覆盖至 2027-12-31 → 下一轮评估自动恢复 converged。
	writeFileAt(t, calPath, "# 覆盖至 2027-12-31\n", baseTime.Add(2*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, fixedClock("2027-01-05T10:00:00+08:00"), quietLog())
	if e := lastEntry(t, cfg.DecisionLog); e.Verdict != VerdictConverged || e.Desired != TargetWork {
		t.Fatalf("after extending coverage: desired=%s verdict=%s, want work/converged", e.Desired, e.Verdict)
	}

	// 3) 热更新日历将工作日 2026-11-19 改为 holiday → 同一工作时段评估立即翻转为 off + act。
	writeFileAt(t, calPath, "# 覆盖至 2027-12-31\n2026-11-19 holiday 临时放假\n", baseTime.Add(4*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, fixedClock("2026-11-19T10:00:00+08:00"), quietLog())
	if e := lastEntry(t, cfg.DecisionLog); e.Desired != TargetOff || e.Verdict != VerdictAct {
		t.Fatalf("after marking holiday: desired=%s verdict=%s, want off/act", e.Desired, e.Verdict)
	}

	// 4) 改回普通工作日，并热更新节点清单加入漂移中的 n3 → 立即发现 n3 漂移，结论为 act。
	writeFileAt(t, calPath, "# 覆盖至 2027-12-31\n", baseTime.Add(6*time.Second))
	writeFileAt(t, nodesPath, "n1\nn2\nn3\n", baseTime.Add(6*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, fixedClock("2026-11-19T10:00:00+08:00"), quietLog())
	e := lastEntry(t, cfg.DecisionLog)
	if e.Desired != TargetWork || e.Verdict != VerdictAct || len(e.Rows) != 3 {
		t.Fatalf("after adding n3: desired=%s verdict=%s rows=%d, want work/act/3", e.Desired, e.Verdict, len(e.Rows))
	}

	// 5) 热更新节点清单移除 n3 → 立即恢复 converged（只评估 n1、n2）。
	writeFileAt(t, nodesPath, "n1\nn2\n", baseTime.Add(8*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, fixedClock("2026-11-19T10:00:00+08:00"), quietLog())
	e = lastEntry(t, cfg.DecisionLog)
	if e.Verdict != VerdictConverged || len(e.Rows) != 2 {
		t.Fatalf("after removing n3: verdict=%s rows=%d, want converged/2", e.Verdict, len(e.Rows))
	}
}

// 坏文件不静默回退旧配置，立刻进入 guard_failed 并告警；改回合法内容后自动自愈，
// 后续再次损坏仍能重新触发告警。
func TestLoopHotReloadBadFileAlertsAndSelfHeals(t *testing.T) {
	dir := t.TempDir()
	calPath := filepath.Join(dir, "calendar.txt")
	nodesPath := filepath.Join(dir, "nodes.txt")
	baseTime := time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC)

	writeFileAt(t, calPath, "# 覆盖至 2026-12-31\n", baseTime)
	writeFileAt(t, nodesPath, "n1\nn2\n", baseTime)

	cfg := loopCfg(t)
	cfg.Calendar = nil
	cfg.Nodes = nil
	cfg.CalendarFile = calPath
	cfg.NodesFile = nodesPath
	nt := &fakeNotifier{}
	cfg.Notifier = nt

	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}

	dedup := &Dedup{}
	reloader := newFileReloader(cfg)
	clock := fixedClock("2026-11-19T10:00:00+08:00")

	// 正常基线：converged，无告警。
	tickWithReloader(cfg, src, dedup, reloader, clock, quietLog())
	if e := lastEntry(t, cfg.DecisionLog); e.Verdict != VerdictConverged {
		t.Fatalf("initial verdict=%s, want converged", e.Verdict)
	}
	if got := nt.snapshot(); len(got) != 0 {
		t.Fatalf("initial events=%+v, want none", got)
	}

	// 日历改坏（缺少 覆盖至）：不得静默复用旧日历，必须进入 guard_failed 且连续多轮去重只告一次。
	writeFileAt(t, calPath, "2026-11-19 invalid_marker\n", baseTime.Add(2*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, clock, quietLog())
	tickWithReloader(cfg, src, dedup, reloader, clock, quietLog())
	if e := lastEntry(t, cfg.DecisionLog); e.Verdict != VerdictGuardFailed {
		t.Fatalf("bad calendar verdict=%s, want guard_failed", e.Verdict)
	}
	events := nt.snapshot()
	if len(events) != 1 || events[0].Verdict != string(VerdictGuardFailed) || !strings.Contains(events[0].Reason, "schedule.calendar") {
		t.Fatalf("events after bad calendar=%+v, want 1 guard_failed mentioning schedule.calendar", events)
	}

	// 修复日历文件：下一轮自动清除错误并恢复 converged。
	writeFileAt(t, calPath, "# 覆盖至 2026-12-31\n", baseTime.Add(4*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, clock, quietLog())
	if e := lastEntry(t, cfg.DecisionLog); e.Verdict != VerdictConverged {
		t.Fatalf("recovered calendar verdict=%s, want converged", e.Verdict)
	}

	// 清单改为空文件：同样必须进入 guard_failed 并触发新一次告警（去重已在恢复期重置）。
	writeFileAt(t, nodesPath, "# empty list\n\n", baseTime.Add(6*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, clock, quietLog())
	if e := lastEntry(t, cfg.DecisionLog); e.Verdict != VerdictGuardFailed {
		t.Fatalf("empty nodes verdict=%s, want guard_failed", e.Verdict)
	}
	events = nt.snapshot()
	if len(events) != 2 || events[1].Verdict != string(VerdictGuardFailed) || !strings.Contains(events[1].Reason, "schedule.nodes") {
		t.Fatalf("events after empty nodes=%+v, want 2nd guard_failed mentioning schedule.nodes", events)
	}

	// 恢复合法清单（含与原文件不同的节点）：下一轮自动自愈。
	writeFileAt(t, nodesPath, "n1\n", baseTime.Add(8*time.Second))
	tickWithReloader(cfg, src, dedup, reloader, clock, quietLog())
	e := lastEntry(t, cfg.DecisionLog)
	if e.Verdict != VerdictConverged || len(e.Rows) != 1 || e.Rows[0].Node != "n1" {
		t.Fatalf("recovered nodes entry=%+v, want converged with [n1]", e)
	}
}

// 端到端 Loop 协程测试：循环运行期间动态修改磁盘文件（合法 → 损坏 → 修复），无需重启即可生效。
func TestLoopGoroutineHotReloadEndToEnd(t *testing.T) {
	dir := t.TempDir()
	calPath := filepath.Join(dir, "calendar.txt")
	nodesPath := filepath.Join(dir, "nodes.txt")
	baseTime := time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC)

	writeFileAt(t, calPath, "# 覆盖至 2026-12-31\n", baseTime)
	writeFileAt(t, nodesPath, "n1\nn2\n", baseTime)

	cfg := loopCfg(t)
	cfg.Interval = 5 * time.Millisecond
	cfg.Calendar = nil
	cfg.Nodes = nil
	cfg.CalendarFile = calPath
	cfg.NodesFile = nodesPath
	nt := &fakeNotifier{}
	cfg.Notifier = nt

	src := &fakeSource{facts: []NodeFact{
		{Name: "n1", Cluster: "maas", Membership: "assigned", Online: true},
		{Name: "n2", Cluster: "maas", Membership: "assigned", Online: true},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Loop(ctx, cfg, src, fixedClock("2026-11-19T10:00:00+08:00"), quietLog())
	}()

	waitForEntry := func(wantVerdict Verdict, wantDesired Target) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			data, err := os.ReadFile(cfg.DecisionLog)
			if err == nil {
				trimmed := strings.TrimRight(string(data), "\n")
				if trimmed != "" {
					parts := strings.Split(trimmed, "\n")
					var e Entry
					if json.Unmarshal([]byte(parts[len(parts)-1]), &e) == nil {
						if e.Verdict == wantVerdict && (wantDesired == "" || e.Desired == wantDesired) {
							return
						}
					}
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for verdict=%s desired=%s", wantVerdict, wantDesired)
	}

	// 1) 启动后收敛于 work/converged。
	waitForEntry(VerdictConverged, TargetWork)

	// 2) 运行中途破坏日历文件 → 自动进入 guard_failed。
	writeFileAt(t, calPath, "corrupt content\n", baseTime.Add(2*time.Second))
	waitForEntry(VerdictGuardFailed, "")

	// 3) 修复日历并将当天改为 holiday → 自动自愈并翻转为 off/act。
	writeFileAt(t, calPath, "# 覆盖至 2026-12-31\n2026-11-19 holiday 放假\n", baseTime.Add(4*time.Second))
	waitForEntry(VerdictAct, TargetOff)

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("loop returned %v, want nil", err)
	}
	events := nt.snapshot()
	if len(events) != 1 || events[0].Verdict != string(VerdictGuardFailed) {
		t.Fatalf("events=%+v, want exactly 1 guard_failed notification during corrupt window", events)
	}
}
