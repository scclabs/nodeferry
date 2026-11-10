package move

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/scclabs/nodeferry/internal/sshx"
)

// 运行时文件漂移判定里"按预期可忽略"的那一部分。
//
// 为什么需要它：这条门禁比的是**整文件 sha256**，而参照物只能取目标控制面——工具只有注册表里
// 那些地址的 SSH，目标集群的 GPU worker 既不在注册表里、也没有通路。于是存在一类**确定性误报**：
// GPU Operator 会在有 GPU 的节点上往 /etc/containerd/config.toml 注入 nvidia 运行时（以及
// `imports = ["/etc/containerd/conf.d/*.toml"]`），而控制面没有 GPU、也就没有这一段。两套集群
// 即便完全同构，这两份文件的字节也必然不同——逼操作者每次搬 GPU 节点都加 --allow-runtime-drift，
// 等于把一个确定性误报变成例行操作，久了就会形成"闭眼加旗标"的习惯，那才是真的风险。
//
// 判定走**内容**而不是"这台机器有没有 GPU"：只有差异恰好落在下面两类注入上才忽略，
// 其余任何差异照旧拒绝（该加旗标还是要加）。忽略的内容会写进日志，不静默吞掉。
const (
	containerdConfigPath = "/etc/containerd/config.toml"
	runcPath             = "/usr/local/bin/runc"

	// containerdImportDir 是 GPU Operator（nvidia-container-toolkit）注入运行时配置的标准位置。
	containerdImportDir = "/etc/containerd/conf.d/"
)

// normalizeContainerdConfig 把一份 containerd config.toml 归一成"语义等价即相同"的形式：
//
//   - 空行与注释：TOML 里不影响语义
//   - 行首行尾空白：缩进/对齐不影响语义（这也是原注释里提到的一类误报）
//   - 只引用 /etc/containerd/conf.d/ 的 imports 行：GPU Operator 的注入点
//   - runtimes.nvidia 整段子树：GPU Operator 注入的 nvidia 运行时
//
// 返回归一化文本，以及被忽略内容的摘要（用于日志与计划输出——绝不静默）。
//
// 归一化的关键一点是**顺序无关**：每个键行都挂上它所属的表路径（`表路径 :: 键行`）后再排序，
// 于是"键序/子表位置不同"不再算差异——GPU Operator 用 containerd config dump 风格重写过
// config.toml（键按字母序、子表挤到父表标量之后），真机上节点与目标控制面对比必是这种形态。
// 只排序不挂表路径是不行的：那样会把"[a] x=1 [b] x=2"与"[a] x=2 [b] x=1"也看成相同。
//
// 仍然是行级归一，不做 TOML 解析：多行数组、非法语法、重复键等形态原样保留，照旧报差异。
func normalizeContainerdConfig(text string) (string, []string) {
	var entries []string
	ignoredImports, ignoredNvidia := 0, 0
	inNvidia := false
	path := "" // 当前表路径（已去引号/空白）
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			// 新表开始：nvidia 那段（含其 .options 等子表）到此为止。
			path = canonicalTablePath(line)
			inNvidia = strings.Contains(strings.ToLower(path), "runtimes.nvidia")
			if inNvidia {
				ignoredNvidia++
			}
			// 表头本身不携带数据（空表等于没写），只用来定路径。
			continue
		}
		if inNvidia {
			ignoredNvidia++
			continue
		}
		if isConfDOnlyImports(line) {
			ignoredImports++
			continue
		}
		if path == "" {
			entries = append(entries, line)
			continue
		}
		entries = append(entries, path+" :: "+line)
	}
	sort.Strings(entries)
	var notes []string
	if ignoredImports > 0 {
		notes = append(notes, fmt.Sprintf("%d 行只引用 %s 的 imports", ignoredImports, containerdImportDir))
	}
	if ignoredNvidia > 0 {
		notes = append(notes, fmt.Sprintf("%d 行 nvidia 运行时配置", ignoredNvidia))
	}
	return strings.Join(entries, "\n"), notes
}

// canonicalTablePath 把 TOML 表头归一成点连路径：
//
//	[plugins."io.containerd.cri.v1.runtime".containerd] → plugins.io.containerd.cri.v1.runtime.containerd
//
// 引号（'x' / "x" 两种写法等价）与空白都不带语义，去掉后两侧才可比；大小写**保留**，
// 因为 TOML 的键区分大小写，折叠大小写会把两张不同的表看成一张。
func canonicalTablePath(line string) string {
	inner := strings.TrimSpace(line)
	for strings.HasPrefix(inner, "[") {
		inner = inner[1:]
	}
	for strings.HasSuffix(inner, "]") {
		inner = inner[:len(inner)-1]
	}
	inner = strings.NewReplacer(`"`, "", `'`, "", " ", "", "\t", "").Replace(inner)
	return strings.Trim(inner, ".")
}

