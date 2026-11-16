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
		t.Errorf("default heartbeat = %s, contract §3.2 says 15s", got)
	}
	for _, tc := range []struct{ name, got, want string }{
		{"tokenFile", a.TokenFile, filepath.Join(base, "enroll.yaml")},
		{"stateDir", a.StateDir, filepath.Join(base, "state")},
		// toolsDir 只能有一个默认值来源：facts 报的 staging、cutover 的备份、join 找的凭据都在
		// 它下面，分头写字面量就会静默对不上。
		{"toolsDir", a.ToolsDir, "~/.nodeferry/tools"},
		{"trustAnchor.caCert", a.TrustAnchor.CACert, filepath.Join(base, "pki", "hub-ca.crt")},
		{"pki.cert", a.PKI.Cert, filepath.Join(base, "pki", "agent.crt")},
		{"pki.key", a.PKI.Key, filepath.Join(base, "pki", "agent.key")},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
	if a.Hub != "" {
		t.Errorf("hub address should have no default (it cannot be guessed), got %q", a.Hub)
	}
	if err := a.Validate(); err == nil {
		t.Error("a config without a hub address must fail validation: the agent must not guess whom to connect to")
	}
}

func TestAgentValidation(t *testing.T) {
	home(t)
	cases := []struct {
		name string
		mut  func(*rolecfg.Agent)
		want string
	}{
		{"ok", func(*rolecfg.Agent) {}, ""},
		{"hub missing port", func(a *rolecfg.Agent) { a.Hub = "192.0.2.10" }, "host:port"},
		{"hub empty host", func(a *rolecfg.Agent) { a.Hub = ":27443" }, "missing the host"},
		{"hub invalid port", func(a *rolecfg.Agent) { a.Hub = "192.0.2.10:0" }, "invalid port"},
		{"heartbeat 0", func(a *rolecfg.Agent) { a.Heartbeat = 0 }, "heartbeat"},
		{"heartbeat 10 minutes", func(a *rolecfg.Agent) { a.Heartbeat = rolecfg.Duration(10 * time.Minute) }, "heartbeat"},
		{"relative state dir", func(a *rolecfg.Agent) { a.StateDir = "state" }, "absolute path"},
		{"wrong fingerprint format", func(a *rolecfg.Agent) { a.TrustAnchor.Fingerprint = "ABC" }, "64 lowercase hex"},
		{"uppercase fingerprint", func(a *rolecfg.Agent) { a.TrustAnchor.Fingerprint = strings.ToUpper(testCAFingerprint) }, "64 lowercase hex"},
		{"valid fingerprint", func(a *rolecfg.Agent) { a.TrustAnchor.Fingerprint = testCAFingerprint }, ""},
		{"relative work dir", func(a *rolecfg.Agent) { a.ToolsDir = "tools" }, "absolute path"},
		{"empty work dir", func(a *rolecfg.Agent) { a.ToolsDir = "" }, "toolsDir must not be empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validAgent(t)
			tc.mut(&a)
			err := a.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("should pass, got: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error should contain %q, got: %v", tc.want, err)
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
		t.Errorf("hub after round trip = %q, want %q", got.Config.Hub, a.Hub)
	}
	if got.Config.Heartbeat != a.Heartbeat {
		t.Errorf("heartbeat after round trip = %s, want %s", got.Config.Heartbeat, a.Heartbeat)
	}
	if got.Config.Log.Format != "json" {
		t.Errorf("log format after round trip = %q", got.Config.Log.Format)
	}
	if got.Config.TrustAnchor.Fingerprint != testCAFingerprint {
		t.Errorf("trust anchor fingerprint after round trip = %q", got.Config.TrustAnchor.Fingerprint)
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
		t.Fatal("should error")
	}
	if !strings.Contains(err.Error(), "tokenFile") {
		t.Errorf("the error should point out the address may come from tokenFile, got: %v", err)
	}
}
