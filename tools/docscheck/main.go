// docscheck 校验文档与代码之间**可机械判定**的一致性。
//
// 存在的理由：这个仓库的文档大量引用代码与彼此，代码一改、目录一挪，引用就会悄悄失真——
// 失真之后没有任何信号，只能靠人再读一遍。本工具只做**客观**判定：
//
//	A. 相对链接可达（文件真的在，路径没有因为挪目录而失效）
//	B. 表格列数自洽（同一张表里每行的竖线数一致）
//	C. 报告契约齐全（`internal/move/report.go` 里每个 JSON 字段都写进了 contract.md）
//
// C 是"新增了字段却忘了冻进契约"的守门人：契约是跨层消费面，漏一个字段就意味着
// 协调器实现者查不到它。
//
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
const contractDoc = "docs/ferry/contract.md"

// reportSource 是报告结构体的定义处。
const reportSource = "internal/move/report.go"

var (
	// 相对 markdown 链接：](...)
	linkRe = regexp.MustCompile(`\]\(([^)]+)\)`)
	// 表格行 / 分隔行
	tableRowRe = regexp.MustCompile(`^\s*\|`)
	tableSepRe = regexp.MustCompile(`^\s*\|[\s\-:|]+\|\s*$`)
	// Go 结构体与其 JSON tag
	structRe  = regexp.MustCompile(`(?s)type\s+(\w+)\s+struct\s*\{(.*?)\n\}`)
	jsonTagRe = regexp.MustCompile("`json:\"([^,\"]+)")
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

	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "文档一致性检查未通过（%d 项）：\n", len(problems))
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  %s\n", p)
		}
		fmt.Fprintln(os.Stderr, "\n修完再提交。规则见 tools/docscheck/main.go 的注释。")
		os.Exit(1)
	}
	fmt.Printf("文档一致性检查通过：%d 份文档；链接、表格、报告契约均自洽。\n", len(docs))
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
