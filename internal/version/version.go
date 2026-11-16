// Package version 收拢「版本号」这件事：构建时注入的二进制版本、协议版本，
// 以及「最低支持版本」赖以比较的规则。
//
// 为什么单独一个包：三个角色（hub / agent / move）都要报版本，而 `internal/cli`
// 是命令行组装层——业务包反过来依赖它是倒挂。构建注入点因此从 `internal/cli` 搬到这里，
// Makefile 的 `-X` 目标同步改到本包。
//
// **两个版本号各管各的**（身份与协议契约 §3.1）：
//
//   - Version 是**二进制版本**（仓库根 VERSION 文件，固定 x.y.z）：升级判断、最低支持版本用它；
//   - Protocol 是**协议版本**（major.minor，对应 proto 包 `nodeferry.v1`）：只有语义不兼容时才动。
//
// 两者不能互相推导：二进制升级不代表协议变了，协议变了也不该靠二进制版本去猜。
package version

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// 构建时由 Makefile 注入（`-X github.com/scclabs/nodeferry/internal/version.Version=…`）。
//
// 默认值 0.0.0-dev 表示「未经 Makefile 构建」：它是语义化版本允许的预发布形式，
// 而 0.0.0 永远不会是真实发布号，因此一眼就能认出这是本地 `go build` 的产物。
var (
	Version = "0.0.0-dev"
	Commit  = "none"
	Date    = "unknown"
)

// Protocol 是协议版本（major.minor），`Hello` 用它做版本协商。
//
// 它与 proto 包名 `nodeferry.v1` 一一对应：只有"改了语义、旧端无法按同一套规则理解"
// 才提升 major（提升即拒绝连接），新增可选字段不提升。改动这里必须同步身份与协议契约 §3.1。
const Protocol = "1.0"

// String 返回一行人类可读的版本描述（`nodeferry version` 的第一行就是它）。
func String() string {
	return fmt.Sprintf("nodeferry %s (commit %s, built %s, %s/%s)",
		Version, Commit, Date, runtime.GOOS, runtime.GOARCH)
}

// Semver 是 `x.y.z[-pre][+meta]` 形式的三段版本号。
type Semver struct {
	Major int
	Minor int
	Patch int
	// Pre 是预发布标识（`-` 之后、`+` 之前），空表示正式版。
	Pre string
	// Meta 是构建元数据（`+` 之后），语义版本规定它**不参与比较**。
	Meta string
}

func (v Semver) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	if v.Meta != "" {
		s += "+" + v.Meta
	}
	return s
}

// Parse 解析版本号。
//
// 刻意**拒绝 `v` 前缀**：`v` 只属于 git tag（`v0.6.1`），版本号本身写 `0.6.1`。
// 本仓库为此付过学费——`nodeferry version` 曾经打印 `a972f75-dirty` 这种既不是版本号、
// 也无法比较的串。宁可在这里报一句能照做的话，也不要在比较时得到错的结论。
func Parse(s string) (Semver, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return Semver{}, fmt.Errorf("version is empty")
	}
	if strings.HasPrefix(raw, "v") || strings.HasPrefix(raw, "V") {
		return Semver{}, fmt.Errorf("version %q has a v prefix: v belongs only to git tags; write the version itself as x.y.z (e.g. 0.6.1)", s)
	}

	var v Semver
	body := raw
	if i := strings.IndexByte(body, '+'); i >= 0 {
		v.Meta = body[i+1:]
		body = body[:i]
		if err := validIdentifiers("build metadata", v.Meta); err != nil {
			return Semver{}, err
		}
	}
	if i := strings.IndexByte(body, '-'); i >= 0 {
		v.Pre = body[i+1:]
		body = body[:i]
		if err := validIdentifiers("pre-release identifier", v.Pre); err != nil {
			return Semver{}, err
		}
	}

	parts := strings.Split(body, ".")
	if len(parts) != 3 {
		return Semver{}, fmt.Errorf("version %q is not three parts (need x.y.z, e.g. 0.6.1)", s)
	}
	dst := []*int{&v.Major, &v.Minor, &v.Patch}
	for i, p := range parts {
		n, err := parseNum(p)
		if err != nil {
			return Semver{}, fmt.Errorf("version %q part %d '%s' is invalid: %w", s, i+1, p, err)
		}
		*dst[i] = n
	}
	return v, nil
}

// parseNum 只接受十进制数字，且拒绝前导零（语义版本的硬要求：`01` 与 `1` 会给出两种写法）。
func parseNum(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("is empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("must be decimal digits only")
		}
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, fmt.Errorf("must not have leading zeros")
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("out of representable range")
	}
	return n, nil
}

