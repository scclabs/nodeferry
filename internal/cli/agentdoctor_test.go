package cli

// `agent doctor` 与 `service` 的命令行层测试：退出码与报告两条对外契约。
// 体检与服务的实际行为在 internal/lifecycle 里测（那边有假 Runner 与假节点会话）。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/lifecycle"
)

func TestAgentDoctorUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"no target given", []string{"agent", "doctor"}},
		{"--node and --from-file together", []string{"agent", "doctor", "--node", "cn-1", "--from-file", "n.txt"}},
		{"--local with --node", []string{"agent", "doctor", "--local", "--node", "cn-1"}},
		{"--local with --report", []string{"agent", "doctor", "--local", "--report", "r.json"}},
		{"--local with --ssh-key", []string{"agent", "doctor", "--local", "--ssh-key", "/k"}},
		{"--local with --dry-run", []string{"agent", "doctor", "--local", "--dry-run"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s: should be a usage error (exit code 2), got %v", c.name, err)
		}
	}
}

func TestAgentServiceLocalRequiresLocalFlag(t *testing.T) {
	roleHome(t)
	app := NewApp()
	root := app.NewRootCmd()
	root.SetArgs([]string{"agent", "service", "--action", "status"})
	err := root.ExecuteContext(context.Background())
	if err == nil || !isUsageErr(err) {
		t.Fatalf("agent service only has the on-node form; missing --local should be a usage error, got %v", err)
	}
	if !strings.Contains(err.Error(), "--local") {
		t.Errorf("the error must say what to add: %v", err)
	}
}

func TestServiceUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"--node and --in together", []string{"service", "status", "--node", "cn-1", "--in", "cluster-a"}},
		{"status given --lines", []string{"service", "status", "--lines", "20"}},
		{"restart given --lines", []string{"service", "restart", "--lines", "20"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s: should be a usage error (exit code 2), got %v", c.name, err)
		}
	}
}

// 设计稿 §3 说 `service` 没有 `--dry-run`、`agent doctor` 没有 `--lines`：给了必须是用法错（2），
// 不能静默忽略——"我明明给了"与"它其实没用"之间差一次故障。
func TestLifecycleCommandsRejectUnknownFlags(t *testing.T) {
	for _, args := range [][]string{
		{"service", "status", "--dry-run"},
		{"agent", "doctor", "--node", "cn-1", "--lines", "3"},
	} {
		roleHome(t)
		app := NewApp()
		root := app.NewRootCmd()
		root.SetArgs(args)
		if err := root.ExecuteContext(context.Background()); err == nil || !isUsageErr(err) {
			t.Errorf("%v: should be a usage error (exit code 2), got %v", args, err)
		}
	}
}

func TestDoctorErrMapsExitCodes(t *testing.T) {
	healthy := &lifecycle.DoctorResult{Nodes: []lifecycle.DoctorNode{{
		Host:   "cn-1",
		Checks: []lifecycle.Check{{Name: "service", State: lifecycle.StepDone}},
	}}}
	if err := doctorErr(healthy, nil); err != nil {
		t.Errorf("all passing should return nil, got %v", err)
	}
	// 有 FAIL（含"没装"）：退 1，不是 5——机器好好的，要人去装/去修。
	broken := &lifecycle.DoctorResult{Nodes: []lifecycle.DoctorNode{{
		Host:   "cn-1",
		Checks: []lifecycle.Check{{Name: "service", State: lifecycle.StepFailed, Reason: "not running"}},
	}}}
	err := doctorErr(broken, nil)
	if code, ok := exitCodeOf(err); ok && code == exitcode.NodeUnreachable {
		t.Errorf("a health-check finding should not exit 5: %v", err)
	}
	if err == nil {
		t.Fatal("a FAIL must return an error")
	}
	// 只是连不上：退 5。
	dead := &lifecycle.DoctorResult{Nodes: []lifecycle.DoctorNode{{
		Host: "cn-2", Unreachable: true, Err: errors.New("ssh: no route to host"),
	}}}
	code, ok := exitCodeOf(doctorErr(dead, nil))
	if !ok || code != exitcode.NodeUnreachable {
		t.Errorf("unreachable should exit %d, got code=%d ok=%v", exitcode.NodeUnreachable, code, ok)
	}
}

