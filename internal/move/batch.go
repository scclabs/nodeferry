package move

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// SkipReason 说明一台节点"为什么没被执行"。
//
// 之所以要分开而不是一个 bool：这三种"没执行"的处置方式完全不同——
// `busy` 等一会儿重跑即可、`batch_locked` 说明另有作业在跑（通常整轮放弃）、
// `interrupted` 是人为或超时。合并成一种会让告警、成功率分母与熔断计数**同时**出错。
type SkipReason string

const (
	// SkipBatchLocked：批次锁被别人占着，整批一个节点都没执行。
	SkipBatchLocked SkipReason = "batch_locked"
	// SkipBusy：这一台的节点锁被别人占着；同批其余节点照常执行。
	SkipBusy SkipReason = "busy"
	// SkipInterrupted：整批被中断（Ctrl-C / 超时），剩下的节点没有被碰过。
	SkipInterrupted SkipReason = "interrupted"
)

// BatchItem 是批量执行里一台节点的结果。
type BatchItem struct {
	// Node 是列表里写的那个标识（IP 或名字）。
	Node string
	// Result 是这一台的执行结论；连判定都没走到就是 nil。
	Result *Result
	// Err 非 nil 表示这一台失败。批量里失败的是**这一台**，不是整批。
	// 注意："没执行"不算失败——那走 Skipped/SkipReason，且不计入失败集合。
	Err error
	// Elapsed 是这一台从开始到结束的墙钟时间。
	Elapsed time.Duration
	// Skipped 表示这台**根本没开始**，因此它的状态与执行前完全一样。
	Skipped bool
	// SkipReason 说明跳过原因；Skipped 为 false 时为空。
	SkipReason SkipReason
}

// Failed 表示这一台需要人跟进（真实失败）。
//
// 被跳过的节点不算失败：它们没被动过，重跑即可，不计入失败集合、不触发熔断计数。
func (it BatchItem) Failed() bool { return it.Err != nil && !it.Skipped }

// BatchSkipped 报告整批是否因为别人持锁而一台都没执行。
func BatchSkipped(items []BatchItem) bool {
	return len(items) > 0 && items[0].SkipReason == SkipBatchLocked
}

// RunBatch 按顺序逐台执行。
//
// 两条策略，都是为"不可逆作业"定的：
//
//   - **顺序，不并发**。批量最怕的不是慢，而是同时有 N 台机器卡在"既回不去也进不来"的窗口里；
//     顺序执行让爆炸半径始终是 1 台，日志也读得懂。单台只要几十秒，一轮十几台是分钟级的事，
//     并发换来的那点时间不值得用可读性与安全去换。
//   - **一台失败不中断其余**。每台都有独立的门禁与独立的窗口，没搬成的节点仍留在原处（无害）；
//     因为第 3 台门禁不过就让第 4~20 台干等，只会把一次作业拆成好几次。失败集合在结尾汇总，
//     退出码仍然非 0。
//
// 中断（Ctrl-C / 超时）是唯一会提前结束的情况：剩下的节点**没有被碰过**，会被标成 Skipped，
// 免得看表的人以为它们也搬过了。
func RunBatch(ctx context.Context, base Options, nodes []string, cfg config.Config,
	reg *registry.Registry, ssh *sshx.Client, log *slog.Logger) ([]BatchItem, error) {

	// 批次锁在**任何节点被执行之前**取：否则第一批已经动过的节点会无法撤销。
	// 拿不到就整批不执行——这正是"跳过"与"失败"必须分开的场景。
	release, err := AcquireFileLock(base.LockFile)
	if err != nil {
		if errors.Is(err, ErrBatchBusy) {
			return []BatchItem{{Node: "(整批)", Skipped: true, SkipReason: SkipBatchLocked, Err: err}}, nil
		}
		return nil, err
	}
	defer release()

	items := make([]BatchItem, 0, len(nodes))
	for i, n := range nodes {
		if err := ctx.Err(); err != nil {
			for _, rest := range nodes[i:] {
				items = append(items, BatchItem{Node: rest, Skipped: true, SkipReason: SkipInterrupted})
			}
			log.Warn("批量已中断：剩下的节点没有被动过", "停止于", n, "未执行", len(nodes)-i)
			return items, err
		}
		log.Info(fmt.Sprintf("批量进度 %d/%d", i+1, len(nodes)), "node", n)
		opts := base
		opts.Node = n
		start := time.Now()
		res, err := Run(ctx, opts, cfg, reg, ssh, log)
		it := BatchItem{Node: n, Result: res, Err: err, Elapsed: time.Since(start)}
		// 节点锁被占：这一台没被执行，不是失败。单列出来，让调用方能把它从
		// 失败计数与成功率分母里排除掉（整批其余节点继续走）。
		if errors.Is(err, ErrNodeBusy) {
			it.Skipped, it.SkipReason = true, SkipBusy
			log.Warn("节点被占用，本次跳过", "node", n)
		}
		items = append(items, it)
	}
	return items, nil
}
