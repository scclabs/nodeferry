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
		t.Errorf("默认起始退避 = %v，契约是 1s", d.Base)
	}
	if d.Max != 30*time.Second {
		t.Errorf("默认上限 = %v，契约是 30s", d.Max)
	}
	if d.Jitter <= 0 {
		t.Error("默认必须带抖动：否则几百台 agent 会同时回来压垮刚起来的 hub")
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
			t.Errorf("Delay(%d) = %v，期望 %v", tc.attempt, got, tc.want)
		}
	}
}

func TestDelayAttemptClampedToOne(t *testing.T) {
	c := fixed(0.5)
	for _, attempt := range []int{0, -1, -100} {
		if got := c.Delay(attempt); got != time.Second {
			t.Errorf("Delay(%d) = %v，期望按第 1 次处理（1s）", attempt, got)
		}
	}
}

func TestJitterBounds(t *testing.T) {
	low := fixed(0).Delay(1)  // 系数 1-0.2 = 0.8
	high := fixed(1).Delay(1) // 系数 1+0.2 = 1.2
	if low != 800*time.Millisecond {
		t.Errorf("抖动下界 = %v，期望 800ms", low)
	}
	if high != 1200*time.Millisecond {
		t.Errorf("抖动上界 = %v，期望 1.2s", high)
	}
	if low >= high {
		t.Error("抖动必须真的把重试时刻摊开（下界 < 上界）")
	}

	// 抖动不能突破上限。
	capHigh := fixed(1).Delay(50)
	if capHigh != 30*time.Second {
		t.Errorf("上限处抖动后 = %v，期望仍被夹在 30s", capHigh)
	}
}

func TestJitterZeroIsHonoured(t *testing.T) {
	// 显式把 Jitter 设为 0 = 关闭抖动（确定性测试需要）。不能因为 normalized 补默认值而被打开。
	c := Default()
	c.Jitter = 0
	if got := c.Delay(1); got != time.Second {
		t.Errorf("关闭抖动后 Delay(1) = %v，期望恰好 1s", got)
	}
}

func TestZeroConfigUsesDefaults(t *testing.T) {
	var c Config // 全零值：调用方忘了配置时不能退化成 0 延迟死循环
	if got := c.Delay(3); got != 4*time.Second {
		t.Errorf("零值配置 Delay(3) = %v，期望按默认参数算出的 4s", got)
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
			t.Errorf("第 %d 组非法配置算出 %v：退避必须为正，否则会变成忙等", i, got)
		}
		if got > 30*time.Second {
			t.Errorf("第 %d 组非法配置算出 %v：超过上限", i, got)
		}
	}
}

func TestWaitRespectsContext(t *testing.T) {
	t.Run("取消即返回", func(t *testing.T) {
		c := Default() // 第一次退避 1s 起
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		err := c.Wait(ctx, 1)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v，期望 context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Errorf("取消后仍等了 %v：中止过程不能被退避拖住", elapsed)
		}
	})

	t.Run("等到头返回 nil", func(t *testing.T) {
		c := Default()
		c.Jitter = 0
		c.Base = 5 * time.Millisecond
		if err := c.Wait(context.Background(), 1); err != nil {
			t.Errorf("err = %v，期望 nil", err)
		}
	})

	t.Run("超时按 ctx 处理", func(t *testing.T) {
		c := Default()
		c.Base = time.Minute
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		if err := c.Wait(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v，期望 context.DeadlineExceeded", err)
		}
	})
}
