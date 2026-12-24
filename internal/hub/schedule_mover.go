package hub

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/schedule"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// scheduleMover 把定时器的一次搬动转成与人工 move 相同的 Submit 请求（进程内调用）。
//
// 权限、冷却、批次锁、就绪核对全部沿用 Submit，不另起一套逻辑。
type scheduleMover struct {
	s        *Server
	ctx      context.Context
	workName string
	offName  string
	notifier schedule.Notifier
}

// Move 提交一批搬动。Accepted==0 视为整批被拒，返回错误（不能当作成功）。
// 受理（Accepted > 0）后，若配置了告警通道，在后台跟踪该批次终态：
// 若存在 skipped / failed / unknown 等未收敛节点或批次终态非 succeeded，补发一次 move_failed 告警。
func (m scheduleMover) Move(nodes []string, target schedule.Target) error {
	to := m.offName
	if target == schedule.TargetWork {
		to = m.workName
	}
	ctx := withScheduler(context.Background())
	resp, err := m.s.Submit(ctx, &wire.SubmitRequest{
		ToCluster:       to,
		Nodes:           nodes,
		ClientVersion:   version.Version,
		ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		return fmt.Errorf("submit: %w", err)
	}
	if resp.GetAccepted() == 0 {
		var reasons []string
		for _, sk := range resp.GetSkipped() {
			reasons = append(reasons, sk.GetReason())
		}
		return fmt.Errorf("batch rejected, nothing executed: %s", strings.Join(reasons, "; "))
	}
	if m.notifier != nil {
		if b, ok := m.s.batches.get(resp.GetBatchId()); ok && b.done != nil {
			watchCtx := m.ctx
			if watchCtx == nil {
				watchCtx = context.Background()
			}
			go m.watchBatchOutcome(watchCtx, b)
		}
	}
	return nil
}

// watchBatchOutcome 在后台等待已受理批次结束；若存在未收敛节点（如业务负载跳过或门禁/动作失败），
// 补发一次 move_failed 告警，避免异步提交受理后静默丢失执行异常。
func (m scheduleMover) watchBatchOutcome(ctx context.Context, b *batch) {
	select {
	case <-b.done:
	case <-ctx.Done():
		return
	}
	snap := b.snapshot()
	reason := batchAnomalyReason(snap)
	if reason == "" {
		return
	}
	now := time.Now
	if m.s != nil && m.s.now != nil {
		now = m.s.now
	}
	m.notifier.Notify(schedule.NewEvent(now(), schedule.VerdictMoveFailed, reason))
}

// batchAnomalyReason 从终态批次快照中提取未收敛节点摘要；全量收敛返回空串。
// 注意节点进度状态字与批次状态字不同（见 run.go nodeStateOf）：节点完成为 "done"，批次完成为 "succeeded"。
func batchAnomalyReason(snap *wire.BatchStatus) string {
	if snap == nil {
		return ""
	}
	var details []string
	for _, np := range snap.GetNodes() {
		st := np.GetState()
		if st == "done" || st == "succeeded" {
			continue
		}
		name := np.GetNode()
		if name == "" {
			name = np.GetMachineId()
		}
		reason := strings.TrimSpace(np.GetReason())
		if reason != "" {
			details = append(details, fmt.Sprintf("%s (%s: %s)", name, st, reason))
		} else {
			details = append(details, fmt.Sprintf("%s (%s)", name, st))
		}
	}
	if len(details) == 0 && snap.GetState() == "succeeded" {
		return ""
	}
	prefix := fmt.Sprintf("scheduled batch %s finished with state %s", snap.GetBatchId(), snap.GetState())
	if len(details) == 0 {
		return prefix
	}
	return prefix + ": " + strings.Join(details, "; ")
}

// scheduleLedgerPath 是"边界已发起"账本的位置：与决策日志同目录。
func scheduleLedgerPath(decisionLog string) string {
	return decisionLog + ".fired"
}
