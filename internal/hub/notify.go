package hub

import (
	"context"
	"slices"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/notify"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// 本文件是批次结束通知在 hub 侧的接线（契约 contract-notify.md）：
// 批次进度 → 事件 → 落盘；投递由 notify.Sender 在后台完成，不占批次锁。

// newSender 在配置了通道时构造投递器；未配置返回 nil。
func newSender(cfg rolecfg.Notify, log logger) (*notify.Sender, error) {
	if len(cfg.Channels) == 0 {
		return nil, nil
	}
	if err := cfg.CheckFiles(); err != nil {
		return nil, err
	}
	dir, err := rolecfg.NotifyDir()
	if err != nil {
		return nil, err
	}
	return notify.NewSender(notify.Options{Dir: dir, Channels: cfg.Targets(), Log: log}), nil
}

// startNotify 启动投递循环，返回停止函数。
func (s *Server) startNotify(ctx context.Context) func() {
	if s.sender == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.sender.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// queueNotification 在批次结束时落盘事件。失败只记日志：通知不改变批次结论。
func (s *Server) queueNotification(b *batch) {
	if s.sender == nil {
		return
	}
	ev, ok := batchNotification(b, s.now())
	if !ok {
		return
	}
	if err := s.sender.Enqueue(ev); err != nil {
		s.log.Error("notify: cannot queue batch notification", "batchId", b.spec.ID, "err", err)
	}
}

// batchNotification 从批次进度装配事件。只有完整搬运（含 join 与 verify）的批次才算
// "切换"；全部节点无变化时不发。
func batchNotification(b *batch, at time.Time) (notify.Event, bool) {
	if !slices.Contains(b.spec.Actions, contract.ActionJoin) || !slices.Contains(b.spec.Actions, contract.ActionVerify) {
		return notify.Event{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	nodes := make([]notify.Node, 0, len(b.progress)+len(b.spec.Skipped))
	for _, p := range b.progress {
		n := notify.Node{Name: p.node.Name, Reason: p.reason}
		if n.Name == "" {
			n.Name = p.node.MachineID
		}
		switch p.state {
		case "done":
			n.Result, n.Reason = notify.Unchanged, ""
			if succeeded(p.actions, contract.ActionJoin) && succeeded(p.actions, contract.ActionVerify) {
				n.Result = notify.Switched
			}
		case "failed":
			n.Result = notify.Failed
		case "skipped":
			n.Result = notify.Skipped
		default:
			n.Result = notify.Unknown
		}
		nodes = append(nodes, n)
	}
	nodes = append(nodes, b.spec.Skipped...)
	ev := notify.NewEvent(at, notify.Batch{
		ID: b.spec.ID, Trigger: b.spec.Trigger, From: b.spec.FromCluster, To: b.spec.ToCluster, Nodes: nodes,
	})
	return ev, ev.Notable()
}

func succeeded(actions []contract.ActionState, a contract.Action) bool {
	return slices.ContainsFunc(actions, func(s contract.ActionState) bool {
		return s.Action == a && s.State == contract.StateSucceeded
	})
}
