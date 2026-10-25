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
			t.Fatalf("%s 不该再被接受，实际 %v", flag, err)
		}
		if err != nil && !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("%s 应当是 unknown flag，实际 %v", flag, err)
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
		t.Fatalf("没有输入应当是用法错误，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("报错要说清需要 kubeconfig：%v", err)
	}
}

// TestWriteConfigFileNeverClobbers：默认不覆盖已存在的文件（那可能是别人正在用的配置）。
func TestWriteConfigFileNeverClobbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodeferry.yaml")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := writeConfigFile(path, "new")
	if err == nil {
		t.Fatal("已存在时应拒绝")
	}
	if !strings.Contains(err.Error(), "删掉") {
		t.Fatalf("报错要说清怎么办：%v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "old" {
		t.Fatalf("文件被改动了: %q", got)
	}
	// 换个路径就能写
	other := filepath.Join(t.TempDir(), "nodeferry.yaml")
	if err := writeConfigFile(other, "new"); err != nil {
		t.Fatalf("新路径应当能写: %v", err)
	}
	if got, _ := os.ReadFile(other); string(got) != "new" {
		t.Fatalf("内容不对: %q", got)
	}
}

// TestConfigCommandIsDocumented：命令必须出现在根命令的说明里（否则用户不知道它存在）。
func TestConfigCommandIsDocumented(t *testing.T) {
	root := NewApp().NewRootCmd()
	cmd, _, err := root.Find([]string{"config", "init"})
	if err != nil {
		t.Fatalf("config init 应当存在: %v", err)
	}
	if cmd.Short == "" || cmd.Long == "" {
		t.Fatalf("config init 缺少说明")
	}
	if !strings.HasPrefix(cmd.Use, "init <kubeconfig>") {
		t.Fatalf("用法行应当体现唯一的输入形式，实际 %q", cmd.Use)
	}
	if !strings.Contains(root.Long, "config") {
		t.Fatalf("根命令说明里应列出 config：%s", root.Long)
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

// writeHomeConfig 把配置写到**唯一位置**（$HOME/.config/nodeferry/config.yaml），
// 并把 HOME 指向临时目录：命令行已经没有 --config 了，测试也走真实路径。
func writeHomeConfig(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "nodeferry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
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
		t.Fatalf("没有 $HOME 时 version 也必须能跑: %v", err)
	}
	if !strings.Contains(out.String(), "nodeferry") {
		t.Fatalf("version 应当打印版本，实际 %q", out.String())
	}
}
