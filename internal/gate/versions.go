package gate

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// 本节是**版本类**前提判据：节点自己的 kubelet 与 containerd 是否落在声明支持的形态里。
//
// 它是 U5 从旧的 SSH 执行链（internal/move/version.go）搬过来的**节点本地**那一半：
// 支持区间、containerd 基线、以及"读不到版本就不放行"。搬到 gate 之后它与其他判据
// 一样参与决策拍——不满足就不开窗口（contract-actions.md §2）。
//
// 没搬过来的那一半（与**目标集群** apiserver 的版本比较、kubelet skew、kubeadm 版本约束）
// 需要目标控制面版本作为输入：旧实现是 SSH 到目标控制面读 admin.conf 时顺带取回来的，
// 那条通路在 U5 已经不存在。**这是已知缺口**（见 dev-plan-by-boundary.md 的 U5 落进展）：
// 补法是让 hub 从目标集群 API 读版本再传进来，而不是把 SSH 读法留着。
//
// 支持区间与 docs/compatibility.md 一致：kubespray v2.32.0 支持 1.34–1.36。
// 改这里必须同步改文档——versions_test.go 会读文档的支持矩阵核对，锁住两者不许各说各话。
var supportedK8sMinors = []int{34, 35, 36}

const (
	// minContainerdMajor 是基线要求：1.34 起 KubeletCgroupDriverFromCRI 转正，
	// 需要 CRI 的 RuntimeConfig RPC，containerd 2.0.0 起才提供。
	minContainerdMajor = 2
)

// k8sVersion 是解析后的点分版本号。
type k8sVersion struct {
	Major, Minor, Patch int
	Raw                 string
}

// parseVersion 解析 "v1.36.4"、"1.36"、"2.3.5-1"、"v1.36.4+k3s1"、"v1.36.0-rc.1" 这类取值。
// 解析不出来就明确失败：宁可报"读不到版本"，也不要拿空值当通过。
func parseVersion(s string) (k8sVersion, bool) {
	raw := strings.TrimSpace(s)
	t := strings.TrimPrefix(raw, "v")
	if i := strings.IndexAny(t, "+-"); i >= 0 {
		t = t[:i]
	}
	parts := strings.Split(t, ".")
	if len(parts) < 2 {
		return k8sVersion{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return k8sVersion{}, false
	}
	patch := 0
	if len(parts) >= 3 {
		patch, _ = strconv.Atoi(parts[2])
	}
	return k8sVersion{Major: maj, Minor: min, Patch: patch, Raw: raw}, true
}

// inSupportedRange 判断是不是我们声明支持的 k8s minor。
func (v k8sVersion) inSupportedRange() bool {
	if v.Major != 1 {
		return false
	}
	for _, m := range supportedK8sMinors {
		if v.Minor == m {
			return true
		}
	}
	return false
}

// atLeast 判断版本是否不低于 major.minor。
func (v k8sVersion) atLeast(major, minor int) bool {
	if v.Major != major {
		return v.Major > major
	}
	return v.Minor >= minor
}

// supportedRangeText 把支持区间渲染成 "1.34–1.36"。
func supportedRangeText() string {
	if len(supportedK8sMinors) == 0 {
		return "(not declared)"
	}
	return fmt.Sprintf("1.%d–1.%d", supportedK8sMinors[0], supportedK8sMinors[len(supportedK8sMinors)-1])
}

// SupportedK8sRangeText 是声明支持的 k8s minor 区间（如 "1.34–1.36"）。
// CLI 的版本声明直接复用它，保证"对外声明"与"门禁判据"永远是同一个区间。
func SupportedK8sRangeText() string { return supportedRangeText() }

// SupportedFormText 是声明支持的唯一部署形态的一句话描述，
// 与 docs/compatibility.md 的"唯一支持形态"一节一致。
const SupportedFormText = "kubespray v2.32.0（Cilium + nftables kube-proxy）"

// checkVersions 判节点自己的版本是否落在支持区间里（纯节点本地判据，不需要目标集群）。
//
// 取不到的两种待遇不同，与旧 preflight 一致：
//   - **kubelet 版本读不到 → 硬失败**：它是"这台机器能不能进这个集群"的前提，
//     而 kubelet 在节点上是既有的（不是我们装的），读不到通常意味着路径/权限出了问题；
//   - **containerd 版本读不到 → 只记 note**：镜像与运行时配置由 prep 负责，
//     这里判不了不等于它会坏。
func (g *gate) checkVersions(f nodefacts.Facts) (notes []string) {
	if kv, ok := parseVersion(f.KubeletVersion); !ok {
		g.failf("cannot read node kubelet version (%q): cannot confirm it is within the supported k8s range %s (see docs/compatibility.md)",
			f.KubeletVersion, supportedRangeText())
	} else if !kv.inSupportedRange() {
		g.failf("node kubelet %s is not within the supported k8s range %s (see docs/compatibility.md)",
			kv.Raw, supportedRangeText())
	}
	cd, ok := parseVersion(f.ContainerdVersion)
	switch {
	case !ok:
		notes = append(notes, fmt.Sprintf("cannot read node containerd version (%q), the %d.0.0 baseline was not checked",
			f.ContainerdVersion, minContainerdMajor))
	case !cd.atLeast(minContainerdMajor, 0):
		g.failf("node containerd %s is below %d.0.0: target cluster 1.34+ requires the CRI RuntimeConfig RPC",
			cd.Raw, minContainerdMajor)
	}
	return notes
}
