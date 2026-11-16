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
		t.Errorf("默认端口 = %d，契约 §4 冻结为 27443", h.Listen.Port)
	}
	if h.Listen.Address != "" && h.Listen.Port == 0 {
		t.Error("地址与端口不该同时留空")
	}
	if h.Limits.CutoverConcurrency != rolecfg.DefaultCutoverConcurrency {
		t.Errorf("默认窗口宽度 = %d，期望 %d", h.Limits.CutoverConcurrency, rolecfg.DefaultCutoverConcurrency)
	}
	if h.Limits.Cooldown.Std().Hours() != 2 {
		t.Errorf("默认冷却期 = %s，运行示例场景 3 要求 2 小时", h.Limits.Cooldown)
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
		{"默认端口 + 具体 IP", "192.0.2.10", 27443, ""},
		{"空地址", "", 27443, "listen.address must not be empty"},
		{"0.0.0.0", "0.0.0.0", 27443, "is an unspecified address"},
		{"域名", "exec-01.example.invalid", 27443, "is not an IP"},
		{"特权端口", "192.0.2.10", 80, "privileged port"},
		{"NodePort 段", "192.0.2.10", 31000, "NodePort"},
		{"临时端口段", "192.0.2.10", 40000, "ephemeral port range"},
		{"k8s 固定端口", "192.0.2.10", 6443, "Kubernetes component port"},
		{"越界", "192.0.2.10", 70000, "out of range"},
		{"显式写 0", "192.0.2.10", 0, "out of range"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := validHub(t)
			h.Listen.Address = tc.address
			h.Listen.Port = tc.port
			err := h.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("应当通过，实际: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应当报错（含 %q）", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("错误信息应含 %q，实际: %v", tc.wantErr, err)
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
		{"窗口 0", func(h *rolecfg.Hub) { h.Limits.CutoverConcurrency = 0 }, true, "0 不是「不限」"},
		{"窗口超上限", func(h *rolecfg.Hub) { h.Limits.CutoverConcurrency = 101 }, true, "多敲一个零要拦下"},
		{"窗口 1", func(h *rolecfg.Hub) { h.Limits.CutoverConcurrency = 1 }, false, "演练时小窗口合法"},
		{"写入拍 0", func(h *rolecfg.Hub) { h.Limits.PrepConcurrency = 0 }, true, ""},
		{"冷却为 0", func(h *rolecfg.Hub) { h.Limits.Cooldown = 0 }, false, "0 = 不设冷却"},
		{"冷却为负", func(h *rolecfg.Hub) { h.Limits.Cooldown = rolecfg.Duration(-1) }, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := validHub(t)
			tc.mut(&h)
			err := h.Validate()
			if tc.bad && err == nil {
				t.Fatalf("应当报错：%s", tc.why)
			}
			if !tc.bad && err != nil {
				t.Fatalf("应当通过: %v", err)
			}
		})
	}
}

func TestRosterAcceptsOnlyEnrolledAndNotRevoked(t *testing.T) {
	in := rolecfg.Identity{
		// 名单里存的是带连字符的大写 UUID 形态：与 /etc/machine-id 的无连字符小写
		// 是同一个值的两种长相，归一化必须让它们相等（契约 §2.1 的唯一口径）。
		Enrolled: []rolecfg.Node{{MachineID: "01234567-89AB-CDEF-0123-456789ABCDEF", Name: "gpu-a1"}},
		Revoked:  []rolecfg.Node{{MachineID: strings.ToUpper(testMachineB), Note: "磁盘故障"}},
	}
	if err := in.Validate(); err != nil {
		t.Fatalf("名单应当合法: %v", err)
	}

	if _, ok := in.IsEnrolled(testMachineA); !ok {
		t.Error("规范化后应当匹配上预登记条目")
	}
	if _, ok := in.CanAccept(testMachineA); !ok {
		t.Error("已预登记且未被拒绝的机器应当被接受")
	}
	if _, ok := in.CanAccept(testMachineB); ok {
		t.Error("拒绝名单里的机器必须被拒绝")
	}
	if _, ok := in.CanAccept("ffffffffffffffffffffffffffffffff"); ok {
		t.Error("不在名单里的机器必须被拒绝")
	}
	if _, ok := in.CanAccept(""); ok {
		t.Error("空的 machine-id 必须被拒绝（取不到值 = 拒绝）")
	}
	if _, ok := in.CanAccept("not-a-machine-id"); ok {
		t.Error("非法 machine-id 必须被拒绝")
	}
}

