package rolecfg_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// enabledSchedule 返回一份启用且完整的调度配置，测试再逐项改坏。
func enabledSchedule() rolecfg.Schedule {
	s := rolecfg.DefaultSchedule()
	s.Enabled = true
	s.Calendar = "/etc/nodeferry/calendar.tsv"
	s.Nodes = "/etc/nodeferry/gpu-nodes.txt"
	s.HoldFile = "/var/lib/nodeferry/hold"
	s.DecisionLog = "/var/lib/nodeferry/schedule/decisions.jsonl"
	s.WorkCluster = "cluster-maas"
	s.OffCluster = "cluster-mlops"
	return s
}

// withClusters 给 validHub 加上 maas / mlops 两套集群，让启用校验能找到它们。
func withClusters(t *testing.T, h rolecfg.Hub) rolecfg.Hub {
	t.Helper()
	h.Clusters = append(h.Clusters, registry.Cluster{
		Name:          "cluster-mlops",
		ControlPlanes: []string{"192.0.2.21"},
		CAFingerprint: strings.Repeat("a", 64),
	})
	h.Clusters[0].Name = "cluster-maas"
	return h
}

// 默认值：关闭、暂用窗口 07:00–20:00、保留 90 天。窗口是配置，不是常量写死。
func TestScheduleDefaults(t *testing.T) {
	home(t)
	s := rolecfg.DefaultSchedule()
	if s.Enabled {
		t.Fatal("schedule must default to disabled (提案 §三：上线前需显式打开)")
	}
	if s.Window.Start != "07:00" || s.Window.End != "20:00" {
		t.Errorf("default window = %s–%s, want 07:00–20:00 (暂用值)", s.Window.Start, s.Window.End)
	}
	if s.Timezone != "Asia/Shanghai" {
		t.Errorf("default timezone = %q", s.Timezone)
	}
	if s.DecisionLogRetentionDays != 90 {
		t.Errorf("default retention = %d, want 90 (研究底稿 §三)", s.DecisionLogRetentionDays)
	}
	if s.DeadlineWait.Std() != 15*time.Minute {
		t.Errorf("default deadline wait = %s, want 15m (maas 硬截止 07:15)", s.DeadlineWait)
	}
	if s.ProtectLead.Std() != 15*time.Minute {
		t.Errorf("default protect lead = %s, want 15m", s.ProtectLead)
	}
}

// 未启用时：即使缺日历、节点清单等，配置也合法（默认配置必须能加载）。
func TestScheduleDisabledDoesNotRequireDependencies(t *testing.T) {
	home(t)
	h := validHub(t)
	h.Schedule = rolecfg.DefaultSchedule()
	if err := h.Validate(); err != nil {
		t.Fatalf("disabled schedule with no dependencies must validate: %v", err)
	}
}

// 启用时：每个依赖项都必须给出，缺一不可（fail closed）。
func TestScheduleEnabledRequiresEveryDependency(t *testing.T) {
	home(t)
	for _, field := range []string{"calendar", "nodes", "holdFile", "decisionLog", "workCluster", "offCluster"} {
		h := withClusters(t, validHub(t))
		h.Schedule = enabledSchedule()
		switch field {
		case "calendar":
			h.Schedule.Calendar = ""
		case "nodes":
			h.Schedule.Nodes = ""
		case "holdFile":
			h.Schedule.HoldFile = ""
		case "decisionLog":
			h.Schedule.DecisionLog = ""
		case "workCluster":
			h.Schedule.WorkCluster = ""
		case "offCluster":
			h.Schedule.OffCluster = ""
		}
		err := h.Validate()
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("enabled with empty %s must be rejected naming it, got %v", field, err)
		}
	}
}

// 启用时集群必须在注册表里：否则会搬到一个调度器够不着的集群。
func TestScheduleEnabledClustersMustBeRegistered(t *testing.T) {
	home(t)
	h := withClusters(t, validHub(t))
	h.Schedule = enabledSchedule()
	h.Schedule.OffCluster = "cluster-ghost"
	err := h.Validate()
	if err == nil || !strings.Contains(err.Error(), "cluster-ghost") {
		t.Fatalf("unregistered offCluster must be rejected, got %v", err)
	}
}

func TestScheduleWorkAndOffClusterMustDiffer(t *testing.T) {
	home(t)
	h := withClusters(t, validHub(t))
	h.Schedule = rolecfg.DefaultSchedule()
	h.Schedule.WorkCluster = "cluster-maas"
	h.Schedule.OffCluster = "cluster-maas"
	if err := h.Validate(); err == nil {
		t.Fatal("workCluster == offCluster must be rejected")
	}
}

