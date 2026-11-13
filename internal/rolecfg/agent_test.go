package rolecfg_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/rolecfg"
)

func validAgent(t *testing.T) rolecfg.Agent {
	t.Helper()
	a, err := rolecfg.DefaultAgent()
	if err != nil {
		t.Fatalf("DefaultAgent: %v", err)
	}
	a.Hub = "192.0.2.10:27443"
	return a
}

func TestAgentDefaults(t *testing.T) {
	dir := home(t)
	a, err := rolecfg.DefaultAgent()
	if err != nil {
		t.Fatalf("DefaultAgent: %v", err)
	}
	base := filepath.Join(dir, ".nodeferry")

	if got := a.Heartbeat.Std(); got != 15*time.Second {
		t.Errorf("默认心跳 = %s，契约 §3.2 为 15s", got)
	}
	for _, tc := range []struct{ name, got, want string }{
		{"tokenFile", a.TokenFile, filepath.Join(base, "enroll.yaml")},
		{"stateDir", a.StateDir, filepath.Join(base, "state")},
		// toolsDir 的默认值必须与 config.yaml 的 toolsDir 默认值同源：hub 侧的 staging/备份与
		// agent 侧的动作落在不同目录时，facts 报的分区、verify 探的镜像、join 找的凭据会静默对不上。
		{"toolsDir", a.ToolsDir, "~/.nodeferry/tools"},
		{"trustAnchor.caCert", a.TrustAnchor.CACert, filepath.Join(base, "pki", "hub-ca.crt")},
		{"pki.cert", a.PKI.Cert, filepath.Join(base, "pki", "agent.crt")},
		{"pki.key", a.PKI.Key, filepath.Join(base, "pki", "agent.key")},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q，期望 %q", tc.name, tc.got, tc.want)
		}
	}
	if a.Hub != "" {
		t.Errorf("hub 地址不该有默认值（猜不出来），实际 %q", a.Hub)
	}
	if err := a.Validate(); err == nil {
		t.Error("没写 hub 地址的配置必须校验失败：agent 不能靠猜去连谁")
	}
}

func TestAgentValidation(t *testing.T) {
	home(t)
	cases := []struct {
		name string
		mut  func(*rolecfg.Agent)
		want string
	}{
		{"正常", func(*rolecfg.Agent) {}, ""},
		{"hub 缺端口", func(a *rolecfg.Agent) { a.Hub = "192.0.2.10" }, "host:port"},
		{"hub 空主机", func(a *rolecfg.Agent) { a.Hub = ":27443" }, "缺少主机"},
		{"hub 端口非法", func(a *rolecfg.Agent) { a.Hub = "192.0.2.10:0" }, "端口非法"},
		{"心跳为 0", func(a *rolecfg.Agent) { a.Heartbeat = 0 }, "heartbeat"},
		{"心跳 10 分钟", func(a *rolecfg.Agent) { a.Heartbeat = rolecfg.Duration(10 * time.Minute) }, "heartbeat"},
		{"状态目录相对路径", func(a *rolecfg.Agent) { a.StateDir = "state" }, "绝对路径"},
		{"指纹形态不对", func(a *rolecfg.Agent) { a.TrustAnchor.Fingerprint = "ABC" }, "64 位小写十六进制"},
		{"指纹大写", func(a *rolecfg.Agent) { a.TrustAnchor.Fingerprint = strings.ToUpper(testCAFingerprint) }, "64 位小写十六进制"},
		{"指纹合法", func(a *rolecfg.Agent) { a.TrustAnchor.Fingerprint = testCAFingerprint }, ""},
		{"工作目录相对路径", func(a *rolecfg.Agent) { a.ToolsDir = "tools" }, "绝对路径"},
		{"工作目录为空", func(a *rolecfg.Agent) { a.ToolsDir = "" }, "toolsDir 不能为空"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validAgent(t)
			tc.mut(&a)
			err := a.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("应当通过，实际: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息应含 %q，实际: %v", tc.want, err)
			}
		})
	}
}

func TestAgentSaveAndLoadRoundTrip(t *testing.T) {
	dir := home(t)
	path := filepath.Join(dir, "agent.yaml")

	a := validAgent(t)
	a.TrustAnchor.Fingerprint = testCAFingerprint
	a.Heartbeat = rolecfg.Duration(30 * time.Second)
	a.Log.Format = "json"
	if err := a.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := rolecfg.LoadAgent(rolecfg.Options{Path: path})
	if err != nil {
		t.Fatalf("LoadAgent: %v", err)
	}
	if got.Config.Hub != a.Hub {
		t.Errorf("往返后 hub = %q，期望 %q", got.Config.Hub, a.Hub)
	}
	if got.Config.Heartbeat != a.Heartbeat {
		t.Errorf("往返后心跳 = %s，期望 %s", got.Config.Heartbeat, a.Heartbeat)
	}
	if got.Config.Log.Format != "json" {
		t.Errorf("往返后日志格式 = %q", got.Config.Log.Format)
	}
	if got.Config.TrustAnchor.Fingerprint != testCAFingerprint {
		t.Errorf("往返后信任锚指纹 = %q", got.Config.TrustAnchor.Fingerprint)
	}
}

func TestAgentHubAddressCanComeFromTokenFile(t *testing.T) {
	home(t)
	// 首次入网前 agent.yaml 里没有 hub 地址是正常的：地址随一次性凭据一起投放。
	// 因此"缺 hub 地址"这条校验错必须说清楚地址可以从哪来，而不是只报一句 not host:port。
	a, err := rolecfg.DefaultAgent()
	if err != nil {
		t.Fatalf("DefaultAgent: %v", err)
	}
	err = a.Validate()
	if err == nil {
		t.Fatal("应当报错")
	}
	if !strings.Contains(err.Error(), "tokenFile") {
		t.Errorf("报错应当指出地址还可以来自 tokenFile，实际: %v", err)
	}
}
