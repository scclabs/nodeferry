package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeAgentHome 把 agent.yaml 写到 $HOME/.nodeferry/agent.yaml 并把 HOME 指向临时目录：
// agent 的配置落点由 rolecfg 决定（全项目唯一位置），测试也走真实路径，不注入路径参数。
func writeAgentHome(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".nodeferry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// agentYAML 是一份合法的最小 agent 配置：hub 是必须项（agent 不能靠猜去连谁）。
func agentYAML(stateDir string) string {
	return "hub: 192.0.2.10:27443\nstateDir: " + stateDir + "\n"
}

// TestAgentRecoverIsReachable：`agent recover` 必须挂在 agent 下且带 --dry-run。
//
// 为什么这条值得单独钉：带外收尾是"hub 不可达"时唯一的自愈路径，它的价值全在"现场敲得出来"。
// 子命令改名/被漏注册在单测里不会红，只有真出事时才会发现——那时没有第二条路可走。
func TestAgentRecoverIsReachable(t *testing.T) {
	home := writeAgentHome(t, agentYAML(filepath.Join(t.TempDir(), "state")))

	app := NewApp()
	var out bytes.Buffer
	app.Out, app.ErrOut = &out, &out
	cmd := app.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"agent", "recover", "--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("agent recover --help must work: %v", err)
	}
	help := out.String()
	for _, want := range []string{"--dry-run", "without networking"} {
		if !strings.Contains(help, want) {
			t.Errorf("help must contain %q, got:\n%s", want, help)
		}
	}
	_ = home
}

// TestAgentRecoverNoopOnFreshNode：从没入过网的节点上跑收尾 = 什么都不做，且**明说理由**。
//
// 这里的重点不是"退出码 0"，而是"不会因为没有凭据就去清身份"：带外场景下运维手里只有这一条
// 命令，它一旦开始"顺手清理"，破坏是不可逆的。所以断言文案里必须说清是"没有可收尾的东西"。
func TestAgentRecoverNoopOnFreshNode(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	writeAgentHome(t, agentYAML(state))

	app := NewApp()
	var out bytes.Buffer
	app.Out, app.ErrOut = &out, &out
	cmd := app.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"agent", "recover", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("nothing to wrap up must not be an error: %v (output %s)", err, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "nothing to wrap up") {
		t.Errorf("should say there is nothing to wrap up, got:\n%s", got)
	}
	if !strings.Contains(got, "join credential") {
		t.Errorf("should say the reason is that there is no in-window credential locally, got:\n%s", got)
	}
	if !strings.Contains(got, "--dry-run") {
		t.Errorf("dry-run should clearly say it was not executed, got:\n%s", got)
	}
	// 进度账目录不该被建出来：dry-run 的承诺是"一个字节都不写"。
	if _, err := os.Stat(state); err == nil {
		t.Errorf("--dry-run must not create the progress ledger directory %s", state)
	}
}

// TestAgentRecoverNeedsConfig：没有 agent.yaml 时要说清"读的是哪份配置"，
// 而不是抛一句路径错误让现场去猜——带外场景下没有第二个信息源。
func TestAgentRecoverNeedsConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	app := NewApp()
	var out bytes.Buffer
	app.Out, app.ErrOut = &out, &out
	cmd := app.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"agent", "recover", "--dry-run"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("must fail when there is no config (must not guess hub and stateDir from defaults)")
	}
	if !strings.Contains(out.String(), "agent.yaml") {
		t.Errorf("error message should name the config file, got:\n%s", out.String())
	}
}
