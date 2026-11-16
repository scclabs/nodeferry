package gate

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// 本节测试锁住三件事：
//  1. 版本解析对真实取值（`v1.36.4+k3s1`、`2.3.5-1`、`v1.36.0-rc.1`）都对；
//  2. 节点版本不在支持区间时**硬失败**（不是提示）；
//  3. 代码接受/拒绝的 k8s minor 与 docs/compatibility.md 的支持矩阵一致——支持范围
//     是对外承诺，不许代码与文档各说各话。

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

func TestCheckVersionsBlocksOutOfRange(t *testing.T) {
	cases := []struct {
		name    string
		kubelet string
		contain string
		wantSub string
	}{
		{"kubelet 不在支持区间", "v1.33.9", "2.1.4", "not within the supported k8s range"},
		{"读不到 kubelet 版本", "", "2.1.4", "cannot read node kubelet version"},
		{"kubelet 版本读得懂但不合法", "v1", "2.1.4", "cannot read node kubelet version"},
		{"containerd 低于 2.0.0", "v1.36.4", "1.7.24", "is below 2.0.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyEnv()
			f.KubeletVersion = tc.kubelet
			f.ContainerdVersion = tc.contain
			problems, _, _ := runGates(f, "192.0.2.21")
			if !containsSub(problems, tc.wantSub) {
				t.Fatalf("blocking message should contain %q, got: %#v", tc.wantSub, problems)
			}
		})
	}
}

func TestCheckVersionsMissingContainerdIsOnlyANote(t *testing.T) {
	// containerd 版本读不到只记 note：镜像与运行时配置由 prep 负责，判不了不等于它会坏。
	// 与 kubelet 不同——后者是"这台机器能不能进这个集群"的前提，读不到就硬失败。
	f := healthyEnv()
	f.ContainerdVersion = ""
	problems, notes, _ := runGates(f, "192.0.2.21")
	if len(problems) != 0 {
		t.Fatalf("containerd 版本读不到不该阻断，实际: %#v", problems)
	}
	if !containsSub(notes, "containerd") {
		t.Fatalf("应当提示没核对 containerd 基线，实际: %#v", notes)
	}
}

// TestSupportedRangeMatchesDoc 锁住不变量：代码接受/拒绝的 k8s minor 必须与
// docs/compatibility.md 支持矩阵一致。
//
// 判据（而不是简单比对一行文案，因为文档还要区分"声明支持"与"能跑但不承诺"）：
//   - 代码接受的每一个 minor，文档里必须有被接受的行；
//   - 区间两端的下一个 minor（1.33 / 1.37）在文档里必须是"拒绝"；
//   - 文档明确拒绝的 minor 不能被代码接受。
func TestSupportedRangeMatchesDoc(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "compatibility.md"))
	if err != nil {
		t.Fatalf("读不到 docs/compatibility.md: %v", err)
	}
	reMinor := regexp.MustCompile(`1\.(\d+)`)
	// 只看"支持矩阵"这一节：文档后面还有 GPU Operator 的兼容表，行格式不同。
	inMatrix := false
	accepted := map[int]bool{}
	rejected := map[int]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "## "):
			inMatrix = strings.HasPrefix(line, "## 支持矩阵")
			continue
		case !inMatrix:
			continue
		}
		if !strings.HasPrefix(line, "|") {
			continue // 标题、说明段落、空行
		}
		cells := strings.Split(line, "|")
		if len(cells) < 8 {
			t.Fatalf("支持矩阵行格式不合预期: %s", line)
		}
		k8sCell := cells[2]
		statusCell := cells[7]
		isReject := strings.Contains(statusCell, "拒绝")
		for _, m := range reMinor.FindAllStringSubmatch(k8sCell, -1) {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				t.Fatalf("解析文档里的 minor 失败: %v", err)
			}
			if isReject {
				rejected[n] = true
			} else {
				accepted[n] = true
			}
		}
	}
	if len(accepted) == 0 {
		t.Fatal("docs/compatibility.md 的支持矩阵里找不到任何被接受的 k8s minor")
	}
	for _, m := range supportedK8sMinors {
		if !accepted[m] {
			t.Errorf("代码接受 1.%d，但文档没有对应的支持行", m)
		}
		if rejected[m] {
			t.Errorf("代码接受 1.%d，但文档把它列为拒绝", m)
		}
	}
	// 区间的两端之外必须被文档拒绝；代码一旦放宽区间，这里就会失败。
	for _, m := range []int{supportedK8sMinors[0] - 1, supportedK8sMinors[len(supportedK8sMinors)-1] + 1} {
		if !rejected[m] {
			t.Errorf("文档应把 1.%d 列为拒绝（代码当前区间 %s）", m, supportedRangeText())
		}
	}
}
