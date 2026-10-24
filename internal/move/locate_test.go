package move

import (
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/registry"
)

// 归属判定是"用户不必选命令"的全部依据，所以把边界穷举出来：
// 判错一处，移动就可能从错误的源集群摘节点，或者把有旧身份的节点直接接进新集群。
func TestDetectSource(t *testing.T) {
	caA, caB, caC := "aaaa1111", "bbbb2222", "cccc3333"
	mlops := registry.Cluster{Name: "mlops", CAFingerprint: caA}
	maas := registry.Cluster{Name: "maas", CAFingerprint: caB}
	other := registry.Cluster{Name: "other", CAFingerprint: caC}
	all := []registry.Cluster{mlops, maas, other}

	cases := []struct {
		name      string
		nodeCA    string
		declared  *registry.Cluster
		to        registry.Cluster
		resuming  bool
		wantSrc   string // 期望源集群名（空 = 无源）
		wantNoSrc bool
		wantErr   string // 期望错误里包含的子串（空 = 不应报错）
	}{
		{
			name:   "未声明源集群：身份属于 A 就判定 A",
			nodeCA: caA, to: maas, wantSrc: "mlops",
		},
		{
			name:   "未声明源集群：身份不属于任何注册集群 → 无源",
			nodeCA: "ffff9999", to: maas, wantNoSrc: true,
		},
		{
			name:   "未声明源集群：节点没有身份（干净节点）→ 无源",
			nodeCA: "", to: maas, wantNoSrc: true,
		},
		{
			name:   "未声明源集群：身份已经是目标 → 拒绝（不必做任何事）",
			nodeCA: caB, to: maas, wantErr: "已经在目标集群",
		},
		{
			name:   "resume：身份已经是目标 → 放行（join 已完成是正常终态）",
			nodeCA: caB, to: maas, resuming: true, wantNoSrc: true,
		},
		{
			name:   "声明了源集群且与身份一致 → 有源",
			nodeCA: caA, declared: &mlops, to: maas, wantSrc: "mlops",
		},
		{
			name:   "声明了源集群但身份属于别人 → 拒绝并指名实际归属（防敲错）",
			nodeCA: caC, declared: &mlops, to: maas, wantErr: "实际属于集群 other",
		},
		{
			name:   "声明了源集群但节点没有身份 → 拒绝（提示去掉 --from）",
			nodeCA: "", declared: &mlops, to: maas, wantErr: "去掉 --from",
		},
		{
			name:   "resume：已 detach 所以没身份 → 放行（中途状态）",
			nodeCA: "", declared: &mlops, to: maas, resuming: true, wantSrc: "mlops",
		},
		{
			name:   "resume：已 join 所以是目标身份 → 放行（中途状态）",
			nodeCA: caB, declared: &mlops, to: maas, resuming: true, wantSrc: "mlops",
		},
		{
			name:   "声明了源集群但身份不在注册表 → 拒绝并指明位置不明",
			nodeCA: "ffff9999", declared: &mlops, to: maas, wantErr: "位置不明",
		},
		{
			name:   "声明源集群时目标是自己 → 拒绝（--from/--to 相同由上层拦住，这里兜底）",
			nodeCA: caA, declared: &mlops, to: mlops, wantErr: "已经在目标集群",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := detectSource(c.nodeCA, c.declared, c.to, all, c.resuming)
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
				if !got.NoSource || got.Source != nil {
					t.Fatalf("应判定为无源，实际: %+v", got)
				}
				return
			}
			if got.Source == nil {
				t.Fatalf("应判定出源集群 %s，实际无源", c.wantSrc)
			}
			if got.Source.Name != c.wantSrc || got.NoSource {
				t.Fatalf("源集群 = %s（NoSource=%v），期望 %s", got.Source.Name, got.NoSource, c.wantSrc)
			}
		})
	}
}

// TestDetectSourceAmbiguousRegistry 锁住"注册表里同一套集群登记了两遍"这种情况：
// CA 相同但名字不同，工具必须拒绝判定而不是随便挑一个。
func TestDetectSourceAmbiguousRegistry(t *testing.T) {
	same := "aaaa1111"
	dup1 := registry.Cluster{Name: "mlops", CAFingerprint: same}
	dup2 := registry.Cluster{Name: "mlops-old", CAFingerprint: same}
	maas := registry.Cluster{Name: "maas", CAFingerprint: "bbbb2222"}

	all := []registry.Cluster{dup1, dup2, maas}
	_, err := detectSource(same, nil, maas, all, false)
	if err == nil || !strings.Contains(err.Error(), "无法判定源集群") {
		t.Fatalf("重复登记应当拒绝判定，实际: %v", err)
	}
	// 声明了 --from 时同理：另一个同名 CA 的登记项必须被指出来
	_, err = detectSource("cccc3333", &dup1, maas, all, false)
	if err == nil || !strings.Contains(err.Error(), "位置不明") {
		t.Fatalf("身份不在注册表时应报位置不明，实际: %v", err)
	}
}

// TestClustersByCAExcludesTarget 锁住"排除目标集群"这件事：
// 否则目标集群自己会被当成源集群，判出"从 maas 搬到 maas"。
func TestClustersByCAExcludesTarget(t *testing.T) {
	to := registry.Cluster{Name: "maas", CAFingerprint: "bbbb2222"}
	all := []registry.Cluster{
		{Name: "mlops", CAFingerprint: "aaaa1111"},
		to,
	}
	if got := clustersByCA(all, "bbbb2222", to.Name); len(got) != 0 {
		t.Fatalf("目标集群不应出现在源候选里: %+v", got)
	}
	if got := clustersByCA(all, "aaaa1111", to.Name); len(got) != 1 || got[0].Name != "mlops" {
		t.Fatalf("应只匹配 mlops: %+v", got)
	}
	// 空 CA 不能匹配任何集群（否则"没有身份"会被判成"属于某集群"）
	if got := clustersByCA(all, "", to.Name); len(got) != 0 {
		t.Fatalf("空 CA 不应匹配任何集群: %+v", got)
	}
}
