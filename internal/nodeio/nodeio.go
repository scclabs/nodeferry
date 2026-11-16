// Package nodeio 是节点上**会改状态**的操作接缝：写文件、动目录、跑命令。
//
// 为什么不直接用 os/exec：agent 的动作（prep/cutover/join/reset）全都作用于节点根文件系统，
// 而"根前缀 + 命令注入"这一点是它们唯一的可测点。事实采集已经这么做（nodefacts.Env），
// 这里嵌进同一套语义，动作实现于是可以在一棵临时目录 + 一串假命令上跑完整流程——测试
// 验的是真实文件系统语义（权限位、原子替换、符号链接），不是自己造的文件系统模型。
//
// 与 nodefacts.Env 的分工：那边只读（采集事实），这边读+写（执行动作）。写能力单独成包，
// 是为了让"谁有权改节点"在 import 关系上一眼可见。
package nodeio

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// Env 是动作侧节点环境。
type Env struct {
	// 读、跑命令、查命令的能力全部复用采集那套：
	// 同一个 Root、同一个 Run，两条路径看到的是**同一个节点**，不会一个读到柜子里、另一个改到柜子外。
	*nodefacts.Env

	// CaptureRun 是 RunCapture 的替换接缝（用例注入假命令用），nil 时用真实实现。
	//
	// 为什么不复用 Run：Run 的语义是“只要 stdout”（采集事实时 stderr 是噪声），
	// 而 RunCapture 要的正是 stderr——两者混成一个，就等于是拿采集的语义去跑动作命令。
	CaptureRun func(ctx context.Context, name string, args ...string) (string, error)
}

// Local 返回打真实节点的环境。
func Local() *Env { return &Env{Env: nodefacts.Local()} }

// New 用给定的根前缀构造环境（测试用；生产用 Local）。
func New(root string) *Env {
	return &Env{Env: &nodefacts.Env{Root: root, Run: runLocal, LookPath: lookPath}}
}

// Path 把节点上的绝对路径映射到当前根之下；Root 为空时原样返回。
func (e *Env) Path(p string) string {
	if e.Root == "" {
		return p
	}
	return filepath.Join(e.Root, p)
}