func TestRosterValidation(t *testing.T) {
	cases := []struct {
		name string
		in   rolecfg.Identity
		want string
	}{
		{
			name: "同名单重复",
			in: rolecfg.Identity{Enrolled: []rolecfg.Node{
				{MachineID: testMachineA},
				{MachineID: "01234567-89ab-cdef-0123-456789abcdef"}, // 归一化后与上一条相同
			}},
			want: "register the same machine twice",
		},
		{
			name: "同时在两份名单",
			in: rolecfg.Identity{
				Enrolled: []rolecfg.Node{{MachineID: testMachineA}},
				Revoked:  []rolecfg.Node{{MachineID: testMachineA}},
			},
			want: "cannot be both pre-registered and revoked",
		},
		{
			name: "非法 machine-id",
			in:   rolecfg.Identity{Enrolled: []rolecfg.Node{{MachineID: "gpu-a1"}}},
			want: "is invalid",
		},
		{
			name: "空名单合法",
			in:   rolecfg.Identity{},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.in.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("应当通过: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息应含 %q，实际: %v", tc.want, err)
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
		t.Errorf("KubeconfigPath = %q，期望 %q", got, want)
	}

	// 集群名不合规时按文件名规则拒绝（与包级 KubeconfigPath 同一套规则）。
	if _, err := h.KubeconfigPath("../cluster-a"); err == nil {
		t.Error("带路径分隔符的集群名必须被拒绝")
	}
}

func TestHubEffectiveMinAgentVersion(t *testing.T) {
	home(t)
	h := validHub(t)

	got, err := h.EffectiveMinAgentVersion("0.7.0")
	if err != nil || got != "0.7.0" {
		t.Fatalf("留空时应当跟随 hub 自身版本，实际 (%q, %v)", got, err)
	}
	h.MinAgentVersion = "0.6.1"
	if got, err = h.EffectiveMinAgentVersion("0.7.0"); err != nil || got != "0.6.1" {
		t.Fatalf("显式配置应当生效，实际 (%q, %v)", got, err)
	}
	h.MinAgentVersion = "v0.6.1" // 带 v 前缀属于 git tag，不是版本号
	if _, err = h.EffectiveMinAgentVersion("0.7.0"); err == nil {
		t.Error("非法版本号必须报错")
	}
	if err := h.Validate(); err == nil {
		t.Error("Validate 也应当拦下非法的 minAgentVersion")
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
		t.Errorf("配置文件权限 = %o，期望 600（名单与信任配置属于控制面凭据）", perm)
	}

	got, err := rolecfg.LoadHub(rolecfg.Options{Path: path})
	if err != nil {
		t.Fatalf("LoadHub: %v", err)
	}
	if got.Config.Listen.Port != h.Listen.Port || got.Config.Listen.Address != h.Listen.Address {
		t.Errorf("往返后监听地址不一致: %+v", got.Config.Listen)
	}
	if got.Config.Limits.Cooldown != h.Limits.Cooldown {
		t.Errorf("往返后冷却期不一致: %s vs %s", got.Config.Limits.Cooldown, h.Limits.Cooldown)
	}
	if len(got.Config.Clusters) != 1 || got.Config.Clusters[0].CAFingerprint != testCAFingerprint {
		t.Errorf("往返后集群注册表不一致: %+v", got.Config.Clusters)
	}
	if _, ok := got.Config.Identity.IsEnrolled(testMachineA); !ok {
		t.Error("往返后名单丢了条目")
	}
	if got.Config.MinAgentVersion != "0.6.1" {
		t.Errorf("往返后 minAgentVersion = %q", got.Config.MinAgentVersion)
	}
	if !got.Exists {
		t.Error("Exists 应当为 true")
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
		t.Fatal("应当报错")
	}
	for _, want := range []string{"listen.address", "ephemeral port range", "log.level", "cutoverConcurrency"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("一次应当报出所有问题，缺少 %q：%v", want, err)
		}
	}
}

func TestLimitsRateLimitsValidation(t *testing.T) {
	// 限速这两项的错误信息要能自己解释"为什么"：它们最常见的两种形态是
	// "照抄了 client-go 默认的 5"与"QPS/Burst 写颠倒了"——两种都不会让 hub 起不来，
	// 只会让批次跑得莫名其妙。
	t.Run("默认值合法", func(t *testing.T) {
		home(t)
		h := validHub(t)
		if h.Limits.APIQPS != rolecfg.DefaultAPIQPS || h.Limits.APIBurst != rolecfg.DefaultAPIBurst {
			t.Fatalf("默认限速 = %d/%d，期望 %d/%d", h.Limits.APIQPS, h.Limits.APIBurst,
				rolecfg.DefaultAPIQPS, rolecfg.DefaultAPIBurst)
		}
		if err := h.Validate(); err != nil {
			t.Fatalf("默认值必须合法: %v", err)
		}
	})
	cases := []struct {
		name    string
		qps     int
		burst   int
		wantErr string
	}{
		{"QPS 为 0（错误信息要解释为什么 5 也算低）", 0, 100, "look stuck"},
		{"写反了", 200, 50, "reversed"},
		{"QPS 越界", rolecfg.MaxAPIQPS + 1, 100, "out of range"},
		{"Burst 越界", 50, rolecfg.MaxAPIBurst + 1, "out of range"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home(t)
			h := validHub(t)
			h.Limits.APIQPS, h.Limits.APIBurst = tc.qps, tc.burst
			err := h.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("应当报错（含 %q），实际: %v", tc.wantErr, err)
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
		t.Fatalf("登记失败: %v", err)
	}
	if changed {
		t.Error("名字没变、条目本来就在：不该报改动")
	}
	if got := h.Identity.Enrolled[0].Name; got != "gpu-a1" {
		t.Errorf("已有的名字不能被目标地址盖掉，得到 %q", got)
	}

	// 空名字才填：新登记的机器得有个抓手。
	fresh := &rolecfg.Hub{Identity: rolecfg.Identity{Enrolled: []rolecfg.Node{{MachineID: testMachineA}}}}
	changed, err = fresh.Enroll(testMachineA, "10.0.0.5", "")
	if err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if !changed || fresh.Identity.Enrolled[0].Name != "10.0.0.5" {
		t.Errorf("空名字时应当填入目标名并报改动：changed=%v name=%q", changed, fresh.Identity.Enrolled[0].Name)
	}
}