// validIdentifiers 校验 `-`/`+` 之后的部分：由 `.` 分隔的非空标识符，字符限 [0-9A-Za-z-]。
func validIdentifiers(what, s string) error {
	if s == "" {
		return fmt.Errorf("%s is empty (`-`/`+` must be followed by content)", what)
	}
	for _, id := range strings.Split(s, ".") {
		if id == "" {
			return fmt.Errorf("%s %q has an empty identifier (two consecutive `.`)", what, s)
		}
		for _, r := range id {
			switch {
			case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '-':
			default:
				return fmt.Errorf("%s %q contains illegal character %q (only [0-9A-Za-z-] and `.` as separator are allowed)", what, s, string(r))
			}
		}
	}
	return nil
}

// Compare 按语义版本规则比较：返回 -1 / 0 / 1。
//
// 预发布标识的规则（与 semver 一致，也是"0.0.0-dev 比任何正式版都旧"这条行为
// 的依据）：有预发布标识的 < 没有的；都有的按标识符逐段比，纯数字按数值比、
// 数字段 < 字母段，前缀相同则段数少的更小。构建元数据不参与比较。
func (v Semver) Compare(o Semver) int {
	if c := compareInt(v.Major, o.Major); c != 0 {
		return c
	}
	if c := compareInt(v.Minor, o.Minor); c != 0 {
		return c
	}
	if c := compareInt(v.Patch, o.Patch); c != 0 {
		return c
	}
	return comparePre(v.Pre, o.Pre)
}

func comparePre(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "": // 没预发布标识 = 正式版，比任何预发布版都新
		return 1
	case b == "":
		return -1
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		x, y := as[i], bs[i]
		xn, xerr := strconv.Atoi(x)
		yn, yerr := strconv.Atoi(y)
		switch {
		case xerr == nil && yerr == nil:
			if c := compareInt(xn, yn); c != 0 {
				return c
			}
		case xerr == nil: // 数字标识符优先级低于字母标识符
			return -1
		case yerr == nil:
			return 1
		default:
			if x != y {
				if x < y {
					return -1
				}
				return 1
			}
		}
	}
	return compareInt(len(as), len(bs))
}

func compareInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// Compare 比较两个版本号字符串（解析失败即报错，不猜、不降级）。
func Compare(a, b string) (int, error) {
	va, err := Parse(a)
	if err != nil {
		return 0, err
	}
	vb, err := Parse(b)
	if err != nil {
		return 0, err
	}
	return va.Compare(vb), nil
}

// AtLeast 判断 v 是否不低于 min（版本协商里"二进制版本 < 最低支持版本即拒绝"就是它）。
func AtLeast(v, min string) (bool, error) {
	c, err := Compare(v, min)
	if err != nil {
		return false, err
	}
	return c >= 0, nil
}

// ProtocolVersion 是协议版本：**只有 major.minor 两段**。
//
// 它刻意不是 Semver：协议协商不做 patch 级比较（同一个 major 内的新增字段必须能被旧端忽略，
// 否则就不该塞进同一个 major）。把它与二进制版本分开，也是为了避免"二进制升级了所以协议也变了"
// 这种想当然的推断。
type ProtocolVersion struct {
	Major int
	Minor int
}

func ParseProtocol(s string) (ProtocolVersion, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return ProtocolVersion{}, fmt.Errorf("protocol version is empty")
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 2 {
		return ProtocolVersion{}, fmt.Errorf("protocol version %q must have two parts major.minor (e.g. 1.0): patch does not take part in protocol negotiation", s)
	}
	var v ProtocolVersion
	dst := []*int{&v.Major, &v.Minor}
	for i, p := range parts {
		n, err := parseNum(p)
		if err != nil {
			return ProtocolVersion{}, fmt.Errorf("protocol version %q part %d '%s' is invalid: %w", s, i+1, p, err)
		}
		*dst[i] = n
	}
	return v, nil
}

func (v ProtocolVersion) String() string { return fmt.Sprintf("%d.%d", v.Major, v.Minor) }

// Compatible 判断对端协议版本能否与本端互通：**只有 major 相同才放行**。
// 这是连接准入的第一道判据（契约 §3.1）：major 不同意味着语义不同，无法降级兼容。
func (v ProtocolVersion) Compatible(o ProtocolVersion) bool { return v.Major == o.Major }

// CurrentProtocol 返回本端的协议版本。
//
// 常量写错属于编程错误，且必须在**启动阶段**就炸出来（而不是在第一条连接上）：
// 因此这里 panic 而不是返回错误。
func CurrentProtocol() ProtocolVersion {
	v, err := ParseProtocol(Protocol)
	if err != nil {
		panic(fmt.Sprintf("version.Protocol constant is invalid (%q): %v", Protocol, err))
	}
	return v
}

// CompatibleWithCurrent 是连接准入的判据：对端协议版本与本端 major 是否相同。
func CompatibleWithCurrent(peer string) (bool, error) {
	v, err := ParseProtocol(peer)
	if err != nil {
		return false, err
	}
	return CurrentProtocol().Compatible(v), nil
}
