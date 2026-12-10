package hub

import (
	"sync"
	"testing"
	"time"

	"github.com/scclabs/nodeferry/internal/wire"
)

// 回归：订阅取消（close 通道）与事件发布（往通道发送）并发时不得 panic。
// publish 在锁外发送；若 cancel 恰好在快照之后、发送之前关闭了通道，就是 send on closed channel。
func TestBatchesPublishRacesCancel(t *testing.T) {
	bs := newBatches(time.Now)
	const iters = 5000
	var wg sync.WaitGroup
	for p := 0; p < 4; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				bs.publish(&wire.Event{BatchId: "b", Message: "x"})
			}
		}()
	}
	for s := 0; s < 4; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				_, cancel := bs.subscribe("b")
				cancel()
			}
		}()
	}
	wg.Wait()
}
