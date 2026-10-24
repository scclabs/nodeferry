package registry

import (
	"strings"
	"testing"
)

const fpA = "cfb35f3c9c19a5570cd0da1a0ee619ad2403ba47341621f92daa73257da36675"
const fpB = "9b36ca802de5ae95aa6d804c5403f2667ade2ab899b39266b76cb1ae62269eb9"

func TestNewValid(t *testing.T) {
	r, err := New([]Cluster{
		{Name: "maas", APIServer: "192.168.3.21", ControlPlanes: []string{"192.168.3.21", "192.168.3.22"}, CAFingerprint: fpA},
		{Name: "mlops", APIServer: "192.168.3.31", ControlPlanes: []string{"192.168.3.31"}, CAFingerprint: fpB},
	})
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
	if r.Len() != 2 {
		t.Fatalf("Len = %d，期望 2", r.Len())
	}
	if got := r.Names(); strings.Join(got, ",") != "maas,mlops" {
		t.Fatalf("Names = %v，期望保持配置顺序", got)
	}
	if _, err := r.Get("mlops"); err != nil {
		t.Fatalf("Get(mlops) 失败: %v", err)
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
	r, _ := New([]Cluster{{Name: "maas", APIServer: "10.0.0.1", ControlPlanes: []string{"10.0.0.1"}, CAFingerprint: fpA}})
	_, err := r.Get("mlps")
	if err == nil || !strings.Contains(err.Error(), "maas") {
		t.Fatalf("未知集群的错误里应列出可用名字，实际: %v", err)
	}
}
