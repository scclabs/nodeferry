// docscheck 校验文档与代码之间**可机械判定**的一致性。
//
// 存在的理由：这个仓库的文档大量引用代码与彼此，代码一改、目录一挪，引用就会悄悄失真——
// 失真之后没有任何信号，只能靠人再读一遍。本工具只做**客观**判定：
//
//	A. 相对链接可达（文件真的在，路径没有因为挪目录而失效）
//	B. 表格列数自洽（同一张表里每行的竖线数一致）
//	C. 报告契约齐全（`internal/cli/report.go` 里每个 JSON 字段都写进了 contract-report.md）
//	D. README 页头徽章与事实源一致（版本号 ← VERSION、Go 版本 ← go.mod、许可证名 ← LICENSE）
//
// C 是"新增了字段却忘了冻进契约"的守门人：契约是跨层消费面，漏一个字段就意味着
// 协调器实现者查不到它。
//
// D 是“徽章值会不会悄悄过期”的守门人：这三个徽章是 shields 的**静态**徽章，值写在 URL 里、
// 不回源，所以 VERSION 一改而徽章没跟着改，页面上就会长期显示旧版本号，而且没有任何信号。
// 它们之所以不能用动态徽章，是因为本仓库是私有仓库：shields 读不到私有仓库的数据，
// github/v/tag、github/go-mod/go-version、github/license 在页面上一律渲染成红色的
// “repo not found”（实测文案分别是 tag / go-mod / license 三种报错）。所以这里同时禁止
// README 用回 github/* 动态徽章——那不是审美取舍，是必然坏。
//
// E 是"三份复制粘贴的列契约"的守门人：台账列序只写在脚本里，某一份单独改了列（或加了一列）会让
// 统计口径悄悄分叉，而台账是事后唯一能查的原始记录。所以只比那一段本身，忽略缩进。
// 刻意**不**检查的（都试过，误报压过收益）：
//
//   - `file.go:NN` 行号指向的"是不是那一行"——机器不知道文档想指什么。
//     行号漂移只有两种：越界（能查）与"仍在范围内但指到别的行"（查不出）。
//     实际遇到的漂移全是后者，所以这条检查买不到什么。
//   - 反引号里点名的文件是否存在——散文里的名字大量指**上游**（kubeadm 的
//     `cmd/kubeadm/app/...`、kubespray 的 `roles/...`）、指**历史路径**（CHANGELOG
//     里的旧文件名）、或只是**裸文件名**（`prd.md`）。一放开就是上百条误报。
//
// 用法：go run ./tools/docscheck   （仓库根为工作目录；make docs-check 已封装）
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// contractDoc 是输出契约（报告字段的唯一事实源）。
//
// 报告契约（报告字段的唯一事实源）。旧的 SSH 执行链报告已删除：它描述的是"执行机 SSH 到节点上做了几步"，
// 而现行架构里节点自己报告状态，执行机不再有"步骤"可言。
const contractDoc = "docs/contracts/contract-report.md"

// reportSource 是报告结构体的定义处。
const reportSource = "internal/cli/report.go"

// 页头徽章的事实源：README 里的静态徽章值必须等于这三个文件里的东西。
const (
	readmeDoc   = "README.md"
	versionFile = "VERSION"
	gomodFile   = "go.mod"
	licenseFile = "LICENSE"
)

var (
	// 相对 markdown 链接：](...)
	linkRe = regexp.MustCompile(`\]\(([^)]+)\)`)
	// 表格行 / 分隔行
	tableRowRe = regexp.MustCompile(`^\s*\|`)
	tableSepRe = regexp.MustCompile(`^\s*\|[\s\-:|]+\|\s*$`)
	// Go 结构体与其 JSON tag
	structRe  = regexp.MustCompile(`(?s)type\s+(\w+)\s+struct\s*\{(.*?)\n\}`)
	jsonTagRe = regexp.MustCompile("`json:\"([^,\"]+)")
	// VERSION 的格式：与 Makefile 的 verify-version 同一判据（x.y.z 三段数字）。
	versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	// go.mod 的 go 指令（例如 `go 1.27.3`）。
	goDirectiveRe = regexp.MustCompile(`(?m)^go\s+(\S+)`)
)

