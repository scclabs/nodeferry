package move

import (
	"fmt"
	"strconv"
	"strings"
)

// 支持区间与 docs/compatibility.md 一致：kubespray v2.32.0 支持 1.34–1.36。
// 改这里必须同步改文档——version_test.go 会读文档核对，锁住两者不许各说各话。
var supportedK8sMinors = []int{34, 35, 36}

const (
	// minContainerdMajor 是基线要求：1.34 起 KubeletCgroupDriverFromCRI 转正，
	// 需要 CRI 的 RuntimeConfig RPC，containerd 2.0.0 起才提供。
	minContainerdMajor = 2
	// maxKubeletSkew 是上游 skew 策略：kubelet 最多落后 apiserver 3 个 minor，且不得更新。
	maxKubeletSkew = 3
)

// version 是解析后的点分版本号。
type version struct {
	Major, Minor, Patch int
	Raw                 string
}

// parseVersion 解析 "v1.36.4"、"1.36"、"2.3.5-1"、"v1.36.4+k3s1"、"v1.36.0-rc.1" 这类取值。
// 解析不出来就明确失败：宁可报"读不到版本"，也不要拿空值当通过。
func parseVersion(s string) (version, bool) {
	raw := strings.TrimSpace(s)
	t := strings.TrimPrefix(raw, "v")
	if i := strings.IndexAny(t, "+-"); i >= 0 {
		t = t[:i]
	}
	parts := strings.Split(t, ".")
	if len(parts) < 2 {
		return version{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return version{}, false
	}
	patch := 0
	if len(parts) >= 3 {
		patch, _ = strconv.Atoi(parts[2])
	}
	return version{Major: maj, Minor: min, Patch: patch, Raw: raw}, true
}

// inSupportedRange 判断是不是我们声明支持的 k8s minor。
func (v version) inSupportedRange() bool {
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
func (v version) atLeast(major, minor int) bool {
	return v.Major > major || (v.Major == major && v.Minor >= minor)
}

// skew 返回 v 相对 apiserver 的 minor 差值（正数表示比 apiserver 新）。
func (v version) skew(api version) int { return v.Minor - api.Minor }

// versionFacts 是一次版本门禁的输入。
type versionFacts struct {
	NodeKubelet    string // 节点 kubelet --version
	NodeKubeadm    string // 节点 kubeadm version -o short
	NodeContainerd string
	NodeRunc       string

	// APIServer 是目标集群 apiserver 的版本；拿不到时退化为目标控制面节点的 kubelet 版本。
	APIServer string
	// APIServerSource 说明 APIServer 的来源，只用于日志。
	APIServerSource string

	TargetKubeadm    string
	TargetContainerd string
	TargetRunc       string
}

// evaluate 按"受支持区间 + 上游 skew 规则"判定。
//
// 返回的 problems 属于"需人工确认"类：默认阻断，操作者确认可互换后可用 --allow-skew 放行；
// notes 只是提示，不阻断。原先的实现拿"kubelet+containerd+runc 字符串全等"当判据，
// 会把同 minor 不同 patch、控制面与 worker 的正常差异误判成失败。
func (v versionFacts) evaluate() (problems, notes []string) {
	node, nodeOK := parseVersion(v.NodeKubelet)
	api, apiOK := parseVersion(v.APIServer)

	if !nodeOK {
		problems = append(problems, fmt.Sprintf("读不到节点 kubelet 版本（%q）", v.NodeKubelet))
	} else if !node.inSupportedRange() {
		problems = append(problems, fmt.Sprintf("节点 kubelet %s 不在支持的 k8s 区间 %s（见 docs/compatibility.md）",
			node.Raw, supportedRangeText()))
	}
	if !apiOK {
		problems = append(problems, fmt.Sprintf("读不到目标集群 apiserver 版本（%q）", v.APIServer))
	} else if !api.inSupportedRange() {
		problems = append(problems, fmt.Sprintf("目标集群 apiserver %s 不在支持的 k8s 区间 %s（见 docs/compatibility.md）",
			api.Raw, supportedRangeText()))
	}

	if nodeOK && apiOK {
		switch d := node.skew(api); {
		case d > 0:
			problems = append(problems, fmt.Sprintf("节点 kubelet %s 比目标集群 apiserver %s 新（上游 skew 策略不允许）",
				node.Raw, api.Raw))
		case -d > maxKubeletSkew:
			problems = append(problems, fmt.Sprintf("节点 kubelet %s 比目标集群 apiserver %s 旧 %d 个 minor，超过上游允许的 %d 个",
				node.Raw, api.Raw, -d, maxKubeletSkew))
		case node.Patch != api.Patch:
			notes = append(notes, fmt.Sprintf("kubelet %s 与 apiserver %s 的 patch 不同（同 minor 内属正常，kubelet 会走自己的版本）",
				node.Raw, api.Raw))
		}
	}

	// kubeadm：kubeadm 的 KubernetesVersionCheck 会在"集群版本 ≥ kubeadm minor+1"时直接报错，
	// 也就是说节点上的 kubeadm 绝不能比目标集群旧，否则 join 必失败。
	if nk, ok1 := parseVersion(v.NodeKubeadm); ok1 {
		if tk, ok2 := parseVersion(v.TargetKubeadm); ok2 && nk.Minor < tk.Minor {
			problems = append(problems, fmt.Sprintf("节点 kubeadm %s 旧于目标集群 kubeadm %s：kubeadm 的 KubernetesVersionCheck 会直接拒绝 join",
				nk.Raw, tk.Raw))
		}
	} else {
		notes = append(notes, fmt.Sprintf("读不到节点 kubeadm 版本（%q），未核对 kubeadm 的版本约束", v.NodeKubeadm))
	}

	// containerd：基线要求 ≥ 2.0.0（1.34 起需要 CRI 的 RuntimeConfig）。
	if cd, ok := parseVersion(v.NodeContainerd); !ok {
		notes = append(notes, fmt.Sprintf("读不到节点 containerd 版本（%q）", v.NodeContainerd))
	} else if !cd.atLeast(minContainerdMajor, 0) {
		problems = append(problems, fmt.Sprintf("节点 containerd %s 低于 %d.0.0：目标集群 1.34+ 需要 CRI 的 RuntimeConfig RPC",
			cd.Raw, minContainerdMajor))
	} else if tcd, ok := parseVersion(v.TargetContainerd); ok && tcd.Minor != cd.Minor {
		notes = append(notes, fmt.Sprintf("节点 containerd %s 与目标控制面 %s 的 minor 不同", cd.Raw, tcd.Raw))
	}
	if nr, ok1 := parseVersion(v.NodeRunc); ok1 {
		if tr, ok2 := parseVersion(v.TargetRunc); ok2 && nr.Minor != tr.Minor {
			notes = append(notes, fmt.Sprintf("节点 runc %s 与目标控制面 %s 的 minor 不同", nr.Raw, tr.Raw))
		}
	}
	return problems, notes
}

// supportedRangeText 把支持区间渲染成 "1.34–1.36"。
func supportedRangeText() string {
	if len(supportedK8sMinors) == 0 {
		return "(未声明)"
	}
	return fmt.Sprintf("1.%d–1.%d", supportedK8sMinors[0], supportedK8sMinors[len(supportedK8sMinors)-1])
}

// SupportedK8sRangeText 是声明支持的 k8s minor 区间（如 "1.34–1.36"）。
// CLI 的版本声明直接复用它，保证“对外声明”与“preflight 门禁”永远是同一个区间。
func SupportedK8sRangeText() string { return supportedRangeText() }

// SupportedFormText 是声明支持的唯一部署形态的一句话描述，
// 与 docs/compatibility.md 的“唯一支持形态”一节一致。
const SupportedFormText = "kubespray v2.32.0（Cilium + nftables kube-proxy）"
