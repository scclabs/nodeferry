package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/schedule"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 关停后调度循环已退出：ServeListener 返回时，决策日志不再变化，目录可被整体清空。
//
// 循环在服务返回前必须结束（stopServe 等的是 ServeListener 返回）；否则返回后循环仍可能
// 写日志（真机上是进程退出前写到一半，测试里是清理目录时报 directory not empty）。
// 不以固定 sleep 等待：返回后每 5ms 检查一次、共 20 次（约 100ms 的观察窗口）。
func TestScheduleStopsWritingBeforeServeReturns(t *testing.T) {
	sdir := t.TempDir()
	logPath := filepath.Join(sdir, "decisions.jsonl")
	cal := filepath.Join(sdir, "calendar.tsv")
	list := filepath.Join(sdir, "nodes.txt")
	os.WriteFile(cal, []byte("# 覆盖至 2026-12-31\n"), 0o600)
	os.WriteFile(list, []byte("gpu-node-1\n"), 0o600)
	f := newFixtureWith(t, func(cfg *rolecfg.Hub) {
		s := rolecfg.DefaultSchedule()
		s.Enabled = true
		s.Mode = rolecfg.ScheduleModeObserve
		s.EvaluateInterval = rolecfg.Duration(time.Second) // 配置下限即 1s；循环启动时还会立即评估一次
		s.Calendar, s.Nodes = cal, list
		s.HoldFile = filepath.Join(sdir, "hold")
		s.DecisionLog = logPath
		s.WorkCluster = "cluster-a"
		s.OffCluster = "cluster-b"
		cfg.Schedule = s
	})

	// 取消并等待 ServeListener 返回。文件可能尚未写出（启动即关停），读不到按空处理。
	f.stopServe()
	before, _ := os.ReadFile(logPath)
	for i := 0; i < 20; i++ {
		time.Sleep(5 * time.Millisecond)
		now, _ := os.ReadFile(logPath)
		if !bytes.Equal(now, before) {
			t.Fatalf("decision log changed %s after ServeListener returned: the schedule loop is still writing after shutdown", time.Duration(i+1)*5*time.Millisecond)
		}
	}
	if err := os.RemoveAll(sdir); err != nil {
		t.Fatalf("schedule dir not removable after shutdown (loop still writing?): %v", err)
	}
}

// 未启用：startSchedule 什么都不做，返回 nil done（调用方可无条件 select）。
func TestStartScheduleDisabledIsNoop(t *testing.T) {
	s := &Server{}
	s.cfg.Schedule.Enabled = false
	done, err := s.startSchedule(context.Background())
	if err != nil {
		t.Fatalf("disabled schedule returned error: %v", err)
	}
	if done != nil {
		t.Fatal("disabled schedule returned a done channel, want nil")
	}
}

// act 模式：配置不全（这里缺窗口）时拒绝启动，而不是静默降级或带病运行。
func TestStartScheduleActRequiresValidConfig(t *testing.T) {
	s := &Server{}
	s.cfg.Schedule.Enabled = true
	s.cfg.Schedule.Mode = "act"
	_, err := s.startSchedule(context.Background())
	if err == nil {
		t.Fatal("act with incomplete config accepted, want error")
	}
}

// 未知模式直接拒绝。
func TestStartScheduleRejectsUnknownMode(t *testing.T) {
	s := &Server{}
	s.cfg.Schedule.Enabled = true
	s.cfg.Schedule.Mode = "turbo"
	_, err := s.startSchedule(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unknown mode: err=%v, want 'not supported'", err)
	}
}