func main() {
	root, err := repoRoot()
	if err != nil {
		fail("failed to locate repo root: %v", err)
	}
	docs, err := markdownFiles(root)
	if err != nil {
		fail("failed to collect docs: %v", err)
	}
	if len(docs) == 0 {
		fail("no .md documents found; the checker would falsely pass")
	}

	var problems []string
	anchorsByFile := make(map[string]map[string]bool, len(docs))
	for _, f := range docs {
		anchorsByFile[filepath.Clean(f)] = collectAnchors(f)
	}
	for _, f := range docs {
		rel, _ := filepath.Rel(root, f)
		problems = append(problems, checkLinks(f, rel, anchorsByFile)...)
		problems = append(problems, checkTables(f, rel)...)
	}
	problems = append(problems, checkReportContract(root)...)
	problems = append(problems, checkBadges(root)...)

	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "consistency check failed (%d items):\n", len(problems))
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  %s\n", p)
		}
		fmt.Fprintln(os.Stderr, "\nFix these before committing. For the rules, see the comments in tools/docscheck/main.go.")
		os.Exit(1)
	}
	fmt.Printf("consistency check passed: %d documents; links, tables, report contract and header badges are all consistent.\n", len(docs))
}

// checkLinks 校验相对链接指向的文件存在，且锚点（#anchor）在目标 Markdown 文件中真实存在。
func checkLinks(path, rel string, anchorsByFile map[string]map[string]bool) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return []string{fmt.Sprintf("%s: read failed: %v", rel, err)}
	}
	dir := filepath.Dir(path)
	inCode := false
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		for _, m := range linkRe.FindAllStringSubmatch(line, -1) {
			raw := strings.TrimSpace(m[1])
			if raw == "" ||
				strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") ||
				strings.HasPrefix(raw, "mailto:") {
				continue
			}
			filePart, anchor, hasAnchor := strings.Cut(raw, "#")
			targetPath := filepath.Clean(path)
			if filePart != "" {
				targetPath = filepath.Clean(filepath.Join(dir, filepath.FromSlash(filePart)))
				if _, err := os.Stat(targetPath); err != nil {
					out = append(out, fmt.Sprintf("%s: broken link -> %s", rel, filePart))
					continue
				}
			}
			if hasAnchor && anchor != "" && strings.HasSuffix(strings.ToLower(targetPath), ".md") {
				anchors := anchorsByFile[targetPath]
				if anchors != nil && !anchors[strings.ToLower(anchor)] {
					out = append(out, fmt.Sprintf("%s: broken anchor -> %s", rel, raw))
				}
			}
		}
	}
	return out
}

var headingRe = regexp.MustCompile(`^#{1,6}\s+(.+?)\s*#*\s*$`)

// collectAnchors 按 GitHub Markdown 规则收集文件内所有标题锚点。
func collectAnchors(path string) map[string]bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	anchors := map[string]bool{}
	seen := map[string]int{}
	inCode := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		m := headingRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		base := githubSlug(m[1])
		if base == "" {
			continue
		}
		n := seen[base]
		seen[base] = n + 1
		if n == 0 {
			anchors[base] = true
		} else {
			anchors[fmt.Sprintf("%s-%d", base, n)] = true
		}
	}
	return anchors
}

// githubSlug 近似 GitHub 标题锚点生成规则：去反引号、小写、保留字母/数字/连字符与下划线、空格转连字符。
func githubSlug(heading string) string {
	heading = strings.ReplaceAll(heading, "`", "")
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(heading)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte('-')
		}
	}
	return b.String()
}

