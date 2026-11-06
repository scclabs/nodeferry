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

// TestUsesLocalProxy：控制面与计算节点的代理判据必须分开。
//
// 真机核对（2026-11-06，192.168.3.21 控制面 / 192.168.3.52 计算节点）：
//   - 控制面 /etc/kubernetes/manifests 里只有 apiserver/controller-manager/scheduler/kube-vip，
//     **没有** nginx-proxy.yml，kubelet.conf 的 server 指向它自己的 IP；
//   - 计算节点有 nginx-proxy.yml，kubelet.conf 指向 localhost:6443。
//
// 所以"读 nginx upstream"这条判据只适用于计算节点。对控制面套用它，会得到
// "读取 nginx upstream 失败"的假告警——把一台完全健康的机器报成异常。
func TestUsesLocalProxy(t *testing.T) {
	if usesLocalProxy(nodefacts.Facts{}) {
		t.Fatal("没有 nginx-proxy 清单的机器不该被判为依赖本地代理")
	}
	controlPlane := nodefacts.Facts{KubeletServer: "https://192.168.3.21:6443"}
	if usesLocalProxy(controlPlane) {
		t.Fatal("控制面（直连自身 apiserver）不该被判为依赖本地代理")
	}
	worker := nodefacts.Facts{
		KubeletServer: "https://localhost:6443",
		Env:           nodefacts.EnvFacts{ProxyManifest: true},
	}
	if !usesLocalProxy(worker) {
		t.Fatal("有 nginx-proxy 清单的计算节点必须被判为依赖本地代理")
	}
}

// TestUsesLocalProxyIgnoresMissingProxyOnProxyNode：判据必须取"清单在不在"，
// 不能取"kubelet.conf 是否写着 localhost"。
//
// 反例很重要：代理该在而没起来时，kubelet.conf 仍写 localhost，但清单是在的——
// 若用 kubelet.conf 当判据就会认为"不需要代理"而放行，漏掉一个真问题。
func TestUsesLocalProxyIgnoresMissingProxyOnProxyNode(t *testing.T) {
	proxyNodeButServerIsLocalhost := nodefacts.Facts{
		KubeletServer: "https://localhost:6443",
		Env:           nodefacts.EnvFacts{ProxyManifest: true},
	}
	if !usesLocalProxy(proxyNodeButServerIsLocalhost) {
		t.Fatal("有代理清单就必须核对 upstream，哪怕 kubelet.conf 写着 localhost")
	}
	// 反向：清单不在，即便 server 写着 localhost（例如代理已被人工清掉），也不算"依赖代理"。
	noManifest := nodefacts.Facts{KubeletServer: "https://localhost:6443"}
	if usesLocalProxy(noManifest) {
		t.Fatal("判据是清单在不在，不是 kubelet.conf 的内容")
	}
}

// TestCheckUpstreams：代理 upstream 必须**恰好**等于目标控制面清单。
//
// 这是"会连错集群"的最后一道判据，但它在真机上只能靠改坏 nginx 配置来验证
// （拿活节点做破坏性实验）。拆成纯函数后用表驱动就能穷举，包括真机上最难造的场景。
func TestCheckUpstreams(t *testing.T) {
	want := []string{"192.168.3.31", "192.168.3.32", "192.168.3.33"}
	cases := []struct {
		name    string
		got     []string
		want    []string
		wantErr string
	}{
		{"完全一致", []string{"192.168.3.31", "192.168.3.32", "192.168.3.33"}, want, ""},
		{"顺序不同不算错（集合比较）", []string{"192.168.3.33", "192.168.3.31", "192.168.3.32"}, want, ""},
		{"少一台：会连错集群", []string{"192.168.3.31", "192.168.3.32"}, want, "≠"},
		{"多一台：混入了别的集群", []string{"192.168.3.31", "192.168.3.32", "192.168.3.33", "10.0.0.9"}, want, "≠"},
		{"指向源集群（搬迁没生效）", []string{"192.168.3.21", "192.168.3.22", "192.168.3.23"}, want, "≠"},
		{"完全为空（nginx 配置读不出 server）", nil, want, "≠"},
		{"一台都不对", []string{"10.99.99.99"}, want, "≠"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkUpstreams(c.got, c.want)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("不该报错，实际: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("必须报错：upstream 不一致意味着节点会连错集群")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("错误信息应含 %q，实际: %v", c.wantErr, err)
			}
		})
	}
}

// TestCheckUpstreamsDoesNotMutateInput：只读入参（调用方可能还要用原切片）。
func TestCheckUpstreamsDoesNotMutateInput(t *testing.T) {
	got := []string{"b", "a"}
	want := []string{"a", "b"}
	if err := checkUpstreams(got, want); err != nil {
		t.Fatal(err)
	}
	if got[0] != "b" || want[0] != "a" {
		t.Fatalf("入参被就地排序了: got=%v want=%v", got, want)
	}
}
