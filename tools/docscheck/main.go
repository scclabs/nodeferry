// docscheck 校验文档与代码之间**可机械判定**的一致性。
//
// 存在的理由：这个仓库的文档大量引用代码与彼此，代码一改、目录一挪，引用就会悄悄失真——
// 失真之后没有任何信号，只能靠人再读一遍。本工具只做**客观**判定：
//
//	A. 相对链接可达（文件真的在，路径没有因为挪目录而失效）
//	B. 表格列数自洽（同一张表里每行的竖线数一致）
//	C. 报告契约齐全（`internal/cli/report.go` 里每个 JSON 字段都写进了 contract-report.md）
//	D. README 页头徽章与事实源一致（版本号 ← VERSION、Go 版本 ← go.mod、许可证名 ← LICENSE）
//	E. cron 入口脚本的台账列契约逐字一致（tick-a / tick-b / tick-win 各带一份拷贝）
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
)

// contractDoc 是输出契约（报告字段的唯一事实源）。
//
// U5（删 SSH 全链）把报告契约从 docs/ferry/contract.md 迁到 docs/refactor/contract-report.md：
// 旧报告的字段描述的是"执行机 SSH 到节点上做了几步"，而新架构里节点自己报告状态、
// 执行机不再有"步骤"可言，那份契约随执行链一起删除。
const contractDoc = "docs/refactor/contract-report.md"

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
		fail("定位仓库根失败: %v", err)
	}
	docs, err := markdownFiles(root)
	if err != nil {
		fail("收集文档失败: %v", err)
	}
	if len(docs) == 0 {
		fail("没有找到任何 .md 文档，检查器会假通过")
	}

	var problems []string
	for _, f := range docs {
		rel, _ := filepath.Rel(root, f)
		problems = append(problems, checkLinks(f, rel)...)
		problems = append(problems, checkTables(f, rel)...)
	}
	problems = append(problems, checkReportContract(root)...)
	problems = append(problems, checkBadges(root)...)
	problems = append(problems, checkTallyContract(root)...)

	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "一致性检查未通过（%d 项）：\n", len(problems))
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  %s\n", p)
		}
		fmt.Fprintln(os.Stderr, "\n修完再提交。规则见 tools/docscheck/main.go 的注释。")
		os.Exit(1)
	}
	fmt.Printf("一致性检查通过：%d 份文档；链接、表格、报告契约、页头徽章、台账列契约均自洽。\n", len(docs))
}

// checkLinks 校验相对链接指向的文件存在。
func checkLinks(path, rel string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return []string{fmt.Sprintf("%s: 读取失败: %v", rel, err)}
	}
	dir := filepath.Dir(path)
	var out []string
	for _, m := range linkRe.FindAllStringSubmatch(string(data), -1) {
		target := strings.TrimSpace(m[1])
		if target == "" || strings.HasPrefix(target, "#") ||
			strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") ||
			strings.HasPrefix(target, "mailto:") {
			continue
		}
		target = strings.SplitN(target, "#", 2)[0]
		if target == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(target))); err != nil {
			out = append(out, fmt.Sprintf("%s: 断链 -> %s", rel, target))
		}
	}
	return out
}

// checkTables 校验同一张表内每行的列数一致。
func checkTables(path, rel string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(string(data), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		if !tableRowRe.MatchString(lines[i]) {
			continue
		}
		j := i
		for j < len(lines) && tableRowRe.MatchString(lines[j]) {
			j++
		}
		block := lines[i:j]
		// 只有第 2 行是分隔行时才当成表格，避免把正文里以 | 开头的行也算进来。
		if len(block) >= 2 && tableSepRe.MatchString(block[1]) {
			want := cells(block[0])
			for k, l := range block {
				if got := cells(l); got != want {
					out = append(out, fmt.Sprintf("%s:%d: 表格第 %d 行有 %d 列，表头是 %d 列",
						rel, i+k+1, k+1, got, want))
				}
			}
		}
		i = j - 1
	}
	return out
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
		return []string{fmt.Sprintf("读不到 %s: %v", readmeDoc, err)}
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
			out = append(out, fmt.Sprintf("%s: 页头徽章与 %s 不一致，应出现 `%s`（%s = %s）",
				readmeDoc, w.source, want, w.label, w.value))
		}
	}
	// 动态徽章必然失败：shields 读不到私有仓库的数据，页面上会重新出现红色的 repo not found。
	if strings.Contains(doc, "img.shields.io/github/") {
		out = append(out, fmt.Sprintf("%s: 不得用回 shields 的 github/* 动态徽章——"+
			"本仓库私有，shields 查不到，会渲染成 repo not found", readmeDoc))
	}
	return out
}

