package cli

// `agent install` 的命令行层测试：只管"参数怎么校验、退出码是几、报告长什么样"。
//
// 编排（四轮顺序、一批一次重启、失败分类）在 internal/lifecycle 里有端到端测试，
// 这里不再造第二套假环境——命令行层最该被钉住的是**退出码与报告**这两条对外契约。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/lifecycle"
)

func TestAgentInstallUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"no target given", []string{"agent", "install"}},
		{"--node and --from-file together", []string{"agent", "install", "--node", "cn-1", "--from-file", "nodes.txt"}},
		{"--local with --node", []string{"agent", "install", "--local", "--node", "cn-1"}},
		{"--local with --report", []string{"agent", "install", "--local", "--report", "r.json"}},
		{"--local with --ssh-user", []string{"agent", "install", "--local", "--ssh-user", "ops"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		app.In = strings.NewReader("")
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s: should be a usage error (exit code 2), got %v", c.name, err)
		}
	}
}

// 节点本机形态的 stdout 是**给执行机读的协议**：失败时也不能往里写任何东西，
// 否则执行机解析到的是半截 kv 行，而错误信息会变成"解析失败"——离真相很远。
func TestAgentInstallLocalKeepsStdoutCleanOnFailure(t *testing.T) {
	roleHome(t)
	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out, app.ErrOut = &out, &errOut
	app.In = strings.NewReader("this is not a credential\\n")
	root := app.NewRootCmd()
	root.SetArgs([]string{"agent", "install", "--local"})

	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("must fail when the credential is unusable")
	}
	if out.Len() != 0 {
		t.Errorf("stdout must stay empty (it is the machine-readable channel), got: %q", out.String())
	}
}

func TestInstallErrMapsExitCodes(t *testing.T) {
	if err := installErr(&lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{{Host: "cn-1"}}}, nil); err != nil {
		t.Errorf("all success should return nil, got %v", err)
	}
	// 只连不上：退 5（那些机器没有被碰过）。
	unreachable := &lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	err := installErr(unreachable, nil)
	code, ok := exitCodeOf(err)
	if !ok || code != exitcode.NodeUnreachable {
		t.Errorf("only unreachable nodes should exit %d, got code=%d ok=%v err=%v", exitcode.NodeUnreachable, code, ok, err)
	}
	// hub 重启后提交面没回来：未执行 + 退 4（不能因为“节点有 Err”就算成 1）
	hubDown := &lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{
		{Host: "cn-1", Err: exitcode.Wrap(exitcode.HubUnreachable, errors.New("the hub submit surface had not returned after restart"))},
	}}
	err = installErr(hubDown, nil)
	if code, ok := exitCodeOf(err); !ok || code != exitcode.HubUnreachable {
		t.Errorf("hub not back should exit %d, got code=%d ok=%v err=%v", exitcode.HubUnreachable, code, ok, err)
	}
	// 有人在节点上执行失败：退 1，**即使另有机器连不上**（有东西被碰过就该去现场看）。
	both := &lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
		{Host: "cn-2", Err: errors.New("agent service failed to start")},
	}}
	err = installErr(both, nil)
	if code, ok := exitCodeOf(err); ok && code == exitcode.NodeUnreachable {
		t.Errorf("mixed failures must report 1 first (a machine was touched): got %d %v", code, err)
	}
	if !strings.Contains(err.Error(), "failed while running") {
		t.Errorf("the error text must say which kind of failure: %v", err)
	}
}

func TestAgentInstallReportCarriesPerNodeOperations(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	res := &lifecycle.InstallResult{
		Target: "hub-1",
		Nodes: []lifecycle.NodeResult{
			{
				Host: "cn-1", MachineID: "0123456789abcdef0123456789abcdef",
				Changed: true, Enrolled: true, Service: lifecycle.ServiceActive,
				Started: started, Finished: time.Now(),
				Steps: []lifecycle.Step{{Name: "install on the node", State: lifecycle.StepDone, Reason: "in place"}},
			},
			{
				Host: "cn-2", Unreachable: true, Err: errors.New("ssh: connect to host cn-2: No route to host"),
				Started: started, Finished: time.Now(),
			},
		},
	}
	rep := newAgentInstallReport(res, nil, started)
	if rep.Schema != ReportSchema || rep.Kind != ReportKindAgentInstall {
		t.Fatalf("report header is wrong: %+v", rep)
	}
	if len(rep.Operations) != 2 {
		t.Fatalf("one operations[] entry per machine, got %d", len(rep.Operations))
	}
	ok := rep.Operations[0]
	if ok.Result != lifecycle.StepDone || !ok.Changed || ok.MachineID == "" || len(ok.Steps) != 1 {
		t.Errorf("successful machines must be fully recorded (result/changed/machineId/steps): %+v", ok)
	}
	if ok.Operator == "" {
		t.Error("operator must not be empty: the report must trace back to a person")
	}
	if _, err := time.Parse(time.RFC3339, ok.StartedAt); err != nil {
		t.Errorf("startedAt must be RFC3339: %q", ok.StartedAt)
	}
	bad := rep.Operations[1]
	if bad.Result != lifecycle.StepSkipped {
		t.Errorf("unreachable machines are recorded as skipped (= not run, rerun is safe), got %q", bad.Result)
	}
	if bad.Reason == "" {
		t.Error("an unreachable machine must still state the reason")
	}
	// 报告必须能序列化（字段名由 docscheck 对着契约核对）。
	if _, err := json.Marshal(rep); err != nil {
		t.Fatalf("the report must serialize: %v", err)
	}
}

// dry-run 的报告要明说"什么都没做"，而不是留下一堆看起来像成功的 done。
func TestAgentInstallDryRunReportMarkedSkipped(t *testing.T) {
	started := time.Now()
	res := &lifecycle.InstallResult{
		DryRun: true,
		Nodes:  []lifecycle.NodeResult{{Host: "cn-1"}},
	}
	rep := newAgentInstallReport(res, nil, started)
	if len(rep.Operations) != 1 || rep.Operations[0].Result != lifecycle.StepSkipped {
		t.Errorf("dry-run operations must be recorded as skipped: %+v", rep.Operations)
	}
}

// hub 没回来时节点侧什么都没开始装：报告里同样记"未执行"（skipped），与退出码 4 对齐——
// 记成 failed 会让读报告的人以为是节点的问题。
func TestAgentInstallReportMarksHubDownAsSkipped(t *testing.T) {
	started := time.Now()
	res := &lifecycle.InstallResult{
		RegistryChanged: true,
		Nodes: []lifecycle.NodeResult{{
			Host: "cn-1", MachineID: "0123456789abcdef0123456789abcdef",
			Err:     exitcode.Wrap(exitcode.HubUnreachable, errors.New("the hub submit surface had not returned after restart")),
			Started: started, Finished: time.Now(),
		}},
	}
	rep := newAgentInstallReport(res, nil, started)
	if rep.Operations[0].Result != lifecycle.StepSkipped {
		t.Errorf("hub not back should be recorded as skipped: %+v", rep.Operations[0])
	}
}
