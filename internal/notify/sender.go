package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// 超过这个时长仍未送达就放弃：过期的切换通知没有意义。
	maxAge = 24 * time.Hour
	// failed/ 里的事件保留时长。
	failedRetention = 7 * 24 * time.Hour
	firstBackoff    = 10 * time.Second
	maxBackoff      = time.Hour
	pollInterval    = 5 * time.Second
	failedDir       = "failed"
)

// Logger 是投递器需要的日志口。
type Logger interface {
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

type discard struct{}

func (discard) Warn(string, ...any)  {}
func (discard) Error(string, ...any) {}

// Options 是投递器的输入。
type Options struct {
	// Dir 是待发目录：<Dir>/<通道类型>/<事件ID>.json，放弃的移到 <Dir>/failed/。
	Dir      string
	Channels []Channel
	Log      Logger
	Now      func() time.Time
}

// Sender 把事件落盘后按通道独立投递（至少一次）。
type Sender struct {
	opts Options
	wake map[string]chan struct{}
}

type pending struct {
	Event    Event     `json:"event"`
	Queued   time.Time `json:"queued"`
	Attempts int       `json:"attempts"`
	Next     time.Time `json:"next"`
}

// Stats 是一个通道的积压与放弃计数。
type Stats struct{ Pending, Failed int }

// NewSender 构造投递器。
func NewSender(opts Options) *Sender {
	if opts.Log == nil {
		opts.Log = discard{}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Sender{opts: opts, wake: map[string]chan struct{}{}}
	for _, ch := range opts.Channels {
		s.wake[ch.Type] = make(chan struct{}, 1)
	}
	return s
}

// Enqueue 为每个通道写一份待发事件。返回 nil 表示全部通道都已落盘；
// 某个通道写失败不影响其余通道。
func (s *Sender) Enqueue(e Event) error {
	now := s.opts.Now()
	var errs []error
	for _, ch := range s.opts.Channels {
		if err := writeJSON(filepath.Join(s.opts.Dir, ch.Type, e.ID+".json"), pending{Event: e, Queued: now}); err != nil {
			errs = append(errs, fmt.Errorf("queue notification for %s: %w", ch.Type, err))
			continue
		}
		select {
		case s.wake[ch.Type] <- struct{}{}:
		default:
		}
	}
	return errors.Join(errs...)
}

// Run 持续投递直到 ctx 取消。通道之间互不等待。
func (s *Sender) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, ch := range s.opts.Channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tick := time.NewTicker(pollInterval)
			defer tick.Stop()
			for {
				s.flushChannel(ctx, ch)
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				case <-s.wake[ch.Type]:
				}
			}
		}()
	}
	wg.Wait()
}

// Flush 把到期的事件各尝试一次。不与 Run 并发使用。
func (s *Sender) Flush(ctx context.Context) {
	for _, ch := range s.opts.Channels {
		s.flushChannel(ctx, ch)
	}
}

func (s *Sender) flushChannel(ctx context.Context, ch Channel) {
	s.purgeFailed()
	dir := filepath.Join(s.opts.Dir, ch.Type)
	for _, name := range jsonFiles(dir) {
		if ctx.Err() != nil {
			return
		}
		path := filepath.Join(dir, name)
		var p pending
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &p)
		}
		if err != nil {
			s.opts.Log.Error("notify: unreadable queued event, giving up", "channel", ch.Type, "file", name, "err", err)
			s.giveUp(ch.Type, path)
			continue
		}
		now := s.opts.Now()
		expired := now.Sub(p.Queued) >= maxAge
		if !expired && now.Before(p.Next) {
			continue
		}
		err = Send(ctx, ch, p.Event, now)
		if err == nil {
			if err := os.Remove(path); err != nil {
				s.opts.Log.Error("notify: delivered but cannot remove queued event, it will be sent again", "channel", ch.Type, "err", err)
			}
			continue
		}
		if ctx.Err() != nil {
			return // 关停打断的不算一次尝试
		}
		p.Attempts++
		if expired {
			s.opts.Log.Error("notify: delivery abandoned", "channel", ch.Type, "batchId", p.Event.Batch.ID, "attempts", p.Attempts, "err", err)
			s.giveUp(ch.Type, path)
			continue
		}
		p.Next = now.Add(backoff(p.Attempts))
		s.opts.Log.Warn("notify: delivery failed, will retry", "channel", ch.Type, "batchId", p.Event.Batch.ID, "attempts", p.Attempts, "err", err)
		if err := writeJSON(path, p); err != nil {
			s.opts.Log.Error("notify: cannot update queued event", "channel", ch.Type, "err", err)
		}
	}
}

// backoff 是指数退避加 ±20% 抖动。
func backoff(attempts int) time.Duration {
	d := maxBackoff
	if attempts < 20 {
		d = min(firstBackoff<<(attempts-1), maxBackoff)
	}
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

func (s *Sender) giveUp(channel, path string) {
	dir := filepath.Join(s.opts.Dir, failedDir)
	dst := filepath.Join(dir, channel+"-"+filepath.Base(path))
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = os.Rename(path, dst)
	}
	if err != nil {
		s.opts.Log.Error("notify: cannot move event to failed/", "channel", channel, "err", err)
		return
	}
	now := s.opts.Now()
	_ = os.Chtimes(dst, now, now) // 保留期从放弃时刻起算
}

// purgeFailed 删掉超过保留期的已放弃事件。
func (s *Sender) purgeFailed() {
	dir := filepath.Join(s.opts.Dir, failedDir)
	now := s.opts.Now()
	for _, name := range jsonFiles(dir) {
		old := filepath.Join(dir, name)
		if info, err := os.Stat(old); err == nil && now.Sub(info.ModTime()) > failedRetention {
			_ = os.Remove(old)
		}
	}
}

// Stats 按通道数待发与已放弃的事件（直接数目录，重启后仍准确）。
func (s *Sender) Stats() map[string]Stats {
	out := map[string]Stats{}
	failed := jsonFiles(filepath.Join(s.opts.Dir, failedDir))
	for _, ch := range s.opts.Channels {
		st := Stats{Pending: len(jsonFiles(filepath.Join(s.opts.Dir, ch.Type)))}
		for _, name := range failed {
			if strings.HasPrefix(name, ch.Type+"-") {
				st.Failed++
			}
		}
		out[ch.Type] = st
	}
	return out
}

// jsonFiles 返回目录下的事件文件名（不含写到一半的临时文件）。
func jsonFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".json") && !strings.HasPrefix(name, ".") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// writeJSON 原子写（同目录临时文件 + rename），权限 0600。
func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
