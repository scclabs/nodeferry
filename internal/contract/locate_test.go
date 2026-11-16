package contract

import (
	"testing"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/registry"
)

// 测试用的两套集群：地址段用文档约定的占位地址（192.0.2.0/24）。
var (
	sampleClusterA = registry.Cluster{
		Name:          "cluster-a",
		APIServer:     "192.0.2.11",
		ControlPlanes: []string{"192.0.2.11", "192.0.2.12"},
		CAFingerprint: sampleCAFingerprint,
	}
	sampleClusterB = registry.Cluster{
		Name:          "cluster-b",
		APIServer:     "192.0.2.21",
		ControlPlanes: []string{"192.0.2.21", "192.0.2.22"},
		CAFingerprint: sampleCAFingerprintB,
	}
)

func testRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg, err := registry.New([]registry.Cluster{sampleClusterA, sampleClusterB})
	if err != nil {
		t.Fatalf("failed to construct registry: %v", err)
	}
	return reg
}

// TestLocate 穷举"节点现状 → 该走哪条路、下一步做什么"的全部组合。
//
// 这是 U1 最该被穷举的一段逻辑：判错的代价不是"多跑一步"，而是把一台正活在别的集群里的
// 机器拆出来、或者把 join 半途的节点当成已完成。
func TestLocate(t *testing.T) {
	reg := testRegistry(t)
	to := sampleClusterB
	unknownCA := "ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00ff00"

	cases := []struct {
		name       string
		facts      nodefacts.Facts
		wantPath   Path
		wantAction Action
	}{
		{
			name: "already a full member of the target cluster",
			facts: nodefacts.Facts{CAFingerprint: to.CAFingerprint, KubeletConf: true, KubeletState: "active",
				ClientCertCN: "system:node:exec-01", ProxyUpstreams: to.ControlPlanes},
			wantPath:   PathVerifyOnly,
			wantAction: ActionVerify,
		},
		{
			// 真机 2026-11-14：kubeadm 起 kubelet 失败时只留下 kubelet.conf、没有客户端证书，
			// kubelet 一直重启（KubeletState 不是 active）。这种节点**不是**完整成员：
			// 判成完整就只剩只读验收，而验收只会失败，节点停在半途没人能修。
			name: "half-done identity: kubelet.conf present, client cert absent, kubelet not running",
			facts: nodefacts.Facts{CAFingerprint: to.CAFingerprint, KubeletConf: true, KubeletState: "activating",
				ProxyUpstreams: to.ControlPlanes},
			wantPath:   PathNoSource,
			wantAction: ActionJoin,
		},
		{
			// 出口：kubelet 在跑说明它已经加载成功了一份客户端身份（证书文件读不到而已）。
			// 判据读不到不该升级成"给一台健康机器开窗口"——cutover 是破坏性的。
			name: "cert file unreadable but kubelet running: still treated as a full member",
			facts: nodefacts.Facts{CAFingerprint: to.CAFingerprint, KubeletConf: true, KubeletState: "active",
				ProxyUpstreams: to.ControlPlanes},
			wantPath:   PathVerifyOnly,
			wantAction: ActionVerify,
		},
		{
			name:       "already a target member, but proxy still points elsewhere: still a full member, left for verify to catch",
			facts:      nodefacts.Facts{CAFingerprint: to.CAFingerprint, KubeletConf: true, KubeletState: "active", ProxyUpstreams: sampleClusterA.ControlPlanes},
			wantPath:   PathVerifyOnly,
			wantAction: ActionVerify,
		},
		{
			// 窗口凭据还在本地 = 上一次 join 没走到收尾。这时必须保留 join：
			// 它是唯一会删掉那份明文凭据的动作（真机 2026-11-14 的缺陷）。
			name: "already a full member, but window credentials remain locally: keep join to finish",
			facts: nodefacts.Facts{CAFingerprint: to.CAFingerprint, KubeletConf: true,
				KubeletState: "active", ProxyUpstreams: to.ControlPlanes, JoinSpecPresent: true},
			wantPath:   PathVerifyOnly,
			wantAction: ActionJoin,
		},
		{
			name:       "clean node: no identity, no proxy",
			facts:      nodefacts.Facts{Hostname: "gpu-b1", KubeletState: "inactive"},
			wantPath:   PathNoSource,
			wantAction: ActionCutover,
		},
		{
			// 代理指向目标 ≠ 窗口还能接着走：窗口凭据是 cutover 写下去的，
			// 它不在（reset 之后就是这样）就必须重开窗口，否则 join 无从下手。
			name:       "clean node, proxy points to target, but no local window credentials: must reopen the window",
			facts:      nodefacts.Facts{KubeletState: "inactive", ProxyUpstreams: to.ControlPlanes},
			wantPath:   PathNoSource,
			wantAction: ActionCutover,
		},
		{
			name: "clean node, proxy points to target, window credentials local: last run was interrupted within the window, continue join",
			facts: nodefacts.Facts{KubeletState: "inactive", ProxyUpstreams: to.ControlPlanes,
				JoinSpecPresent: true},
			wantPath:   PathNoSource,
			wantAction: ActionJoin,
		},
		{
			name:       "only target CA, no kubelet.conf (join half-done), proxy not yet repointed",
			facts:      nodefacts.Facts{CAFingerprint: to.CAFingerprint, KubeletConf: false, ProxyUpstreams: sampleClusterA.ControlPlanes},
			wantPath:   PathNoSource,
			wantAction: ActionCutover,
		},
		{
			name:       "only target CA, proxy points to target: finish join forward",
			facts:      nodefacts.Facts{CAFingerprint: to.CAFingerprint, KubeletConf: false, ProxyUpstreams: to.ControlPlanes},
			wantPath:   PathNoSource,
			wantAction: ActionJoin,
		},
		{
			name:       "live member of the source cluster: open a window",
			facts:      nodefacts.Facts{CAFingerprint: sampleClusterA.CAFingerprint, KubeletConf: true, KubeletState: "active", ProxyUpstreams: sampleClusterA.ControlPlanes},
			wantPath:   PathSource,
			wantAction: ActionCutover,
		},
		{
			name:       "source cluster half-removed (kubelet stopped, identity moved away): continue from current state",
			facts:      nodefacts.Facts{CAFingerprint: sampleClusterA.CAFingerprint, KubeletConf: false, KubeletState: "inactive"},
			wantPath:   PathSource,
			wantAction: ActionCutover,
		},
		{
			name:       "unfamiliar CA + full identity: location unknown, cannot decide automatically",
			facts:      nodefacts.Facts{CAFingerprint: unknownCA, KubeletConf: true, KubeletState: "active"},
			wantPath:   PathAmbiguous,
			wantAction: "",
		},
		{
			name:       "unfamiliar CA + leftovers only, proxy not repointed: clean up and redo",
			facts:      nodefacts.Facts{CAFingerprint: unknownCA, KubeletConf: false},
			wantPath:   PathNoSource,
			wantAction: ActionCutover,
		},
		{
			name:       "unfamiliar CA + leftovers only, proxy points to target: continue join",
			facts:      nodefacts.Facts{CAFingerprint: unknownCA, KubeletConf: false, ProxyUpstreams: to.ControlPlanes},
			wantPath:   PathNoSource,
			wantAction: ActionJoin,
		},
		{
			name:       "proxy covers only part of the target control plane: does not count as pointing to target",
			facts:      nodefacts.Facts{ProxyUpstreams: []string{to.ControlPlanes[0]}},
			wantPath:   PathNoSource,
			wantAction: ActionCutover,
		},
		{
			name:       "proxy points to both target and old cluster: does not count as pointing to target",
			facts:      nodefacts.Facts{ProxyUpstreams: []string{sampleClusterA.ControlPlanes[0], to.ControlPlanes[0], to.ControlPlanes[1]}},
			wantPath:   PathNoSource,
			wantAction: ActionCutover,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Locate(tc.facts, reg, to)
			if got.Path != tc.wantPath {
				t.Errorf("path is %q, want %q (reason: %s)", got.Path, tc.wantPath, got.Reason)
			}
			if got.NextAction != tc.wantAction {
				t.Errorf("next action is %q, want %q (reason: %s)", got.NextAction, tc.wantAction, got.Reason)
			}
			if got.Reason == "" {
				t.Error("the conclusion must include a reason that can be copied into logs/reports")
			}
			// 纯函数：同样输入必须同样输出（不读时钟、不读环境、不留状态）。
			if again := Locate(tc.facts, reg, to); again != got {
				t.Errorf("two calls gave different conclusions: %+v vs %+v", got, again)
			}
		})
	}
}

// TestLocateRequiresUnambiguousOwnership 断言"注册表里两套集群共用 CA"这种配置错误
// 在加载阶段就被拦住——Locate 的判定完全依赖"CA 指纹唯一"这个前提。
func TestLocateRequiresUnambiguousOwnership(t *testing.T) {
	dup := sampleClusterA
	dup.Name = "cluster-c"
	if _, err := registry.New([]registry.Cluster{sampleClusterA, dup}); err == nil {
		t.Fatal("two clusters sharing a CA fingerprint should be rejected: otherwise 'which cluster this node belongs to' cannot be determined")
	}
}
