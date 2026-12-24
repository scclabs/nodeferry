package rolecfg_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// yamlUnmarshal 用与实现相同的严格模式解析（已知字段之外一律报错）。
func yamlUnmarshal(t *testing.T, doc string, out any) error {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(doc))
	dec.KnownFields(true)
	return dec.Decode(out)
}

const (
	testCAFingerprint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testMachineA      = "0123456789abcdef0123456789abcdef"
	testMachineB      = "fedcba9876543210fedcba9876543210"
)

// validHub 返回一份能通过校验的 hub 配置，测试再逐项把它改坏。
func validHub(t *testing.T) rolecfg.Hub {
	t.Helper()
	h, err := rolecfg.DefaultHub()
	if err != nil {
		t.Fatalf("DefaultHub: %v", err)
	}
	h.Listen.Address = "192.0.2.10"
	h.Clusters = []registry.Cluster{{
		Name:          "cluster-a",
		ControlPlanes: []string{"192.0.2.11", "192.0.2.12", "192.0.2.13"},
		CAFingerprint: testCAFingerprint,
	}}
	return h
}

func TestHubDefaultsMatchContract(t *testing.T) {
	home(t)
	h := validHub(t)
	if h.Listen.Port != 27443 {
		t.Errorf("default port = %d, contract §4 freezes it at 27443", h.Listen.Port)
	}
	if h.Listen.Address != "" && h.Listen.Port == 0 {
		t.Error("address and port must not both be empty")
	}
	if h.Limits.CutoverConcurrency != rolecfg.DefaultCutoverConcurrency {
		t.Errorf("default cutover window = %d, want %d", h.Limits.CutoverConcurrency, rolecfg.DefaultCutoverConcurrency)
	}
	if h.Limits.Cooldown.Std().Hours() != 2 {
		t.Errorf("default cooldown = %s, example scenario 3 requires 2 hours", h.Limits.Cooldown)
	}
}