// isConfDOnlyImports 判断这行 imports 是否**只**引用 /etc/containerd/conf.d/ 下的文件。
// 只要出现别的路径（例如被手工塞进来的 /root/mirror.toml），就照旧算真差异。
func isConfDOnlyImports(line string) bool {
	rest, ok := strings.CutPrefix(line, "imports")
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, "=") {
		return false
	}
	paths := quotedStrings(rest)
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, containerdImportDir) {
			return false
		}
	}
	return true
}

// quotedStrings 取出字符串字面量（只处理本文件用得到的形态：单行 TOML 数组）。
func quotedStrings(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		q := s[i]
		if q != '"' && q != '\'' {
			continue
		}
		j := strings.IndexByte(s[i+1:], q)
		if j < 0 {
			return out
		}
		out = append(out, s[i+1:i+1+j])
		i += j + 1
	}
	return out
}

// classifyContainerdDrift 判断两份 config.toml 的差异是否属于"按预期可忽略"的那一类。
//
// 返回：
//   - benign：可忽略。成立条件是归一化后完全一致，即差异只在形式（注释/空行/缩进/键序/表序）
//     上，或只在 nvidia 运行时子树与只引用 /etc/containerd/conf.d/ 的 imports 上；
//   - ignored：被忽略的内容摘要（写进日志，让人看得见"忽略了什么"）；
//   - detail：仍需人工确认的差异。**给出差异行**而不是两个 sha256 前缀——决定要不要放行
//     靠的是"差在哪"，不是"哈希不同"。
func classifyContainerdDrift(nodeText, cpText string) (bool, string, string) {
	nodeNorm, nodeNotes := normalizeContainerdConfig(nodeText)
	cpNorm, cpNotes := normalizeContainerdConfig(cpText)
	notes := append(append([]string{}, nodeNotes...), cpNotes...)
	if nodeNorm == cpNorm {
		if len(notes) == 0 {
			// 归一化后一致、且没摘掉任何注入：差异只是形式（注释/空行/缩进/键序/表序）。
			notes = []string{"仅形式差异（注释/空行/缩进/键序/表序）"}
		}
		return true, strings.Join(notes, "、"), ""
	}
	return false, strings.Join(notes, "、"), diffLines(nodeNorm, cpNorm, 5)
}

// diffLines 概括两份已归一化文本的差异："节点独有 / 目标独有"各取前若干行。
func diffLines(nodeNorm, cpNorm string, max int) string {
	nodeLines, cpLines := splitNonEmpty(nodeNorm), splitNonEmpty(cpNorm)
	var parts []string
	if only := missingFrom(nodeLines, cpLines, max); len(only) > 0 {
		parts = append(parts, "节点独有: "+strings.Join(quotedList(only), " | "))
	}
	if only := missingFrom(cpLines, nodeLines, max); len(only) > 0 {
		parts = append(parts, "目标独有: "+strings.Join(quotedList(only), " | "))
	}
	if len(parts) == 0 {
		// 归一化后两侧都有内容却对不上条目：理论上到不了（排序是确定的），留个兜底不报空话。
		return "内容不同（差异行未能概括，请直接 diff 两份文件）"
	}
	return strings.Join(parts, "; ")
}

func splitNonEmpty(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// missingFrom 返回 a 里"b 中不存在的"行（按出现次数计，最多 max 条，超出以 … 提示）。
func missingFrom(a, b []string, max int) []string {
	count := make(map[string]int, len(b))
	for _, l := range b {
		count[l]++
	}
	var out []string
	for _, l := range a {
		if count[l] > 0 {
			count[l]--
			continue
		}
		if len(out) >= max {
			out = append(out, "…")
			break
		}
		out = append(out, l)
	}
	return out
}

func quotedList(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		out = append(out, clip(l, 120))
	}
	return out
}

// fileText 取回远端文件内容（只读）。
//
// 用一行标记区分"文件不存在"与"内容为空"：先 printf 标记，再 cat；标记行之后就是内容。
func fileText(ctx context.Context, ex *sshx.Client, host, path string) (string, bool, error) {
	const missing = "__NODEFERRY_MISSING__"
	script := fmt.Sprintf("if [ -e %s ]; then printf 'EXISTS\\n'; cat %s; else printf '%s\\n'; fi",
		sshx.ShellQuote(path), sshx.ShellQuote(path), missing)
	res, err := ex.RunScript(ctx, host, script)
	if err != nil {
		return "", false, fmt.Errorf("读取 %s:%s 的内容失败: %w", host, path, err)
	}
	if strings.HasPrefix(res.Stdout, missing) {
		return "", false, nil
	}
	head, rest, found := strings.Cut(res.Stdout, "\n")
	if found && strings.TrimSpace(head) == "EXISTS" {
		return rest, true, nil
	}
	// 形状不认识（远端 shell 行为异常等）：把整段当内容交给上层判定，宁可误报也不静默放过。
	return res.Stdout, true, nil
}
