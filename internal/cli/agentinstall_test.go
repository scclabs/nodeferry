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
		{"没有给目标", []string{"agent", "install"}},
		{"--node 与 --from-file 同时给", []string{"agent", "install", "--node", "cn-1", "--from-file", "nodes.txt"}},
		{"--local 带 --node", []string{"agent", "install", "--local", "--node", "cn-1"}},
		{"--local 带 --report", []string{"agent", "install", "--local", "--report", "r.json"}},
		{"--local 带 --ssh-user", []string{"agent", "install", "--local", "--ssh-user", "ops"}},
	}
	for _, c := range cases {
		roleHome(t)
		app := NewApp()
		app.In = strings.NewReader("")
		root := app.NewRootCmd()
		root.SetArgs(c.args)
		err := root.ExecuteContext(context.Background())
		if err == nil || !isUsageErr(err) {
			t.Errorf("%s：应当是用法错误（退出码 2），实际 %v", c.name, err)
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
	app.In = strings.NewReader("这不是一份凭据\n")
	root := app.NewRootCmd()
	root.SetArgs([]string{"agent", "install", "--local"})

	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("凭据不可用时必须失败")
	}
	if out.Len() != 0 {
		t.Errorf("stdout 必须留空（它是机器可读通道），得到：%q", out.String())
	}
}

func TestInstallErrMapsExitCodes(t *testing.T) {
	if err := installErr(&lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{{Host: "cn-1"}}}, nil); err != nil {
		t.Errorf("全部成功应当返回 nil，得到 %v", err)
	}
	// 只连不上：退 5（那些机器没有被碰过）。
	unreachable := &lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	err := installErr(unreachable, nil)
	code, ok := exitCodeOf(err)
	if !ok || code != exitcode.NodeUnreachable {
		t.Errorf("只有节点连不上时应当退 %d，得到 code=%d ok=%v err=%v", exitcode.NodeUnreachable, code, ok, err)
	}
	// hub 重启后提交面没回来：未执行 + 退 4（不能因为“节点有 Err”就算成 1）
	hubDown := &lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{
		{Host: "cn-1", Err: exitcode.Wrap(exitcode.HubUnreachable, errors.New("重启后 hub 的提交面还没回来"))},
	}}
	err = installErr(hubDown, nil)
	if code, ok := exitCodeOf(err); !ok || code != exitcode.HubUnreachable {
		t.Errorf("hub 没回来应当退 %d，得到 code=%d ok=%v err=%v", exitcode.HubUnreachable, code, ok, err)
	}
	// 有人在节点上执行失败：退 1，**即使另有机器连不上**（有东西被碰过就该去现场看）。
	both := &lifecycle.InstallResult{Nodes: []lifecycle.NodeResult{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
		{Host: "cn-2", Err: errors.New("agent 服务起不来")},
	}}
	err = installErr(both, nil)
	if code, ok := exitCodeOf(err); ok && code == exitcode.NodeUnreachable {
		t.Errorf("混着失败时必须优先报 1（有机器被碰过）：得到 %d %v", code, err)
	}
	if !strings.Contains(err.Error(), "failed while running") {
		t.Errorf("错误文本要说清是哪一类失败：%v", err)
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
				Steps: []lifecycle.Step{{Name: "安装到节点本机", State: lifecycle.StepDone, Reason: "就位"}},
			},
			{
				Host: "cn-2", Unreachable: true, Err: errors.New("ssh: connect to host cn-2: No route to host"),
				Started: started, Finished: time.Now(),
			},
		},
	}
	rep := newAgentInstallReport(res, nil, started)
	if rep.Schema != ReportSchema || rep.Kind != ReportKindAgentInstall {
		t.Fatalf("报告头不对：%+v", rep)
	}
	if len(rep.Operations) != 2 {
		t.Fatalf("每台一条 operations[]，得到 %d", len(rep.Operations))
	}
	ok := rep.Operations[0]
	if ok.Result != lifecycle.StepDone || !ok.Changed || ok.MachineID == "" || len(ok.Steps) != 1 {
		t.Errorf("成功的机器要记全（result/changed/machineId/steps）：%+v", ok)
	}
	if ok.Operator == "" {
		t.Error("operator 不能为空：报告要能回溯到人")
	}
	if _, err := time.Parse(time.RFC3339, ok.StartedAt); err != nil {
		t.Errorf("startedAt 必须是 RFC3339：%q", ok.StartedAt)
	}
	bad := rep.Operations[1]
	if bad.Result != lifecycle.StepSkipped {
		t.Errorf("连不上的机器记 skipped（=未执行，重跑即可），得到 %q", bad.Result)
	}
	if bad.Reason == "" {
		t.Error("连不上也要写明原因")
	}
	// 报告必须能序列化（字段名由 docscheck 对着契约核对）。
	if _, err := json.Marshal(rep); err != nil {
		t.Fatalf("报告必须能序列化: %v", err)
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
		t.Errorf("dry-run 的 operations 必须记 skipped：%+v", rep.Operations)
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
			Err:     exitcode.Wrap(exitcode.HubUnreachable, errors.New("重启后 hub 的提交面还没回来")),
			Started: started, Finished: time.Now(),
		}},
	}
	rep := newAgentInstallReport(res, nil, started)
	if rep.Operations[0].Result != lifecycle.StepSkipped {
		t.Errorf("hub 没回来应当记 skipped：%+v", rep.Operations[0])
	}
}