// versionValue 读 VERSION 并校验 x.y.z：徽章宁可红，也不显示一个格式都不对的版本号。
func versionValue(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, versionFile))
	if err != nil {
		return "", fmt.Errorf("读不到 %s: %v", versionFile, err)
	}
	v := strings.TrimSpace(string(b))
	if !versionRe.MatchString(v) {
		return "", fmt.Errorf("%s 里的版本号 %q 不是 x.y.z", versionFile, v)
	}
	return v, nil
}

// goDirectiveValue 读 go.mod 的 go 指令值（例如 1.27.3）。徽章显示的就是它本身，不做规范化：
// 不一致时人要知道“哪个是真的”，而不是“哪个被加工过”。
func goDirectiveValue(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, gomodFile))
	if err != nil {
		return "", fmt.Errorf("读不到 %s: %v", gomodFile, err)
	}
	m := goDirectiveRe.FindStringSubmatch(string(b))
	if m == nil {
		return "", fmt.Errorf("%s 里找不到 go 指令，徽章的值无从判断", gomodFile)
	}
	return m[1], nil
}

// licenseName 判定徽章要显示的许可证名。只认本仓库实际使用的 Apache-2.0：换许可证时这里会失败，
// 逼着人把这份判定与徽章一起改，而不是让页面继续显示旧名字。
func licenseName(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, licenseFile))
	if err != nil {
		return "", fmt.Errorf("读不到 %s: %v", licenseFile, err)
	}
	s := string(b)
	if strings.Contains(s, "Apache License") && strings.Contains(s, "Version 2.0") {
		return "Apache-2.0", nil
	}
	return "", fmt.Errorf("%s 不是 Apache-2.0：换许可证后请同步本判定与 README 页头徽章", licenseFile)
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
		return []string{fmt.Sprintf("读不到 %s: %v", reportSource, err)}
	}
	doc, err := os.ReadFile(filepath.Join(root, contractDoc))
	if err != nil {
		return []string{fmt.Sprintf("读不到契约 %s: %v", contractDoc, err)}
	}
	contract := string(doc)

	structs := structRe.FindAllStringSubmatch(string(src), -1)
	if len(structs) == 0 {
		return []string{fmt.Sprintf("%s 里没解析出任何结构体，检查器会假通过", reportSource)}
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
			out = append(out, fmt.Sprintf("%s: %s 的字段 %q 没有写进契约（新增字段必须冻进去）",
				contractDoc, name, f))
		}
	}
	if total == 0 {
		out = append(out, fmt.Sprintf("%s 里没解析出任何 json tag，检查器会假通过", reportSource))
	}
	return out
}

// tallyContractScripts 是三份 cron 入口脚本；它们各自带一份"报告 → 12 列台账"的 jq 程序。
var tallyContractScripts = []string{
	"deploy/scheduled-ferry/tick-a.sh",
	"deploy/scheduled-ferry/tick-b.sh",
	"deploy/scheduled-ferry/tick-win.sh",
}

// checkTallyContract 断言三份脚本里的台账段一致（只比内容、忽略缩进：tick-win.sh 外面多一层 DRY_RUN 分支）。
func checkTallyContract(root string) []string {
	const (
		startMark = `jq -r --arg ts "$TS"` // 台账段起点
		endMark   = "台账解析失败"               // 起点之后的第一处终点（解析失败兜底行）
		fallback  = "无报告文件"                // 另一条兜底分支，也必须仍在
	)
	segs := make(map[string]string, len(tallyContractScripts))
	for _, rel := range tallyContractScripts {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return []string{fmt.Sprintf("读不到 %s: %v", rel, err)}
		}
		src := string(data)
		var seg []string
		for _, ln := range strings.Split(src, "\n") {
			if len(seg) == 0 && !strings.Contains(ln, startMark) {
				continue
			}
			seg = append(seg, strings.TrimSpace(ln))
			if strings.Contains(ln, endMark) {
				break
			}
		}
		if len(seg) == 0 {
			return []string{fmt.Sprintf("%s: 找不到台账段（应以 %s 开头）", rel, startMark)}
		}
		if !strings.Contains(src, fallback) {
			return []string{fmt.Sprintf("%s: 找不到台账兜底分支 %q", rel, fallback)}
		}
		segs[rel] = strings.Join(seg, "\n")
	}
	var out []string
	base := tallyContractScripts[0]
	for _, rel := range tallyContractScripts[1:] {
		if segs[rel] != segs[base] {
			out = append(out, fmt.Sprintf("%s: 台账段与 %s 不一致（列序/列数是跨脚本契约，三处必须同改）", rel, base))
		}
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
			return "", fmt.Errorf("从 %s 向上找不到 go.mod", dir)
		}
		dir = parent
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "docscheck: "+format+"\n", args...)
	os.Exit(1)
}
