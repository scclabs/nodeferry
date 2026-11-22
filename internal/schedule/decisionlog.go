package schedule

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Entry 是决策日志的一行（JSON Lines，一次评估一行）。
//
// 只追加、不改写已有行（清理除外）。Time 用 RFC3339，带时区偏移，便于人读与排查。
type Entry struct {
	Time    string  `json:"time"`
	Desired Target  `json:"desired"`
	Verdict Verdict `json:"verdict"`
	Rows    []Row   `json:"rows"`
	// Act 记录 act 模式下这次评估的动作说明（发起、未发起的原因）。observe 下为空，不写出。
	Act string `json:"act,omitempty"`
	// Events 是本次评估产生的告警事件（moved / move_failed；评估级的在 NotifyFilter 里）。
	// 与 Act 同源：文本给人读，事件给告警命令读。不落盘——告警是旁路，决策日志只记决策。
	Events []Event `json:"-"`
}

// NewEntry 把一次评估结果转成日志条目。
func NewEntry(now time.Time, r Result) Entry {
	return Entry{
		Time:    now.Format(time.RFC3339),
		Desired: r.Desired,
		Verdict: r.Verdict,
		Rows:    r.Rows,
	}
}

// AppendEntry 追加一行到日志文件。文件与目录不存在时创建（目录 0700，文件 0600）。
//
// 每次写入都是一整行并以换行结束，便于中途断电后只损失最后一行而不污染前面的记录。
func AppendEntry(path string, e Entry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("decision log: encode: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("decision log: mkdir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("decision log: open: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("decision log: write: %w", err)
	}
	return nil
}

// PruneEntries 删除早于 now-retentionDays 的日志行，保留其余行原样（含顺序）。
//
// 设计约束：
//   - 保留期来自配置（默认 90 天）；retentionDays < 1 直接拒绝，不把"0"理解成"全删"。
//   - 无法解析时间的行整体拒绝清理并报错：宁可保留可疑数据，也不静默丢弃。
//   - 文件不存在视为无需清理。
//   - 通过临时文件 + rename 原子替换，清理中途失败不会留下半截文件。
func PruneEntries(path string, now time.Time, retentionDays int) (removed int, err error) {
	if retentionDays < 1 {
		return 0, fmt.Errorf("decision log: retention must be >= 1 day, got %d", retentionDays)
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("decision log: read: %w", err)
	}

	cutoff := now.AddDate(0, 0, -retentionDays)
	var keep bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		raw := sc.Bytes()
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(raw, &e); err != nil {
			return 0, fmt.Errorf("decision log: line %d: cannot parse, refusing to prune: %w", lineNo, err)
		}
		t, err := time.Parse(time.RFC3339, e.Time)
		if err != nil {
			return 0, fmt.Errorf("decision log: line %d: bad time %q, refusing to prune: %w", lineNo, e.Time, err)
		}
		if t.Before(cutoff) {
			removed++
			continue
		}
		keep.Write(raw)
		keep.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("decision log: scan: %w", err)
	}
	if removed == 0 {
		return 0, nil
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, keep.Bytes(), 0o600); err != nil {
		return 0, fmt.Errorf("decision log: write temp: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("decision log: replace: %w", err)
	}
	return removed, nil
}
