package cli

// `hub init` 的命令行层测试：只管"参数怎么校验、退出码是几、报告长什么样"。
// 编排本身（写文件、装二进制、启停服务）在 internal/lifecycle 里有端到端测试，
// 这里不再重复造一套假环境——命令行层最该被钉住的是**退出码与报告**这两条对外契约。

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestHubInitNeedsKubeconfigFlag(t *testing.T) {
	roleHome(t) // 配置目录存在，确保失败原因是"没给 --kubeconfig"而不是别的
	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	root.SetArgs([]string{"hub", "init"})

	err := root.ExecuteContext(context.Background())
	if err == nil || !isUsageErr(err) {
		t.Fatalf("没给 --kubeconfig 应当是用法错误（退出码 2），实际 %v", err)
	}
}

func TestHubInitFailureStillWritesReport(t *testing.T) {
	roleHome(t)
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "hub-init.json")

	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	root := app.NewRootCmd()
	// 指向一个不存在的 kubeconfig：推导阶段就失败，但报告必须照样落地——
	// 失败时报告才是最有用的东西（走到哪一步、改了什么）。
	root.SetArgs([]string{"hub", "init", "--kubeconfig", filepath.Join(dir, "nope.conf"),
		"--report", reportPath})

	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("kubeconfig 读不了时必须失败")
	}
	// 没包 exitcode 的错误默认就是 Failure（分类不出来绝不能被当成没事）。
	if code, _ := exitCodeOf(err); code != 1 {
		t.Fatalf("真实失败应当退 1，实际 %d: %v", code, err)
	}
	data, rerr := os.ReadFile(reportPath)
	if rerr != nil {
		t.Fatalf("失败时也必须写出报告: %v", rerr)
	}
	var rep Report
	if uerr := json.Unmarshal(data, &rep); uerr != nil {
		t.Fatalf("报告必须是合法 JSON: %v\n%s", uerr, data)
	}
	if rep.Schema != ReportSchema || rep.Kind != ReportKindHubInit {
		t.Errorf("报告的 schema/kind 不对：%q / %q", rep.Schema, rep.Kind)
	}
	if len(rep.Operations) != 1 {
		t.Fatalf("失败也要有一条 operation 记录，实际 %d 条", len(rep.Operations))
	}
	op := rep.Operations[0]
	if op.Action != ReportKindHubInit || op.Result != "failed" {
		t.Errorf("operation 应当是 hub-init/failed，实际 %q/%q", op.Action, op.Result)
	}
	if op.Reason == "" || op.StartedAt == "" || op.FinishedAt == "" {
		t.Errorf("失败记录必须带上原因与时刻：%+v", op)
	}
	if op.Operator == "" {
		t.Error("报告要能回答“这次是谁动的”，operator 不该为空")
	}
}

func TestHubInitReportStdoutSuppressesHumanOutput(t *testing.T) {
	roleHome(t)
	dir := t.TempDir()

	app := NewApp()
	var out, errOut bytes.Buffer
	app.Out = &out
	app.ErrOut = &errOut
	root := app.NewRootCmd()
	root.SetArgs([]string{"hub", "init", "--kubeconfig", filepath.Join(dir, "nope.conf"), "--report", "-"})

	if err := root.ExecuteContext(context.Background()); err == nil {
		t.Fatal("kubeconfig 读不了时必须失败")
	}
	// stdout 只能有 JSON（报告占了它，人读输出改走 stderr）。
	var rep Report
	if uerr := json.Unmarshal(out.Bytes(), &rep); uerr != nil {
		t.Fatalf("--report - 时 stdout 必须是一份干净的 JSON: %v\n%s", uerr, out.String())
	}
	if rep.Kind != ReportKindHubInit {
		t.Errorf("stdout 的报告 kind 应当是 hub-init，实际 %q", rep.Kind)
	}
	if got := errOut.String(); got == "" {
		t.Error("人读输出应当改走 stderr")
	}
}