// WriteFile 原子写入：同目录临时文件 → chmod → rename。
//
// 为什么必须原子：这些文件（containerd / kubelet 配置、静态 Pod 清单）随时被别的进程读，
// 截断的中间态会让 containerd 直接起不来——而那一步正好落在不可逆窗口里。rename 在同一
// 文件系统内是原子的，读到的要么是旧内容、要么是新内容。
func (e *Env) WriteFile(path string, data []byte, mode os.FileMode) error {
	full := e.Path(path)
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".nodeferry-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	// 失败路径一律清掉临时文件：留在现场的文件会让人以为配置已经写了一半。
	defer func() {
		if _, statErr := os.Stat(tmpName); statErr == nil {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return fmt.Errorf("set %s permissions %v: %w", tmpName, mode, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, full); err != nil {
		return fmt.Errorf("replace %s with %s: %w", tmpName, full, err)
	}
	return nil
}

// MkdirAll 建目录（含父目录）。
func (e *Env) MkdirAll(path string, mode os.FileMode) error {
	if err := os.MkdirAll(e.Path(path), mode); err != nil {
		return fmt.Errorf("create directory %s: %w", path, err)
	}
	return nil
}

// Remove 删一个文件或空目录；不存在不算错（动作要幂等，重跑不该因为"已经删过了"失败）。
func (e *Env) Remove(path string) error {
	if err := os.Remove(e.Path(path)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// RemoveAll 递归删除。
//
// 这里有一道**安全闸**，判两件事，缺一不可：
//   - 请求的路径本身是节点根（`/`、空串、`.`）——这是"写错了变量"的典型形态；
//   - 解析到真实节点根——生产里 Root 为空，`Path("/")` 就是 `/`，删下去是整机。
//
// 只看解析结果是不够的：测试里 Root 指向一棵临时树，`RemoveAll("/")` 会被拼成那个临时根，
// 此时"解析后是 `/`"永远不成立，而它要防的恰恰是"某处把 `/` 传进来"。所以两件都要判。
//
// reset 这类动作是拿节点路径去删东西的，一旦算空或写成 `/`，就是整机被删——这种错不允许
// 靠"小心"来防，要靠代码拦。
func (e *Env) RemoveAll(path string) error {
	clean := filepath.Clean(path)
	if clean == "/" || clean == "." || clean == "" {
		return fmt.Errorf("refusing recursive delete of %q: the requested path is the node root", path)
	}
	full := filepath.Clean(e.Path(path))
	if full == "/" {
		return fmt.Errorf("refusing recursive delete of %q: it resolves to the root directory %s", path, full)
	}
	if err := os.RemoveAll(full); err != nil {
		return fmt.Errorf("recursively remove %s: %w", path, err)
	}
	return nil
}

// Chmod 改权限位。
func (e *Env) Chmod(path string, mode os.FileMode) error {
	if err := os.Chmod(e.Path(path), mode); err != nil {
		return fmt.Errorf("change %s permissions to %v: %w", path, mode, err)
	}
	return nil
}

// Symlink 建符号链接。target 是绝对路径时会带上根前缀（测试里必须落在同一棵树下），
// 相对路径按原样交给内核（相对链接的目标语义本来就相对链接所在目录）。
func (e *Env) Symlink(target, link string) error {
	t := target
	if filepath.IsAbs(target) {
		t = e.Path(target)
	}
	// 链接已存在时先删：动作幂等，重跑不该报 "file exists"。
	if err := os.Remove(e.Path(link)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear old link %s: %w", link, err)
	}
	if err := os.Symlink(t, e.Path(link)); err != nil {
		return fmt.Errorf("create link %s -> %s: %w", link, target, err)
	}
	return nil
}

// CopyFile 把 src 复制到 dst（原子写），权限用 mode。
//
// 用途：把 staging 里的运行时/CNI 插件下发到最终位置。用复制而不是硬链接/软链接，
// 是因为 staging 事后会被清理，链接会变成悬空文件。
func (e *Env) CopyFile(src, dst string, mode os.FileMode) error {
	data, ok := e.ReadFile(src)
	if !ok {
		return fmt.Errorf("source file to copy cannot be read: %s", src)
	}
	return e.WriteFile(dst, data, mode)
}

// runLocal 是 Run 的生产实现：只要 stdout，stderr 是各命令自己的噪声。
func runLocal(ctx context.Context, name string, args ...string) (string, error) {
	return nodefacts.RunLocal(ctx, name, args...)
}

// RunCapture 跑一条命令并**连 stderr 一起**收回来。
//
// 只给“失败诊断在 stderr”的命令用（kubeadm join / kubeadm reset）：它们的错误文本
// 就是排障的全部材料，丢了它就只剩一句 exit status 1。其余命令继续走 Run(Output)，
// 那里 stderr 是噪声。
func (e *Env) RunCapture(ctx context.Context, name string, args ...string) (string, error) {
	if e.CaptureRun != nil {
		return e.CaptureRun(ctx, name, args...)
	}
	return nodefacts.RunLocalCombined(ctx, name, args...)
}

// lookPath 复刻 exec.LookPath，避免本包再引一次 os/exec。
func lookPath(name string) (string, error) {
	return nodefacts.LookPathLocal(name)
}

// SafeRemovePrefix 判断某个路径是否落在允许清理的前缀之下（reset 用）。
//
// 单独写成纯函数是为了能被单测钉住：它是"删什么"的最后一层判据，混在流程里最容易漏测。
func SafeRemovePrefix(path string, allowed ...string) bool {
	p := filepath.Clean(path)
	for _, a := range allowed {
		prefix := filepath.Clean(a)
		if p == prefix || strings.HasPrefix(p, prefix+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