// 启用的完整配置应通过校验。
func TestScheduleEnabledCompleteValidates(t *testing.T) {
	home(t)
	h := withClusters(t, validHub(t))
	h.Schedule = enabledSchedule()
	if err := h.Validate(); err != nil {
		t.Fatalf("complete enabled schedule should validate: %v", err)
	}
}

// 窗口：起止格式与顺序都要校验；跨午夜拒绝。
func TestScheduleWindowValidation(t *testing.T) {
	home(t)
	for _, c := range [][2]string{
		{"7:00", "20:00"},  // 不补零
		{"20:00", "07:00"}, // 跨午夜
		{"07:00", "25:00"}, // 越界
	} {
		h := validHub(t)
		h.Schedule = rolecfg.DefaultSchedule()
		h.Schedule.Window.Start, h.Schedule.Window.End = c[0], c[1]
		if err := h.Validate(); err == nil {
			t.Errorf("window %s–%s must be rejected", c[0], c[1])
		}
	}
}

// 窗口可配置：改成别的值就应通过（证明没有写死）。
func TestScheduleWindowIsConfigurable(t *testing.T) {
	home(t)
	h := validHub(t)
	h.Schedule = rolecfg.DefaultSchedule()
	h.Schedule.Window.Start, h.Schedule.Window.End = "08:00", "19:00"
	if err := h.Validate(); err != nil {
		t.Fatalf("08:00–19:00 is a valid configured window: %v", err)
	}
	w, err := h.Schedule.WindowRange()
	if err != nil || w.StartMin != 480 || w.EndMin != 1140 {
		t.Fatalf("WindowRange should be 480..1140, got %+v err=%v", w, err)
	}
}

// 时区：非 IANA 名拒绝；空值拒绝。
func TestScheduleTimezoneValidation(t *testing.T) {
	home(t)
	for _, tz := range []string{"", "Mars/Olympus", "UTC+8"} {
		h := validHub(t)
		h.Schedule = rolecfg.DefaultSchedule()
		h.Schedule.Timezone = tz
		if err := h.Validate(); err == nil {
			t.Errorf("timezone %q must be rejected", tz)
		}
	}
	h := validHub(t)
	h.Schedule = rolecfg.DefaultSchedule()
	h.Schedule.Timezone = "Asia/Shanghai"
	if err := h.Validate(); err != nil {
		t.Fatalf("Asia/Shanghai should validate: %v", err)
	}
}