// 最近已过去的边界：07:00–20:00 之间是当天 07:00；20:00 之后是当天 20:00；
// 00:00–07:00 之间是前一天 20:00。两个边界都要被识别，否则 20:00 的 maas→mlops 无法发起。
// 边界按配置时区换算：UTC 时刻换算后仍落到本地边界（07:30 北京时间 → 当天 07:00）。
func TestNearestPastBoundary(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	win, _ := schedule.NewWindow("07:00", "20:00")
	b := windowBoundaries(loc, win)
	cases := []struct {
		now, want string
	}{
		{"2026-11-20T07:02:00+08:00", "2026-11-20T07:00:00+08:00"},
		{"2026-11-20T15:00:00+08:00", "2026-11-20T07:00:00+08:00"},
		{"2026-11-20T20:01:00+08:00", "2026-11-20T20:00:00+08:00"},
		{"2026-11-20T23:30:00+08:00", "2026-11-20T20:00:00+08:00"},
		{"2026-11-21T03:00:00+08:00", "2026-11-20T20:00:00+08:00"},
	}
	for _, c := range cases {
		got := b(rfc(c.now))
		if !got.Equal(rfc(c.want)) {
			t.Errorf("boundary(%s)=%s, want %s", c.now, got.Format(time.RFC3339), c.want)
		}
	}
	// 边界按配置时区换算：UTC 23:30（=北京 07:30）算出的边界仍是北京当天 07:00，
	// 而不是按 UTC 日期取的边界。
	utcNow := time.Date(2026, 11, 18, 23, 30, 0, 0, time.UTC)
	if got := b(utcNow); !got.Equal(rfc("2026-11-19T07:00:00+08:00")) {
		t.Fatalf("boundary(UTC %s)=%s, want 2026-11-19T07:00:00+08:00 (local day from the configured timezone)", utcNow, got.Format(time.RFC3339))
	}
}

// 边界方向由窗口配置决定（不写死 7 点）：起点 → work，终点 → off，
// 两者都不是的边界（窗口被改、跨天）方向不明，不得发起。
func TestBoundaryTargetByBoundaryTime(t *testing.T) {
	win, err := schedule.NewWindow("07:00", "20:00")
	if err != nil {
		t.Fatal(err)
	}
	of := boundaryTargetOf(win)
	if tgt, ok := of(rfc("2026-11-20T07:00:00+08:00")); !ok || tgt != schedule.TargetWork {
		t.Fatalf("07:00 boundary -> %q,%v, want work (mlops->maas)", tgt, ok)
	}
	if tgt, ok := of(rfc("2026-11-20T20:00:00+08:00")); !ok || tgt != schedule.TargetOff {
		t.Fatalf("20:00 boundary -> %q,%v, want off (maas->mlops)", tgt, ok)
	}
	if _, ok := of(rfc("2026-11-20T12:00:00+08:00")); ok {
		t.Fatal("12:00 boundary is not a window edge, direction must be unknown")
	}
}

// 窗口起点改成 06:00（配置项，不写死）：06:00 边界必须判为 work 方向，
// 否则起点边界永远静默不发起（此前 boundaryTargetOf 写死 Hour()==7 的缺陷）。
func TestBoundaryTargetNonDefaultWindowStart(t *testing.T) {
	win, err := schedule.NewWindow("06:00", "20:00")
	if err != nil {
		t.Fatal(err)
	}
	of := boundaryTargetOf(win)
	if tgt, ok := of(rfc("2026-11-20T06:00:00+08:00")); !ok || tgt != schedule.TargetWork {
		t.Fatalf("06:00 boundary -> %q,%v, want work", tgt, ok)
	}
	if tgt, ok := of(rfc("2026-11-20T20:00:00+08:00")); !ok || tgt != schedule.TargetOff {
		t.Fatalf("20:00 boundary -> %q,%v, want off", tgt, ok)
	}
}

