package rolecfg_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写文件 %s 失败: %v", path, err)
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
		{"hub.yaml", rolecfg.HubPath, filepath.Join(want, "hub.yaml")},
		{"agent.yaml", rolecfg.AgentPath, filepath.Join(want, "agent.yaml")},
		{"move.yaml", rolecfg.MovePath, filepath.Join(want, "move.yaml")},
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
			t.Errorf("%s = %q，期望 %q", tc.name, got, tc.want)
		}
	}

	kc, err := rolecfg.KubeconfigPath("cluster-a")
	if err != nil {
		t.Fatalf("KubeconfigPath: %v", err)
	}
	if kc != filepath.Join(want, "kubeconfig", "cluster-a.conf") {
		t.Errorf("KubeconfigPath = %q，期望 %q", kc, filepath.Join(want, "kubeconfig", "cluster-a.conf"))
	}
}

func TestKubeconfigPathRejectsUnsafeClusterName(t *testing.T) {
	home(t)
	// 集群名会变成文件名：带分隔符的名字能把登记凭据写到目录树之外，
	// 而"哪个集群的凭据"必须能从约定里读出来（契约 §5.2）。
	for _, name := range []string{"", "  ", "../cluster-a", "a/b", `a\b`, ".."} {
		if got, err := rolecfg.KubeconfigPath(name); err == nil {
			t.Errorf("集群名 %q 应当被拒绝，却得到 %q", name, got)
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
			t.Errorf("Expand(%q) = %q，期望 %q", tc.in, got, tc.want)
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
			t.Fatalf("%q 解析失败: %v", tc.yaml, err)
		}
		if got := c.Timeout.String(); got != tc.want {
			t.Errorf("%q → %s，期望 %s", tc.yaml, got, tc.want)
		}
	}

	var c cfg
	if err := yamlUnmarshal(t, "timeout: 半小时", &c); err == nil {
		t.Error("非法时长必须报错，而不是静默当成 0")
	}
	if err := yamlUnmarshal(t, "timeout: [30s]", &c); err == nil {
		t.Error("非法类型必须报错")
	}
}

func TestLogValidateAndEnvOverride(t *testing.T) {
	for _, ok := range []rolecfg.Log{{Level: "debug", Format: "text"}, {Level: "error", Format: "json"}} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v 应当合法: %v", ok, err)
		}
	}
	for _, bad := range []rolecfg.Log{{Level: "trace", Format: "text"}, {Level: "info", Format: "logfmt"}} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%+v 应当非法", bad)
		}
	}

	home(t)
	writeFile(t, mustPath(t, rolecfg.MovePath), "log:\n  level: warn\n  format: text\n")
	env := map[string]string{rolecfg.EnvLogLevel: "debug", rolecfg.EnvLogFormat: "json"}
	got, err := rolecfg.LoadMove(rolecfg.Options{Env: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatalf("LoadMove: %v", err)
	}
	// 环境变量 > 文件：排障时临时改一下不该还要去改文件。
	if got.Config.Log.Level != "debug" || got.Config.Log.Format != "json" {
		t.Errorf("环境变量没有压过文件: %+v", got.Config.Log)
	}
}

func TestLogLoggerIsUniform(t *testing.T) {
	var buf bytes.Buffer
	log := rolecfg.Log{Level: "info", Format: "json"}
	log.Logger(&buf).Info("开始执行", "node", "gpu-a1")
	out := buf.String()
	if !strings.Contains(out, `"msg"`) || !strings.Contains(out, "gpu-a1") {
		t.Errorf("json 日志缺少结构化字段: %q", out)
	}

	buf.Reset()
	text := rolecfg.Log{Level: "info", Format: "text"}
	text.Logger(&buf).Info("开始执行", "node", "gpu-a1")
	if out := buf.String(); !strings.Contains(out, "msg=") || strings.Contains(out, "{") {
		t.Errorf("text 日志格式不对: %q", out)
	}
}

func TestEachRoleReadsOnlyItsOwnKeys(t *testing.T) {
	home(t)

	// 把 hub 的键写进 agent.yaml：这是三个角色最典型的串味方式。
	agentPath := mustPath(t, rolecfg.AgentPath)
	writeFile(t, agentPath, "listen:\n  address: 192.0.2.10\n  port: 27443\n")
	_, err := rolecfg.LoadAgent(rolecfg.Options{})
	if err == nil {
		t.Fatal("agent.yaml 里的 hub 键必须报错：静默忽略会让「按角色取子集」名存实亡")
	}
	if !strings.Contains(err.Error(), "listen") || !strings.Contains(err.Error(), "agent") {
		t.Errorf("报错应当指出写错的键与角色，实际: %v", err)
	}

	// 把 move 的键写进 hub.yaml：同样必须报错。
	writeFile(t, mustPath(t, rolecfg.HubPath), "socket: ~/.nodeferry/hub.sock\n")
	if _, err := rolecfg.LoadHub(rolecfg.Options{}); err == nil {
		t.Fatal("hub.yaml 里的 move 键必须报错")
	}

	// 纯写错一个键名（拼写错误）也必须报错，而不是用默认值继续跑。
	writeFile(t, mustPath(t, rolecfg.MovePath), "sokcet: ~/.nodeferry/hub.sock\n")
	if _, err := rolecfg.LoadMove(rolecfg.Options{}); err == nil {
		t.Fatal("拼错的键必须报错")
	}
}

func TestExplicitPathMustExistButDefaultMayNot(t *testing.T) {
	dir := home(t)

	// 显式指定的路径不存在 = 写错了，必须报错（否则会静默用默认值跑起来）。
	if _, err := rolecfg.LoadMove(rolecfg.Options{Path: filepath.Join(dir, "nope.yaml")}); err == nil {
		t.Fatal("显式路径不存在时必须报错")
	}

	// 默认落点不存在是正常的：还没生成配置的机器上，命令要能给出该写哪个文件。
	got, err := rolecfg.LoadMove(rolecfg.Options{})
	if err != nil {
		t.Fatalf("默认落点缺失不该报错: %v", err)
	}
	if got.Exists {
		t.Error("Exists 应当为 false")
	}
	if got.Config.Socket != mustPath(t, rolecfg.SocketPath) {
		t.Errorf("缺文件时应当用默认 socket，实际 %q", got.Config.Socket)
	}
	if !strings.Contains(rolecfg.MissingHint(got.Path), "config init") {
		t.Errorf("缺文件提示应当告诉人怎么办: %q", rolecfg.MissingHint(got.Path))
	}
}

func TestPathsNeedHome(t *testing.T) {
	t.Setenv("HOME", "")
	if _, err := rolecfg.Dir(); err == nil {
		t.Error("取不到 $HOME 时必须报错：配置落点不能靠猜")
	}
}

// mustPath 让测试里的"默认落点"断言与实现同源（不各自拼一遍路径）。
func mustPath(t *testing.T, f func() (string, error)) string {
	t.Helper()
	p, err := f()
	if err != nil {
		t.Fatalf("取默认路径失败: %v", err)
	}
	return p
}
