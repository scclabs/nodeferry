package schedule

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// 记录调用顺序的假 Ledger 与 Mover，用来验证"先记账、后提交"。
type orderRec struct {
	mu      sync.Mutex
	calls   []string
	fired   map[string]bool
	moveErr error
	moved   [][]string
}

func (o *orderRec) Has(b time.Time) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.fired[b.Format(time.RFC3339)], nil
}

func (o *orderRec) Mark(b time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "mark")
	o.fired[b.Format(time.RFC3339)] = true
	return nil
}

func (o *orderRec) Move(nodes []string, target Target) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "move:"+string(target))
	o.moved = append(o.moved, nodes)
	return o.moveErr
}

func actCfg(t *testing.T, o *orderRec) LoopConfig {
	cfg := loopCfg(t)
	cfg.Boundary = func(time.Time) time.Time { return rfc("2026-11-20T07:00:00+08:00") }
	cfg.BoundaryTarget = func(b time.Time) (Target, bool) {
		if b.Hour() == 7 {
			return TargetWork, true
		}
		return TargetOff, true
	}
	cfg.ActWait = 15 * time.Minute
	cfg.Ledger = o
	cfg.Mover = o
	return cfg
}

// 边界内有漂移：先 mark，后 move，且只移动漂移节点。
func TestActStepMarksBeforeMove(t *testing.T) {
	o := &orderRec{fired: map[string]bool{}}
	cfg := actCfg(t, o)
	res := actResult(TargetWork, VerdictAct, "n1", "n2")
	msg := actStep(cfg, rfc("2026-11-20T07:02:00+08:00"), res, &Entry{}, quietLog())
	if len(o.calls) != 2 || o.calls[0] != "mark" || o.calls[1] != "move:work" {
		t.Fatalf("calls=%v, want [mark move:work]", o.calls)
	}
	if len(o.moved) != 1 || len(o.moved[0]) != 2 {
		t.Fatalf("moved=%v, want one batch of 2 drifted nodes", o.moved)
	}
	if msg == "" {
		t.Fatal("empty act message")
	}
}

// 同一边界第二次评估：不再发起。
func TestActStepNoSecondMoveSameBoundary(t *testing.T) {
	o := &orderRec{fired: map[string]bool{}}
	cfg := actCfg(t, o)
	res := actResult(TargetWork, VerdictAct, "n1")
	actStep(cfg, rfc("2026-11-20T07:02:00+08:00"), res, &Entry{}, quietLog())
	actStep(cfg, rfc("2026-11-20T07:03:00+08:00"), res, &Entry{}, quietLog())
	if len(o.moved) != 1 {
		t.Fatalf("move count=%d, want 1 across two evaluations of one boundary", len(o.moved))
	}
}

// 提交被拒绝：边界已消耗，不重试（留给人工）。
func TestActStepRejectedMoveIsNotRetried(t *testing.T) {
	o := &orderRec{fired: map[string]bool{}, moveErr: errors.New("another batch is running")}
	cfg := actCfg(t, o)
	res := actResult(TargetWork, VerdictAct, "n1")
	actStep(cfg, rfc("2026-11-20T07:02:00+08:00"), res, &Entry{}, quietLog())
	actStep(cfg, rfc("2026-11-20T07:04:00+08:00"), res, &Entry{}, quietLog())
	if len(o.moved) != 1 {
		t.Fatalf("retried after rejection: move count=%d", len(o.moved))
	}
}

// 没有边界方向配置或账本：不发起（配置不全时宁可不动）。
func TestActStepMisconfiguredDoesNotMove(t *testing.T) {
	o := &orderRec{fired: map[string]bool{}}
	cfg := actCfg(t, o)
	cfg.Ledger = nil
	res := actResult(TargetWork, VerdictAct, "n1")
	actStep(cfg, rfc("2026-11-20T07:02:00+08:00"), res, &Entry{}, quietLog())
	if len(o.moved) != 0 {
		t.Fatal("moved with no ledger configured")
	}
}

// 部署或重启发生在边界窗口已过（如 00:42 对应 20:00 边界）：账本无记录也不补发。
// 这是"部署 act 不会误搬"的保证。
func TestActStepDoesNotCatchUpAfterWindow(t *testing.T) {
	o := &orderRec{fired: map[string]bool{}}
	cfg := actCfg(t, o)
	cfg.Boundary = func(time.Time) time.Time { return rfc("2026-11-19T20:00:00+08:00") }
	cfg.BoundaryTarget = func(time.Time) (Target, bool) { return TargetOff, true }
	res := actResult(TargetOff, VerdictAct, "n1")
	msg := actStep(cfg, rfc("2026-11-20T00:42:00+08:00"), res, &Entry{}, quietLog())
	if len(o.moved) != 0 {
		t.Fatalf("caught up a closed window: moved=%v (%s)", o.moved, msg)
	}
}