// 数值下限：评估间隔不能过小，保留天数不能为 0，时长不能为负。
func TestScheduleNumericBounds(t *testing.T) {
	home(t)
	cases := map[string]func(*rolecfg.Schedule){
		"evaluateInterval too small": func(s *rolecfg.Schedule) { s.EvaluateInterval = rolecfg.Duration(100 * time.Millisecond) },
		"negative deadlineWait":      func(s *rolecfg.Schedule) { s.DeadlineWait = rolecfg.Duration(-time.Minute) },
		"negative protectLead":       func(s *rolecfg.Schedule) { s.ProtectLead = rolecfg.Duration(-time.Minute) },
		"zero retention":             func(s *rolecfg.Schedule) { s.DecisionLogRetentionDays = 0 },
	}
	for name, mutate := range cases {
		h := validHub(t)
		h.Schedule = rolecfg.DefaultSchedule()
		mutate(&h.Schedule)
		if err := h.Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

// 严格模式：旧配置（没有 schedule 段）必须照常加载，默认关闭。
func TestScheduleOldConfigStillLoads(t *testing.T) {
	dir := home(t)
	path := filepath.Join(dir, "nodeferry.yaml")
	h := validHub(t)
	if err := h.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := rolecfg.LoadHub(rolecfg.Options{Path: path})
	if err != nil {
		t.Fatalf("existing config must still load: %v", err)
	}
	if got.Config.Schedule.Enabled {
		t.Fatal("loaded config without an enabled schedule must stay disabled")
	}
}

// 往返：启用的调度配置写盘再读回，字段不丢。
func TestScheduleRoundTrip(t *testing.T) {
	dir := home(t)
	path := filepath.Join(dir, "nodeferry.yaml")
	h := withClusters(t, validHub(t))
	h.Schedule = enabledSchedule()
	h.Schedule.Window.Start, h.Schedule.Window.End = "08:00", "19:00"
	h.Schedule.DecisionLogRetentionDays = 30
	if err := h.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := rolecfg.LoadHub(rolecfg.Options{Path: path})
	if err != nil {
		t.Fatalf("LoadHub: %v", err)
	}
	s := got.Config.Schedule
	if !s.Enabled || s.Window.Start != "08:00" || s.Window.End != "19:00" ||
		s.DecisionLogRetentionDays != 30 || s.WorkCluster != "cluster-maas" || s.OffCluster != "cluster-mlops" {
		t.Fatalf("schedule fields lost in round trip: %+v", s)
	}
}

// 路径展开：~ 必须展开成真实路径，日志里出现的才是真实路径。
func TestSchedulePathsAreExpanded(t *testing.T) {
	dir := home(t)
	path := filepath.Join(dir, "nodeferry.yaml")
	h := withClusters(t, validHub(t))
	h.Schedule = enabledSchedule()
	h.Schedule.Calendar = "~/cal/calendar.tsv"
	if err := h.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := rolecfg.LoadHub(rolecfg.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(got.Config.Schedule.Calendar, "~") {
		t.Fatalf("calendar path must be expanded, got %q", got.Config.Schedule.Calendar)
	}
}

// 模式：默认 observe（只评估，不搬动）；未知值拒绝；act 必须显式写出。
func TestScheduleModeDefaultsToObserve(t *testing.T) {
	home(t)
	s := rolecfg.DefaultSchedule()
	if s.Mode != rolecfg.ScheduleModeObserve {
		t.Fatalf("default mode = %q, want observe（先只读运行）", s.Mode)
	}
}

func TestScheduleModeValidation(t *testing.T) {
	home(t)
	for _, m := range []string{"", "Act", "move", "dry-run"} {
		h := withClusters(t, validHub(t))
		h.Schedule = enabledSchedule()
		h.Schedule.Mode = m
		if err := h.Validate(); err == nil {
			t.Errorf("mode %q must be rejected", m)
		}
	}
	for _, m := range []string{rolecfg.ScheduleModeObserve, rolecfg.ScheduleModeAct} {
		h := withClusters(t, validHub(t))
		h.Schedule = enabledSchedule()
		h.Schedule.Mode = m
		if err := h.Validate(); err != nil {
			t.Errorf("mode %q should validate: %v", m, err)
		}
	}
}

// notifyCmd 的校验：启用时必须是绝对路径、普通文件、owner 有执行位。
// 命令是 root 执行的，配置校验时就要把"不是能安全 exec 的东西"挡下来。
func TestScheduleNotifyCmdValidation(t *testing.T) {
	home(t)
	dir := t.TempDir()
	exe := filepath.Join(dir, "notify.sh")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	noexec := filepath.Join(dir, "noexec.sh")
	if err := os.WriteFile(noexec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	base := func() rolecfg.Hub {
		h := withClusters(t, validHub(t))
		h.Schedule = enabledSchedule()
		return h
	}

	// 合法：绝对路径 + 可执行文件。
	h := base()
	h.Schedule.NotifyCmd = exe
	if err := h.Validate(); err != nil {
		t.Fatalf("valid notifyCmd rejected: %v", err)
	}

	// 相对路径：拒绝（hub 以 root 运行，无 $PATH 查找）。
	h = base()
	h.Schedule.NotifyCmd = "notify.sh"
	if err := h.Validate(); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("relative notifyCmd accepted: %v", err)
	}

	// 无执行位：拒绝。
	h = base()
	h.Schedule.NotifyCmd = noexec
	if err := h.Validate(); err == nil || !strings.Contains(err.Error(), "execute permission") {
		t.Fatalf("non-executable notifyCmd accepted: %v", err)
	}

	// 目录：拒绝。
	h = base()
	h.Schedule.NotifyCmd = dir
	if err := h.Validate(); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory notifyCmd accepted: %v", err)
	}

	// 不存在：拒绝。
	h = base()
	h.Schedule.NotifyCmd = filepath.Join(dir, "missing.sh")
	if err := h.Validate(); err == nil || !strings.Contains(err.Error(), "missing.sh") {
		t.Fatalf("missing notifyCmd accepted: %v", err)
	}

	// 未启用时不校验（enabled: false 写了 notifyCmd 只是待命，不挡启动）。
	h = base()
	h.Schedule.Enabled = false
	h.Schedule.NotifyCmd = "relative-while-disabled"
	if err := h.Validate(); err != nil {
		t.Fatalf("notifyCmd validated while disabled: %v", err)
	}
}
