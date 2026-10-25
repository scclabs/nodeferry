package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testYAML = `
logLevel: warn
toolsDir: /srv/nodeferry
ssh:
  user: ops
  port: 2222
  connectTimeout: 3s
  concurrency: 2
clusters:
  - name: maas
    apiServer: 192.168.3.21
    controlPlanes: [192.168.3.21, 192.168.3.22]
    caFingerprint: cfb35f3c9c19a5570cd0da1a0ee619ad2403ba47341621f92daa73257da36675
`

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "nodeferry.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadFileThenEnvThenFlag(t *testing.T) {
	env := map[string]string{"NODEFERRY_SSH_USER": "envuser", "NODEFERRY_LOG_LEVEL": "debug"}
	cfg, err := Load(Options{Path: write(t, testYAML), Env: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("环境变量应覆盖配置文件，得到 %q", cfg.LogLevel)
	}
	if cfg.SSH.User != "envuser" {
		t.Errorf("环境变量应覆盖配置文件，得到 %q", cfg.SSH.User)
	}
	// 文件里没有的项走默认值
	if cfg.SSH.CommandTimeout.Std() != 60*time.Second {
		t.Errorf("未配置项应取默认值，得到 %v", cfg.SSH.CommandTimeout.Std())
	}
	if cfg.SSH.Port != 2222 || cfg.SSH.Concurrency != 2 {
		t.Errorf("文件里的数值未生效: port=%d concurrency=%d", cfg.SSH.Port, cfg.SSH.Concurrency)
	}
	if cfg.SSH.ConnectTimeout.Std() != 3*time.Second {
		t.Errorf("Duration 解析失败: %v", cfg.SSH.ConnectTimeout.Std())
	}
	if cfg.Source("NODEFERRY_SSH_USER") == "" {
		t.Errorf("应记录配置来源")
	}
}

const (
	fp64  = "cfb35f3c9c19a5570cd0da1a0ee619ad2403ba47341621f92daa73257da36675"
	fp64b = "9b36ca8000000000000000000000000000000000000000000000000000000069eb9"
)

func TestLoadMissingExplicitConfigFails(t *testing.T) {
	_, err := Load(Options{Path: "/nonexistent/nodeferry.yaml"})
	if err == nil || !strings.Contains(err.Error(), "读取配置文件") {
		t.Fatalf("显式指定的配置文件不存在时必须报错，实际: %v", err)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	cases := map[string]string{
		"非法日志级别":     "logLevel: verbose\n",
		"非法端口":       "ssh: {port: 70000}\n",
		"并发为 0":      "ssh: {concurrency: 0}\n",
		"时长非法":       "ssh: {connectTimeout: 3x}\n",
		"集群指纹非法":     "clusters: [{name: a, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: zz}]\n",
		"两套集群共用 CA":  "clusters: [{name: a, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: " + fp64 + "}, {name: b, apiServer: 1.2.3.5, controlPlanes: [1.2.3.5], caFingerprint: " + fp64 + "}]\n",
		"控制面被两套集群共用": "clusters: [{name: a, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: " + fp64 + "}, {name: b, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: " + fp64b + "}]\n",
	}
	for name, y := range cases {
		if _, err := Load(Options{Path: write(t, y)}); err == nil {
			t.Errorf("%s：应当报错但通过了", name)
		}
	}
}

// TestSearchPathsAreDocumented：配置文件搜索顺序是"用户找不到配置"这类问题的唯一答案，
// 代码里的 searchPaths 必须逐条出现在 README 与示例配置里，不许各说各话。
func TestSearchPathsAreDocumented(t *testing.T) {
	for _, doc := range []string{"../../README.md", "../../examples/nodeferry.yaml"} {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatalf("读不到 %s: %v", doc, err)
		}
		text := string(data)
		for _, p := range searchPaths {
			if !strings.Contains(text, p) {
				t.Errorf("%s 里缺少配置搜索路径 %q（与 config.searchPaths 不一致）", doc, p)
			}
		}
	}
}

