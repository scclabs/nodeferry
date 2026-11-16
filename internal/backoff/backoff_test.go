package backoff

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fixed 返回一个注入固定随机数的配置：测试要的是确定性，不是统计性质。
func fixed(v float64) Config {
	c := Default()
	c.Rand = func() float64 { return v }
	return c
}

func TestDefaultMatchesContract(t *testing.T) {
	// 契约 §3.2 写死了这三个数：1s 起、上限 30s、带抖动。改动必须同步契约。
	d := Default()
	if d.Base != time.Second {
		t.Errorf("default initial backoff = %v, contract is 1s", d.Base)
	}
	if d.Max != 30*time.Second {
		t.Errorf("default cap = %v, contract is 30s", d.Max)
	}
	if d.Jitter <= 0 {
		t.Error("default must include jitter: otherwise hundreds of agents would all come back at once and overwhelm the freshly started hub")
	}
}

func TestDelayGrowthAndCap(t *testing.T) {
	// 抖动取中点（0.5）时抖动系数正好是 1，可以干净地断言增长规律。
	c := fixed(0.5)
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
		{6, 30 * time.Second}, // 32s 被 30s 上限截住
		{7, 30 * time.Second},
		{100, 30 * time.Second}, // 大量尝试也不能溢出（逐次相乘而不是 Pow）
	}
	for _, tc := range cases {
		if got := c.Delay(tc.attempt); got != tc.want {
			t.Errorf("Delay(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestDelayAttemptClampedToOne(t *testing.T) {
	c := fixed(0.5)
	for _, attempt := range []int{0, -1, -100} {
		if got := c.Delay(attempt); got != time.Second {
			t.Errorf("Delay(%d) = %v, want it treated as attempt 1 (1s)", attempt, got)
		}
	}
}

func TestJitterBounds(t *testing.T) {
	low := fixed(0).Delay(1)  // 系数 1-0.2 = 0.8
	high := fixed(1).Delay(1) // 系数 1+0.2 = 1.2
	if low != 800*time.Millisecond {
		t.Errorf("jitter lower bound = %v, want 800ms", low)
	}
	if high != 1200*time.Millisecond {
		t.Errorf("jitter upper bound = %v, want 1.2s", high)
	}
	if low >= high {
		t.Error("jitter must actually spread retry times (lower bound < upper bound)")
	}

	// 抖动不能突破上限。
	capHigh := fixed(1).Delay(50)
	if capHigh != 30*time.Second {
		t.Errorf("after jitter at the cap = %v, want still clamped to 30s", capHigh)
	}
}

func TestJitterZeroIsHonoured(t *testing.T) {
	// 显式把 Jitter 设为 0 = 关闭抖动（确定性测试需要）。不能因为 normalized 补默认值而被打开。
	c := Default()
	c.Jitter = 0
	if got := c.Delay(1); got != time.Second {
		t.Errorf("Delay(1) with jitter off = %v, want exactly 1s", got)
	}
}

func TestZeroConfigUsesDefaults(t *testing.T) {
	var c Config // 全零值：调用方忘了配置时不能退化成 0 延迟死循环
	if got := c.Delay(3); got != 4*time.Second {
		t.Errorf("zero-value config Delay(3) = %v, want 4s computed from default parameters", got)
	}
}

func TestInvalidConfigFallsBackToDefaults(t *testing.T) {
	// 退避是故障路径：参数写错就地取默认，不把"可恢复的断连"变成"要人介入的停机"。
	cases := []Config{
		{Base: -time.Second, Max: -time.Second},
		{Base: time.Second, Max: time.Millisecond}, // Max < Base
		{Base: time.Second, Factor: 0.5},           // 越退越快
		{Base: time.Second, Jitter: 5},             // 抖动大于 100%
	}
	for i, tc := range cases {
		got := tc.Delay(2)
		if got <= 0 {
			t.Errorf("invalid config #%d produced %v: backoff must be positive, otherwise it becomes a busy wait", i, got)
		}
		if got > 30*time.Second {
			t.Errorf("invalid config #%d produced %v: exceeds the cap", i, got)
		}
	}
}

func TestWaitRespectsContext(t *testing.T) {
	t.Run("cancel returns immediately", func(t *testing.T) {
		c := Default() // 第一次退避 1s 起
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		err := c.Wait(ctx, 1)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Errorf("still waited after cancel %v: abort must not be held up by backoff", elapsed)
		}
	})

	t.Run("returns nil when done", func(t *testing.T) {
		c := Default()
		c.Jitter = 0
		c.Base = 5 * time.Millisecond
		if err := c.Wait(context.Background(), 1); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})

	t.Run("timeout is handled via ctx", func(t *testing.T) {
		c := Default()
		c.Base = time.Minute
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		if err := c.Wait(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want context.DeadlineExceeded", err)
		}
	})
}
