package cli

// `agent upgrade` 与 `agent uninstall` 的命令行层测试：
// 目标解析（三选一）、退出码、报告字段（回滚点必须落进报告）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/lifecycle"
)

func TestUpgradeAndUninstallUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"upgrade 没给目标", []string{"agent", "upgrade"}},
		{"uninstall 没给目标", []string{"agent", "uninstall"}},
		{"upgrade 同时给 --node 与 --in", []string{"agent", "upgrade", "--node", "cn-1", "--in", "maas"}},
		{"upgrade 同时给 --node 与 --from-file", []string{"agent", "upgrade", "--node", "cn-1", "--from-file", "n.txt"}},
		{"upgrade --local 带 --node", []string{"agent", "upgrade", "--local", "--node", "cn-1"}},
		{"upgrade --local 带 --dry-run", []string{"agent", "upgrade", "--local", "--dry-run"}},
		{"uninstall --local 带 --keep-registry", []string{"agent", "uninstall", "--local", "--keep-registry"}},
		{"uninstall --local 带 --report", []string{"agent", "uninstall", "--local", "--report", "r.json"}},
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

func TestUpgradeErrMapsExitCodes(t *testing.T) {
	if err := upgradeErr(&lifecycle.UpgradeResult{Nodes: []lifecycle.UpgradeNode{{Host: "cn-1"}}}, nil); err != nil {
		t.Errorf("全成功应当 nil：%v", err)
	}
	dead := &lifecycle.UpgradeResult{Nodes: []lifecycle.UpgradeNode{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	if code, ok := exitCodeOf(upgradeErr(dead, nil)); !ok || code != exitcode.NodeUnreachable {
		t.Errorf("只是连不上应当退 %d：code=%d ok=%v", exitcode.NodeUnreachable, code, ok)
	}
	broken := &lifecycle.UpgradeResult{Nodes: []lifecycle.UpgradeNode{{Host: "cn-1", Err: errors.New("服务没起来")}}}
	err := upgradeErr(broken, nil)
	if err == nil {
		t.Fatal("升级失败必须返回错误")
	}
	if code, ok := exitCodeOf(err); ok && code == exitcode.NodeUnreachable {
		t.Errorf("节点上执行失败不该退 5（那台机器已经被碰过了）：%v", err)
	}
}

func TestUninstallErrMapsExitCodes(t *testing.T) {
	if err := uninstallErr(&lifecycle.UninstallResult{Nodes: []lifecycle.UninstallNode{{Host: "cn-1"}}}, nil); err != nil {
		t.Errorf("全成功应当 nil：%v", err)
	}
	dead := &lifecycle.UninstallResult{Nodes: []lifecycle.UninstallNode{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	if code, ok := exitCodeOf(uninstallErr(dead, nil)); !ok || code != exitcode.NodeUnreachable {
		t.Errorf("只是连不上应当退 %d：code=%d ok=%v", exitcode.NodeUnreachable, code, ok)
	}
}

func TestUpgradeReportKeepsRollbackPoint(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	backup := "/root/.nodeferry/bin/nodeferry.bak"
	res := &lifecycle.UpgradeResult{
		Target: "hub-1",
		Nodes: []lifecycle.UpgradeNode{
			{
				Host: "cn-1", MachineID: "0123456789abcdef0123456789abcdef",
				Installed: true, Changed: true, Backup: backup, Unit: lifecycle.UnitActive,
				Started: started, Finished: time.Now(),
				Steps: []lifecycle.Step{{Name: "replace binary", State: lifecycle.StepDone, Reason: backup}},
			},
			{Host: "cn-2", Unreachable: true, Err: errors.New("ssh: no route to host"), Started: started, Finished: time.Now()},
			{Host: "cn-3", Installed: true, Changed: false, Unit: lifecycle.UnitActive, Started: started, Finished: time.Now()},
		},
	}
	rep := newAgentUpgradeReport(res, nil, started)
	if rep.Kind != ReportKindAgentUpgrade {
		t.Fatalf("kind 应当是 %q：%q", ReportKindAgentUpgrade, rep.Kind)
	}
	if rep.Operations[0].Action != ActionUpgrade {
		t.Errorf("action 应当是 %q（契约 §4 词表）：%q", ActionUpgrade, rep.Operations[0].Action)
	}
	if rep.Operations[0].Backup != backup {
		t.Errorf("回滚点必须落进报告（那是人工回滚的唯一线索）：%+v", rep.Operations[0])
	}
	if rep.Operations[1].Result != lifecycle.StepSkipped {
		t.Errorf("连不上的机器记 skipped：%+v", rep.Operations[1])
	}
	if rep.Operations[2].Result != lifecycle.StepDone || rep.Operations[2].Reason == "" {
		t.Errorf("“已是最新”也要在报告里说清：%+v", rep.Operations[2])
	}
	if len(rep.Operations[0].Steps) != 1 || rep.Operations[0].Steps[0].Name != "replace binary" {
		t.Errorf("步骤要带进报告：%+v", rep.Operations[0].Steps)
	}
}

func TestUninstallReportRecordsRegistryDecision(t *testing.T) {
	started := time.Now()
	res := &lifecycle.UninstallResult{
		Target: "hub-1",
		Nodes: []lifecycle.UninstallNode{
			{
				Host: "cn-1", MachineID: "0123456789abcdef0123456789abcdef", Changed: true,
				RegistryRevoked: true, Started: started, Finished: time.Now(),
			},
			{Host: "cn-2"},
		},
	}
	rep := newAgentUninstallReport(res, nil, started, false)
	if rep.Kind != ReportKindAgentUninstall || rep.Operations[0].Action != ActionUninstall {
		t.Fatalf("报告头不对：kind=%q action=%q", rep.Kind, rep.Operations[0].Action)
	}
	if !strings.Contains(rep.Operations[1].Reason, "不用卸") {
		t.Errorf("已经干净的机器要如实说明：%+v", rep.Operations[1])
	}
	keep := newAgentUninstallReport(res, nil, started, true)
	if !strings.Contains(keep.Operations[0].Reason, "--keep-registry") {
		t.Errorf("--keep-registry 要留痕（否则事后看不出名单为什么没变）：%+v", keep.Operations[0])
	}
}