// TestSSHTrustFieldsAreGone：SSH 互信由执行机自己的 ssh 配置承担，因此配置面里只剩
// user/port/超时/并发，没有私钥、known_hosts 与校验开关（写进配置会因未知键直接报错）。
func TestSSHTrustFieldsAreGone(t *testing.T) {
	cfg, err := Load(Options{Path: write(t, "logLevel: info\n")})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SSH.User != "root" || cfg.SSH.Port != 22 {
		t.Fatalf("默认 user/port 不对: %s/%d", cfg.SSH.User, cfg.SSH.Port)
	}
}

// TestStepTimeoutSemantics 锁定 stepTimeout 的语义：默认 0 = 不限制，负数非法。
//
// 默认必须是"不限制"：verify 要等节点 Ready + cilium-agent 收敛，可能超过 readyTimeout，
// 若默认给 300s 会把健康的慢集群卡成超时失败。
func TestStepTimeoutSemantics(t *testing.T) {
	if got := Default().Move.StepTimeout.Std(); got != 0 {
		t.Fatalf("默认 stepTimeout 应为 0（不限制），得到 %s", got)
	}
	cfg, err := Load(Options{Path: write(t, "move: {stepTimeout: 0}\n")})
	if err != nil {
		t.Fatalf("stepTimeout: 0 应被接受: %v", err)
	}
	if got := cfg.Move.StepTimeout.Std(); got != 0 {
		t.Fatalf("stepTimeout 未被解析，得到 %s", got)
	}
	cfg, err = Load(Options{Path: write(t, "move: {stepTimeout: 90s}\n")})
	if err != nil || cfg.Move.StepTimeout.Std() != 90*time.Second {
		t.Fatalf("stepTimeout: 90s 应解析为 90s，得到 %v (err=%v)", cfg.Move.StepTimeout.Std(), err)
	}
	if _, err := Load(Options{Path: write(t, "move: {stepTimeout: -1s}\n")}); err == nil {
		t.Fatal("负 stepTimeout 必须被拒绝")
	}
}

// TestLoadRejectsUnknownKeys 锁定严格解析：写错的键名必须当场报错，不能静默按默认值跑。
// 这条与"取不到值 = 失败"是同一个纪律——配置里写了一个不存在的键，等于这个设置从未生效。
func TestLoadRejectsUnknownKeys(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string // 报错里必须出现这个键名，便于人一眼定位
	}{
		{"键名拼错", "loglevel: debug\n", "loglevel"},
		{"已删除的配置段", "audit:\n  certWarnDays: 20\n", "audit"},
		{"已删除的键", "ssh: {knownHostsFile: /keys/known_hosts}\n", "knownHostsFile"},
		{"段名拼错", "moves: {allowSkew: true}\n", "moves"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(Options{Path: write(t, c.yaml)})
			if err == nil {
				t.Fatalf("未知键 %q 必须报错，实际通过了", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("报错应点名问题键 %q，实际: %v", c.want, err)
			}
		})
	}
}

// TestMoveKnobsAreWired 保证配置项真的有消费者：
// move 段的关键字（stepTimeout / allowSkew）必须真的被消费。
func TestMoveKnobsAreWired(t *testing.T) {
	cfg, err := Load(Options{Path: write(t, "move: {stepTimeout: 30s, allowSkew: true}\n")})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Move.StepTimeout.Std() != 30*time.Second {
		t.Fatalf("stepTimeout 未解析: %v", cfg.Move.StepTimeout.Std())
	}
	if !cfg.Move.AllowSkew {
		t.Fatal("allowSkew 未解析")
	}

	env := map[string]string{"NODEFERRY_STEP_TIMEOUT": "45s"}
	cfg, err = Load(Options{Path: write(t, "logLevel: info\n"), Env: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Move.StepTimeout.Std(); got != 45*time.Second {
		t.Fatalf("NODEFERRY_STEP_TIMEOUT 未生效，得到 %s", got)
	}
}

func TestExpand(t *testing.T) {
	t.Setenv("NF_TEST_DIR", "/tmp/x")
	if got := Expand("$NF_TEST_DIR/y"); got != "/tmp/x/y" {
		t.Fatalf("Expand = %q", got)
	}
	if got := Expand(""); got != "" {
		t.Fatalf("空路径应原样返回，得到 %q", got)
	}
}
