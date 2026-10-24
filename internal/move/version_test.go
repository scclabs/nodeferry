package move

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// healthyVersions 是一套"完全合规"的版本组合：基线 k8s 1.36 / containerd 2.3.5 / runc 1.4.3。
func healthyVersions() versionFacts {
	return versionFacts{
		NodeKubelet:      "v1.36.4",
		NodeKubeadm:      "v1.36.4",
		NodeContainerd:   "2.3.5",
		NodeRunc:         "1.4.3",
		APIServer:        "v1.36.4",
		APIServerSource:  "apiserver",
		TargetKubeadm:    "v1.36.4",
		TargetContainerd: "2.3.5",
		TargetRunc:       "1.4.3",
	}
}

func TestVersionGateHealthyPasses(t *testing.T) {
	problems, notes := healthyVersions().evaluate()
	if len(problems) != 0 {
		t.Fatalf("合规组合不应有阻断，实际: %#v", problems)
	}
	if len(notes) != 0 {
		t.Fatalf("合规组合不应有提示，实际: %#v", notes)
	}
}

// TestVersionGateAllowsSameMinorDifferentPatch 是这次改动的核心回归：
// 旧实现拿"kubelet+containerd+runc 字符串全等"当判据，同 minor 不同 patch 会被误拒。
func TestVersionGateAllowsSameMinorDifferentPatch(t *testing.T) {
	v := healthyVersions()
	v.NodeKubelet = "v1.36.2" // 同 minor、patch 更旧
	problems, notes := v.evaluate()
	if len(problems) != 0 {
		t.Fatalf("同 minor 不同 patch 不应阻断，实际: %#v", problems)
	}
	if !containsSub(notes, "patch 不同") {
		t.Fatalf("应提示 patch 差异，实际: %#v", notes)
	}
}

func TestVersionGateBlocks(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*versionFacts)
		wantSub string
	}{
		{"节点 minor 不在支持区间", func(v *versionFacts) { v.NodeKubelet = "v1.33.9" }, "不在支持的 k8s 区间"},
		{"目标 minor 不在支持区间", func(v *versionFacts) { v.APIServer = "v1.37.0" }, "不在支持的 k8s 区间"},
		{"低一个 minor 也不在区间", func(v *versionFacts) { v.NodeKubelet = "v1.33.0"; v.APIServer = "v1.34.0" }, "1.33"},
		{"kubelet 比 apiserver 新", func(v *versionFacts) { v.NodeKubelet = "v1.36.4"; v.APIServer = "v1.35.4" }, "比目标集群 apiserver"},
		{"kubelet 落后超过 3 个 minor", func(v *versionFacts) {
			v.NodeKubelet = "v1.32.1"
			v.APIServer = "v1.36.4"
		}, "超过上游允许的"},
		{"读不到 kubelet 版本", func(v *versionFacts) { v.NodeKubelet = "" }, "读不到节点 kubelet 版本"},
		{"读不到 apiserver 版本", func(v *versionFacts) { v.APIServer = "unknown" }, "读不到目标集群 apiserver 版本"},
		{"kubeadm 旧于目标集群", func(v *versionFacts) { v.NodeKubeadm = "v1.35.4" }, "拒绝 join"},
		{"containerd 低于 2.0.0", func(v *versionFacts) { v.NodeContainerd = "1.7.24" }, "低于 2.0.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := healthyVersions()
			tc.mutate(&v)
			problems, _ := v.evaluate()
			if len(problems) == 0 {
				t.Fatal("应被拦下，但没有产生任何阻断")
			}
			if !containsSub(problems, tc.wantSub) {
				t.Fatalf("阻断信息应包含 %q，实际: %#v", tc.wantSub, problems)
			}
		})
	}
}

// TestVersionGateThreeMinorSkewIsAllowed：落后 3 个 minor 是上游允许的上限，不能误伤。
// 1.33 不在支持区间里，所以这里用"区间内最大跨度"来验证规则本身不越界。
func TestVersionGateSkewBoundary(t *testing.T) {
	v := healthyVersions()
	v.NodeKubelet = "v1.34.0"
	v.APIServer = "v1.36.4"
	problems, _ := v.evaluate()
	if containsSub(problems, "超过上游允许") {
		t.Fatalf("落后 2 个 minor 不应触发 skew 阻断: %#v", problems)
	}
}

func TestVersionGateNotesAreNotBlocking(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*versionFacts)
		wantSub string
	}{
		{"containerd minor 不同", func(v *versionFacts) { v.TargetContainerd = "2.2.0" }, "containerd"},
		{"runc minor 不同", func(v *versionFacts) { v.TargetRunc = "1.3.0" }, "runc"},
		{"读不到 kubeadm", func(v *versionFacts) { v.NodeKubeadm = "" }, "kubeadm"},
		{"读不到 containerd", func(v *versionFacts) { v.NodeContainerd = "" }, "containerd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := healthyVersions()
			tc.mutate(&v)
			problems, notes := v.evaluate()
			if len(problems) != 0 {
				t.Fatalf("提示类差异不应阻断，实际: %#v", problems)
			}
			if !containsSub(notes, tc.wantSub) {
				t.Fatalf("提示应包含 %q，实际: %#v", tc.wantSub, notes)
			}
		})
	}
}

func TestParseVersion(t *testing.T) {
	cases := []struct {
		in              string
		maj, min, patch int
		ok              bool
	}{
		{"v1.36.4", 1, 36, 4, true},
		{"1.36", 1, 36, 0, true},
		{"2.3.5-1", 2, 3, 5, true},
		{"v1.36.4+k3s1", 1, 36, 4, true},
		{"v1.36.0-rc.1", 1, 36, 0, true},
		{"1.7.24", 1, 7, 24, true},
		{"", 0, 0, 0, false},
		{"unknown", 0, 0, 0, false},
		{"v1", 0, 0, 0, false},
	}
	for _, tc := range cases {
		got, ok := parseVersion(tc.in)
		if ok != tc.ok || got.Major != tc.maj || got.Minor != tc.min || got.Patch != tc.patch {
			t.Errorf("parseVersion(%q) = (%+v,%v)，期望 (%d,%d,%d,%v)", tc.in, got, ok, tc.maj, tc.min, tc.patch, tc.ok)
		}
	}
}

func TestSupportedRangeText(t *testing.T) {
	if got := supportedRangeText(); got != "1.34–1.36" {
		t.Fatalf("支持区间文案 = %q", got)
	}
}

// TestSupportedRangeMatchesDoc 锁住不变量：代码里的支持区间必须与文档声明的一致。
// 支持范围是对外承诺，不许代码与文档各说各话。
func TestSupportedRangeMatchesDoc(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "compatibility.md"))
	if err != nil {
		t.Fatalf("读不到 docs/compatibility.md: %v", err)
	}
	re := regexp.MustCompile(`1\.(\d+)`)
	var declared []int
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, "声明支持（与 kubespray") {
			continue
		}
		for _, m := range re.FindAllStringSubmatch(line, -1) {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				t.Fatalf("解析文档里的 minor 失败: %v", err)
			}
			declared = append(declared, n)
		}
	}
	if len(declared) == 0 {
		t.Fatal("docs/compatibility.md 的支持矩阵里找不到声明支持的 k8s minor")
	}
	if len(declared) != len(supportedK8sMinors) {
		t.Fatalf("文档声明 %v，代码声明 %v", declared, supportedK8sMinors)
	}
	for i := range declared {
		if declared[i] != supportedK8sMinors[i] {
			t.Fatalf("文档声明 %v，代码声明 %v", declared, supportedK8sMinors)
		}
	}
}
