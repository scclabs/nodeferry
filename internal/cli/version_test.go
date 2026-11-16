package cli

import (
	"bytes"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/scclabs/nodeferry/internal/version"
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
		t.Fatalf("failed to read %s: %v", name, err)
	}
	return string(data)
}

// parseSemver 把 x.y.z 解析为可比较的三元组。
func parseSemver(t *testing.T, v string) [3]int {
	t.Helper()
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		t.Fatalf("version %q is not three x.y.z segments", v)
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			t.Fatalf("version %q segment %d is not a number: %v", v, i+1, err)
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
		t.Fatalf("VERSION must be three x.y.z numeric segments (no v prefix, no suffix), currently %q", v)
	}
}

// TestInjectedVersionComesFromVersionFile 锁定"版本号只有两个合法来源"：
// 构建时由 Makefile 注入的 VERSION 文件内容，或未经 Makefile 构建的 0.0.0-dev 默认值。
// 不允许在代码里另写一个看起来像真实发布号的版本串。
func TestInjectedVersionComesFromVersionFile(t *testing.T) {
	fileVer := strings.TrimSpace(repoFile(t, "VERSION"))
	const devDefault = "0.0.0-dev"
	if version.Version != devDefault && version.Version != fileVer {
		t.Fatalf("Version = %q: neither %q (the uninjected default) nor the %q in the VERSION file", version.Version, devDefault, fileVer)
	}
	if devDefault == fileVer {
		t.Fatalf("the VERSION file should not be %q (it is reserved for an uninjected local build)", devDefault)
	}
}

// TestVersionNotBehindChangelog 锁定"VERSION 与变更日志不能脱节"：
// VERSION 要么大于最新已发布版本（开发中），要么等于它（这次提交就是该版本的发布提交，
// 此时它也是将要被 tag 的那个提交）；它绝不能更小，并要求 CHANGELOG 保留 [Unreleased] 段。
//
// 为什么允许相等：打成 tag 的提交必须满足"从它构建出来的二进制报的版本号 == tag"，
// 所以发版提交的 VERSION 正好等于刚发布的号；若要求严格大于，发布提交自己就会失败。
func TestVersionNotBehindChangelog(t *testing.T) {
	ver := parseSemver(t, strings.TrimSpace(repoFile(t, "VERSION")))
	changelog := repoFile(t, "CHANGELOG.md")

	if !strings.Contains(changelog, "## [Unreleased]") {
		t.Fatal("CHANGELOG is missing the [Unreleased] section: it is the unreleased version VERSION points to")
	}

	matches := releasedRe.FindAllStringSubmatch(changelog, -1)
	if len(matches) == 0 {
		t.Fatal("no released version heading found in CHANGELOG (e.g. ## [0.1.0] - 2026-10-24)")
	}
	newest := parseSemver(t, matches[0][1])
	for _, m := range matches[1:] {
		if v := parseSemver(t, m[1]); less(newest, v) {
			newest = v
		}
	}

	if less(ver, newest) {
		t.Fatalf("VERSION=%d.%d.%d is behind the newest released version %d.%d.%d in CHANGELOG: "+
			"version and changelog are out of sync; raise VERSION to at least that version", ver[0], ver[1], ver[2], newest[0], newest[1], newest[2])
	}
}

// TestVersionOutputFirstLineIsMachineReadable 钉住发布工作流依赖的那个接口：
// `nodeferry version` 的**第一行**是机器可读的（`nodeferry <x.y.z> (commit …, built …)`），
// 因此工作流用 `version | awk 'NR==1 {print $2}'` 就能拿到与标签比对的版本号；第二行是给人看的
// 支持形态。这条约束不是形式主义：曾漏掉 NR==1，第二行的第二个字段（kubespray）被拼进版本号，
// 发布在自己"校验产物自报版本号"的守卫上被拦下——单测把第一行的形状锁住，避免再来一次。
func TestVersionOutputFirstLineIsMachineReadable(t *testing.T) {
	app := NewApp()
	var out bytes.Buffer
	app.Out = &out
	cmd := app.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version command failed: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		t.Fatalf("version must print at least one line, got:\\n%s", out.String())
	}
	fields := strings.Fields(lines[0])
	if len(fields) < 2 || fields[0] != "nodeferry" {
		t.Fatalf("the first line should be `nodeferry <version> (commit …)`, got %q", lines[0])
	}
	if fields[1] != version.Version {
		t.Fatalf("the second field of the first line should be the injected version %q, got %q", version.Version, fields[1])
	}
	// 测试二进制没有经过 Makefile 注入，此时是文档化的 0.0.0-dev；发布工作流跑的是注入后的构建，
	// 那个场合必须是 x.y.z（TestInjectedVersionComesFromVersionFile 守着"只有两个合法来源"）。
	if fields[1] != "0.0.0-dev" && !semverRe.MatchString(fields[1]) {
		t.Fatalf("the second field of the first line must be x.y.z (the release workflow reads it), got %q", fields[1])
	}
}