func TestAgentDoctorReportRecordsChecksAsSteps(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	res := &lifecycle.DoctorResult{
		Target: "hub-1",
		Nodes: []lifecycle.DoctorNode{
			{
				Host: "cn-1", MachineID: "0123456789abcdef0123456789abcdef",
				Started: started, Finished: time.Now(),
				Checks: []lifecycle.Check{
					{Name: "service", State: lifecycle.StepDone, Reason: "running"},
					{Name: "enrollment self-check", State: lifecycle.StepSkipped, Reason: "service running, no redundant dial"},
				},
			},
			{
				Host: "cn-2", Unreachable: true, Err: errors.New("ssh: no route to host"),
				Started: started, Finished: time.Now(),
			},
		},
	}
	rep := newAgentDoctorReport(res, nil, started)
	if rep.Kind != ReportKindAgentDoctor || rep.Schema != ReportSchema {
		t.Fatalf("report header is wrong: %+v", rep)
	}
	first := rep.Operations[0]
	if first.Action != ActionDoctor {
		t.Errorf("action should be %q (contract §4 vocabulary): %q", ActionDoctor, first.Action)
	}
	if first.Result != lifecycle.StepDone || len(first.Steps) != 2 {
		t.Errorf("check items must go into steps[]: %+v", first)
	}
	if first.Steps[1].State != lifecycle.StepSkipped {
		t.Error("skip must be kept as-is (calling an unchecked item checked is a false negative)")
	}
	if first.Changed {
		t.Error("doctor changes nothing: changed must always be false")
	}
	if rep.Operations[1].Result != lifecycle.StepSkipped {
		t.Errorf("unreachable machines are recorded as skipped: %+v", rep.Operations[1])
	}
	if _, err := json.Marshal(rep); err != nil {
		t.Fatalf("the report must serialize: %v", err)
	}
}

func TestNewServiceReportMapsActions(t *testing.T) {
	cases := map[string]string{
		lifecycle.ServiceStatus:  ActionServiceStatus,
		lifecycle.ServiceRestart: ActionServiceRestart,
		lifecycle.ServiceLogs:    ActionServiceLogs,
	}
	for verb, want := range cases {
		res := &lifecycle.ServiceResult{
			Action: verb,
			Nodes: []lifecycle.ServiceNodeResult{{
				Host: "cn-1", Output: "x", Started: time.Now(), Finished: time.Now(),
			}},
		}
		rep := newServiceReport(verb, []string{"cn-1"}, res, nil, time.Now())
		if rep.Kind != ReportKindService {
			t.Errorf("%s: kind should be %q", verb, ReportKindService)
		}
		if rep.Operations[0].Action != want {
			t.Errorf("%s: action should be %q, got %q", verb, want, rep.Operations[0].Action)
		}
	}
}

func TestServiceErrMapsExitCodes(t *testing.T) {
	ok := &lifecycle.ServiceResult{Nodes: []lifecycle.ServiceNodeResult{{Host: "cn-1"}}}
	if err := serviceErr(ok, nil); err != nil {
		t.Errorf("all success should be nil: %v", err)
	}
	dead := &lifecycle.ServiceResult{Nodes: []lifecycle.ServiceNodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	code, ok2 := exitCodeOf(serviceErr(dead, nil))
	if !ok2 || code != exitcode.NodeUnreachable {
		t.Errorf("only unreachable should exit %d: code=%d ok=%v", exitcode.NodeUnreachable, code, ok2)
	}
	mixed := &lifecycle.ServiceResult{Nodes: []lifecycle.ServiceNodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
		{Host: "cn-2", Err: errors.New("systemctl restart failed")},
	}}
	if code, ok := exitCodeOf(serviceErr(mixed, nil)); ok && code == exitcode.NodeUnreachable {
		t.Errorf("mixed failures must report 1 first (a machine was touched): %d", code)
	}
}
