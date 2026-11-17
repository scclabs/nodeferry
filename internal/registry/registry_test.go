package registry

import (
	"strings"
	"testing"
)

const fpA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
const fpB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

func TestNewValid(t *testing.T) {
	r, err := New([]Cluster{
		{Name: "cluster-b", APIServer: "192.0.2.21", ControlPlanes: []string{"192.0.2.21", "192.0.2.22"}, CAFingerprint: fpA},
		{Name: "cluster-a", APIServer: "192.0.2.31", ControlPlanes: []string{"192.0.2.31"}, CAFingerprint: fpB},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.Len() != 2 {
		t.Fatalf("Len = %d, want 2", r.Len())
	}
	if got := r.Names(); strings.Join(got, ",") != "cluster-b,cluster-a" {
		t.Fatalf("Names = %v, want the configuration order", got)
	}
	if _, err := r.Get("cluster-a"); err != nil {
		t.Fatalf("Get(cluster-a) failed: %v", err)
	}
}

func TestNewEmptyAllowed(t *testing.T) {
	// 空注册表合法：version/help 这类命令不该被配置校验拦住。
	r, err := New(nil)
	if err != nil {
		t.Fatalf("an empty list should be valid, got error: %v", err)
	}
	if r.Len() != 0 {
		t.Fatalf("Len = %d, want 0", r.Len())
	}
}

func TestNewRejectsBadInput(t *testing.T) {
	cases := map[string]Cluster{
		"invalid IP":               {Name: "a", APIServer: "not-an-ip", ControlPlanes: []string{"not-an-ip"}, CAFingerprint: fpA},
		"wrong fingerprint length": {Name: "a", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: "abc"},
		"uppercase fingerprint":    {Name: "a", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: strings.ToUpper(fpA)},
		"apiServer not in list":    {Name: "a", APIServer: "10.0.0.9", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA},
		"name with space":          {Name: "a b", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA},
		"empty control plane":      {Name: "a", APIServer: "10.0.0.1", CAFingerprint: fpA},
	}
	for name, c := range cases {
		if _, err := New([]Cluster{c}); err == nil {
			t.Errorf("%s: should have failed but passed", name)
		}
	}
}

// TestNewRejectsSharedIdentity：两套集群不能共用 CA 指纹，也不能共用控制面 IP——
// 前者让"这台节点属于谁"无法判定，后者意味着同一台机器同时是两边控制面。
func TestNewRejectsSharedIdentity(t *testing.T) {
	_, err := New([]Cluster{
		{Name: "a", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA},
		{Name: "b", APIServer: "10.0.0.2", ControlPlanes: []string{"10.0.0.2"}, CAFingerprint: fpA},
	})
	if err == nil || !strings.Contains(err.Error(), "must not share a CA") {
		t.Fatalf("a shared CA fingerprint must be rejected, got: %v", err)
	}

	_, err = New([]Cluster{
		{Name: "a", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA},
		{Name: "b", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpB},
	})
	if err == nil || !strings.Contains(err.Error(), "already belongs to cluster") {
		t.Fatalf("a control-plane IP shared by two clusters must be rejected, got: %v", err)
	}
}

func TestNewReportsAllErrors(t *testing.T) {
	_, err := New([]Cluster{
		{Name: "bad1", APIServer: "x", ControlPlanes: []string{"x"}, CAFingerprint: "1"},
		{Name: "bad2", APIServer: "y", ControlPlanes: []string{"y"}, CAFingerprint: "2"},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "bad1") || !strings.Contains(err.Error(), "bad2") {
		t.Fatalf("all entry errors should be reported at once, got: %v", err)
	}
}

func TestGetUnknownListsAvailable(t *testing.T) {
	r, _ := New([]Cluster{{Name: "cluster-b", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA}})
	_, err := r.Get("mlps")
	if err == nil || !strings.Contains(err.Error(), "cluster-b") {
		t.Fatalf("the unknown-cluster error should list the available names, got: %v", err)
	}
}

// TestEffectiveAPIServer 钉住"缺省 apiServer = 控制面列表的第一个"这条规则：
// 生成侧（setup.Resolve）**故意**不填 apiServer，所以谁要集群入口都必须先补缺省值。
// 漏补的实况：调用方拿空串去当入口用，报 "apiserver address \"\" has no hostname"。
func TestEffectiveAPIServer(t *testing.T) {
	cases := []struct {
		why  string
		c    Cluster
		want string
	}{
		{"explicit apiServer wins",
			Cluster{APIServer: "10.0.0.9", ControlPlanes: []string{"10.0.0.1", "10.0.0.2"}}, "10.0.0.9"},
		{"unset falls back to the first control plane",
			Cluster{ControlPlanes: []string{"10.0.0.1", "10.0.0.2"}}, "10.0.0.1"},
		{"nothing to fall back to stays empty",
			Cluster{}, ""},
	}
	for _, tc := range cases {
		if got := tc.c.EffectiveAPIServer(); got != tc.want {
			t.Errorf("%s: EffectiveAPIServer() = %q, want %q", tc.why, got, tc.want)
		}
	}
}

// TestNewFillsEffectiveAPIServer：New 存进注册表的是补过缺省值的那一份（运行期读到的
// 永远是具体 IP，不会有人再遇到空 apiServer）。
func TestNewFillsEffectiveAPIServer(t *testing.T) {
	r, err := New([]Cluster{{Name: "a", ControlPlanes: []string{"10.0.0.1", "10.0.0.2"}, CAFingerprint: fpA}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := r.Get("a")
	if err != nil {
		t.Fatalf("Get(a): %v", err)
	}
	if got.APIServer != "10.0.0.1" {
		t.Fatalf("apiServer should default to controlPlanes[0], got %q", got.APIServer)
	}
}
