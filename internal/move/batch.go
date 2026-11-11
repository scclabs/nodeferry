package move

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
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
	// SkipInterrupted：整批被中断（Ctrl-C / 超时），这些节点**没有被碰过**。
	//
	// 注意它只覆盖"连 Run 都没进"的那些：中断时已经在跑的机器是被碰过的（可能停在 limbo），
	// 因此它们算**失败**而不是"未执行"——说成没执行是撒谎。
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

// EffectiveConcurrency 决定这一次真正同时跑几台。
//
// 取值优先级：explicit（命令行 --concurrency）> configured（配置 move.concurrency）> 内置默认；
// 最后钳到 len(nodes)——要搬的比并发度还少时，多出来的槽位本来就是空的，不算错误。
//
// **超上限是错误，不是钳值**：这个数字直接等于"最坏情况下同时处于不可逆窗口的机器数"，
// 静默钳到上限会让人以为"我设的 100 生效了"，而实际窗口宽度是 16——那是两次完全不同的作业。
// 同理 0/负数也不表示"不限"：它只可能是漏传或漏填。
func EffectiveConcurrency(explicit, configured, nodes int) (int, error) {
	n := explicit
	if n <= 0 {
		n = configured
	}
	if n <= 0 {
		n = config.DefaultConcurrency
	}
	if n < 1 || n > config.MaxConcurrency {
		return 0, fmt.Errorf("并发度 %d 非法（合法区间 1-%d）：它等于最坏情况下同时处于不可逆窗口的节点数",
			n, config.MaxConcurrency)
	}
	if nodes > 0 && n > nodes {
		n = nodes
	}
	return n, nil
}

// RunBatch 批量执行：**并发有上限，一台失败不中断其余**。
//
// 与原"一次一台"相比，换掉的只有排队方式；三条语义一个字没动：
//
//   - **一台失败不中断其余**。每台都有独立的门禁与独立的窗口，没搬成的节点仍留在原处（无害）；
//     因为第 3 台门禁不过就让其余干等，只会把一次作业拆成好几次。worker 只记录自己的失败，
//     绝不取消共享 ctx（那会把别的机器从窗口中间掐断）。失败集合在结尾汇总，退出码仍然非 0。
//   - **保序**。结果按下标写回，items 的顺序恒等于列表顺序——表尾的逐台重跑命令与
//     `--report` 的 `items[]` 都按这个顺序被人读、被 jq 读，因此不能用 channel 收结果。
//   - **中断只掐"未启动"**。已经在跑的机器会收 ctx 取消、走完各自的收尾（join-env 与 token
//     的清理都走 WithoutCancel），然后才返回；未启动的标 Skipped + SkipInterrupted。
//
// 并发度只改变"同时有几台在不可逆窗口里"，不改变任何一台**内部**的步骤顺序——"顺序即安全"
// 说的是单台内部的 Do→Ver 顺序（token 等稍后必需的东西必须在破坏性步骤之前备好），
// 这条与并发无关；跨台的窗口彼此独立（源集群记录、旧身份文件、代理 upstream 全是每台各一份）。
//
// 【锁为什么必须等到最后】release 由 defer 触发，而 wg.Wait() 在返回之前：若反过来
// （先放锁、后等 worker），进程会"看起来结束了"却还有机器在窗口里动，而锁已经让给了另一个作业。
func RunBatch(ctx context.Context, base Options, nodes []string, cfg config.Config,
	reg *registry.Registry, ssh *sshx.Client, log *slog.Logger) ([]BatchItem, error) {

	return runBatchWith(ctx, base, nodes, cfg, log, func(ctx context.Context, opts Options) (*Result, error) {
		return Run(ctx, opts, cfg, reg, ssh, log)
	})
}

// runBatchWith 是 RunBatch 的实现主体，把"一台怎么跑"作为参数注入。
//
// 注入点存在的唯一理由是测试：并发行为（同时几台、结果保序、锁什么时候释放、中断怎么分类）
// 必须能被**确定性**地断言，而"让假 ssh 睡一会儿再看墙钟"在 CI 上必然偶发；用包级变量当钩子
// 又会让 -race 与并行测试互相咬——所以钩子是参数，不是全局。
func runBatchWith(ctx context.Context, base Options, nodes []string, cfg config.Config, log *slog.Logger,
	runOne func(context.Context, Options) (*Result, error)) ([]BatchItem, error) {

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

	n, err := EffectiveConcurrency(base.Concurrency, cfg.Move.Concurrency, len(nodes))
	if err != nil {
		return nil, err
	}
	// 窗口宽度必须先说出来：它就是这个作业的风险面，事后也要能从日志里还原。
	log.Info(fmt.Sprintf("批量开始：%d 台，并发 %d（最坏 %d 台同时处于不可逆窗口）", len(nodes), n, n))

	items := make([]BatchItem, len(nodes)) // 按下标写 → 顺序恒等于列表顺序
	var (
		mu      sync.Mutex // 只保护两个进度计数
		started int
		done    int
	)
	var wg sync.WaitGroup
	sem := make(chan struct{}, n)

	// abort 是中断的收尾：从第 i 台起都标成"未启动"（它们没被碰过），等已在跑的机器收尾，
	// 再把 ctx 的错误交回调用方（退出码 3 靠它）。已经在跑的机器由各自的 worker 记录成失败。
	abort := func(i int) ([]BatchItem, error) {
		for j := i; j < len(nodes); j++ {
			items[j] = BatchItem{Node: nodes[j], Skipped: true, SkipReason: SkipInterrupted}
		}
		log.Warn("批量已中断：未启动的节点没有被碰过", "未执行", len(nodes)-i)
		// 等已在跑的机器收尾，然后才轮到 deferred release 放锁。
		wg.Wait()
		return items, ctx.Err()
	}

	for i, node := range nodes {
		// 先看中断再看槽位：select 在"ctx 已取消 + 有空槽位"时是**随机**选的，先抢槽位会时不时
		// 多起一台注定要失败的机器，把"没轮到"报成"失败"。中断收尾只写一处，免得两处逻辑漂移。
		if ctx.Err() != nil {
			return abort(i)
		}
		// 拿不到槽位就在这里等（而不是先起 goroutine 再阻塞），于是"同时在跑的数量"有硬上限，
		// 而且 ctx 一取消就能立刻从这里退出。
		select {
		case <-ctx.Done():
			return abort(i)
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(i int, node string) {
			defer wg.Done()
			defer func() { <-sem }()

			mu.Lock()
			started++
			k := started
			mu.Unlock()
			log.Info(fmt.Sprintf("批量进度 开始 %d/%d", k, len(nodes)), "node", node)

			opts := base
			opts.Node = node
			start := time.Now()
			res, err := runOne(ctx, opts)
			it := BatchItem{Node: node, Result: res, Err: err, Elapsed: time.Since(start)}
			// 节点锁被占：这一台没被执行，不是失败。单列出来，让调用方能把它从
			// 失败计数与成功率分母里排除掉（整批其余节点继续走）。
			if errors.Is(err, ErrNodeBusy) {
				it.Skipped, it.SkipReason = true, SkipBusy
				log.Warn("节点被占用，本次跳过", "node", node)
			}
			items[i] = it

			mu.Lock()
			done++
			d := done
			mu.Unlock()
			log.Info(fmt.Sprintf("批量进度 完成 %d/%d", d, len(nodes)), "node", node,
				"elapsed", it.Elapsed.Round(time.Millisecond))
		}(i, node)
	}
	wg.Wait()
	return items, nil
}
