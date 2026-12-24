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
		{"upgrade given no target", []string{"agent", "upgrade"}},
		{"uninstall given no target", []string{"agent", "uninstall"}},
		{"upgrade with --node and --in together", []string{"agent", "upgrade", "--node", "cn-1", "--in", "maas"}},
		{"upgrade with --node and --from-file together", []string{"agent", "upgrade", "--node", "cn-1", "--from-file", "n.txt"}},
		{"upgrade --local with --node", []string{"agent", "upgrade", "--local", "--node", "cn-1"}},
		{"upgrade --local with --dry-run", []string{"agent", "upgrade", "--local", "--dry-run"}},
		{"uninstall --local with --keep-registry", []string{"agent", "uninstall", "--local", "--keep-registry"}},
		{"uninstall --local with --report", []string{"agent", "uninstall", "--local", "--report", "r.json"}},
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

func TestUpgradeErrMapsExitCodes(t *testing.T) {
	if err := upgradeErr(&lifecycle.UpgradeResult{Nodes: []lifecycle.UpgradeNode{{Host: "cn-1"}}}, nil); err != nil {
		t.Errorf("all success should be nil: %v", err)
	}
	dead := &lifecycle.UpgradeResult{Nodes: []lifecycle.UpgradeNode{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	if code, ok := exitCodeOf(upgradeErr(dead, nil)); !ok || code != exitcode.NodeUnreachable {
		t.Errorf("unreachable should exit %d: code=%d ok=%v", exitcode.NodeUnreachable, code, ok)
	}
	broken := &lifecycle.UpgradeResult{Nodes: []lifecycle.UpgradeNode{{Host: "cn-1", Err: errors.New("service did not come up")}}}
	err := upgradeErr(broken, nil)
	if err == nil {
		t.Fatal("a failed upgrade must return an error")
	}
	if code, ok := exitCodeOf(err); ok && code == exitcode.NodeUnreachable {
		t.Errorf("an on-node failure must not exit 5 (that machine was already touched): %v", err)
	}
}

func TestUninstallErrMapsExitCodes(t *testing.T) {
	if err := uninstallErr(&lifecycle.UninstallResult{Nodes: []lifecycle.UninstallNode{{Host: "cn-1"}}}, nil); err != nil {
		t.Errorf("all success should be nil: %v", err)
	}
	dead := &lifecycle.UninstallResult{Nodes: []lifecycle.UninstallNode{
		{Host: "cn-1", Unreachable: true, Err: errors.New("ssh: no route to host")},
	}}
	if code, ok := exitCodeOf(uninstallErr(dead, nil)); !ok || code != exitcode.NodeUnreachable {
		t.Errorf("unreachable should exit %d: code=%d ok=%v", exitcode.NodeUnreachable, code, ok)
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
		t.Fatalf("kind should be %q: %q", ReportKindAgentUpgrade, rep.Kind)
	}
	if rep.Operations[0].Action != ActionUpgrade {
		t.Errorf("action should be %q (contract §4 vocabulary): %q", ActionUpgrade, rep.Operations[0].Action)
	}
	if rep.Operations[0].Backup != backup {
		t.Errorf("the rollback point must be in the report (it is the only lead for a manual rollback): %+v", rep.Operations[0])
	}
	if !rep.Operations[0].Changed {
		t.Errorf("a replaced node must record changed=true in report: %+v", rep.Operations[0])
	}
	if rep.Operations[1].Result != lifecycle.StepSkipped || rep.Operations[1].Changed {
		t.Errorf("unreachable machines are recorded as skipped with changed=false: %+v", rep.Operations[1])
	}
	if rep.Operations[2].Result != lifecycle.StepDone || rep.Operations[2].Reason == "" || rep.Operations[2].Changed {
		t.Errorf("\"already latest\" must also be stated in the report with changed=false: %+v", rep.Operations[2])
	}
	if len(rep.Operations[0].Steps) != 1 || rep.Operations[0].Steps[0].Name != "replace binary" {
		t.Errorf("steps must be carried into the report: %+v", rep.Operations[0].Steps)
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
		t.Fatalf("report header is wrong: kind=%q action=%q", rep.Kind, rep.Operations[0].Action)
	}
	if !rep.Operations[0].Changed {
		t.Errorf("an uninstalled node must record changed=true in report: %+v", rep.Operations[0])
	}
	if !strings.Contains(rep.Operations[1].Reason, "nothing to uninstall") || rep.Operations[1].Changed {
		t.Errorf("an already-clean machine must be stated truthfully with changed=false: %+v", rep.Operations[1])
	}
	keep := newAgentUninstallReport(res, nil, started, true)
	if !strings.Contains(keep.Operations[0].Reason, "--keep-registry") {
		t.Errorf("--keep-registry must leave a trace (otherwise it is unclear why the registry did not change): %+v", keep.Operations[0])
	}
}
