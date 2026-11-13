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
clusters:
  - name: cluster-b
    apiServer: 192.0.2.21
    controlPlanes: [192.0.2.21, 192.0.2.22]
    caFingerprint: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`

// anyCluster 是"最简合法集群"：0.3.0 起 clusters 为空是**错误**（那等于还没配置，
// 报错会直接告诉你先跑 config init），因此只测解析/合并的用例也要带上一套。
const anyCluster = `
clusters:
  - name: cluster-a
    controlPlanes: [192.0.2.31]
    caFingerprint: 1111111111111111111111111111111111111111111111111111111111111111
`

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "nodeferry.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestConfigPathIsTheOnlyLocation：配置只有一个位置，没有搜索顺序、没有环境变量、没有 --config。
// 这个测试阻止"再顺手加一个搜索路径"——每多一个位置，就多一类"我改的那份为什么没生效"。
func TestConfigPathIsTheOnlyLocation(t *testing.T) {
	if len(searchPaths) != 1 || searchPaths[0] != "~/.nodeferry/config.yaml" {
		t.Fatalf("配置位置应当唯一且为 ~/.nodeferry/config.yaml，实际 %v", searchPaths)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	got, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".nodeferry", "config.yaml"); got != want {
		t.Fatalf("ConfigPath() = %q，期望 %q", got, want)
	}
}

// TestMissingConfigSaysWhatToDo：还没有配置文件时，报错要把"位置"和"下一步命令"一起说清楚。
func TestMissingConfigSaysWhatToDo(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // 干净的 HOME：默认位置没有文件
	_, err := Load(Options{})
	if err == nil {
		t.Fatal("没有集群应当报错")
	}
	for _, want := range []string{"config init", "~/.nodeferry/config.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("报错里应当出现 %q：%v", want, err)
		}
	}
}

// TestOnlyCanonicalConfigIsRead：NODEFERRY_CONFIG 这类"第二个位置"已经删除，
// 放在别处的文件不会被读到（避免"环境变量指向的配置其实没生效"的错觉）。
func TestOnlyCanonicalConfigIsRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".nodeferry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 唯一位置放一份 logLevel: warn 的合法配置
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("logLevel: warn\n"+anyCluster), 0o600); err != nil {
		t.Fatal(err)
	}
	// 别处再放一份 logLevel: error，并通过历史环境变量指向它
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.yaml")
	if err := os.WriteFile(elsewhere, []byte("logLevel: error\n"+anyCluster), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Options{Env: func(k string) string {
		if k == "NODEFERRY_CONFIG" {
			return elsewhere
		}
		return ""
	}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != "warn" {
		t.Fatalf("应当只读 ~/.nodeferry/config.yaml，得到 logLevel=%q", cfg.LogLevel)
	}
}

// TestMinimalConfigIsOnlyClusters 锁定"必须写的只有 clusters"：其余项都有可用的默认值。
func TestMinimalConfigIsOnlyClusters(t *testing.T) {
	minimal := `
clusters:
  - name: cluster-a
    controlPlanes: [192.0.2.31, 192.0.2.32]
    caFingerprint: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  - name: cluster-b
    controlPlanes: [192.0.2.21]
    caFingerprint: fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210
`
	cfg, err := Load(Options{Path: write(t, minimal), Env: func(string) string { return "" }})
	if err != nil {
		t.Fatalf("最小配置应当能直接加载: %v", err)
	}
	if cfg.SSH.User != "root" || cfg.SSH.Port != 22 {
		t.Errorf("ssh 默认值应可用（root/22），得到 %q/%d", cfg.SSH.User, cfg.SSH.Port)
	}
	if cfg.ToolsDir == "" || cfg.Move.ReadyTimeout.Std() <= 0 {
		t.Errorf("默认值缺失: toolsDir=%q readyTimeout=%v", cfg.ToolsDir, cfg.Move.ReadyTimeout.Std())
	}
	// apiServer 没写：应取该集群控制面列表的第一个
	a, err := cfg.Registry()
	if err != nil {
		t.Fatalf("Registry: %v", err)
	}
	if c, err := a.Get("cluster-a"); err != nil || c.APIServer != "192.0.2.31" {
		t.Errorf("apiServer 缺省应取 controlPlanes[0]，得到 %#v (%v)", c, err)
	}
}

// TestSSHUserAndPortCanDeferToSSHConfig：user 留空 / port=0 = 不传 -l/-p，交给执行机的 ~/.ssh/config。
func TestSSHUserAndPortCanDeferToSSHConfig(t *testing.T) {
	yaml := `
