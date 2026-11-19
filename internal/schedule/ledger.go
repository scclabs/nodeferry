package schedule

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FiredLedger 记录已经为哪些边界发起过搬动。
//
// 为什么要持久化：hub 重启后内存状态丢失；如果只放内存，重启后同一个 07:00 边界会被再次发起。
// 每行一个边界的 RFC3339 时间，追加写，文件 0600。
type FiredLedger struct {
	path string
}

// NewFiredLedger 绑定到一个账本文件。文件不存在视为"尚未发起过任何边界"。
func NewFiredLedger(path string) *FiredLedger {
	return &FiredLedger{path: path}
}

// Has 报告某个边界是否已经发起过。
func (l *FiredLedger) Has(boundary time.Time) (bool, error) {
	f, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open fired ledger: %w", err)
	}
	defer f.Close()
	want := boundary.UTC().Format(time.RFC3339)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == want {
			return true, nil
		}
	}
	if err := sc.Err(); err != nil {
		return false, fmt.Errorf("read fired ledger: %w", err)
	}
	return false, nil
}

// Mark 追加记录"这个边界已发起"。先记账再提交（见 hub 侧），
// 所以即使提交途中崩溃，重启后也不会对同一边界重复发起。
func (l *FiredLedger) Mark(boundary time.Time) error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return fmt.Errorf("create ledger dir: %w", err)
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open fired ledger: %w", err)
	}
	defer f.Close()
	_, err = f.WriteString(boundary.UTC().Format(time.RFC3339) + "\n")
	return err
}
