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

// AcquireLock 取得节点级排它锁，返回释放函数。
//
// 已有人持锁时报出持锁进程的信息（pid/起始时间），让人能判断"到底有没有人在跑"。
func AcquireLock(dir, node string) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建锁目录 %s 失败: %w", dir, err)
	}
	p := filepath.Join(dir, sanitize(node)+".lock")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开锁文件 %s 失败: %w", p, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder, _ := os.ReadFile(p)
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("节点 %s 已有另一次搬运正在执行（%s）；若确认没有，等它结束即可——锁由内核持有，进程退出会自动释放",
				node, strings.TrimSpace(string(holder)))
		}
		return nil, fmt.Errorf("锁定节点 %s 失败: %w", node, err)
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
