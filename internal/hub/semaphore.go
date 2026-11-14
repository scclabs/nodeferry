package hub

import "context"

// semaphore 是"同时最多 N 个"的许可池。
//
// 用带缓冲的 channel 而不是自己数数：`select` 天然把"等许可"与"被取消"放在一处，
// 不必再维护一个条件变量加一个取消标志——后者最容易出的错是取消后忘了唤醒等待者，
// 表现是批次"跑着跑着不动了"。
type semaphore struct {
	slots chan struct{}
	width int
}

func newSemaphore(width int) *semaphore {
	if width < 1 {
		// 宽度 0 会让所有许可永远拿不到（批次静默卡死）。配置校验已经拦过，
		// 这里兜底成 1：少并发是性能问题，卡死是正确性问题。
		width = 1
	}
	return &semaphore{slots: make(chan struct{}, width), width: width}
}

// acquire 取一个许可；ctx 取消时返回 false（调用方据此收摊，而不是继续往下走）。
func (s *semaphore) acquire(ctx context.Context) bool {
	if s == nil {
		return true
	}
	select {
	case s.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// release 归还许可。没取过就归还（或重复归还）会让池子越用越宽，
// 因此这里只从通道里读一个；读不到说明调用方自己搞错了配平。
func (s *semaphore) release() {
	if s == nil {
		return
	}
	select {
	case <-s.slots:
	default:
	}
}
