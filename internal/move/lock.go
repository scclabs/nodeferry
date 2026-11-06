package move

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// 工具不落任何状态，唯一需要"跨进程"约定的东西是：同一台节点不允许被两次搬运同时操作。
//
// 用 flock(2) 而不是"写一个 pid 文件"：锁由内核持有，进程无论怎么死（Ctrl-C、OOM、
// 断电、超时被杀）都会自动释放。这条性质是"重跑永远可行"的前提——如果锁是磁盘上的
// 一个文件，一次中断就会留下永远挡住重跑的陈旧锁，那本身就成了需要人清理的"状态"。
//
// 代价（必须在文档里说清）：flock 只在同一台执行机上生效。两个操作者从不同机器
// 同时搬同一台节点，锁挡不住；真正的安全网是每一步都幂等。
//
// 锁文件放在用户缓存目录：它是本机、本用户私有的东西，与节点/集群状态无关。
func lockDir() string {
	if base, err := os.UserCacheDir(); err == nil && base != "" {
		return filepath.Join(base, "nodeferry", "locks")
	}
	return filepath.Join(os.TempDir(), "nodeferry-locks")
}

// 哨兵错误：让"因为别人在跑所以本次没执行"能被编程判别，而不是去匹配错误文本。
//
// 这两个错误是退出码 3（跳过）的**唯一机器判据**。区分它们不是为了好看：
// 调用方对"节点忙"与"整批忙"的处置完全不同——前者等一会儿重跑这台即可，
// 后者说明另有作业在跑，通常应当整轮放弃。
var (
	// ErrNodeBusy：该节点已被另一次搬运持锁。粒度是"这一台"，其余节点不受影响。
	ErrNodeBusy = errors.New("节点已有另一次搬运正在执行")
	// ErrBatchBusy：批次锁已被占，说明同一台执行机上已有正在跑的批量作业。
	ErrBatchBusy = errors.New("已有另一次批量搬运正在执行")
)

// AcquireLock 取得节点级排它锁，返回释放函数。
//
// 已有人持锁时报出持锁进程的信息（pid/起始时间），让人能判断"到底有没有人在跑"。
// 争用返回的错误包装了 ErrNodeBusy，调用方用 errors.Is 判定，不要匹配文本。
func AcquireLock(dir, node string) (func(), error) {
	return flockFile(nodeDirLockPath(dir, node), "节点 "+node, ErrNodeBusy,
		"节点 %s 已有另一次搬运正在执行（%s）；若确认没有，等它结束即可——锁由内核持有，进程退出会自动释放")
}

// AcquireFileLock 取得进程级排它锁（批次锁）。
//
// 与节点锁是**同一套机制的不同粒度**：节点锁挡的是"同一台机器被两次搬运"，
// 批次锁挡的是"同一台执行机上两个批量作业对撞"。它对**既定的批量清单**整体生效，
// 用来替代外层 `flock -n` —— 外层锁拿不到时进程压根没启动，退出码无从表达；
// 由工具自己持锁，"没执行"才能以退出码 3 如实报出。
//
// 不预设路径：锁文件放哪是调用方的事（定时任务通常与 cron 行同目录），工具不猜。
// path 为空表示调用方不需要批次锁，返回空释放函数。
func AcquireFileLock(path string) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	return flockFile(path, "批次锁 "+path, ErrBatchBusy,
		"另一批搬运正在进行（%s）；本次未执行任何节点，等它结束再重跑即可——锁由内核持有，进程退出会自动释放")
}

// flockFile 是节点锁与批次锁共用的实现：非阻塞 flock，争用即返回，不排队。
//
// 不排队是刻意的：自动摆渡的语义是"抢不到就跳过并留痕"，排队会让一批作业
// 无声地堆积起来，等锁的人既不知道为什么等、也判断不了要不要等。
func flockFile(path, what string, busy error, busyFormat string) (func(), error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("创建锁目录 %s 失败: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开锁文件 %s 失败: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder, _ := os.ReadFile(path)
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w：%s", busy, fmt.Sprintf(busyFormat, what, strings.TrimSpace(string(holder))))
		}
		return nil, fmt.Errorf("锁定 %s 失败: %w", what, err)
	}
	// 锁本身是权威；文件内容只为"谁在跑"提供线索，因此可以截断重写。
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(fmt.Sprintf("pid=%d host=%s started=%s\n",
		os.Getpid(), hostnameOr("?"), time.Now().Format(time.RFC3339))), 0)
	_ = f.Sync()
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// nodeDirLockPath 是节点锁在锁目录里的路径（保留原有的命名与清理规则）。
func nodeDirLockPath(dir, node string) string {
	return filepath.Join(dir, sanitize(node)+".lock")
}

// sanitize 把节点名/IP 变成安全的文件名（锁文件、日志都用同一套规则）。
func sanitize(s string) string {
	return strings.NewReplacer(".", "-", "/", "-", ":", "-", " ", "").Replace(s)
}

func hostnameOr(fallback string) string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return fallback
}
