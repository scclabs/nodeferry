package rolecfg_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// home 把 $HOME 指向一个临时目录，于是 ~/.nodeferry 下的落点是可控的。
// 测试必须能造"配置文件不存在"与"放错了键"两种现场，否则「按角色取子集」这条没法验证。
func home(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("failed to create directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write file %s: %v", path, err)
	}
}

func TestPathsAreUnderNodeferryDir(t *testing.T) {
	dir := home(t)
	want := filepath.Join(dir, ".nodeferry")

	cases := []struct {
		name string
		got  func() (string, error)
		want string
	}{
		{"nodeferry.yaml", rolecfg.HubPath, filepath.Join(want, "nodeferry.yaml")},
		{"agent.yaml", rolecfg.AgentPath, filepath.Join(want, "agent.yaml")},
		{"hub.sock", rolecfg.SocketPath, filepath.Join(want, "hub.sock")},
		{"state", rolecfg.StateDir, filepath.Join(want, "state")},
		{"pki", rolecfg.PKIDir, filepath.Join(want, "pki")},
		{"enroll.yaml", rolecfg.EnrollPath, filepath.Join(want, "enroll.yaml")},
		{"kubeconfig", rolecfg.KubeconfigDir, filepath.Join(want, "kubeconfig")},
	}
	for _, tc := range cases {
		got, err := tc.got()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}

	kc, err := rolecfg.KubeconfigPath("cluster-a")
	if err != nil {
		t.Fatalf("KubeconfigPath: %v", err)
	}
	if kc != filepath.Join(want, "kubeconfig", "cluster-a.conf") {
		t.Errorf("KubeconfigPath = %q, want %q", kc, filepath.Join(want, "kubeconfig", "cluster-a.conf"))
	}
}

func TestKubeconfigPathRejectsUnsafeClusterName(t *testing.T) {
	home(t)
	// 集群名会变成文件名：带分隔符的名字能把登记凭据写到目录树之外，
	// 而"哪个集群的凭据"必须能从约定里读出来（契约 §5.2）。
	for _, name := range []string{"", "  ", "../cluster-a", "a/b", `a\b`, ".."} {
		if got, err := rolecfg.KubeconfigPath(name); err == nil {
			t.Errorf("cluster name %q should be rejected, got %q", name, got)
		}
	}
}

