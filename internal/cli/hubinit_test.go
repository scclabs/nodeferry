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
		t.Fatalf("missing --kubeconfig should be a usage error (exit code 2), got %v", err)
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
		t.Fatal("must fail when the kubeconfig cannot be read")
	}
	// 没包 exitcode 的错误默认就是 Failure（分类不出来绝不能被当成没事）。
	if code, _ := exitCodeOf(err); code != 1 {
		t.Fatalf("a real failure should exit 1, got %d: %v", code, err)
	}
	data, rerr := os.ReadFile(reportPath)
	if rerr != nil {
		t.Fatalf("the report must be written even on failure: %v", rerr)
	}
	var rep Report
	if uerr := json.Unmarshal(data, &rep); uerr != nil {
		t.Fatalf("the report must be valid JSON: %v\\n%s", uerr, data)
	}
	if rep.Schema != ReportSchema || rep.Kind != ReportKindHubInit {
		t.Errorf("report schema/kind is wrong: %q / %q", rep.Schema, rep.Kind)
	}
	if len(rep.Operations) != 1 {
		t.Fatalf("a failure must also have an operation record, got %d", len(rep.Operations))
	}
	op := rep.Operations[0]
	if op.Action != ReportKindHubInit || op.Result != "failed" {
		t.Errorf("operation should be hub-init/failed, got %q/%q", op.Action, op.Result)
	}
	if op.Reason == "" || op.StartedAt == "" || op.FinishedAt == "" {
		t.Errorf("the failure record must include the reason and time: %+v", op)
	}
	if op.Operator == "" {
		t.Error("the report must answer who ran it; operator must not be empty")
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
		t.Fatal("must fail when the kubeconfig cannot be read")
	}
	// stdout 只能有 JSON（报告占了它，人读输出改走 stderr）。
	var rep Report
	if uerr := json.Unmarshal(out.Bytes(), &rep); uerr != nil {
		t.Fatalf("with --report -, stdout must be clean JSON: %v\\n%s", uerr, out.String())
	}
	if rep.Kind != ReportKindHubInit {
		t.Errorf("the stdout report kind should be hub-init, got %q", rep.Kind)
	}
	if got := errOut.String(); got == "" {
		t.Error("human-readable output should go to stderr")
	}
}
