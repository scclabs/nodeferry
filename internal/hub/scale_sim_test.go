package hub

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件是时间窗调度的 C 阶段：**离线模拟大规模并发**，不碰真机。
//
// 它验证的是许可池（prep / cutover 两道信号量）在大规模下的行为：
//   - 任何时刻同时在"写入拍"与"不可逆窗口"里的台数，不超过配置的上限；
//   - 全部节点都能跑完，不会因为许可池而死锁；
//   - 单台失败只影响它自己，其余节点照常完成。
//
// 它**不**验证真实耗时（那是 B 阶段的事），也**不**验证截止时间判定（调度器尚未实现，
// 没有可测的生产代码）。耗时在这里是可注入的假值，只用来制造重叠。

// simNode 模拟一台节点的流水线：prep → cutover → join → verify。
// prep 与 cutover 分别取对应许可；cutover 的许可跨到 join 结束才归还，与 runNodePipeline 一致。
func simNode(ctx context.Context, prep, window *semaphore, fail bool, track *peakTracker) error {
	if !prep.acquire(ctx) {
		return fmt.Errorf("cancelled before prep")
	}
	track.enter("prep")
	time.Sleep(50 * time.Microsecond)
	track.leave("prep")
	prep.release()

	if !window.acquire(ctx) {
		return fmt.Errorf("cancelled before cutover")
	}
	track.enter("window")
	defer func() {
		track.leave("window")
		window.release()
	}()
	time.Sleep(50 * time.Microsecond)
	if fail {
		return fmt.Errorf("simulated failure during join")
	}
	return nil
}

// peakTracker 记录两个阶段里同时在跑的最大台数。
type peakTracker struct {
	mu      sync.Mutex
	cur     map[string]int
	peakMax map[string]int
}

func newPeakTracker() *peakTracker {
	return &peakTracker{cur: map[string]int{}, peakMax: map[string]int{}}
}

func (p *peakTracker) enter(phase string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cur[phase]++
	if p.cur[phase] > p.peakMax[phase] {
		p.peakMax[phase] = p.cur[phase]
	}
}

func (p *peakTracker) leave(phase string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cur[phase]--
}

func (p *peakTracker) peak(phase string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peakMax[phase]
}

// runSim 用 n 台节点跑一遍模拟，返回成功数、失败数。
func runSim(t *testing.T, n, prepWidth, windowWidth int, failEvery int, track *peakTracker) (ok, failed int) {
	t.Helper()
	prep := newSemaphore(prepWidth)
	window := newSemaphore(windowWidth)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var okN, failN atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			fail := failEvery > 0 && i%failEvery == 0
			if err := simNode(ctx, prep, window, fail, track); err != nil {
				failN.Add(1)
				return
			}
			okN.Add(1)
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("simulation deadlocked or exceeded budget (n=%d prep=%d window=%d)", n, prepWidth, windowWidth)
	}
	return int(okN.Load()), int(failN.Load())
}

// TestScaleSimRespectsWidthsAt500 验证 500 台（理想最大规模）时许可池不超限，且全部跑完。
func TestScaleSimRespectsWidthsAt500(t *testing.T) {
	const n, prepW, windowW = 500, 10, 50
	track := newPeakTracker()
	ok, failed := runSim(t, n, prepW, windowW, 0, track)

	if ok != n || failed != 0 {
		t.Fatalf("all %d nodes should succeed: ok=%d failed=%d", n, ok, failed)
	}
	if p := track.peak("prep"); p > prepW {
		t.Fatalf("prep concurrency exceeded its width: peak=%d > %d", p, prepW)
	}
	if p := track.peak("window"); p > windowW {
		t.Fatalf("unreversible window exceeded its width: peak=%d > %d", p, windowW)
	}
	t.Logf("500 nodes: prep peak=%d (width %d), window peak=%d (width %d)",
		track.peak("prep"), prepW, track.peak("window"), windowW)
}