// 保护期判定：窗口两侧（前提前量、后截止窗）都拦人工批次，窗口中段放行。
// prev/next 双查是关键：只查下一个会把"刚过边界的截止窗口"漏掉（07:10 时
// next 已是 20:00，但 07:00 那批的截止 07:15 还没到，锁仍该留给调度器）。
func TestBoundaryProtect(t *testing.T) {
	protectedCfg := func() rolecfg.Schedule {
		return rolecfg.Schedule{
			Enabled:      true,
			Timezone:     "Asia/Shanghai",
			Window:       rolecfg.ScheduleWindow{Start: "07:00", End: "20:00"},
			ProtectLead:  rolecfg.Duration(15 * time.Minute),
			DeadlineWait: rolecfg.Duration(15 * time.Minute),
		}
	}
	at := func(s string) *Server {
		cfg := protectedCfg()
		ts := rfc(s)
		srv := &Server{now: func() time.Time { return ts }}
		srv.cfg.Schedule = cfg
		return srv
	}
	cases := []struct {
		now, want string // want: "protected" 或 ""（放行）
	}{
		{"2026-11-20T06:50:00+08:00", "protected"}, // 07:00 边界前提前量内
		{"2026-11-20T07:05:00+08:00", "protected"}, // 07:00 边界后截止窗内（prev 侧）
		{"2026-11-20T07:15:01+08:00", ""},          // 截止已过，窗口中段放行
		{"2026-11-20T12:00:00+08:00", ""},          // 窗口中段
		{"2026-11-20T19:50:00+08:00", "protected"}, // 20:00 边界前提前量内
		{"2026-11-20T20:10:00+08:00", "protected"}, // 20:00 边界后截止窗内
		{"2026-11-20T23:00:00+08:00", ""},          // 夜间：明天 07:00 的提前量未到
		{"2026-11-21T03:00:00+08:00", ""},          // 凌晨：昨 20:00 截止已过、今 07:00 提前量未到
		{"2026-11-21T06:45:00+08:00", "protected"}, // 次日 07:00 边界前提前量起点
	}
	for _, c := range cases {
		s := at(c.now)
		got := s.boundaryProtect(context.Background())
		if c.want == "protected" && got == "" {
			t.Errorf("boundaryProtect(%s) = \"\", want protection", c.now)
		}
		if c.want == "" && got != "" {
			t.Errorf("boundaryProtect(%s) = %q, want pass", c.now, got)
		}
	}

	// 未启用：恒放行，即使时刻落在默认窗口的保护期里。
	s := at("2026-11-20T06:50:00+08:00")
	s.cfg.Schedule.Enabled = false
	if got := s.boundaryProtect(context.Background()); got != "" {
		t.Errorf("disabled schedule rejected manual batch: %q", got)
	}

	// 调度器自己的提交：即使在保护期内也放行（否则自我封锁）。
	s = at("2026-11-20T06:50:00+08:00")
	if got := s.boundaryProtect(withScheduler(context.Background())); got != "" {
		t.Errorf("scheduler submission rejected inside protection: %q", got)
	}

	// 时区非法：fail closed，宁可拒人工批次也不带着算不出的保护期放行。
	s = at("2026-11-20T12:00:00+08:00")
	s.cfg.Schedule.Timezone = "Not/AZone"
	if got := s.boundaryProtect(context.Background()); got == "" {
		t.Error("invalid timezone passed, want refusal (fail closed)")
	}
}

// schedWorkCluster / schedOffCluster 是定时器测试用的两个集群名（与 fixture 注册表一致）。
const (
	schedWorkCluster = "cluster-b"
	schedOffCluster  = "cluster-a"
)

// TestScheduleMoveMapsDirectionAndRecordsScheduler 钉住定时器自动提交（Move，唯一的无人值守提交入口）：
// 方向映射（TargetWork→工作集群，TargetOff→非工作集群，来源由节点归属推断）、审计以 scheduler 身份留痕、
// 批次真的跑完而不是只停在受理。方向映射错一次，节点就会被搬回原来的集群。
func TestScheduleMoveMapsDirectionAndRecordsScheduler(t *testing.T) {
	cases := []struct {
		name             string
		member           func(*nodefacts.Identity) // nil = cluster-a 的完整成员
		target           schedule.Target
		wantFrom, wantTo string
	}{
		{"work target: a cluster-a node moves to the work cluster", nil, schedule.TargetWork, "cluster-a", schedWorkCluster},
		{"off target: a cluster-b node moves back to the off cluster", clusterBMember, schedule.TargetOff, "cluster-b", schedOffCluster},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			lg := &captureLog{}
			f.srv.log = lg // 必须在任何 RPC 之前注入：之后的 goroutine 会读 s.log
			f.onlineRealAgentWith(t, tc.member, newRecordingAgent())
			stubTokenWriter(f)
			stubRuntimeFetch(f)
			stubSourceCluster(f)
			stubGatePasses(f)
			f.srv.nodePruner = func(string) (nodePruneClient, error) { return &fakePruner{cilium: map[string]bool{}}, nil }

			m := scheduleMover{s: f.srv, workName: schedWorkCluster, offName: schedOffCluster}
			if err := m.Move([]string{testName}, tc.target); err != nil {
				t.Fatalf("Move should be accepted: %v", err)
			}
			batches := f.srv.batches.list()
			if len(batches) != 1 {
				t.Fatalf("want exactly one batch registered by Move, got %d", len(batches))
			}
			b := batches[0]
			waitFor(t, func() bool { return !b.isRunning() }, "scheduled batch should finish")
			if got := b.snapshot().GetState(); got != "succeeded" {
				t.Fatalf("scheduled batch state = %q, want succeeded", got)
			}
			if b.spec.FromCluster != tc.wantFrom || b.spec.ToCluster != tc.wantTo {
				t.Fatalf("batch direction = %s -> %s, want %s -> %s", b.spec.FromCluster, b.spec.ToCluster, tc.wantFrom, tc.wantTo)
			}

			audit := lg.last(t)
			if audit["callerUid"] != "scheduler" || audit["callerAddr"] != "in-process" {
				t.Fatalf("audit identity = uid %v addr %v, want scheduler / in-process", audit["callerUid"], audit["callerAddr"])
			}
			if audit["from"] != tc.wantFrom || audit["to"] != tc.wantTo {
				t.Fatalf("audit direction = %v -> %v, want %s -> %s", audit["from"], audit["to"], tc.wantFrom, tc.wantTo)
			}
		})
	}
}

