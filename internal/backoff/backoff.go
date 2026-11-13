// Package backoff 提供带抖动的指数退避。
//
// 它是身份与协议契约 §3.2 那条约定的唯一实现：agent 断连后
// **1s → 2s → … → 上限 30s，带抖动**。
//
// 为什么必须有抖动：断连往往不是一台机器的事——hub 重启、交换机抖一下，几百台 agent
// 会同时掉线。没有抖动，它们会在同一毫秒一起回来，把"重连"变成一次自我发起的 SYN 洪峰，
// 刚起来的 hub 又被压垮、再次全体重连。抖动把这一刻摊开。
//
// 为什么单独一个包：hub 与 agent 都要退避（agent 重连、hub 重试对节点的下发），
// 而"同一件事只有一个实现"是本仓库的硬规矩；重试策略各写一份，两边迟早会不一样。
package backoff

import (
	"context"
	"math/rand"
	"time"
)

// Config 是退避参数。零值经 normalized 补齐为 Default()。
type Config struct {
	// Base 是第一次退避的时长。
	Base time.Duration
	// Max 是退避上限（超过它就不再增长）。
	Max time.Duration
	// Factor 是每次退避的增长倍数。
	Factor float64
	// Jitter 是抖动幅度（0.2 表示 ±20%）。0 表示不抖动——只允许在"确定性测试"里这么用。
	Jitter float64
	// Rand 返回 [0,1) 的随机数；可注入以便测试。nil 表示用全局随机源。
	Rand func() float64
}

// Default 返回契约约定的默认退避：1s 起，翻倍增长，30s 封顶，±20% 抖动。
func Default() Config {
	return Config{
		Base:   time.Second,
		Max:    30 * time.Second,
		Factor: 2,
		Jitter: 0.2,
		Rand:   rand.Float64,
	}
}

// normalized 补齐未设置（或明显非法）的字段。
//
// 非法值就地取默认而不是报错：退避是"出故障时"的路径，在这里因为配置写错而失败，
// 只会把一个可恢复的断连变成需要人介入的停机。真正该拦的配置错误由配置校验负责。
func (c Config) normalized() Config {
	d := Default()
	if c.Base > 0 {
		d.Base = c.Base
	}
	if c.Max > 0 {
		d.Max = c.Max
	}
	if d.Max < d.Base {
		d.Max = d.Base
	}
	if c.Factor > 1 {
		d.Factor = c.Factor
	}
	if c.Jitter > 0 && c.Jitter < 1 {
		d.Jitter = c.Jitter
	}
	if c.Jitter == 0 {
		d.Jitter = 0 // 显式关掉抖动（测试用）
		d.Rand = nil
	}
	if c.Rand != nil {
		d.Rand = c.Rand
	}
	return d
}

// Delay 返回第 attempt 次重试前应当等多久（attempt 从 1 开始；小于 1 按 1 处理）。
//
// 增长用逐次相乘而不是 math.Pow：attempt 很大时 Pow 会溢出成 +Inf，
// 而这里只需判断"到没到上限"。
func (c Config) Delay(attempt int) time.Duration {
	cfg := c.normalized()
	if attempt < 1 {
		attempt = 1
	}
	limit := float64(cfg.Max)

	d := float64(cfg.Base)
	for i := 1; i < attempt; i++ {
		if d >= limit {
			break
		}
		d *= cfg.Factor
	}
	if d > limit {
		d = limit
	}

	if cfg.Jitter > 0 && cfg.Rand != nil {
		// 均匀分布到 [1-Jitter, 1+Jitter]。
		d *= 1 + cfg.Jitter*(2*cfg.Rand()-1)
		// 抖动后再夹一次上限：抖动只该让重试更分散，不该突破上限。
		if d > limit {
			d = limit
		}
	}
	if d < 0 {
		d = 0
	}
	return time.Duration(d)
}

// Wait 等待第 attempt 次退避，可被 ctx 打断。
//
// 重连循环必须用它而不是 time.Sleep：否则 Ctrl-C（或 hub 主动停 agent）之后
// 进程还要睡满 30 秒才退出，systemd 只能上 SIGKILL。
func (c Config) Wait(ctx context.Context, attempt int) error {
	d := c.Delay(attempt)
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
