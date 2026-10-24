package cli

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// 版本号规范（x.y.z）由仓库根的 VERSION 文件唯一决定，Makefile 读它并注入 Version，
// 构建前还会校验格式。这里把同一套不变量在单测里再锁一遍，因为"人忘了改"比"格式写错"
// 更常见：发版时改了 CHANGELOG 却忘了升 VERSION，CI 必须红，而不是发出一个名不副实的版本。

// semverRe 只接受 x.y.z 三段数字：不接受 v 前缀（它属于 git tag），不接受预发布/构建后缀。
var semverRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// releasedRe 匹配 CHANGELOG 里"已发布"的版本标题，例如 `## [0.1.0] - 2026-10-24`。
// `## [Unreleased]` 不会被匹配——它正是 VERSION 指向的那个"将要发布的版本"。
var releasedRe = regexp.MustCompile(`(?m)^## \[([0-9]+\.[0-9]+\.[0-9]+)\]`)

// repoFile 读仓库根的文件（go test 的工作目录固定为被测包目录）。
func repoFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../" + name)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", name, err)
	}
	return string(data)
}

// parseSemver 把 x.y.z 解析为可比较的三元组。
func parseSemver(t *testing.T, v string) [3]int {
	t.Helper()
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		t.Fatalf("版本号 %q 不是 x.y.z 三段", v)
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			t.Fatalf("版本号 %q 的第 %d 段不是数字: %v", v, i+1, err)
		}
		out[i] = n
	}
	return out
}

func less(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

func TestVersionFileIsSemver(t *testing.T) {
	v := strings.TrimSpace(repoFile(t, "VERSION"))
	if !semverRe.MatchString(v) {
		t.Fatalf("VERSION 必须是 x.y.z 三段数字（不带 v 前缀、不带后缀），当前为 %q", v)
	}
}

// TestInjectedVersionComesFromVersionFile 锁定"版本号只有两个合法来源"：
// 构建时由 Makefile 注入的 VERSION 文件内容，或未经 Makefile 构建的 0.0.0-dev 默认值。
// 不允许在代码里另写一个看起来像真实发布号的版本串。
func TestInjectedVersionComesFromVersionFile(t *testing.T) {
	fileVer := strings.TrimSpace(repoFile(t, "VERSION"))
	const devDefault = "0.0.0-dev"
	if Version != devDefault && Version != fileVer {
		t.Fatalf("Version = %q：既不是 %q（未注入的默认值），也不是 VERSION 文件里的 %q", Version, devDefault, fileVer)
	}
	if devDefault == fileVer {
		t.Fatalf("VERSION 文件不该是 %q（它专用于表示未注入的本地构建）", devDefault)
	}
}

// TestVersionIsAheadOfChangelog 锁定"VERSION 表示下一个要发布的版本"：
// 它必须严格大于 CHANGELOG 里最新的已发布版本，并要求 CHANGELOG 保留 [Unreleased] 段。
// 发版漏升 VERSION（或升了号却忘了新开 [Unreleased]）都会在这里失败。
func TestVersionIsAheadOfChangelog(t *testing.T) {
	ver := parseSemver(t, strings.TrimSpace(repoFile(t, "VERSION")))
	changelog := repoFile(t, "CHANGELOG.md")

	if !strings.Contains(changelog, "## [Unreleased]") {
		t.Fatal("CHANGELOG 缺少 [Unreleased] 段：它是 VERSION 指向的那个待发布版本")
	}

	matches := releasedRe.FindAllStringSubmatch(changelog, -1)
	if len(matches) == 0 {
		t.Fatal("CHANGELOG 里找不到任何已发布版本标题（形如 ## [0.1.0] - 2026-10-24）")
	}
	newest := parseSemver(t, matches[0][1])
	for _, m := range matches[1:] {
		if v := parseSemver(t, m[1]); less(newest, v) {
			newest = v
		}
	}

	if !less(newest, ver) {
		t.Fatalf("VERSION=%d.%d.%d 必须大于 CHANGELOG 里最新的已发布版本 %d.%d.%d："+
			"发版后请把 VERSION 升到下一个号，并新开 [Unreleased] 段", ver[0], ver[1], ver[2], newest[0], newest[1], newest[2])
	}
}
