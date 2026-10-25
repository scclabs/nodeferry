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
		t.Fatalf("意外错误: %v", err)
	}
	if r.Len() != 2 {
		t.Fatalf("Len = %d，期望 2", r.Len())
	}
	if got := r.Names(); strings.Join(got, ",") != "cluster-b,cluster-a" {
		t.Fatalf("Names = %v，期望保持配置顺序", got)
	}
	if _, err := r.Get("cluster-a"); err != nil {
		t.Fatalf("Get(cluster-a) 失败: %v", err)
	}
}

func TestNewEmptyAllowed(t *testing.T) {
	// 空注册表合法：version/help 这类命令不该被配置校验拦住。
	r, err := New(nil)
	if err != nil {
		t.Fatalf("空列表应当合法，实际报错: %v", err)
	}
	if r.Len() != 0 {
		t.Fatalf("Len = %d，期望 0", r.Len())
	}
}

func TestNewRejectsBadInput(t *testing.T) {
	cases := map[string]Cluster{
		"非法 IP":          {Name: "a", APIServer: "not-an-ip", ControlPlanes: []string{"not-an-ip"}, CAFingerprint: fpA},
		"指纹长度不对":         {Name: "a", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: "abc"},
		"指纹大写":           {Name: "a", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: strings.ToUpper(fpA)},
		"apiServer 不在列表": {Name: "a", APIServer: "10.0.0.9", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA},
		"名字含空格":          {Name: "a b", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA},
		"控制面为空":          {Name: "a", APIServer: "10.0.0.1", CAFingerprint: fpA},
	}
	for name, c := range cases {
		if _, err := New([]Cluster{c}); err == nil {
			t.Errorf("%s：应当报错但通过了", name)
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
	if err == nil || !strings.Contains(err.Error(), "不能共用 CA") {
		t.Fatalf("共用 CA 指纹必须被拒绝，实际: %v", err)
	}

	_, err = New([]Cluster{
		{Name: "a", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA},
		{Name: "b", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpB},
	})
	if err == nil || !strings.Contains(err.Error(), "已属于集群") {
		t.Fatalf("控制面 IP 被两套集群共用必须被拒绝，实际: %v", err)
	}
}

func TestNewReportsAllErrors(t *testing.T) {
	_, err := New([]Cluster{
		{Name: "bad1", APIServer: "x", ControlPlanes: []string{"x"}, CAFingerprint: "1"},
		{Name: "bad2", APIServer: "y", ControlPlanes: []string{"y"}, CAFingerprint: "2"},
	})
	if err == nil {
		t.Fatal("应当报错")
	}
	if !strings.Contains(err.Error(), "bad1") || !strings.Contains(err.Error(), "bad2") {
		t.Fatalf("应当一次性报出所有条目的错误，实际: %v", err)
	}
}

func TestGetUnknownListsAvailable(t *testing.T) {
	r, _ := New([]Cluster{{Name: "cluster-b", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA}})
	_, err := r.Get("mlps")
	if err == nil || !strings.Contains(err.Error(), "cluster-b") {
		t.Fatalf("未知集群的错误里应列出可用名字，实际: %v", err)
	}
}