// TestScheduleMoveErrorsWhenTheBatchIsNotAccepted 钉住 Accepted==0：整批未受理时 Move 必须返回错误
// （否则定时器会把没有发生的搬动当成已发生），且错误里带着 hub 给出的原因。
func TestScheduleMoveErrorsWhenTheBatchIsNotAccepted(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *fixture)
		node  string
		want  string
	}{
		{"node is not in the online view", func(*testing.T, *fixture) {}, "gpu-zzz", "is not in the online view"},
		{"node is online but its membership is unknown", func(t *testing.T, f *fixture) {
			f.onlineAgent(t, testMachineID, testName, "198.51.100.7:45678")
		}, testName, "membership is"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(t, f)
			m := scheduleMover{s: f.srv, workName: schedWorkCluster, offName: schedOffCluster}
			err := m.Move([]string{c.node}, schedule.TargetWork)
			if err == nil || !contains(err.Error(), "batch rejected, nothing executed") || !contains(err.Error(), c.want) {
				t.Fatalf("Move error = %v, want a whole-batch rejection mentioning %q", err, c.want)
			}
			if n := len(f.srv.batches.list()); n != 0 {
				t.Fatalf("a rejected batch must leave nothing in the registry, got %d", n)
			}
		})
	}
}

// TestSchedulerSubmitMayNotCarryAllowWorkloads 钉住"定时器不得带 allow_workloads"（submit.go）。
// Move 不暴露该字段，所以在 Submit 层用 scheduler ctx 断言；对照组是同一请求走人工路径，被受理——
// 证明拒绝只因为调用方是定时器。
func TestSchedulerSubmitMayNotCarryAllowWorkloads(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.onlineRealAgentWith(t, nil, newRecordingAgent())
	req := func() *wire.SubmitRequest {
		return &wire.SubmitRequest{
			ToCluster: schedWorkCluster, Nodes: []string{testName}, Actions: []wire.Action{wire.Action_FACTS},
			AllowWorkloads: true, ClientVersion: version.Version, ProtocolVersion: version.CurrentProtocol().String(),
		}
	}

	resp, err := f.srv.Submit(withScheduler(ctx), req())
	if err != nil {
		t.Fatalf("Submit must not fail with an RPC error: %v", err)
	}
	if resp.GetAccepted() != 0 || len(resp.GetSkipped()) != 1 || !contains(resp.GetSkipped()[0].GetReason(), "may not pass allow_workloads") {
		t.Fatalf("scheduler with allow_workloads must be rejected as a whole batch: %+v", resp)
	}
	if n := len(f.srv.batches.list()); n != 0 {
		t.Fatalf("a rejected scheduler batch must leave nothing in the registry, got %d", n)
	}

	resp, err = f.srv.Submit(ctx, req())
	if err != nil || resp.GetAccepted() != 1 {
		t.Fatalf("the same request on the manual path should be accepted: %v %+v", err, resp)
	}
	b, _ := f.srv.batches.get(resp.GetBatchId())
	waitFor(t, func() bool { return !b.isRunning() }, "manual control batch should finish")
}

