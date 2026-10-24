package move

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 步骤状态。
const (
	StatusOK      = "ok"
	StatusFailed  = "failed"
	StatusRunning = "running"
)

// StepRecord 是单个步骤的执行记录（台账的核心：每一步的计划/结果/耗时都落盘）。
type StepRecord struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	StartedAt time.Time `json:"startedAt"`
	ElapsedMS int64     `json:"elapsedMs"`
	Note      string    `json:"note,omitempty"`
	Err       string    `json:"err,omitempty"`
}

// 作业类型：move = 跨集群平移（有源集群），join = 单集群接入（无源集群）。
const (
	KindMove = "move"
	KindJoin = "join"
)

// Job 是一次作业的台账。
type Job struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Node      string    `json:"node"`
	NodeName  string    `json:"nodeName"`
	NodeIP    string    `json:"nodeIP"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	Snapshot  string    `json:"snapshot,omitempty"`
	CAHash    string    `json:"caHash,omitempty"` // 只记 CA hash，绝不记 token 明文

	// 破坏性/风险选项随台账落盘：续跑时以台账为准，
	// 避免"原作业带了 --clean-target、续跑忘了加"而静默改变行为。
	CleanTarget bool         `json:"cleanTarget,omitempty"`
	Force       bool         `json:"force,omitempty"`
	Reset       bool         `json:"reset,omitempty"`
	Steps       []StepRecord `json:"steps"`

	path string
}

// NewJob 创建作业目录与台账。目录名带时间戳，便于人工翻查。
func NewJob(jobDir, kind, from, to, node string) (*Job, error) {
	if kind == "" {
		kind = KindMove
	}
	now := time.Now()
	id := now.Format("20060102-150405") + "-" + sanitize(from) + "2" + sanitize(to)
	if kind == KindJoin {
		id = now.Format("20060102-150405") + "-join-" + sanitize(to)
	}
	dir := filepath.Join(jobDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	j := &Job{ID: id, Kind: kind, Node: node, From: from, To: to, CreatedAt: now, UpdatedAt: now,
		path: filepath.Join(dir, "job.json")}
	if err := j.Save(); err != nil {
		return nil, err
	}
	// latest 用相对目标（只写目录名）：否则在 jobDir 内部解析会变成 jobDir/jobDir/…（真实踩过）。
	latest := filepath.Join(jobDir, "latest")
	_ = os.Remove(latest)
	if err := os.Symlink(id, latest); err != nil {
		// symlink 失败不影响作业本身
		_ = err
	}
	return j, nil
}

// OpenJob 按 id 打开作业；id 为空时取 latest。
func OpenJob(jobDir, id string) (*Job, error) {
	dir := filepath.Join(jobDir, id)
	if id == "" {
		var err error
		if dir, err = filepath.EvalSymlinks(filepath.Join(jobDir, "latest")); err != nil {
			return nil, fmt.Errorf("没有可续跑的作业（%s/latest 不存在）", jobDir)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "job.json"))
	if err != nil {
		return nil, fmt.Errorf("读取作业台账失败: %w", err)
	}
	j := &Job{}
	if err := json.Unmarshal(data, j); err != nil {
		return nil, fmt.Errorf("解析作业台账失败: %w", err)
	}
	j.path = filepath.Join(dir, "job.json")
	return j, nil
}

// Dir 返回作业目录。
func (j *Job) Dir() string { return filepath.Dir(j.path) }

// Save 原子写入台账（先写临时文件再 rename，避免中断留下半截 JSON）。
func (j *Job) Save() error {
	j.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp := j.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, j.path)
}

// Record 追加/覆盖某步骤的记录并落盘。
func (j *Job) Record(rec StepRecord) error {
	replaced := false
	for i := range j.Steps {
		if j.Steps[i].ID == rec.ID {
			j.Steps[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		j.Steps = append(j.Steps, rec)
	}
	return j.Save()
}

// Status 返回某步骤状态；ok=false 表示尚未执行。
func (j *Job) Status(id string) (string, bool) {
	for _, s := range j.Steps {
		if s.ID == id {
			return s.Status, true
		}
	}
	return "", false
}

// FirstUnfinished 返回第一个未成功的步骤 ID（用于 resume）。
func (j *Job) FirstUnfinished(order []string) (string, bool) {
	for _, id := range order {
		if st, ok := j.Status(id); !ok || st != StatusOK {
			return id, true
		}
	}
	return "", false
}

// Summary 返回便于打印的一行摘要。
func (j *Job) Summary() string {
	parts := make([]string, 0, len(j.Steps))
	for _, s := range j.Steps {
		mark := map[string]string{StatusOK: "✓", StatusFailed: "✗", StatusRunning: "…"}[s.Status]
		if mark == "" {
			mark = "?"
		}
		parts = append(parts, fmt.Sprintf("%s%s", mark, s.ID))
	}
	arrow := j.From + "→" + j.To
	if j.From == "" {
		arrow = "接入" + j.To
	}
	return fmt.Sprintf("job=%s %s node=%s [%s]", j.ID, arrow, j.Node, strings.Join(parts, " "))
}

// lockPath 是"同一节点不允许并发平移"的锁。
func lockPath(jobDir, node string) string {
	return filepath.Join(jobDir, ".lock-"+sanitize(node))
}

// AcquireLock 取得节点级排它锁。已存在锁时报出占用者，避免两个作业同时动一台机器。
func AcquireLock(jobDir, node, jobID string) (func(), error) {
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		return nil, err
	}
	p := lockPath(jobDir, node)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			data, _ := os.ReadFile(p)
			return nil, fmt.Errorf("节点 %s 已有平移作业在跑（%s）；如确认无人在跑，删除 %s 后重试",
				node, strings.TrimSpace(string(data)), p)
		}
		return nil, err
	}
	_, _ = fmt.Fprintf(f, "%s %s\n", jobID, time.Now().Format(time.RFC3339))
	_ = f.Close()
	return func() { _ = os.Remove(p) }, nil
}

// List 返回全部作业 ID（按时间倒序）。
func List(jobDir string) ([]string, error) {
	entries, err := os.ReadDir(jobDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	if len(ids) == 0 {
		return nil, errors.New("没有任何平移作业")
	}
	return ids, nil
}

func sanitize(s string) string {
	return strings.NewReplacer(".", "-", "/", "-", ":", "-", " ", "").Replace(s)
}