func TestExpand(t *testing.T) {
	dir := home(t)
	t.Setenv("NODEFERRY_TEST_DIR", "/tmp/nd-test")
	cases := []struct{ in, want string }{
		{"~/pki/ca.crt", filepath.Join(dir, "pki/ca.crt")},
		{"~", dir},
		{"/abs/path", "/abs/path"},
		{"$NODEFERRY_TEST_DIR/ca.crt", "/tmp/nd-test/ca.crt"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := rolecfg.Expand(tc.in); got != tc.want {
			t.Errorf("Expand(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDurationParsesHumanReadableAndSeconds(t *testing.T) {
	type cfg struct {
		Timeout rolecfg.Duration `yaml:"timeout"`
	}
	cases := []struct {
		yaml string
		want string
	}{
		{"timeout: 30s", "30s"},
		{"timeout: 2m", "2m0s"},
		{"timeout: 1h", "1h0m0s"},
		{"timeout: 15", "15s"}, // 纯数字按秒解释
		{"timeout: 0", "0s"},
	}
	for _, tc := range cases {
		var c cfg
		if err := yamlUnmarshal(t, tc.yaml, &c); err != nil {
			t.Fatalf("%q failed to parse: %v", tc.yaml, err)
		}
		if got := c.Timeout.String(); got != tc.want {
			t.Errorf("%q → %s, want %s", tc.yaml, got, tc.want)
		}
	}

	var c cfg
	if err := yamlUnmarshal(t, "timeout: half-hour", &c); err == nil {
		t.Error("an invalid duration must be an error, not silently treated as 0")
	}
	if err := yamlUnmarshal(t, "timeout: [30s]", &c); err == nil {
		t.Error("an invalid type must be an error")
	}
}

func TestLogValidateAndEnvOverride(t *testing.T) {
	for _, ok := range []rolecfg.Log{{Level: "debug", Format: "text"}, {Level: "error", Format: "json"}} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v should be valid: %v", ok, err)
		}
	}
	for _, bad := range []rolecfg.Log{{Level: "trace", Format: "text"}, {Level: "info", Format: "logfmt"}} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%+v should be invalid", bad)
		}
	}

	home(t)
	writeFile(t, mustPath(t, rolecfg.HubPath), "log:\n  level: warn\n  format: text\n")
	env := map[string]string{rolecfg.EnvLogLevel: "debug", rolecfg.EnvLogFormat: "json"}
	got, err := rolecfg.LoadHubClient(rolecfg.Options{Env: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatalf("LoadHubClient: %v", err)
	}
	// 环境变量 > 文件：排障时临时改一下不该还要去改文件。
	if got.Config.Log.Level != "debug" || got.Config.Log.Format != "json" {
		t.Errorf("environment variables did not override the file: %+v", got.Config.Log)
	}
}

func TestLogLoggerIsUniform(t *testing.T) {
	var buf bytes.Buffer
	log := rolecfg.Log{Level: "info", Format: "json"}
	log.Logger(&buf).Info("starting", "node", "gpu-a1")
	out := buf.String()
	if !strings.Contains(out, `"msg"`) || !strings.Contains(out, "gpu-a1") {
		t.Errorf("json log is missing structured fields: %q", out)
	}

	buf.Reset()
	text := rolecfg.Log{Level: "info", Format: "text"}
	text.Logger(&buf).Info("starting", "node", "gpu-a1")
	if out := buf.String(); !strings.Contains(out, "msg=") || strings.Contains(out, "{") {
		t.Errorf("text log format is wrong: %q", out)
	}
}

func TestEachFileReadsOnlyItsOwnKeys(t *testing.T) {
	home(t)

	// 把执行机的键写进 agent.yaml：这是两个文件最典型的串味方式。
	agentPath := mustPath(t, rolecfg.AgentPath)
	writeFile(t, agentPath, "listen:\n  address: 192.0.2.10\n  port: 27443\n")
	_, err := rolecfg.LoadAgent(rolecfg.Options{})
	if err == nil {
		t.Fatal("the hub key in agent.yaml must be an error: silently ignoring it would make per-role subsets meaningless")
	}
	if !strings.Contains(err.Error(), "listen") || !strings.Contains(err.Error(), "agent") {
		t.Errorf("the error should name the misspelled key and the role, got: %v", err)
	}

	// 反向串味同样必须报错：把 agent 的键写进执行机配置。
	writeFile(t, mustPath(t, rolecfg.HubPath), "heartbeat: 30s\n")
	if _, err := rolecfg.LoadHub(rolecfg.Options{}); err == nil {
		t.Fatal("the agent key in nodeferry.yaml must be an error")
	}

	// 纯写错一个键名（拼写错误）也必须报错，而不是用默认值继续跑。
	writeFile(t, mustPath(t, rolecfg.HubPath), "sokcet: ~/.nodeferry/hub.sock\n")
	if _, err := rolecfg.LoadHubClient(rolecfg.Options{}); err == nil {
		t.Fatal("a misspelled key must be an error")
	}

	// move 的设置现在住在执行机配置的 move: 子段里——它必须合法（不再算"串味"）。
	writeFile(t, mustPath(t, rolecfg.HubPath), "move:\n  timeout: 30m\n")
	client, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		t.Fatalf("the move: section of nodeferry.yaml should be valid: %v", err)
	}
	if client.Config.Move.Timeout.Std() != 30*time.Minute {
		t.Errorf("move.timeout = %s, want 30m", client.Config.Move.Timeout)
	}

	// 超时太小同样是错的：1ms 只会让每次调用都失败（要么不写 = 不限制）。
	writeFile(t, mustPath(t, rolecfg.HubPath), "move:\n  timeout: 1ms\n")
	if _, err := rolecfg.LoadHubClient(rolecfg.Options{}); err == nil {
		t.Fatal("a too-small move.timeout must be an error")
	}
}

func TestExplicitPathMustExistButDefaultMayNot(t *testing.T) {
	dir := home(t)

	// 显式指定的路径不存在 = 写错了，必须报错（否则会静默用默认值跑起来）。
	if _, err := rolecfg.LoadHubClient(rolecfg.Options{Path: filepath.Join(dir, "nope.yaml")}); err == nil {
		t.Fatal("a missing explicit path must be an error")
	}

	// 默认落点不存在是正常的：还没生成配置的机器上，命令要能给出该写哪个文件。
	got, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		t.Fatalf("a missing default location should not be an error: %v", err)
	}
	if got.Exists {
		t.Error("Exists should be false")
	}
	if got.Config.Socket != mustPath(t, rolecfg.SocketPath) {
		t.Errorf("with the file missing the default socket should be used, got %q", got.Config.Socket)
	}
	if !strings.Contains(rolecfg.MissingHint(got.Path), "config init") {
		t.Errorf("the missing-file hint should tell the user what to do: %q", rolecfg.MissingHint(got.Path))
	}
}

func TestPathsNeedHome(t *testing.T) {
	t.Setenv("HOME", "")
	if _, err := rolecfg.Dir(); err == nil {
		t.Error("without $HOME an error must be returned: the config location cannot be guessed")
	}
}

// mustPath 让测试里的"默认落点"断言与实现同源（不各自拼一遍路径）。
func mustPath(t *testing.T, f func() (string, error)) string {
	t.Helper()
	p, err := f()
	if err != nil {
		t.Fatalf("failed to get the default path: %v", err)
	}
	return p
}

