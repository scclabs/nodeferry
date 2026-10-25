package cluster

import (
	"strings"
	"testing"
)

// 判据来自真机形态：池 /13、每节点掩码 24（下面的取值是文档地址，只要求形态一致）。
func TestPoolContainsRealWorldValues(t *testing.T) {
	const pool = "10.244.0.0/13"
	for _, cidr := range []string{
		"10.244.0.0/24", "10.244.11.0/24", "10.244.4.0/24", "10.247.255.0/24", // 池内取值（最后一个是池的上边界 /24）
	} {
		if err := PoolContains(pool, 24, cidr); err != nil {
			t.Errorf("%s 应当属于 %s: %v", cidr, pool, err)
		}
	}
	cases := map[string]string{
		"10.255.8.0/24":  "不属于池（落在池外，例如 Service CIDR 一侧）",
		"172.32.0.0/24":  "超出池上界",
		"10.244.11.0/16": "掩码不是 24（比池内块大）",
		"10.244.11.0/28": "掩码不是 24（过小）",
	}
	for cidr, why := range cases {
		if err := PoolContains(pool, 24, cidr); err == nil {
			t.Errorf("%s 应当被拒绝：%s", cidr, why)
		}
	}
	if err := PoolContains("not-a-cidr", 24, "10.244.0.0/24"); err == nil {
		t.Error("非法池网段应报错")
	}
	if err := PoolContains(pool, 24, ""); err == nil {
		t.Error("空节点网段必须报错（取不到值 = 失败）")
	}
}

// TestPoolContainsCrossClusterResidue 覆盖"带着另一套集群的旧块加入"这一真实故障：
// 两套集群池相同，因此必须靠掩码与池边界判定，而不是靠"和 Node.spec.podCIDR 相等"。
// TestPoolContainsRequiresMaskSize 锁定"取不到掩码 = 失败"。
//
// 早期实现用 `maskSize > 0 && ...` 的条件，掩码缺失（=0）时静默跳过掩码比较，
// 而 design.md 把"掩码一致"列为验收判据之一——静默降级就是假绿灯。
func TestPoolContainsRequiresMaskSize(t *testing.T) {
	for _, mask := range []int{0, -1} {
		if err := PoolContains("10.244.0.0/13", mask, "10.244.11.0/24"); err == nil {
			t.Errorf("maskSize=%d 必须报错（不得静默跳过掩码核对）", mask)
		}
	}
}

func TestPoolContainsCrossClusterResidue(t *testing.T) {
	err := PoolContains("10.244.0.0/13", 24, "10.255.5.0/24")
	if err == nil || !strings.Contains(err.Error(), "不在集群池") {
		t.Fatalf("跨池残留必须被拒绝，实际: %v", err)
	}
}