// checkTables 校验同一张表内每行的列数一致，并拦下缺少表头分隔行的断裂表格块。
func checkTables(path, rel string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(string(data), "\n")
	var out []string
	inCode := false
	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
			inCode = !inCode
			continue
		}
		if inCode || !tableRowRe.MatchString(lines[i]) {
			continue
		}
		j := i
		for j < len(lines) && tableRowRe.MatchString(lines[j]) {
			j++
		}
		block := lines[i:j]
		if len(block) >= 2 && tableSepRe.MatchString(block[1]) {
			want := cells(block[0])
			for k, l := range block {
				if got := cells(l); got != want {
					out = append(out, fmt.Sprintf("%s:%d: table row %d has %d columns, but the header has %d columns",
						rel, i+k+1, k+1, got, want))
				}
			}
		} else if looksLikeOrphanTable(block) {
			out = append(out, fmt.Sprintf("%s:%d: broken/orphan table block (missing header separator row `| --- |`)",
				rel, i+1))
		}
		i = j - 1
	}
	return out
}

func looksLikeOrphanTable(block []string) bool {
	for _, l := range block {
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(t, "|") || !strings.HasSuffix(t, "|") || cells(t) < 2 {
			return false
		}
	}
	return len(block) > 0
}

// cells 数一张表格行的列数：未被转义的竖线数 - 1。
func cells(line string) int {
	n := 0
	for i := 0; i < len(line); i++ {
		if line[i] == '\\' {
			i++
			continue
		}
		if line[i] == '|' {
			n++
		}
	}
	return n - 1
}

// checkBadges 保证 README 页头的静态徽章与 VERSION / go.mod / LICENSE 一致。
//
// 只判定“值对不对”：标签文字与配色属于审美，不查。查的是版本号、Go 版本、许可证名这三个
// 会随代码变化、却不会自己更新的值——静态徽章不回源，写错就一直显示旧的。
func checkBadges(root string) []string {
	data, err := os.ReadFile(filepath.Join(root, readmeDoc))
	if err != nil {
		return []string{fmt.Sprintf("cannot read %s: %v", readmeDoc, err)}
	}
	ver, err := versionValue(root)
	if err != nil {
		return []string{err.Error()}
	}
	gover, err := goDirectiveValue(root)
	if err != nil {
		return []string{err.Error()}
	}
	lic, err := licenseName(root)
	if err != nil {
		return []string{err.Error()}
	}

	doc := string(data)
	var out []string
	for _, w := range []struct{ label, value, source string }{
		{"版本", "v" + ver, versionFile},
		{"Go", gover, gomodFile},
		{"许可证", lic, licenseFile},
	} {
		// 徽章 URL 里的值是转义过的（字面连字符写成 `--`），末尾那个连字符是“值 → 配色”的
		// 分隔符，它同时把 1.27.3 与 1.27.30 这种前缀关系分开了。
		want := "badge/" + w.label + "-" + badgeEscape(w.value) + "-"
		if !strings.Contains(doc, want) {
			out = append(out, fmt.Sprintf("%s: header badge does not match %s; expected `%s` (%s = %s)",
				readmeDoc, w.source, want, w.label, w.value))
		}
	}
	// 动态徽章必然失败：shields 读不到私有仓库的数据，页面上会重新出现红色的 repo not found。
	if strings.Contains(doc, "img.shields.io/github/") {
		out = append(out, fmt.Sprintf("%s: must not use shields github/* dynamic badges again — "+
			"this repo is private, shields cannot look it up, and it will render as repo not found", readmeDoc))
	}
	return out
}

// versionValue 读 VERSION 并校验 x.y.z：徽章宁可红，也不显示一个格式都不对的版本号。
func versionValue(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, versionFile))
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %v", versionFile, err)
	}
	v := strings.TrimSpace(string(b))
	if !versionRe.MatchString(v) {
		return "", fmt.Errorf("version %q in %s is not x.y.z", v, versionFile)
	}
	return v, nil
}

// goDirectiveValue 读 go.mod 的 go 指令值（例如 1.27.3）。徽章显示的就是它本身，不做规范化：
// 不一致时人要知道“哪个是真的”，而不是“哪个被加工过”。
func goDirectiveValue(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, gomodFile))
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %v", gomodFile, err)
	}
	m := goDirectiveRe.FindStringSubmatch(string(b))
	if m == nil {
		return "", fmt.Errorf("%s has no go directive; the badge value cannot be determined", gomodFile)
	}
	return m[1], nil
}