// 秒数超出 time.Duration（int64 纳秒）能表示的范围时必须报错。此前它会静默回绕：
// limits.cooldown: 18446744074 被读成约 0.29 秒，冷却护栏等于失效。
func TestDurationRejectsSecondsOverflow(t *testing.T) {
	type cfg struct {
		Timeout rolecfg.Duration `yaml:"timeout"`
	}
	for _, in := range []string{"18446744074", "9223372037", "-9223372037"} {
		var c cfg
		err := yamlUnmarshal(t, "timeout: "+in, &c)
		if err == nil {
			t.Errorf("timeout: %s must be an error, got %s (the value wrapped around silently)", in, c.Timeout)
			continue
		}
		if !strings.Contains(err.Error(), "9223372036") || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("timeout: %s: the error should name the line and the limit, got: %v", in, err)
		}
	}

	// 上限本身与未溢出的负数仍是合法值：判据偏一位会误伤合法配置，既有行为不变。
	for _, tc := range []struct {
		in   string
		want time.Duration
	}{
		{"9223372036", 9223372036 * time.Second},
		{"-9223372036", -9223372036 * time.Second},
		{"-5", -5 * time.Second},
	} {
		var c cfg
		if err := yamlUnmarshal(t, "timeout: "+tc.in, &c); err != nil {
			t.Errorf("timeout: %s must still parse: %v", tc.in, err)
			continue
		}
		if c.Timeout.Std() != tc.want {
			t.Errorf("timeout: %s = %s, want %s", tc.in, c.Timeout, tc.want)
		}
	}
}

// 每一个用 Duration 的字段都必须受同样的保护（它们共用一个类型）。
func TestEveryDurationFieldRejectsOverflow(t *testing.T) {
	home(t)
	hubPath := mustPath(t, rolecfg.HubPath)
	agentPath := mustPath(t, rolecfg.AgentPath)

	writeFile(t, hubPath, "limits:\n  cooldown: 18446744074\n")
	if _, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true}); err == nil {
		t.Error("limits.cooldown overflow must be an error")
	}
	// 18446744077 回绕后是约 3.29 秒，能通过既有的下限校验：只有溢出判断能挡住它。
	writeFile(t, hubPath, "move:\n  timeout: 18446744077\n")
	if _, err := rolecfg.LoadHubClient(rolecfg.Options{}); err == nil {
		t.Error("move.timeout overflow must be an error")
	}
	writeFile(t, hubPath, "schedule:\n  evaluateInterval: 18446744074\n")
	if _, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true}); err == nil {
		t.Error("schedule.evaluateInterval overflow must be an error")
	}
	writeFile(t, agentPath, "heartbeat: 18446744074\n")
	if _, err := rolecfg.LoadAgent(rolecfg.Options{SkipValidate: true}); err == nil {
		t.Error("heartbeat overflow must be an error")
	}
}

// 第二份 YAML 文档此前会被整段静默忽略（只解码了一次），与"严格解析"的承诺不符。
// 只有一份文档、以及末尾单独的 `---`（空文档，不含内容）必须仍然合法。
func TestConfigFileRejectsSecondDocument(t *testing.T) {
	home(t)
	path := mustPath(t, rolecfg.HubPath)
	const first = "move:\n  timeout: 30m\n"

	for _, second := range []string{"---\nextra: true\n", "---\nmove:\n  timeout: 1h\n", "---\n: [\n"} {
		writeFile(t, path, first+second)
		if _, err := rolecfg.LoadHubClient(rolecfg.Options{}); err == nil {
			t.Errorf("a second document %q must be an error: it would be silently ignored", second)
		} else if !strings.Contains(err.Error(), "exactly one YAML document") {
			t.Errorf("the error should say only one YAML document is allowed, got: %v", err)
		}
	}

	for _, doc := range []string{first, first + "---\n", first + "---", first + "# 注释\n", first + "---\n# 只有注释\n", "---\n" + first} {
		writeFile(t, path, doc)
		got, err := rolecfg.LoadHubClient(rolecfg.Options{})
		if err != nil {
			t.Errorf("%q must still load: %v", doc, err)
			continue
		}
		if got.Config.Move.Timeout.Std() != 30*time.Minute {
			t.Errorf("%q: move.timeout = %s, want 30m", doc, got.Config.Move.Timeout)
		}
	}

	// agent 角色走同一条读取路径，也要守住。
	writeFile(t, mustPath(t, rolecfg.AgentPath), "heartbeat: 30s\n---\nhub: 192.0.2.10:27443\n")
	if _, err := rolecfg.LoadAgent(rolecfg.Options{SkipValidate: true}); err == nil {
		t.Error("a second document in agent.yaml must be an error")
	}
}

// 配置文件超过 1 MiB 必须拒绝（此前 os.ReadFile 没有上限）；恰好 1 MiB 仍然合法。
func TestConfigFileSizeLimit(t *testing.T) {
	home(t)
	path := mustPath(t, rolecfg.HubPath)
	const (
		limit = 1 << 20
		body  = "move:\n  timeout: 30m\n#"
	)
	padTo := func(n int) string { return body + strings.Repeat("x", n-len(body)-1) + "\n" }

	writeFile(t, path, padTo(limit))
	if _, err := rolecfg.LoadHubClient(rolecfg.Options{}); err != nil {
		t.Fatalf("a file of exactly the limit must still load: %v", err)
	}

	writeFile(t, path, padTo(limit+1))
	_, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err == nil {
		t.Fatal("a config file larger than 1 MiB must be rejected")
	}
	if !strings.Contains(err.Error(), "1048576") {
		t.Errorf("the error should state the limit in bytes, got: %v", err)
	}
}