func TestListenValidation(t *testing.T) {
	home(t)
	cases := []struct {
		name    string
		address string
		port    int
		wantErr string // 空串 = 期望通过
	}{
		{"default port + specific IP", "192.0.2.10", 27443, ""},
		{"empty address", "", 27443, "listen.address must not be empty"},
		{"0.0.0.0", "0.0.0.0", 27443, "is an unspecified address"},
		{"loopback", "127.0.0.1", 27443, "is a loopback address"},
		{"IPv6 loopback", "::1", 27443, "is a loopback address"},
		{"domain name", "exec-01.example.invalid", 27443, "is not an IP"},
		{"privileged port", "192.0.2.10", 80, "privileged port"},
		{"NodePort range", "192.0.2.10", 31000, "NodePort"},
		{"ephemeral port range", "192.0.2.10", 40000, "ephemeral port range"},
		{"k8s fixed port", "192.0.2.10", 6443, "Kubernetes component port"},
		{"out of range", "192.0.2.10", 70000, "out of range"},
		{"explicit 0", "192.0.2.10", 0, "out of range"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := validHub(t)
			h.Listen.Address = tc.address
			h.Listen.Port = tc.port
			err := h.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("should pass, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("should error (containing %q)", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error should contain %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestHubLimitsValidation(t *testing.T) {
	home(t)
	for _, tc := range []struct {
		name string
		mut  func(*rolecfg.Hub)
		bad  bool
		why  string
	}{
		{"window 0", func(h *rolecfg.Hub) { h.Limits.CutoverConcurrency = 0 }, true, "0 is not unlimited"},
		{"window above max", func(h *rolecfg.Hub) { h.Limits.CutoverConcurrency = 101 }, true, "a stray extra zero must be caught"},
		{"window 1", func(h *rolecfg.Hub) { h.Limits.CutoverConcurrency = 1 }, false, "a small window is valid for drills"},
		{"write batch 0", func(h *rolecfg.Hub) { h.Limits.PrepConcurrency = 0 }, true, ""},
		{"cooldown 0", func(h *rolecfg.Hub) { h.Limits.Cooldown = 0 }, false, "0 = no cooldown"},
		{"negative cooldown", func(h *rolecfg.Hub) { h.Limits.Cooldown = rolecfg.Duration(-1) }, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := validHub(t)
			tc.mut(&h)
			err := h.Validate()
			if tc.bad && err == nil {
				t.Fatalf("should error: %s", tc.why)
			}
			if !tc.bad && err != nil {
				t.Fatalf("should pass: %v", err)
			}
		})
	}
}

func TestRosterAcceptsOnlyEnrolledAndNotRevoked(t *testing.T) {
	in := rolecfg.Identity{
		// 名单里存的是带连字符的大写 UUID 形态：与 /etc/machine-id 的无连字符小写
		// 是同一个值的两种长相，归一化必须让它们相等（契约 §2.1 的唯一口径）。
		Enrolled: []rolecfg.Node{{MachineID: "01234567-89AB-CDEF-0123-456789ABCDEF", Name: "gpu-a1"}},
		Revoked:  []rolecfg.Node{{MachineID: strings.ToUpper(testMachineB), Note: "disk failure"}},
	}
	if err := in.Validate(); err != nil {
		t.Fatalf("list should be valid: %v", err)
	}

	if _, ok := in.IsEnrolled(testMachineA); !ok {
		t.Error("after normalization it should match the pre-registered entry")
	}
	if _, ok := in.CanAccept(testMachineA); !ok {
		t.Error("a pre-registered, non-revoked machine should be accepted")
	}
	if _, ok := in.CanAccept(testMachineB); ok {
		t.Error("a machine on the revoked list must be rejected")
	}
	if _, ok := in.CanAccept("ffffffffffffffffffffffffffffffff"); ok {
		t.Error("a machine not on the list must be rejected")
	}
	if _, ok := in.CanAccept(""); ok {
		t.Error("an empty machine-id must be rejected (no value = reject)")
	}
	if _, ok := in.CanAccept("not-a-machine-id"); ok {
		t.Error("an invalid machine-id must be rejected")
	}
}

func TestRosterValidation(t *testing.T) {
	cases := []struct {
		name string
		in   rolecfg.Identity
		want string
	}{
		{
			name: "duplicate within one list",
			in: rolecfg.Identity{Enrolled: []rolecfg.Node{
				{MachineID: testMachineA},
				{MachineID: "01234567-89ab-cdef-0123-456789abcdef"}, // 归一化后与上一条相同
			}},
			want: "register the same machine twice",
		},
		{
			name: "on both lists",
			in: rolecfg.Identity{
				Enrolled: []rolecfg.Node{{MachineID: testMachineA}},
				Revoked:  []rolecfg.Node{{MachineID: testMachineA}},
			},
			want: "cannot be both pre-registered and revoked",
		},
		{
			name: "invalid machine-id",
			in:   rolecfg.Identity{Enrolled: []rolecfg.Node{{MachineID: "gpu-a1"}}},
			want: "is invalid",
		},
		{
			name: "empty list is valid",
			in:   rolecfg.Identity{},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.in.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("should pass: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error should contain %q, got: %v", tc.want, err)
			}
		})
	}
}

func TestHubKubeconfigPathUsesConfiguredDir(t *testing.T) {
	home(t)
	h := validHub(t)
	h.KubeconfigDir = "~/kubeconfig"
	got, err := h.KubeconfigPath("cluster-a")
	if err != nil {
		t.Fatalf("KubeconfigPath: %v", err)
	}
	homeDir, _ := os.UserHomeDir()
	if want := filepath.Join(homeDir, "kubeconfig", "cluster-a.conf"); got != want {
		t.Errorf("KubeconfigPath = %q, want %q", got, want)
	}

	// 集群名不合规时按文件名规则拒绝（与包级 KubeconfigPath 同一套规则）。
	if _, err := h.KubeconfigPath("../cluster-a"); err == nil {
		t.Error("a cluster name with a path separator must be rejected")
	}
}

