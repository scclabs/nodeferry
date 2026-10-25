package move

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/registry"
)

// 归属判定是"用户不必选命令"的全部依据，也是幂等的全部依据：判错一处，移动就可能从错误的
// 源集群摘节点、把有旧身份的节点直接接进新集群、或者把"搬完了"错判成"还得再搬一遍"。
// 因此这里把边界穷举出来，尤其是"半成品"（有 CA 但没有 kubelet.conf）这一类。
func TestDetectSource(t *testing.T) {
	caA, caB, caC := "aaaa1111", "bbbb2222", "cccc3333"
	clusterA := registry.Cluster{Name: "cluster-a", CAFingerprint: caA}
	clusterB := registry.Cluster{Name: "cluster-b", CAFingerprint: caB}
	other := registry.Cluster{Name: "other", CAFingerprint: caC}
	all := []registry.Cluster{clusterA, clusterB, other}

	full := func(ca string) nodeIdentity { return nodeIdentity{CAFingerprint: ca, KubeletConf: true} }
	half := func(ca string) nodeIdentity { return nodeIdentity{CAFingerprint: ca} }

	cases := []struct {
		name      string
		id        nodeIdentity
		declared  *registry.Cluster
		to        registry.Cluster
		reset     bool
		wantSrc   string // 期望源集群名（空 = 无源）
		wantNoSrc bool
		wantInTgt bool
		wantErr   string // 期望错误里包含的子串（空 = 不应报错）
	}{
		{
			name: "未声明源集群：完整身份属于 A 就判定 A",
			id:   full(caA), to: clusterB, wantSrc: "cluster-a",
		},
		{
			name: "未声明源集群：身份不属于任何注册集群 → 无源",
			id:   full("ffff9999"), to: clusterB, wantNoSrc: true,
		},
		{
			name: "未声明源集群：节点完全没有身份（干净节点）→ 无源",
			id:   nodeIdentity{}, to: clusterB, wantNoSrc: true,
		},
		{
			// 半成品是最容易判错的一类：kubeadm 先落 PKI 后写 kubelet.conf，
			// 只有 CA 时它不是目标集群的成员，必须清理重做。
			name: "未声明源集群：只有目标 CA 没有 kubelet.conf（join 半途而废）→ 无源",
			id:   half(caB), to: clusterB, wantNoSrc: true,
		},
		{
			name: "未声明源集群：已是目标集群的完整成员 → 只做验收",
			id:   full(caB), to: clusterB, wantInTgt: true,
		},
		{
			name: "未声明源集群：已是目标成员但显式 --reset → 推倒重来（无源）",
			id:   full(caB), to: clusterB, reset: true, wantNoSrc: true,
		},
		{
			name: "未声明源集群：CA 不在注册表但有 kubelet.conf → 无源（门禁再要 --reset）",
			id:   full("ffff9999"), to: clusterB, wantNoSrc: true,
		},
		{
			name: "声明了源集群且身份一致 → 有源",
			id:   full(caA), declared: &clusterA, to: clusterB, wantSrc: "cluster-a",
		},
		{
			// detach 中断后的真实状态：CA 还是 A，但身份文件已被归档。
			name: "声明了源集群且只剩 CA（上次 detach 中断）→ 仍有源，从现状继续",
			id:   half(caA), declared: &clusterA, to: clusterB, wantSrc: "cluster-a",
		},
		{
			name: "声明了源集群但身份属于别人 → 拒绝并指名实际归属（防敲错）",
			id:   full(caC), declared: &clusterA, to: clusterB, wantErr: "实际属于集群 other",
		},
		{
			name: "声明了源集群但节点没有身份 → 拒绝（提示去掉 --from）",
			id:   nodeIdentity{}, declared: &clusterA, to: clusterB, wantErr: "去掉 --from",
		},
		{
			name: "声明了源集群但身份不在注册表 → 拒绝并指明位置不明",
			id:   full("ffff9999"), declared: &clusterA, to: clusterB, wantErr: "位置不明",
		},
		{
			name: "声明了源集群但节点已是目标成员 → 拒绝并给出 status/--reset 两条出路",
			// 已经是目标成员：--from 不再拦人（批量/中断后重跑必须幂等），走只做验收
			id: full(caB), declared: &clusterA, to: clusterB, wantInTgt: true,
		},
		{
			name: "声明了源集群但节点已是目标成员且 --reset → 有源？不，推倒重来（无源）",
			id:   full(caB), declared: &clusterA, to: clusterB, reset: true, wantNoSrc: true,
		},
		{
			// 上一次 join 到目标集群只做了一半，操作者又照抄了带 --from 的旧命令。
			name: "声明了源集群但节点有目标 CA 而没 kubelet.conf → 提示去掉 --from 重跑",
			id:   half(caB), declared: &clusterA, to: clusterB, wantErr: "半途而废",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := detectSource(c.id, c.declared, c.to, all, c.reset)
			if c.wantErr != "" {
				if err == nil {
					t.Fatalf("应当报错（含 %q），实际无错：%+v", c.wantErr, got)
				}
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("错误信息应含 %q，实际: %v", c.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if c.wantNoSrc {
				if !got.NoSource || got.Source != nil || got.InTarget {
					t.Fatalf("应判定为无源，实际: %+v", got)
				}
				return
			}
			if c.wantInTgt {
				if !got.InTarget || got.Source != nil || got.NoSource {
					t.Fatalf("应判定为「已是目标成员」，实际: %+v", got)
				}
				return
			}
			if got.Source == nil {
				t.Fatalf("应判定出源集群 %s，实际无源", c.wantSrc)
			}
			if got.Source.Name != c.wantSrc || got.NoSource || got.InTarget {
				t.Fatalf("源集群 = %s（NoSource=%v InTarget=%v），期望 %s",
					got.Source.Name, got.NoSource, got.InTarget, c.wantSrc)
			}
		})
	}
}

// TestCompleteMemberNeedsBoth 锁住完整性判据：CA 与 kubelet.conf 缺一不可。
func TestCompleteMemberNeedsBoth(t *testing.T) {
	ca := "bbbb2222"
	if !(nodeIdentity{CAFingerprint: ca, KubeletConf: true}).completeMember(ca) {
		t.Fatal("CA + kubelet.conf 才是完整成员")
	}
	if (nodeIdentity{CAFingerprint: ca}).completeMember(ca) {
		t.Fatal("只有 CA（join 半途而废）不能算完整成员")
	}
	if (nodeIdentity{KubeletConf: true}).completeMember(ca) {
		t.Fatal("没有 CA 不能算完整成员")
	}
	if (nodeIdentity{CAFingerprint: ca, KubeletConf: true}).completeMember("") {
		t.Fatal("空 CA 不能匹配任何集群")
	}
}

// TestDetectSourceAmbiguousRegistry 锁住"注册表里同一套集群登记了两遍"这种情况：
// CA 相同但名字不同，工具必须拒绝判定而不是随便挑一个。
func TestDetectSourceAmbiguousRegistry(t *testing.T) {
	same := "aaaa1111"
	dup1 := registry.Cluster{Name: "cluster-a", CAFingerprint: same}
	dup2 := registry.Cluster{Name: "cluster-a-old", CAFingerprint: same}
	clusterB := registry.Cluster{Name: "cluster-b", CAFingerprint: "bbbb2222"}

	all := []registry.Cluster{dup1, dup2, clusterB}
	_, err := detectSource(nodeIdentity{CAFingerprint: same, KubeletConf: true}, nil, clusterB, all, false)
	if err == nil || !strings.Contains(err.Error(), "无法判定源集群") {
		t.Fatalf("重复登记应当拒绝判定，实际: %v", err)
	}
	// 声明了 --from 时同理：身份不在注册表里必须指出来
	_, err = detectSource(nodeIdentity{CAFingerprint: "cccc3333", KubeletConf: true}, &dup1, clusterB, all, false)
	if err == nil || !strings.Contains(err.Error(), "位置不明") {
		t.Fatalf("身份不在注册表时应报位置不明，实际: %v", err)
	}
}

// TestClustersByCAExcludesTarget 锁住"排除目标集群"这件事：
// 否则目标集群自己会被当成源集群，判出"从 clusterB 搬到 cluster-b"。
func TestClustersByCAExcludesTarget(t *testing.T) {
	to := registry.Cluster{Name: "cluster-b", CAFingerprint: "bbbb2222"}
	all := []registry.Cluster{
		{Name: "cluster-a", CAFingerprint: "aaaa1111"},
		to,
	}
	if got := clustersByCA(all, "bbbb2222", to.Name); len(got) != 0 {
		t.Fatalf("目标集群不应出现在源候选里: %+v", got)
	}
	if got := clustersByCA(all, "aaaa1111", to.Name); len(got) != 1 || got[0].Name != "cluster-a" {
		t.Fatalf("应只匹配 clusterA: %+v", got)
	}
	// 空 CA 不能匹配任何集群（否则"没有身份"会被判成"属于某集群"）
	if got := clustersByCA(all, "", to.Name); len(got) != 0 {
		t.Fatalf("空 CA 不应匹配任何集群: %+v", got)
	}
}
