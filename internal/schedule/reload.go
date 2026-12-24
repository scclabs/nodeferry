package schedule

import (
	"errors"
	"fmt"
	"os"
	"time"
)

type fileStamp struct {
	modTime time.Time
	size    int64
	valid   bool
}

func stampOf(fi os.FileInfo) fileStamp {
	return fileStamp{
		modTime: fi.ModTime(),
		size:    fi.Size(),
		valid:   true,
	}
}

func (s fileStamp) equal(other fileStamp) bool {
	return s.valid && other.valid && s.modTime.Equal(other.modTime) && s.size == other.size
}

// fileReloader 在 Loop 生命周期内按 (ModTime, Size) 热加载日历与节点清单文件。
//
// 路径为空时直接使用静态配置（兼容未配置文件路径的调用方与单测）。
// 路径非空时，每轮评估先 os.Stat：文件未变化则复用内存缓存，不重复读盘；
// 文件首次加载、发生变化或处于失败状态时重新读取解析。
// 读取或解析失败时绝不静默回退旧值掩盖配置错误，而是返回错误进入 guard_failed；
// 文件修复后下一轮评估自动恢复并更新内存状态。
type fileReloader struct {
	loc *time.Location

	calPath  string
	cal      Calendar
	calStamp fileStamp
	calLoads int

	nodesPath  string
	nodes      []string
	nodesStamp fileStamp
	nodesLoads int
}

func newFileReloader(cfg LoopConfig) *fileReloader {
	return &fileReloader{
		loc:       cfg.Loc,
		calPath:   cfg.CalendarFile,
		cal:       cfg.Calendar,
		nodesPath: cfg.NodesFile,
		nodes:     append([]string(nil), cfg.Nodes...),
	}
}

func (r *fileReloader) loadCalendar() (Calendar, error) {
	if r.calPath == "" {
		return r.cal, nil
	}
	fi, err := os.Stat(r.calPath)
	if err != nil {
		r.cal = nil
		r.calStamp.valid = false
		return nil, fmt.Errorf("schedule.calendar: %w", err)
	}
	cur := stampOf(fi)
	if r.calStamp.equal(cur) && r.cal != nil {
		return r.cal, nil
	}
	f, err := os.Open(r.calPath)
	if err != nil {
		r.cal = nil
		r.calStamp.valid = false
		return nil, fmt.Errorf("schedule.calendar: %w", err)
	}
	defer f.Close()
	fi2, err := f.Stat()
	if err != nil {
		r.cal = nil
		r.calStamp.valid = false
		return nil, fmt.Errorf("schedule.calendar: %w", err)
	}
	cal, err := ParseCalendar(f, r.loc)
	if err != nil {
		r.cal = nil
		r.calStamp.valid = false
		return nil, fmt.Errorf("schedule.calendar: %w", err)
	}
	r.cal = cal
	r.calStamp = stampOf(fi2)
	r.calLoads++
	return r.cal, nil
}

func (r *fileReloader) loadNodes() ([]string, error) {
	if r.nodesPath == "" {
		return r.nodes, nil
	}
	fi, err := os.Stat(r.nodesPath)
	if err != nil {
		r.nodes = nil
		r.nodesStamp.valid = false
		return nil, fmt.Errorf("schedule.nodes: %w", err)
	}
	cur := stampOf(fi)
	if r.nodesStamp.equal(cur) && len(r.nodes) > 0 {
		return r.nodes, nil
	}
	f, err := os.Open(r.nodesPath)
	if err != nil {
		r.nodes = nil
		r.nodesStamp.valid = false
		return nil, fmt.Errorf("schedule.nodes: %w", err)
	}
	defer f.Close()
	fi2, err := f.Stat()
	if err != nil {
		r.nodes = nil
		r.nodesStamp.valid = false
		return nil, fmt.Errorf("schedule.nodes: %w", err)
	}
	nodes, err := ParseNodeList(f)
	if err != nil {
		r.nodes = nil
		r.nodesStamp.valid = false
		return nil, fmt.Errorf("schedule.nodes: %w", err)
	}
	r.nodes = nodes
	r.nodesStamp = stampOf(fi2)
	r.nodesLoads++
	return r.nodes, nil
}

// resolve 返回本轮评估应使用的日历与节点清单，以及合并后的加载错误（若有）。
func (r *fileReloader) resolve(log ErrorLogger) (Calendar, []string, error) {
	cal, calErr := r.loadCalendar()
	if calErr != nil && log != nil {
		log.Error("schedule: reload calendar failed", "path", r.calPath, "err", calErr)
	}
	nodes, nodesErr := r.loadNodes()
	if nodesErr != nil && log != nil {
		log.Error("schedule: reload nodes failed", "path", r.nodesPath, "err", nodesErr)
	}
	return cal, nodes, combineErrors(calErr, nodesErr)
}

func combineErrors(errs ...error) error {
	var nonNil []error
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		return nonNil[0]
	default:
		return errors.Join(nonNil...)
	}
}
