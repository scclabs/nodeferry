package hub

import (
	"context"
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/schedule"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// scheduleMover 把定时器的一次搬动转成与人工 move 相同的 Submit 请求（进程内调用）。
//
// 权限、冷却、批次锁、就绪核对全部沿用 Submit，不另起一套逻辑。
type scheduleMover struct {
	s        *Server
	workName string
	offName  string
}

// Move 提交一批搬动。Accepted==0 视为整批被拒，返回错误（不能当作成功）。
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
	return nil
}

// scheduleLedgerPath 是"边界已发起"账本的位置：与决策日志同目录。
func scheduleLedgerPath(decisionLog string) string {
	return decisionLog + ".fired"
}