func TestHubEffectiveMinAgentVersion(t *testing.T) {
	home(t)
	h := validHub(t)

	got, err := h.EffectiveMinAgentVersion("0.7.0")
	if err != nil || got != "0.7.0" {
		t.Fatalf("when left empty it should follow the hub's own version, got (%q, %v)", got, err)
	}
	h.MinAgentVersion = "0.6.1"
	if got, err = h.EffectiveMinAgentVersion("0.7.0"); err != nil || got != "0.6.1" {
		t.Fatalf("explicit config should take effect, got (%q, %v)", got, err)
	}
	h.MinAgentVersion = "v0.6.1" // 带 v 前缀属于 git tag，不是版本号
	if _, err = h.EffectiveMinAgentVersion("0.7.0"); err == nil {
		t.Error("an invalid version must be an error")
	}
	if err := h.Validate(); err == nil {
		t.Error("Validate should also reject an invalid minAgentVersion")
	}
}

func TestHubSaveAndLoadRoundTrip(t *testing.T) {
	dir := home(t)
	path := filepath.Join(dir, "nodeferry.yaml")

	h := validHub(t)
	h.Identity = rolecfg.Identity{Enrolled: []rolecfg.Node{{MachineID: testMachineA, Name: "gpu-a1"}}}
	h.MinAgentVersion = "0.6.1"
	if err := h.Save(path); err != nil {
		t.Fatalf("Save: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("config file mode = %o, want 600 (lists and trust config are control-plane credentials)", perm)
	}

	got, err := rolecfg.LoadHub(rolecfg.Options{Path: path})
	if err != nil {
		t.Fatalf("LoadHub: %v", err)
	}
	if got.Config.Listen.Port != h.Listen.Port || got.Config.Listen.Address != h.Listen.Address {
		t.Errorf("listen address differs after round trip: %+v", got.Config.Listen)
	}
	if got.Config.Limits.Cooldown != h.Limits.Cooldown {
		t.Errorf("cooldown differs after round trip: %s vs %s", got.Config.Limits.Cooldown, h.Limits.Cooldown)
	}
	if len(got.Config.Clusters) != 1 || got.Config.Clusters[0].CAFingerprint != testCAFingerprint {
		t.Errorf("cluster registry differs after round trip: %+v", got.Config.Clusters)
	}
	if _, ok := got.Config.Identity.IsEnrolled(testMachineA); !ok {
		t.Error("list lost an entry after round trip")
	}
	if got.Config.MinAgentVersion != "0.6.1" {
		t.Errorf("minAgentVersion after round trip = %q", got.Config.MinAgentVersion)
	}
	if !got.Exists {
		t.Error("Exists should be true")
	}
}

func TestHubValidateReportsAllProblemsAtOnce(t *testing.T) {
	home(t)
	h := validHub(t)
	h.Listen.Address = ""
	h.Listen.Port = 40000
	h.Log.Level = "trace"
	h.Limits.CutoverConcurrency = 0
	err := h.Validate()
	if err == nil {
		t.Fatal("should error")
	}
	for _, want := range []string{"listen.address", "ephemeral port range", "log.level", "cutoverConcurrency"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("all problems should be reported at once, missing %q: %v", want, err)
		}
	}
}

