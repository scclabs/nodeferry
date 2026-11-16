package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigInitHasExactlyOneInputForm：输入只留一种（kubeconfig 位置参数）。
// 曾经存在过的 --cluster/--kubeconfig 必须已经不认——"选择太多"本身就是心智负担。
func TestConfigInitHasExactlyOneInputForm(t *testing.T) {
	for _, flag := range []string{"--cluster", "--kubeconfig", "--force", "--out"} {
		root := NewApp().NewRootCmd()
		root.SetArgs([]string{"config", "init", flag, "x"})
		err := root.Execute()
		if err == nil || !isUsageErr(err) {
			t.Fatalf("%s should no longer be accepted, got %v", flag, err)
		}
		if err != nil && !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("%s should be an unknown flag, got %v", flag, err)
		}
	}
}

// TestConfigInitRequiresKubeconfig：不给 kubeconfig 时是用法错误（退出码 2），
// 而且要在连任何集群之前就说清楚怎么用。
func TestConfigInitRequiresKubeconfig(t *testing.T) {
	root := NewApp().NewRootCmd()
	root.SetArgs([]string{"config", "init"})
	err := root.Execute()
	if err == nil || !isUsageErr(err) {
		t.Fatalf("no input should be a usage error, got %v", err)
	}
	if !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("the error must say a kubeconfig is required: %v", err)
	}
}

// TestConfigCommandIsDocumented：命令必须出现在根命令的说明里（否则用户不知道它存在）。
func TestConfigCommandIsDocumented(t *testing.T) {
	root := NewApp().NewRootCmd()
	cmd, _, err := root.Find([]string{"config", "init"})
	if err != nil {
		t.Fatalf("config init should exist: %v", err)
	}
	if cmd.Short == "" || cmd.Long == "" {
		t.Fatalf("config init is missing a description")
	}
	if !strings.HasPrefix(cmd.Use, "init <kubeconfig>") {
		t.Fatalf("the usage line should show the single input form, got %q", cmd.Use)
	}
	if !strings.Contains(root.Long, "config") {
		t.Fatalf("the root command description should list config: %s", root.Long)
	}
}

// anyClusterYAML 是一套最简合法集群：clusters 为空现在是错误（那等于还没配置），
// 因此"只关心用法错误"的测试也要给一份完整配置。
const anyClusterYAML = `
clusters:
  - name: cluster-a
    controlPlanes: [192.0.2.31]
    caFingerprint: 1111111111111111111111111111111111111111111111111111111111111111
`

// writeHomeConfig 把执行机配置写到**唯一位置**（$HOME/.nodeferry/nodeferry.yaml），
// 并把 HOME 指向临时目录：命令行没有 --config，测试也走真实路径。
func writeHomeConfig(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".nodeferry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "nodeferry.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestVersionNeedsNoConfig：version 是排查"我装的到底是哪个版本"的命令，
// 因此不能依赖配置——配置为空、甚至 $HOME 不存在（容器/systemd）都必须能跑。
func TestVersionNeedsNoConfig(t *testing.T) {
	t.Setenv("HOME", "") // 连主目录都没有：配置位置无法定位
	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	cmd := app.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version must run even without $HOME: %v", err)
	}
	if !strings.Contains(out.String(), "nodeferry") {
		t.Fatalf("version should print the version, got %q", out.String())
	}
}