ssh: {user: "", port: 0}
clusters:
  - name: cluster-a
    controlPlanes: [192.0.2.31]
    caFingerprint: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
`
	cfg, err := Load(Options{Path: write(t, yaml), Env: func(string) string { return "" }})
	if err != nil {
		t.Fatalf("留空 user / port=0 应当合法: %v", err)
	}
	if cfg.SSH.User != "" || cfg.SSH.Port != 0 {
		t.Errorf("应保持「交给 ssh 配置」的取值，得到 %q/%d", cfg.SSH.User, cfg.SSH.Port)
	}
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
	if cfg.SSH.Port != 2222 {
		t.Errorf("文件里的数值未生效: port=%d", cfg.SSH.Port)
	}
	if cfg.SSH.ConnectTimeout.Std() != 3*time.Second {
		t.Errorf("Duration 解析失败: %v", cfg.SSH.ConnectTimeout.Std())
	}
	if cfg.Source("NODEFERRY_SSH_USER") == "" {
		t.Errorf("应记录配置来源")
	}
}

const (
	fp64  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	fp64b = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestLoadMissingExplicitConfigFails(t *testing.T) {
	_, err := Load(Options{Path: "/nonexistent/nodeferry.yaml"})
	if err == nil || !strings.Contains(err.Error(), "读取配置文件") {
		t.Fatalf("显式指定的配置文件不存在时必须报错，实际: %v", err)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	cases := map[string]string{
		"非法日志级别": "logLevel: verbose\n",
		"非法端口":   "ssh: {port: 70000}\n",

		"时长非法":          "ssh: {connectTimeout: 3x}\n",
		"toolsDir 相对路径": "toolsDir: tools\n", // 相对路径会在各主机上落到不同位置
		"集群指纹非法":        "clusters: [{name: a, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: zz}]\n",
		"两套集群共用 CA":     "clusters: [{name: a, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: " + fp64 + "}, {name: b, apiServer: 1.2.3.5, controlPlanes: [1.2.3.5], caFingerprint: " + fp64 + "}]\n",
		"控制面被两套集群共用":    "clusters: [{name: a, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: " + fp64 + "}, {name: b, apiServer: 1.2.3.4, controlPlanes: [1.2.3.4], caFingerprint: " + fp64b + "}]\n",
	}
	for name, y := range cases {
		if _, err := Load(Options{Path: write(t, y)}); err == nil {
			t.Errorf("%s：应当报错但通过了", name)
		}
	}
}

// TestSearchPathsAreDocumented：配置位置是"用户找不到配置"这类问题的唯一答案，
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
	cfg, err := Load(Options{Path: write(t, "logLevel: info\n"+anyCluster)})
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
	cfg, err := Load(Options{Path: write(t, "move: {stepTimeout: 0}\n"+anyCluster)})
	if err != nil {
		t.Fatalf("stepTimeout: 0 应被接受: %v", err)
	}
	if got := cfg.Move.StepTimeout.Std(); got != 0 {
		t.Fatalf("stepTimeout 未被解析，得到 %s", got)
	}
	cfg, err = Load(Options{Path: write(t, "move: {stepTimeout: 90s}\n"+anyCluster)})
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
	cfg, err := Load(Options{Path: write(t, "move: {stepTimeout: 30s, allowSkew: true}\n"+anyCluster)})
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
	cfg, err = Load(Options{Path: write(t, "logLevel: info\n"+anyCluster), Env: func(k string) string { return env[k] }})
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

// TestToolsDirDefaultIsUnderNodeferry：远端工作目录的默认值必须符合项目约定
// （工具相关的东西都收在 `~/.nodeferry/` 下），而且它只在文档里写对是不够的——
// 运维是照着 README/示例找文件的，两边必须一致。
func TestToolsDirDefaultIsUnderNodeferry(t *testing.T) {
	def := Default().ToolsDir
	if def != "~/.nodeferry/tools" {
		t.Fatalf("toolsDir 默认值 = %q，期望 ~/.nodeferry/tools", def)
	}
	// 默认值本身必须过校验（否则 `config init` 生成的配置一加载就报错）。
	if err := Default().ValidateShape(); err != nil {
		t.Errorf("默认配置应当通过形态校验: %v", err)
	}
	for _, doc := range []string{"../../README.md", "../../examples/nodeferry.yaml", "../../docs/runbook.md"} {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatalf("读不到 %s: %v", doc, err)
		}
		if !strings.Contains(string(data), def) {
			t.Errorf("%s 里没有出现默认工作目录 %q（代码与文档必须一致）", doc, def)
		}
	}
}

// TestToolsDirShape：只允许绝对路径或 `~/` 开头。
//
// `~` 的展开是**每台主机自己的事**（见 internal/move/toolsdir.go），配置层既不展开也不猜；
// 但相对路径必须在这里就拒掉——同一份配置在节点与目标控制面上会落到不同目录。
func TestToolsDirShape(t *testing.T) {
	ok := []string{"~/.nodeferry/tools", "~", "/root/tools", "/srv/nodeferry"}
	for _, dir := range ok {
		c := Default()
		c.ToolsDir = dir
		if err := c.ValidateShape(); err != nil {
			t.Errorf("toolsDir %q 应当合法: %v", dir, err)
		}
	}
	bad := []string{"", "   ", "tools", "./tools", "tools/sub"}
	for _, dir := range bad {
		c := Default()
		c.ToolsDir = dir
		if err := c.ValidateShape(); err == nil {
			t.Errorf("toolsDir %q 应当被拒绝", dir)
		}
	}
}

// TestExampleConfigIsLoadable：示例文件的抬头写着“cp examples/nodeferry.yaml ~/.nodeferry/config.yaml
// 后按实际环境修改”——那它至少得能被**真实加载器**接受，否则照抄的第一步就报错。
//
// 真机上就踩过：cluster-a 的 caFingerprint 手抄时少了一位（63 位），而从 0.3.1 一直没人发现，
// 直到有人真去 cp。指纹是“这台机器属于哪套集群”的唯一判据，形状全靠校验拦——
// 所以这里直接让示例过一遍完整校验（含集群、地址、指纹、可选段）。
func TestExampleConfigIsLoadable(t *testing.T) {
	// Env 传空函数：本机环境变量不能影响这份“照抄即可用”的断言。
	if _, err := Load(Options{Path: "../../examples/nodeferry.yaml", Env: func(string) string { return "" }}); err != nil {
		t.Fatalf("examples/nodeferry.yaml 应当是一份合法配置（照抄即可用）: %v", err)
	}
}

// TestMoveConcurrencyShape 钉住配置里的并发度区间。
//
// 上限不是"性能建议"而是安全边界：它直接等于**最坏情况下同时处于不可逆窗口的机器数**，
// 写成 101 的后果是 101 台一起停在 limbo——所以在这里就拒，而不是运行的时候静默钳值。
func TestMoveConcurrencyShape(t *testing.T) {
	for _, n := range []int{1, DefaultConcurrency, MaxConcurrency} {
		c := Default()
		c.Move.Concurrency = n
		if err := c.ValidateShape(); err != nil {
			t.Errorf("move.concurrency = %d 应当合法: %v", n, err)
		}
	}
	for _, n := range []int{0, -1, MaxConcurrency + 1, 1000} {
		c := Default()
		c.Move.Concurrency = n
		err := c.ValidateShape()
		if err == nil {
			t.Errorf("move.concurrency = %d 应当被拒绝", n)
			continue
		}
		if !strings.Contains(err.Error(), "concurrency") {
			t.Errorf("报错要指名 move.concurrency，实际 %v", err)
		}
	}
}