func TestLimitsRateLimitsValidation(t *testing.T) {
	// 限速这两项的错误信息要能自己解释"为什么"：它们最常见的两种形态是
	// "照抄了 client-go 默认的 5"与"QPS/Burst 写颠倒了"——两种都不会让 hub 起不来，
	// 只会让批次跑得莫名其妙。
	t.Run("defaults are valid", func(t *testing.T) {
		home(t)
		h := validHub(t)
		if h.Limits.APIQPS != rolecfg.DefaultAPIQPS || h.Limits.APIBurst != rolecfg.DefaultAPIBurst {
			t.Fatalf("default rate limit = %d/%d, want %d/%d", h.Limits.APIQPS, h.Limits.APIBurst,
				rolecfg.DefaultAPIQPS, rolecfg.DefaultAPIBurst)
		}
		if err := h.Validate(); err != nil {
			t.Fatalf("defaults must be valid: %v", err)
		}
	})
	cases := []struct {
		name    string
		qps     int
		burst   int
		wantErr string
	}{
		{"QPS 0 (the error must explain why 5 is also low)", 0, 100, "look stuck"},
		{"reversed", 200, 50, "reversed"},
		{"QPS out of range", rolecfg.MaxAPIQPS + 1, 100, "out of range"},
		{"Burst out of range", 50, rolecfg.MaxAPIBurst + 1, "out of range"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home(t)
			h := validHub(t)
			h.Limits.APIQPS, h.Limits.APIBurst = tc.qps, tc.burst
			err := h.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("should error (containing %q), got: %v", tc.wantErr, err)
			}
		})
	}
}

// TestHubEnrollKeepsExistingName 钉住一条"不覆盖人的抓手"的纪律：
// `agent install` 传进来的是"这次用的目标"（常常是 IP），而 identity.enrolled[].name 是
// 操作者预登记时写下的名字、清单与 `nodes <名字>` 引用的也是它。用 IP 盖掉它会让引用旧名字的
// 清单悄悄失效（真机 2026-11-15 踩过：一次 `agent install --from-file`（清单里是 IP）
// 把 5 台机器从 `cn-192-168-3-50` 之类改成了 IP）。名字为空时才填。
func TestHubEnrollKeepsExistingName(t *testing.T) {
	h := &rolecfg.Hub{Identity: rolecfg.Identity{Enrolled: []rolecfg.Node{{MachineID: testMachineA, Name: "gpu-a1"}}}}
	changed, err := h.Enroll(testMachineA, "10.0.0.5", "")
	if err != nil {
		t.Fatalf("enrollment failed: %v", err)
	}
	if changed {
		t.Error("name unchanged and entry already present: no change should be reported")
	}
	if got := h.Identity.Enrolled[0].Name; got != "gpu-a1" {
		t.Errorf("an existing name must not be overwritten by the target address, got %q", got)
	}

	// 空名字才填：新登记的机器得有个抓手。
	fresh := &rolecfg.Hub{Identity: rolecfg.Identity{Enrolled: []rolecfg.Node{{MachineID: testMachineA}}}}
	changed, err = fresh.Enroll(testMachineA, "10.0.0.5", "")
	if err != nil {
		t.Fatalf("enrollment failed: %v", err)
	}
	if !changed || fresh.Identity.Enrolled[0].Name != "10.0.0.5" {
		t.Errorf("with an empty name the target name should be filled in and a change reported: changed=%v name=%q", changed, fresh.Identity.Enrolled[0].Name)
	}
}

func TestHubMetricsListenValidation(t *testing.T) {
	base, err := rolecfg.DefaultHub()
	if err != nil {
		t.Fatalf("DefaultHub: %v", err)
	}
	base.Listen.Address = "192.0.2.10"

	cases := []struct {
		name    string
		addr    string
		wantErr bool
	}{
		{name: "empty disabled", addr: "", wantErr: false},
		{name: "loopback valid", addr: "127.0.0.1:27444", wantErr: false},
		{name: "ipv6 loopback valid", addr: "[::1]:27444", wantErr: false},
		{name: "hostname rejected", addr: "localhost:27444", wantErr: true},
		{name: "privileged port rejected", addr: "127.0.0.1:80", wantErr: true},
		{name: "missing port rejected", addr: "127.0.0.1", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.MetricsListen = tc.addr
			err := cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for metricsListen=%q", tc.addr)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for metricsListen=%q: %v", tc.addr, err)
			}
		})
	}
}
