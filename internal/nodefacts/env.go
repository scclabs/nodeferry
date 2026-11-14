package nodefacts

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Env 是采集动作所依赖的节点本地环境：一个文件系统根前缀 + 两个 OS 原语。
//
// 为什么是"结构体 + 函数字段"而不是接口：它描述的正是**操作系统边界**（文件系统与进程），
// 生产实现只有一个（直接打操作系统），测试实现在一个临时根目录 + 脚本化命令上跑。按
// docs/refactor/dev-plan-by-boundary.md §9：进程/角色边界之外不为测试引入抽象层次，
// 所以这里不留接口、也不做"实现类型动物园"——Root 就是那唯一的可替换点。
type Env struct {
	// Root 是文件系统根前缀：生产为空串（真实根），测试指向一个临时目录。
	//
	// 有了它，测试就是"真实文件系统 + 假命令"，而不是"再造一套文件系统"：
	// 路径拼接、符号链接、权限位这些语义直接用操作系统的，不必自己模拟。
	Root string

	// Run 执行一条外部命令，返回 stdout（已去掉尾部换行）。
	//
	// 命令非零退出时**同时**返回 error 与 stdout：systemctl is-active 就是
	// "退出码非零 + stdout 里有 inactive/failed" 的典型，只要 error 不要输出会丢掉事实。
	Run func(ctx context.Context, name string, args ...string) (string, error)

	// LookPath 判定命令是否存在（等价于脚本里的 command -v）。
	LookPath func(name string) (string, error)
}

// Local 返回打真实操作系统的环境。
func Local() *Env {
	return &Env{Root: "", Run: RunLocal, LookPath: LookPathLocal}
}

// RunLocal 是 Run 的生产实现。
//
// 导出是给 internal/nodeio 用的：动作侧要拿到"同一个节点、同一套命令语义"，
// 而不是各自再写一遍 exec（那两套迟早会在超时/输出处理上分叉）。
//
// 用 Output() 而不是 CombinedOutput()：采集只关心 stdout，stderr 里是各命令自己的噪声
// （旧脚本每一处都写了 2>/dev/null，这里等价）。Output() 在非零退出时仍然把已读到的
// stdout 交回来，正是上面 Run 需要的语义。
func RunLocal(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

// RunLocalCombined 是 Run 的第二个生产实现：**stdout 与 stderr 一起收**。
//
// 为什么要有它（而不是把 RunLocal 改成 CombinedOutput）：两者的用途不同。
//   - 采集事实：只关心 stdout。stderr 是各命令自己的噪声（旧脚本每一处都写了 2>/dev/null），
//     混进来会把 `sysctl -n`、`systemctl is-active` 这类“stdout 就是要解析的值”的命令弄脏。
//   - 跑动作命令：失败时的诊断几乎全在 stderr。kubeadm 尤其如此——它把 “token 无效 /
//     参数非法” 这类结论写在 stderr，只收 stdout 的结果是“exit status 1 + 一份空日志”。
//     2026-11-14 真机验收就是这么被坑掉一轮的（见 docs/refactor/acceptance-record-live.md）。
//
// 交回来的文本是“已读到的合并输出”，即使命令非零退出也保留——错误信息要的正是它。
func RunLocalCombined(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

// LookPathLocal 等价于 exec.LookPath（导出理由同 RunLocal）。
func LookPathLocal(name string) (string, error) { return exec.LookPath(name) }

// path 把节点上的绝对路径映射到当前根之下；Root 为空时原样返回。
func (e *Env) path(p string) string {
	if e.Root == "" {
		return p
	}
	return filepath.Join(e.Root, p)
}

// stripRoot 去掉根前缀：事实里绝不能出现测试的临时目录。
func (e *Env) stripRoot(p string) string {
	if e.Root == "" {
		return p
	}
	return strings.TrimPrefix(p, e.Root)
}

// ReadFile 读一个文件；读不到（不存在、是目录、没权限）时 ok=false。
//
// 对应旧脚本里的 `-r`：采集的默认姿势是"取不到就留空，由上层判 FAIL"，
// 而不是把"文件不在"升级成采集失败。
func (e *Env) ReadFile(path string) ([]byte, bool) {
	b, err := os.ReadFile(e.path(path))
	if err != nil {
		return nil, false
	}
	return b, true
}

// ReadText 读一个文件并去掉首尾空白；读不到返回空串。
func (e *Env) ReadText(path string) string {
	b, ok := e.ReadFile(path)
	if !ok {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// FileExists 判定普通文件（或可读的非常规文件）是否存在；目录不算。
func (e *Env) FileExists(path string) bool {
	st, err := os.Stat(e.path(path))
	return err == nil && !st.IsDir()
}

// DirExists 判定目录是否存在。
func (e *Env) DirExists(path string) bool {
	st, err := os.Stat(e.path(path))
	return err == nil && st.IsDir()
}

// Executable 判定文件存在且至少有一个执行位。
//
// 为什么单独有这个判定："配置里写了 runc"不等于"runc 可执行"——后者才是能不能起容器的
// 分界线，两者混为一谈会放过一个假绿灯（旧脚本为此专门写了一行 runc_ok）。
func (e *Env) Executable(path string) bool {
	st, err := os.Stat(e.path(path))
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode().Perm()&0o111 != 0
}

// ListDir 返回目录下的条目名（不排序，与 `ls` 一样按文件系统顺序）；读不到返回 nil。
//
// 只返回**名字**、不带路径：这些名字会进事实与报告，带上前缀（测试里就是临时目录）
// 既没意义也会让测试变得脆弱。
func (e *Env) ListDir(path string) []string {
	entries, err := os.ReadDir(e.path(path))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, ent := range entries {
		out = append(out, ent.Name())
	}
	return out
}

// Glob 按 shell 通配返回匹配到的**条目名**；无匹配返回 nil。
func (e *Env) Glob(pattern string) []string {
	matches, err := filepath.Glob(e.path(pattern))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, filepath.Base(m))
	}
	return out
}

// EvalSymlinks 等价于 `readlink -f`：把路径解析到最终目标；失败返回空串。
//
// 返回值同样去掉根前缀（生产 Root 为空，等于原样返回）。
func (e *Env) EvalSymlinks(path string) string {
	resolved, err := filepath.EvalSymlinks(e.path(path))
	if err != nil {
		return ""
	}
	return e.stripRoot(resolved)
}

// Output 执行命令、忽略退出码、返回去空白后的 stdout（等价旧脚本的 `$(cmd 2>/dev/null || true)`）。
func (e *Env) Output(ctx context.Context, name string, args ...string) string {
	out, _ := e.Run(ctx, name, args...)
	return strings.TrimSpace(out)
}

// RunOK 执行命令并保留退出码，stdout 同样去空白。
func (e *Env) RunOK(ctx context.Context, name string, args ...string) (string, error) {
	out, err := e.Run(ctx, name, args...)
	return strings.TrimSpace(out), err
}

// HasCommand 判定命令是否存在（等价 `command -v`）。
func (e *Env) HasCommand(name string) bool {
	if e.LookPath == nil {
		return false
	}
	_, err := e.LookPath(name)
	return err == nil
}
