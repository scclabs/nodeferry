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
		{"没有给目标", []string{"agent", "doctor"}},
		{"--node 与 --from-file 同时给", []string{"agent", "doctor", "--node", "cn-1", "--from-file", "n.txt"}},
		{"--local 带 --node", []string{"agent", "doctor", "--local", "--node", "cn-1"}},
		{"--local 带 --report", []string{"agent", "doctor", "--local", "--report", "r.json"}},
		{"--local 带 --ssh-key", []string{"agent", "doctor", "--local", "--ssh-key", "/k"}},
		{"--local 带 --dry-run", []string{"agent", "doctor", "--local", "--dry-run"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s：应当是用法错误（退出码 2），实际 %v", c.name, err)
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
		t.Fatalf("agent service 只有节点本机形态，缺 --local 应当是用法错误，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "--local") {
		t.Errorf("错误里要说清要加什么：%v", err)
	}
}

func TestServiceUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"--node 与 --in 同时给", []string{"service", "status", "--node", "cn-1", "--in", "cluster-a"}},
		{"status 却给了 --lines", []string{"service", "status", "--lines", "20"}},
		{"restart 却给了 --lines", []string{"service", "restart", "--lines", "20"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s：应当是用法错误（退出码 2），实际 %v", c.name, err)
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
			t.Errorf("%v：应当是用法错误（退出码 2），实际 %v", args, err)
		}
	}
}

func TestDoctorErrMapsExitCodes(t *testing.T) {
	healthy := &lifecycle.DoctorResult{Nodes: []lifecycle.DoctorNode{{
		Host:   "cn-1",
		Checks: []lifecycle.Check{{Name: "服务", State: lifecycle.StepDone}},
	}}}
	if err := doctorErr(healthy, nil); err != nil {
		t.Errorf("全过应当返回 nil，得到 %v", err)
	}
	// 有 FAIL（含"没装"）：退 1，不是 5——机器好好的，要人去装/去修。
	broken := &lifecycle.DoctorResult{Nodes: []lifecycle.DoctorNode{{
		Host:   "cn-1",
		Checks: []lifecycle.Check{{Name: "服务", State: lifecycle.StepFailed, Reason: "没在跑"}},
	}}}
	err := doctorErr(broken, nil)
	if code, ok := exitCodeOf(err); ok && code == exitcode.NodeUnreachable {
		t.Errorf("体检发现问题不该退 5：%v", err)
	}
	if err == nil {
		t.Fatal("有 FAIL 必须返回错误")
	}
	// 只是连不上：退 5。
	dead := &lifecycle.DoctorResult{Nodes: []lifecycle.DoctorNode{{
		Host: "cn-2", Unreachable: true, Err: errors.New("ssh: no route to host"),
	}}}
	code, ok := exitCodeOf(doctorErr(dead, nil))
	if !ok || code != exitcode.NodeUnreachable {
		t.Errorf("只是连不上应当退 %d，得到 code=%d ok=%v", exitcode.NodeUnreachable, code, ok)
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
					{Name: "服务", State: lifecycle.StepDone, Reason: "在跑"},
					{Name: "接入自检", State: lifecycle.StepSkipped, Reason: "服务在跑，不重复拨号"},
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
		t.Fatalf("报告头不对：%+v", rep)
	}
	first := rep.Operations[0]
	if first.Action != ActionDoctor {
		t.Errorf("action 应当是 %q（契约 §4 的词表）：%q", ActionDoctor, first.Action)
	}
	if first.Result != lifecycle.StepDone || len(first.Steps) != 2 {
		t.Errorf("体检项要进 steps[]：%+v", first)
	}
	if first.Steps[1].State != lifecycle.StepSkipped {
		t.Error("skip 必须原样保留（把没查的说成查过就是假阴性）")
	}
	if first.Changed {
		t.Error("体检不改东西：changed 必须恒为 false")
	}
	if rep.Operations[1].Result != lifecycle.StepSkipped {
		t.Errorf("连不上的机器记 skipped：%+v", rep.Operations[1])
	}
	if _, err := json.Marshal(rep); err != nil {
		t.Fatalf("报告要能序列化: %v", err)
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
			t.Errorf("%s：kind 应当是 %q", verb, ReportKindService)
		}
		if rep.Operations[0].Action != want {
			t.Errorf("%s：action 应当是 %q，得到 %q", verb, want, rep.Operations[0].Action)
		}
	}
}

func TestServiceErrMapsExitCodes(t *testing.T) {
	ok := &lifecycle.ServiceResult{Nodes: []lifecycle.ServiceNodeResult{{Host: "cn-1"}}}
	if err := serviceErr(ok, nil); err != nil {
		t.Errorf("全成功应当 nil：%v", err)
	}
	dead := &lifecycle.ServiceResult{Nodes: []lifecycle.ServiceNodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	code, ok2 := exitCodeOf(serviceErr(dead, nil))
	if !ok2 || code != exitcode.NodeUnreachable {
		t.Errorf("只有连不上应当退 %d：code=%d ok=%v", exitcode.NodeUnreachable, code, ok2)
	}
	mixed := &lifecycle.ServiceResult{Nodes: []lifecycle.ServiceNodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
		{Host: "cn-2", Err: errors.New("systemctl restart 失败")},
	}}
	if code, ok := exitCodeOf(serviceErr(mixed, nil)); ok && code == exitcode.NodeUnreachable {
		t.Errorf("混着失败必须优先报 1（有机器被碰过）：%d", code)
	}
}