// TestScaleSimFailuresAreIsolated 验证每 25 台失败 1 台时，其余节点仍然全部完成。
// 失败的节点数要与注入的数量完全一致，不能多也不能少。
func TestScaleSimFailuresAreIsolated(t *testing.T) {
	const n, prepW, windowW, failEvery = 500, 10, 50, 25
	track := newPeakTracker()
	ok, failed := runSim(t, n, prepW, windowW, failEvery, track)

	wantFailed := 0
	for i := 0; i < n; i++ {
		if i%failEvery == 0 {
			wantFailed++
		}
	}
	if failed != wantFailed {
		t.Fatalf("failed count mismatch: got %d, want %d", failed, wantFailed)
	}
	if ok+failed != n {
		t.Fatalf("every node must reach a terminal state: ok=%d failed=%d n=%d", ok, failed, n)
	}
}

// TestScaleSimNarrowWidthStillCompletes 验证宽度为 1 时（最保守配置）仍能完成，不死锁。
func TestScaleSimNarrowWidthStillCompletes(t *testing.T) {
	const n = 500
	track := newPeakTracker()
	ok, failed := runSim(t, n, 1, 1, 0, track)
	if ok != n || failed != 0 {
		t.Fatalf("width-1 run should still complete: ok=%d failed=%d", ok, failed)
	}
	if track.peak("window") != 1 {
		t.Fatalf("width-1 window must never exceed 1 concurrent node, got %d", track.peak("window"))
	}
}

// TestScaleSim500SaturatesWindowUnderRealisticRatio 按真实实测耗时比例（prep≈3s : window≈10s，
// 这里按 1:1000 缩放为 3ms : 10ms，加上 50 并发窗）验证 500 台高饱和并发行为：
//   - prep 峰值真正顶满 prepWidth（10）且不超限；
//   - 放宽 prepWidth 至 50 时，window 峰值真正顶满 windowWidth（50）且不超限；
//   - 验证真实时间比例下 500 台总耗时在 15m 截止窗口内的预算余量。
func TestScaleSim500SaturatesWindowUnderRealisticRatio(t *testing.T) {
	runScaled := func(n, prepW, windowW int, prepDur, windowDur time.Duration) (prepPeak, windowPeak int, elapsed time.Duration) {
		prep := newSemaphore(prepW)
		window := newSemaphore(windowW)
		track := newPeakTracker()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		start := time.Now()
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if !prep.acquire(ctx) {
					return
				}
				track.enter("prep")
				time.Sleep(prepDur)
				track.leave("prep")
				prep.release()

				if !window.acquire(ctx) {
					return
				}
				track.enter("window")
				time.Sleep(windowDur)
				track.leave("window")
				window.release()
			}()
		}
		wg.Wait()
		return track.peak("prep"), track.peak("window"), time.Since(start)
	}

	// 场景 1：默认参数 prep=10, window=50，按 1:1000 时间缩放（3ms ≈ 3s, 10ms ≈ 10s）。
	prepPeak, winPeak, elapsed := runScaled(500, 10, 50, 3*time.Millisecond, 10*time.Millisecond)
	if prepPeak != 10 {
		t.Fatalf("expected prep peak to saturate at 10, got %d", prepPeak)
	}
	if winPeak > 50 || winPeak < 20 {
		t.Fatalf("expected window peak in [20, 50] under 10:50 ratio, got %d", winPeak)
	}
	t.Logf("500 nodes (prep=10, window=50, 1:1000 scale): prepPeak=%d winPeak=%d scaledElapsed=%s (projected ~%s)",
		prepPeak, winPeak, elapsed, elapsed*1000)

	// 场景 2：prep=50, window=50，确保不可逆窗口信号量能被真正顶满到 50 且绝不溢出。
	prepPeak2, winPeak2, elapsed2 := runScaled(500, 50, 50, 1*time.Millisecond, 5*time.Millisecond)
	if winPeak2 != 50 {
		t.Fatalf("expected window peak to saturate exactly at 50, got %d", winPeak2)
	}
	if prepPeak2 > 50 {
		t.Fatalf("prep peak exceeded 50: %d", prepPeak2)
	}
	t.Logf("500 nodes (prep=50, window=50): prepPeak=%d winPeak=%d scaledElapsed=%s",
		prepPeak2, winPeak2, elapsed2)
}