// TestStartScheduleHotReloadsCalendarAndNodes 验证 startSchedule 把日历与节点清单文件路径
// 接入调度循环：运行期间修改磁盘文件无需重启 Hub 即可在下一评估周期自动生效。
func TestStartScheduleHotReloadsCalendarAndNodes(t *testing.T) {
	dir := t.TempDir()
	calPath := filepath.Join(dir, "calendar.tsv")
	nodesPath := filepath.Join(dir, "nodes.txt")
	logPath := filepath.Join(dir, "decisions.jsonl")

	if err := os.WriteFile(calPath, []byte("# 覆盖至 2099-12-31\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nodesPath, []byte("gpu-initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := registry.New([]registry.Cluster{
		{Name: "cluster-a", ControlPlanes: []string{"192.0.2.1"}, CAFingerprint: strings.Repeat("a", 64)},
		{Name: "cluster-b", ControlPlanes: []string{"192.0.2.2"}, CAFingerprint: strings.Repeat("b", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := rolecfg.DefaultSchedule()
	sc.Enabled = true
	sc.Mode = rolecfg.ScheduleModeObserve
	sc.EvaluateInterval = rolecfg.Duration(20 * time.Millisecond)
	sc.Calendar = calPath
	sc.Nodes = nodesPath
	sc.HoldFile = filepath.Join(dir, "hold")
	sc.DecisionLog = logPath
	sc.WorkCluster = "cluster-b"
	sc.OffCluster = "cluster-a"

	srv := &Server{
		reg:      reg,
		sessions: newSessions(time.Now, time.Minute),
		batches:  newBatches(time.Now),
		log:      silentLog{},
		now:      time.Now,
	}
	srv.cfg.Schedule = sc

	ctx, cancel := context.WithCancel(context.Background())
	done, err := srv.startSchedule(ctx)
	if err != nil {
		t.Fatalf("startSchedule: %v", err)
	}
	defer func() {
		cancel()
		<-done
	}()

	lastEntry := func() (schedule.Entry, bool) {
		data, err := os.ReadFile(logPath)
		if err != nil {
			return schedule.Entry{}, false
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			line := strings.TrimSpace(lines[i])
			if line == "" {
				continue
			}
			var e schedule.Entry
			if err := json.Unmarshal([]byte(line), &e); err == nil {
				return e, true
			}
		}
		return schedule.Entry{}, false
	}

	// 1. 初始评估看到 gpu-initial。
	waitFor(t, func() bool {
		e, ok := lastEntry()
		return ok && len(e.Rows) == 1 && e.Rows[0].Node == "gpu-initial"
	}, "initial schedule evaluation should load gpu-initial")

	// 2. 运行期更新节点清单文件，下一评估周期无需重启即可切换为 gpu-reloaded。
	if err := os.WriteFile(nodesPath, []byte("gpu-reloaded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bump := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(nodesPath, bump, bump)

	waitFor(t, func() bool {
		e, ok := lastEntry()
		return ok && len(e.Rows) == 1 && e.Rows[0].Node == "gpu-reloaded"
	}, "updated nodes file should hot reload into schedule loop")

	// 3. 运行期修改日历文件使其过期，下一评估周期无需重启即进入 guard_failed。
	if err := os.WriteFile(calPath, []byte("# 覆盖至 2020-01-01\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bump = time.Now().Add(4 * time.Second)
	_ = os.Chtimes(calPath, bump, bump)

	waitFor(t, func() bool {
		e, ok := lastEntry()
		return ok && e.Verdict == schedule.VerdictGuardFailed
	}, "expired calendar file should hot reload and trigger guard_failed")

	// 4. 修复日历文件后自动恢复离开 guard_failed。
	if err := os.WriteFile(calPath, []byte("# 覆盖至 2099-12-31\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bump = time.Now().Add(6 * time.Second)
	_ = os.Chtimes(calPath, bump, bump)

	waitFor(t, func() bool {
		e, ok := lastEntry()
		return ok && e.Verdict != schedule.VerdictGuardFailed && len(e.Rows) == 1 && e.Rows[0].Node == "gpu-reloaded"
	}, "repaired calendar file should hot reload and recover from guard_failed")
}

// TestScheduleMoveNotifiesOnBackgroundBatchAnomaly 验证定时搬运受理后：
// 1) 若后台节点因源集群存在业务 Pod 被 skipped，notifyCmd 收到补发的 move_failed 告警；
// 2) 若后台节点在动作执行期变为 failed，notifyCmd 同样收到补发的 move_failed 告警；
// 3) 若全部受理节点均收敛（done / succeeded），安静退出，不重复发告警。
func TestScheduleMoveNotifiesOnBackgroundBatchAnomaly(t *testing.T) {
	makeNotifyScript := func(t *testing.T) (schedule.Notifier, string) {
		t.Helper()
		dir := t.TempDir()
		outPath := filepath.Join(dir, "events.jsonl")
		script := filepath.Join(dir, "notify.sh")
		// 每次调用把事件 JSON 追写一行到 outPath，便于精确反序列化断言。
		body := "#!/bin/sh\ncat >> " + outPath + "\nprintf '\\n' >> " + outPath + "\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return newCmdNotifier(script, silentLog{}), outPath
	}

	readEvents := func(path string) []schedule.Event {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		var out []schedule.Event
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var ev schedule.Event
			if err := json.Unmarshal([]byte(line), &ev); err == nil {
				out = append(out, ev)
			}
		}
		return out
	}

	t.Run("node skipped due to running workload pod triggers move_failed alert", func(t *testing.T) {
		f := newFixture(t)
		agent := newRecordingAgent()
		agent.facts = nodeFactsSourceMember()
		f.onlineRealAgentWith(t, nil, agent)
		stubTokenWriter(f)
		stubRuntimeFetch(f)
		stubSourceCluster(f)
		stubGatePasses(f)
		// 覆写 sourcePods：模拟源集群节点上仍有正在运行的业务 Pod。
		web := podNamed("app", "train-job-1", corev1.PodRunning, "ReplicaSet")
		f.srv.sourcePods = func(string) (podReader, error) {
			return fakePods{pods: []corev1.Pod{web}}, nil
		}
		f.srv.nodePruner = func(string) (nodePruneClient, error) { return &fakePruner{cilium: map[string]bool{}}, nil }

		notifier, outPath := makeNotifyScript(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		m := scheduleMover{
			s:        f.srv,
			ctx:      ctx,
			workName: schedWorkCluster,
			offName:  schedOffCluster,
			notifier: notifier,
		}
		if err := m.Move([]string{testName}, schedule.TargetWork); err != nil {
			t.Fatalf("Move should be accepted: %v", err)
		}
		batches := f.srv.batches.list()
		if len(batches) != 1 {
			t.Fatalf("want 1 batch, got %d", len(batches))
		}
		b := batches[0]
		waitFor(t, func() bool { return !b.isRunning() }, "batch should finish")
		waitFor(t, func() bool { return len(readEvents(outPath)) > 0 }, "notifyCmd should receive move_failed alert")

		events := readEvents(outPath)
		if len(events) != 1 {
			t.Fatalf("want 1 alert event, got %d: %+v", len(events), events)
		}
		ev := events[0]
		if ev.Verdict != string(schedule.VerdictMoveFailed) {
			t.Fatalf("alert verdict = %q, want %q", ev.Verdict, schedule.VerdictMoveFailed)
		}
		for _, want := range []string{b.spec.ID, "skipped", testName, "app/train-job-1"} {
			if !strings.Contains(ev.Reason, want) {
				t.Errorf("alert reason %q missing %q", ev.Reason, want)
			}
		}
	})

	t.Run("node action failure triggers move_failed alert", func(t *testing.T) {
		f := newFixture(t)
		agent := newRecordingAgent()
		agent.failOn[contract.ActionCutover] = errors.New("simulated cutover failure")
		f.onlineRealAgentWith(t, nil, agent)
		stubTokenWriter(f)
		stubRuntimeFetch(f)
		stubSourceCluster(f)
		stubGatePasses(f)
		f.srv.nodePruner = func(string) (nodePruneClient, error) { return &fakePruner{cilium: map[string]bool{}}, nil }

		notifier, outPath := makeNotifyScript(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		m := scheduleMover{
			s:        f.srv,
			ctx:      ctx,
			workName: schedWorkCluster,
			offName:  schedOffCluster,
			notifier: notifier,
		}
		if err := m.Move([]string{testName}, schedule.TargetWork); err != nil {
			t.Fatalf("Move should be accepted: %v", err)
		}
		b := f.srv.batches.list()[0]
		waitFor(t, func() bool { return !b.isRunning() }, "batch should finish")
		waitFor(t, func() bool { return len(readEvents(outPath)) > 0 }, "notifyCmd should receive move_failed alert")

		events := readEvents(outPath)
		if len(events) != 1 {
			t.Fatalf("want 1 alert event, got %d: %+v", len(events), events)
		}
		ev := events[0]
		if ev.Verdict != string(schedule.VerdictMoveFailed) {
			t.Fatalf("alert verdict = %q, want %q", ev.Verdict, schedule.VerdictMoveFailed)
		}
		for _, want := range []string{b.spec.ID, "failed", testName, "simulated cutover failure"} {
			if !strings.Contains(ev.Reason, want) {
				t.Errorf("alert reason %q missing %q", ev.Reason, want)
			}
		}
	})

	t.Run("all nodes converged stays silent", func(t *testing.T) {
		f := newFixture(t)
		f.onlineRealAgentWith(t, nil, newRecordingAgent())
		stubTokenWriter(f)
		stubRuntimeFetch(f)
		stubSourceCluster(f)
		stubGatePasses(f)
		f.srv.nodePruner = func(string) (nodePruneClient, error) { return &fakePruner{cilium: map[string]bool{}}, nil }

		var mu sync.Mutex
		var got []schedule.Event
		rec := funcNotifier(func(e schedule.Event) {
			mu.Lock()
			got = append(got, e)
			mu.Unlock()
		})

		m := scheduleMover{
			s:        f.srv,
			workName: schedWorkCluster,
			offName:  schedOffCluster,
			notifier: rec,
		}
		if err := m.Move([]string{testName}, schedule.TargetWork); err != nil {
			t.Fatalf("Move should be accepted: %v", err)
		}
		b := f.srv.batches.list()[0]
		waitFor(t, func() bool { return !b.isRunning() }, "batch should finish")
		// 给后台 watch goroutine 一点调度时间，确认其安静退出。
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 0 {
			t.Fatalf("fully succeeded batch must not trigger follow-up alert, got %+v", got)
		}
	})
}

type funcNotifier func(schedule.Event)

func (fn funcNotifier) Notify(e schedule.Event) { fn(e) }

// clusterBMember 把节点摆成 cluster-b 的完整成员（CA 指纹与代理上游都指向 cluster-b）。
func clusterBMember(id *nodefacts.Identity) {
	id.CAFingerprint = testClusterBFingerprint
	id.ProxyUpstreams = []string{"192.0.2.2"}
}

// captureLog 收集提交审计，供断言"以谁的身份提交"。auditSubmit 对每次提交（受理或拒绝）都写一条
// "submission accepted"，因此 last 取到的总是最近一次提交的审计。
type captureLog struct {
	mu    sync.Mutex
	audit []map[string]any
}

func (c *captureLog) Debug(string, ...any) {}
func (c *captureLog) Warn(string, ...any)  {}
func (c *captureLog) Error(string, ...any) {}

func (c *captureLog) Info(msg string, args ...any) {
	if msg != "submission accepted" {
		return
	}
	kv := map[string]any{}
	for i := 0; i+1 < len(args); i += 2 {
		if k, ok := args[i].(string); ok {
			kv[k] = args[i+1]
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.audit = append(c.audit, kv)
}

// last 取最近一次提交的审计键值对。
func (c *captureLog) last(t *testing.T) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.audit) == 0 {
		t.Fatal("no submission audit record was written")
	}
	return c.audit[len(c.audit)-1]
}

// rfc 解析 RFC3339 时刻（测试辅助；schedule 包的同名辅助不跨包可见）。
func rfc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}
