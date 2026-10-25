package move

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// BatchItem 是批量执行里一台节点的结果。
type BatchItem struct {
	// Node 是列表里写的那个标识（IP 或名字）。
	Node string
	// Result 是这一台的执行结论；连判定都没走到就是 nil。
	Result *Result
	// Err 非 nil 表示这一台失败。批量里失败的是**这一台**，不是整批。
	Err error
	// Elapsed 是这一台从开始到结束的墙钟时间。
	Elapsed time.Duration
	// Skipped 表示这台根本没开始（整批被中断），因此它的状态与执行前完全一样。
	Skipped bool
}

// Failed 表示这一台需要人跟进。
func (it BatchItem) Failed() bool { return it.Err != nil }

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

	items := make([]BatchItem, 0, len(nodes))
	for i, n := range nodes {
		if err := ctx.Err(); err != nil {
			for _, rest := range nodes[i:] {
				items = append(items, BatchItem{Node: rest, Skipped: true})
			}
			log.Warn("批量已中断：剩下的节点没有被动过", "停止于", n, "未执行", len(nodes)-i)
			return items, err
		}
		log.Info(fmt.Sprintf("批量进度 %d/%d", i+1, len(nodes)), "node", n)
		opts := base
		opts.Node = n
		start := time.Now()
		res, err := Run(ctx, opts, cfg, reg, ssh, log)
		items = append(items, BatchItem{Node: n, Result: res, Err: err, Elapsed: time.Since(start)})
	}
	return items, nil
}
