package move

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// status 是操作者现场唯一的观察入口，它给出的"这台机器现在属于谁"必须与搬运时的判定一致：
// 同一份事实、同一套结论，否则会出现"status 说无主、move 说属于 A"这种自相矛盾。
func TestClassifyIdentity(t *testing.T) {
	all := []registry.Cluster{
		{Name: "cluster-a", CAFingerprint: "aaaa1111"},
		{Name: "cluster-b", CAFingerprint: "bbbb2222"},
	}
	cases := []struct {
		name     string
		facts    nodefacts.Facts
		wantName string
		wantKind string
	}{
		{"干净节点", nodefacts.Facts{}, "", "detached"},
		{"只有引导残留", nodefacts.Facts{BootstrapKubeletConf: true}, "", "bootstrap"},
		{"未注册的 CA", nodefacts.Facts{CAFingerprint: "ffff9999", KubeletConf: true}, "", "unregistered"},
		{"完整成员", nodefacts.Facts{CAFingerprint: "bbbb2222", KubeletConf: true}, "cluster-b", "member"},
		{"只有 CA 没有 kubelet.conf（join 半途而废）", nodefacts.Facts{CAFingerprint: "bbbb2222"}, "cluster-b", "half-join"},
		{"只剩 CA 没有 kubelet.conf（半摘除）", nodefacts.Facts{CAFingerprint: "aaaa1111"}, "cluster-a", "half-join"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			name, kind := classifyIdentity(c.facts, all)
			if name != c.wantName || kind != c.wantKind {
				t.Fatalf("得到 (%q,%q)，期望 (%q,%q)", name, kind, c.wantName, c.wantKind)
			}
		})
	}
}

// TestClassifyIdentityShowsDuplicates 锁定"注册表里同一套集群登记两遍"时 status 的呈现：
// 搬运路径会直接拒绝判定，status 不是执行动作、所以只报告——但两个名字都必须露出来，
// 否则人去查 --from 时会发现自己不知道该填哪个。
func TestClassifyIdentityShowsDuplicates(t *testing.T) {
	all := []registry.Cluster{
		{Name: "cluster-a", CAFingerprint: "aaaa1111"},
		{Name: "cluster-a-old", CAFingerprint: "aaaa1111"},
	}
	name, kind := classifyIdentity(nodefacts.Facts{CAFingerprint: "aaaa1111", KubeletConf: true}, all)
	if kind != "member" {
		t.Fatalf("kind = %q", kind)
	}
	if !strings.Contains(name, "cluster-a") || !strings.Contains(name, "cluster-a-old") {
		t.Fatalf("重复登记的两个名字都应出现，实际 %q", name)
	}
}

func TestNodeStatusOK(t *testing.T) {
	if !(&NodeStatus{}).OK() {
		t.Fatal("没有问题就是健康")
	}
	if (&NodeStatus{Health: []string{"x"}}).OK() {
		t.Fatal("有问题就不健康")
	}
}

func TestYesNo(t *testing.T) {
	if yesNo(true) != "有" || yesNo(false) != "无" {
		t.Fatal("yesNo 输出必须是「有/无」，不能是 true/false（中文报告里会很不协调）")
	}
}