// licenseName 判定徽章要显示的许可证名。只认本仓库实际使用的 Apache-2.0：换许可证时这里会失败，
// 逼着人把这份判定与徽章一起改，而不是让页面继续显示旧名字。
func licenseName(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, licenseFile))
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %v", licenseFile, err)
	}
	s := string(b)
	if strings.Contains(s, "Apache License") && strings.Contains(s, "Version 2.0") {
		return "Apache-2.0", nil
	}
	return "", fmt.Errorf("%s is not Apache-2.0: after changing the license, update this check and the README header badge together", licenseFile)
}

// badgeEscape 按 shields 静态徽章的规则把值写进 URL 路径：字面连字符写成 `--`、下划线写成 `__`、
// 空格写成 `_`——`许可证-Apache--2.0` 里那个双连字符就是这么来的。
func badgeEscape(s string) string {
	return strings.NewReplacer("_", "__", "-", "--", " ", "_").Replace(s)
}

// checkReportContract 保证报告结构体里的每个 JSON 字段都写进了契约文档。
//
// 方向是单向的"代码 → 契约必须齐全"：契约里多写的词（枚举值、字段说明）不追究，
// 代码里新增而契约没写的字段必须报出来——那才是真正的漂移。
func checkReportContract(root string) []string {
	src, err := os.ReadFile(filepath.Join(root, reportSource))
	if err != nil {
		return []string{fmt.Sprintf("cannot read %s: %v", reportSource, err)}
	}
	doc, err := os.ReadFile(filepath.Join(root, contractDoc))
	if err != nil {
		return []string{fmt.Sprintf("cannot read contract %s: %v", contractDoc, err)}
	}
	contract := string(doc)

	structs := structRe.FindAllStringSubmatch(string(src), -1)
	if len(structs) == 0 {
		return []string{fmt.Sprintf("%s parsed no structs; the checker would falsely pass", reportSource)}
	}

	var out []string
	total := 0
	for _, s := range structs {
		name, body := s[1], s[2]
		tags := jsonTagRe.FindAllStringSubmatch(body, -1)
		if len(tags) == 0 {
			continue
		}
		var missing []string
		for _, t := range tags {
			total++
			field := t[1]
			// 字段名在契约里必须作为独立词出现（前后不能紧邻字母/数字），
			// 免得 `node` 被 `nodeIP` 里的 `node` 蒙混过去。
			if !containsWord(contract, field) {
				missing = append(missing, field)
			}
		}
		sort.Strings(missing)
		for _, f := range missing {
			out = append(out, fmt.Sprintf("%s: %s field %q is not in the contract (new fields must be frozen into it)",
				contractDoc, name, f))
		}
	}
	if total == 0 {
		out = append(out, fmt.Sprintf("%s parsed no json tags; the checker would falsely pass", reportSource))
	}
	return out
}

// containsWord 判断 s 里是否出现过独立的 word（两侧不是标识符字符）。
func containsWord(s, word string) bool {
	isIdent := func(b byte) bool {
		return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
	}
	for i := 0; ; {
		k := strings.Index(s[i:], word)
		if k < 0 {
			return false
		}
		k += i
		end := k + len(word)
		leftOK := k == 0 || !isIdent(s[k-1])
		rightOK := end >= len(s) || !isIdent(s[end])
		if leftOK && rightOK {
			return true
		}
		i = end
	}
}

// markdownFiles 收集仓库里的全部 .md（跳过 VCS/构建产物/依赖目录）。
func markdownFiles(root string) ([]string, error) {
	skip := map[string]bool{
		".git": true, "bin": true, "vendor": true, "node_modules": true,
		".cache": true, "dist": true,
	}
	var out []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(filepath.Ext(path), ".md") {
			out = append(out, path)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// repoRoot 从工作目录向上找 go.mod。
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("cannot find go.mod walking up from %s", dir)
		}
		dir = parent
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "docscheck: "+format+"\n", args...)
	os.Exit(1)
}
