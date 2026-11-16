// Package logfile 是 nodeferry 所有落盘日志的唯一实现（设计：docs/design.md「日志」）。
//
// 约定（运维视角，只有这几条）：
//   - 所有日志统一落在 <~/.nodeferry>/logs/ 下，不再散落到 toolsDir 等别处；
//   - 运行日志按天切分：<role>-YYYY-MM-DD.log（hub / agent），当天写的始终是当天的文件；
//   - 保留最近 KeepDays 天的运行日志，更旧的按天删除（只删 <role>-*.log 这一种文件）；
//   - join 日志 kubeadm-join-<unix秒>.log 与之同目录，**不自动删除**（它是排障的一手材料）。
//
// 为什么程序内切分而不是 logrotate：一条二进制、跨平台行为一致，不需要 install.sh 再写一份
// 外部配置；也不会出现 copytruncate 的丢行窗口。
package logfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

const (
	// DefaultKeepDays 是运行日志的默认保留天数。
	DefaultKeepDays = 14
	// ArchiveDirName 是升级时旧日志（节点工作目录里的 join 日志）的归档子目录。
	ArchiveDirName = "archive"
	// dateLayout 是按天切分的文件名日期格式。
	dateLayout = "2006-01-02"
)

// Rotator 是一个按天切换文件的 io.Writer。
//
// 每次 Write 都检查日期：跨过午夜就关掉旧文件、打开新文件，并顺便按保留天数清理旧文件。
// 清理失败只影响磁盘占用，绝不能让日志写入失败，所以清理错误被忽略（写入错误才返回）。
type Rotator struct {
	mu       sync.Mutex
	dir      string
	role     string
	keepDays int
	now      func() time.Time

	day  string
	file *os.File
}

// Open 打开（必要时创建）当天的运行日志文件，并立即做一次保留清理。
//
// dir 不存在时按 0700 建好；文件权限 0600（日志里可能有 kubeadm 的原文输出）。
func Open(dir, role string, keepDays int) (*Rotator, error) {
	return open(dir, role, keepDays, time.Now)
}

func open(dir, role string, keepDays int, now func() time.Time) (*Rotator, error) {
	if role == "" {
		return nil, errors.New("log file needs a role name (hub / agent)")
	}
	if keepDays <= 0 {
		keepDays = DefaultKeepDays
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create log directory %s: %w", dir, err)
	}
	r := &Rotator{dir: dir, role: role, keepDays: keepDays, now: now}
	if err := r.rotateLocked(); err != nil {
		return nil, err
	}
	return r, nil
}

// Write 实现 io.Writer：日期变了就先切到新文件。
func (r *Rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now().Format(dateLayout) != r.day {
		if err := r.rotateLocked(); err != nil {
			return 0, err
		}
	}
	return r.file.Write(p)
}

// Close 关闭当前文件。
func (r *Rotator) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}

// Path 返回当前正在写的日志文件路径（排障提示与 service logs 使用）。
func (r *Rotator) Path() string { return filepath.Join(r.dir, FileName(r.role, r.day)) }

// rotateLocked 调用方须持有 mu。
func (r *Rotator) rotateLocked() error {
	day := r.now().Format(dateLayout)
	f, err := os.OpenFile(filepath.Join(r.dir, FileName(r.role, day)), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", FileName(r.role, day), err)
	}
	if r.file != nil {
		_ = r.file.Close()
	}
	r.file = f
	r.day = day
	_ = Prune(r.dir, r.role, r.keepDays, r.now())
	return nil
}

// FileName 返回某角色某天的运行日志文件名：<role>-YYYY-MM-DD.log。
func FileName(role, day string) string { return role + "-" + day + ".log" }

// Prune 删除 <role>-YYYY-MM-DD.log 中日期早于 (now - keepDays) 的文件。
//
// 只认严格匹配这一种文件名：join 日志、归档目录、运维自己放的文件一律不碰。
func Prune(dir, role string, keepDays int, now time.Time) error {
	if keepDays <= 0 {
		return nil
	}
	cutoff := now.AddDate(0, 0, -keepDays).Format(dateLayout)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	pattern := regexp.MustCompile("^" + regexp.QuoteMeta(role) + `-(\d{4}-\d{2}-\d{2})\.log$`)
	var firstErr error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := pattern.FindStringSubmatch(e.Name())
		if m == nil || m[1] >= cutoff {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Tee 返回一个同时写给 stderr 与日志文件的 writer。
//
// stderr 保留：systemd 下它会进 journal，是 unit 启动失败（配置坏、端口占用）时唯一的兜底出口。
func Tee(stderr io.Writer, file io.Writer) io.Writer {
	if file == nil {
		return stderr
	}
	return io.MultiWriter(stderr, file)
}

// MigrateJoinLogs 把节点工作目录里的旧 join 日志（toolsDir/logs/kubeadm-join-*.log）整体移到
// logsDir/archive/。只移动、不删除（它可能是排障的唯一材料）；目标已存在的同名文件保留两份，
// 不覆盖。返回实际移动的文件数。
//
// 只在旧目录存在且与新目录不同时工作；幂等（第二次调用没有可移动的文件）。
func MigrateJoinLogs(oldDir, logsDir string) (int, error) {
	if oldDir == "" || filepath.Clean(oldDir) == filepath.Clean(logsDir) {
		return 0, nil
	}
	entries, err := os.ReadDir(oldDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("read old log directory %s: %w", oldDir, err)
	}
	archive := filepath.Join(logsDir, ArchiveDirName)
	moved := 0
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".log" {
			continue
		}
		if err := os.MkdirAll(archive, 0o700); err != nil {
			return moved, fmt.Errorf("create archive directory %s: %w", archive, err)
		}
		dst := filepath.Join(archive, e.Name())
		if _, err := os.Stat(dst); err == nil {
			dst = filepath.Join(archive, "old-"+e.Name())
		}
		if err := os.Rename(filepath.Join(oldDir, e.Name()), dst); err != nil {
			return moved, fmt.Errorf("archive %s: %w", e.Name(), err)
		}
		moved++
	}
	return moved, nil
}
