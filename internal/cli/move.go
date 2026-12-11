package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// newMoveCmd 是搬运命令：**提交 + 看进度**，仅此两件事（计划 §4 U4）。
//
// 它不直连节点、不自带调度、不保留"绕过 hub 的单台旁路"：
//
//   - 直连节点意味着进程内的第二个调度者，hub 的并发/熔断/冷却/限速/批次锁在它身上
//     全部失效——而那几个护栏保护的是**不可逆窗口**，它们被绕过的代价不是"慢一点"；
//   - 单台排障不需要旁路：**一台也是一批**（`--node X`），护栏照常生效；
//   - 因此"能不能跑"只有一个答案来源：hub 的受理结论（就绪核对的逐条理由）。
//
// 一次调用做三件事：读执行机配置（nodeferry.yaml）里的提交面 → `Submit` → 跟着 `Watch` 看进度。
// 退出码（CLI 契约 §1）：0 全部成功；1 有节点失败；3 未执行（整批被拒 / 全部没轮到）；
// 4 连不上 hub（提交面不可达，什么都没提交）；2 用法错。
func (a *App) newMoveCmd() *cobra.Command {
	var (
		to             string
		from           string
		nodeFlag       []string
		nodesFile      string
		concurrency    int32
		forceCooling   bool
		keepSourceNode bool
		allowWorkloads bool
		detach         bool
		reportFile     string
		// nodes 由 Args 解析一次（那里是"校验参数"的位置），RunE 直接用解析结果。
		nodes []string
	)
	cmd := &cobra.Command{
		Use:   "move --to <target-cluster> [--from <source-cluster>] (--node <machine> | --nodes <file>)",
		Short: "move nodes to the target cluster (submitted to the hub, progress followed)",
		Long: `Move one or more nodes to the cluster given by --to: the run is submitted to the hub, then progress is followed here.
This command is a thin client: it never connects to nodes and schedules nothing itself, so the hub keeps the single answer
to "may this batch run" (concurrency window, cooldown, circuit breaker, batch lock).

What to move (pick one):
  --node <machine>   repeatable; a single node is also a batch (guardrails still apply)
  --nodes <file>     list file, one machine per line, # comments (not a comma-separated list; that form is hub dispatch --nodes)
  A machine may be written as machine-id / pre-registered name / IP / node name.

Where to:
  --to <cluster>     required; a cluster name from the registry (nodeferry config check lists them)
  --from <cluster>   optional; by default each machine's current membership is used (CA fingerprint matched against the
                     registry). Every machine in a batch must belong to the same cluster; when it cannot be inferred, the
                     whole batch is refused with a per-item reason (unknown / incomplete / migrating / unassigned
                     membership, unrecognised node name, cross-cluster batch).

Default pipeline prep → cutover → join → verify, decided on site by the hub; safe to rerun (nodes already moved only get verified).

Switches that change this run (the rest lives on the hub side, above all the guardrails):
  --concurrency N     narrow the window (0 = the hub config value)
  --force-cooling     relax the cooldown for a planned window (not a bypass of the window or the circuit breaker)
  --keep-source-node  keep the old Node registration in the source cluster (cleared by default after the move)
  --allow-workloads   move a node that still runs workload pods (default: skip it and list the pods; not drained)
  --detach            submit and return; follow it later with nodeferry status --batch <batch-id>
  --report <file|->   write the machine-readable result as JSON (- = stdout, progress then moves to stderr)

Exit codes: 0 success; 1 a node failed; 2 usage error; 3 not executed (the whole batch was refused, or every node was
skipped: nothing was changed); 4 cannot reach hub (nothing was submitted).
Pre-checks use nodeferry status and nodeferry hub dispatch --action facts; there is no separate --plan switch.

Examples:
  nodeferry move --node 192.0.2.54 --to cluster-b                     # one machine; source inferred from its membership
  nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt    # a batch from a list file
  nodeferry move --from cluster-a --to cluster-b --node 192.0.2.54 --node cn-192-168-3-50
  nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt --concurrency 2 --force-cooling
  nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt --detach
  nodeferry status --batch <batch-id>                                 # the batch that was just submitted
  nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt --report /root/.nodeferry/logs/last.json
  nodeferry move --from cluster-a --to cluster-b --node 192.0.2.54 --keep-source-node
  nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt    # after a failure: rerun, moved nodes are verified only`,
		// move 与 hub 同机：提交面 socket 与等待超时都读执行机那一份 nodeferry.yaml，
		// 日志也据此建（见 setupClient）。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.setupClient() },
		// 标志校验放在 Args 里：cobra 的顺序是「校验参数 → PersistentPreRunE（读配置）→ RunE」，
		// 因此写错参数的人先拿到用法错误（退出码 2），不会先撞上"配置读不到"那种环境问题——
		// 那会让人以为是环境坏了，而其实只是少写了一个 --to。
		Args: func(cmd *cobra.Command, _ []string) error {
			if err := cobra.NoArgs(cmd, nil); err != nil {
				return err
			}
			var err error
			if nodes, err = moveNodeInput(nodeFlag, nodesFile); err != nil {
				return err
			}
			if strings.TrimSpace(to) == "" {
				return usagef("missing --to: the target cluster (use a cluster name from the registry; `nodeferry config check` lists them)")
			}
			if concurrency < 0 {
				return usagef("--concurrency must not be negative (0 = use the window width from the hub config)")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 参数与机器清单已经在 Args 里校验并解析过，这里只提交。
			return a.runMove(cmd.Context(), moveRequest{
				nodes: nodes, from: strings.TrimSpace(from), to: strings.TrimSpace(to),
				concurrency: concurrency, forceCooling: forceCooling, detach: detach,
				keepSourceNode: keepSourceNode, allowWorkloads: allowWorkloads,
				reportFile: reportFile,
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&to, "to", "", "target cluster name (a name from the registry) (required)")
	f.StringVar(&from, "from", "", "source cluster name; by default inferred from each machine's current membership (if it cannot be inferred, the whole batch is rejected with an explanation)")
	f.StringArrayVar(&nodeFlag, "node", nil, "machine to move (machine-id / pre-registered name / IP / node name); repeat to give several")
	f.StringVar(&nodesFile, "nodes", "", "node list file (one machine per line, # comments); not a comma-separated list (that is hub dispatch --nodes)")
	f.Int32Var(&concurrency, "concurrency", 0, "window width: affects cutover only; 0 = use the hub config value; can only narrow")
	f.BoolVar(&forceCooling, "force-cooling", false, "relax cooldown (does not bypass concurrency and the circuit breaker)")
	f.BoolVar(&keepSourceNode, "keep-source-node", false,
		"keep the old Node registration in the source cluster (cleared after the move by default; leaving it stalls that node's DaemonSet and mirror Pods)")
	f.BoolVar(&allowWorkloads, "allow-workloads", false,
		"move a node even if it still runs workload pods on the source cluster (default: skip such a node and list its pods)")
	f.BoolVar(&detach, "detach", false, "return after submitting without following progress (view it with nodeferry status --batch <id>)")
	f.StringVar(&reportFile, "report", "", "write the machine-readable result as JSON to this file; - writes to stdout (progress then goes to stderr)")
	return cmd
}

// moveRequest 是一次搬运请求（已校验过的形态）。
type moveRequest struct {
	nodes          []string
	from           string
	to             string
	concurrency    int32
	forceCooling   bool
	keepSourceNode bool
	allowWorkloads bool
	detach         bool
	reportFile     string
}

// moveNodeInput 解析"要搬哪几台"。
//
// 两种写法二选一，且必须给一个：没有节点的搬运请求没有意义，而"忘了给"与"给空了"
// 都应当在本地立刻拦下（提交出去只会得到一条更绕的拒绝原因，还让人的注意力从
// 参数跑到了 hub 的报错上）。
func moveNodeInput(nodeFlag []string, nodesFile string) ([]string, error) {
	if nodesFile != "" && len(nodeFlag) > 0 {
		return nil, usagef("--node and --nodes are mutually exclusive: use --node (repeatable) for a few machines, --nodes <file> for a batch")
	}
	var nodes []string
	if nodesFile != "" {
		loaded, err := readNodeList(nodesFile)
		if err != nil {
			return nil, err
		}
		nodes = loaded
	} else {
		for _, n := range nodeFlag {
			if s := strings.TrimSpace(n); s != "" {
				nodes = append(nodes, s)
			}
		}
	}
	if len(nodes) == 0 {
		return nil, usagef("no machines given to move: use --node <machine-id|pre-registered name|IP|node name> (repeatable) or --nodes <file>")
	}
	return nodes, nil
}

// readNodeList 读节点清单文件：每行一台，# 之后是注释。
//
// 空行与注释必须被容忍：这份清单通常是手写或从工单里粘出来的，
// 因为一行注释就整批拒绝是最没必要的那种失败。
func readNodeList(path string) ([]string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, usagef("read node list %s failed: %v", path, err)
	}
	defer func() { _ = fh.Close() }()
	var out []string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		text := sc.Text()
		if i := strings.Index(text, "#"); i >= 0 {
			text = text[:i]
		}
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, text)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read node list %s failed: %w", path, err)
	}
	if len(out) == 0 {
		return nil, usagef("node list %s contains no nodes (blank lines and # comments do not count)", path)
	}
	return out, nil
}

func (a *App) runMove(ctx context.Context, req moveRequest) error {
	loadedMove, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		return err
	}
	conn, err := hub.DialSubmit(ctx, loadedMove.Config.Socket)
	if err != nil {
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"%w\nno task was submitted. First confirm the hub is running (`nodeferry hub serve`); there is only one submit socket "+
				"(the hub listens, the local client connects; same value), and this machine reads %s", err, loadedMove.Path))
	}
	defer func() { _ = conn.Close() }()
	return a.moveWith(ctx, wire.NewHubSubmitClient(conn), req, loadedMove.Config.Move.Timeout.Std())
}

// moveWith 是"提交 + 看进度"的全部逻辑（连接之外的每一步）。
//
// 与连接分开放，是为了这一段能被单独测：它是这个命令的行为本体（受理怎么报、
// 跳过怎么打、退出码怎么定），而"能不能连上 socket"是环境问题，不该成为
// 测不到前者的理由。
func (a *App) moveWith(ctx context.Context, client wire.HubSubmitClient, req moveRequest, timeout time.Duration) error {
	// 人读输出与报告分流：`--report -` 时进度走 stderr、报告走 stdout。
	out := a.humanOut(req.reportFile)

	// 动作序列不填 = hub 的默认流水线（契约 §3.1）。move 少一个"动作"旋钮，
	// 就少一种"有人用搬运命令跑了半条流水线"的现场；逐动作排障是 `hub dispatch` 的事。
	resp, err := client.Submit(ctx, &wire.SubmitRequest{
		FromCluster:     req.from,
		ToCluster:       req.to,
		Nodes:           req.nodes,
		Concurrency:     req.concurrency,
		ForceCooling:    req.forceCooling,
		KeepSourceNode:  req.keepSourceNode,
		AllowWorkloads:  req.allowWorkloads,
		ClientVersion:   version.Version,
		ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		return submitError(err)
	}
	if resp.GetAccepted() == 0 {
		// 整批拒绝 = 本次未执行（退 3）：逐条原因就是运维照着处理的那句话。
		for _, sk := range resp.GetSkipped() {
			fmt.Fprintf(a.ErrOut, "not executed: %s %s\n", entryLabel(sk), sk.GetReason())
		}
		return skipf(errors.New("readiness check failed: the whole batch was rejected, **no action was dispatched** (fix each reason above, then rerun)"))
	}
	batchID := resp.GetBatchId()
	// 方向以 **hub 记下的**为准：`--from` 缺省时那个值是 hub 按归属推断出来的，
	// 报告与进度都得用它——用调用方的输入会在推断场景下写出一个空方向。
	direction := resp.GetFromCluster()
	if strings.TrimSpace(direction) == "" {
		direction = req.from
	}
	inferredNote := ""
	if req.from == "" {
		inferredNote = " (source cluster inferred from machine membership)"
	}
	fmt.Fprintf(out, "direction: %s → %s%s\n", direction, req.to, inferredNote)
	fmt.Fprintf(out, "accepted: batch %s, %d node(s), action %s\n",
		batchID, resp.GetAccepted(), actionsTextOf(nil))
	// 被按台跳过的（冷却）打在 stderr：受理了但没跑的那几台，正是事后最容易被误读的地方。
	for _, sk := range resp.GetSkipped() {
		fmt.Fprintf(a.ErrOut, "skipped in this batch: %s %s\n", entryLabel(sk), sk.GetReason())
	}
	if req.detach {
		fmt.Fprintf(out, "submitted (not followed): nodeferry status --batch %s\n", batchID)
		// detach 时报告只能写"已受理"这一刻的快照：批次还在跑，结论未定。
		a.emitReport(req.reportFile, newMoveReport(version.Version,
			&wire.BatchStatus{BatchId: batchID, FromCluster: direction, ToCluster: req.to, State: "running"},
			resp.GetSkipped()))
		return nil
	}

	// 跟着看进度：事件流负责"正在发生什么"，最终结论仍以 Status 为准——
	// 事件可能因为流断而缺尾巴，而退出码不能靠推测。
	followErr := a.followBatch(ctx, client, batchID, out, timeout)
	final, err := a.finalStatus(ctx, client, batchID)
	if err == nil && !isTerminalBatchState(final.GetState()) {
		// 流已结束但批次未到终态（超时、断流）：逐台的 running 不是"失败"，结果未知。
		err = fmt.Errorf("the hub still reports the batch as %s", final.GetState())
	}
	if err != nil {

		// 拿不到最终状态 = 结果未知。既不能当成功，也不能当失败：退 1 会把"不知道"
		// 写成"搬坏了"，而运维的下一步动作完全不同（契约 §3.5 的口径：
		// 不得当成失败，也不得盲目重发）。
		// "结果未知"正是最需要留痕的现场：报告照样落一份，state 写 unknown。
		a.emitReport(req.reportFile, newMoveReport(version.Version,
			&wire.BatchStatus{BatchId: batchID, FromCluster: direction, ToCluster: req.to, State: "unknown"},
			resp.GetSkipped()))
		return exitcode.Wrap(exitcode.Failure, fmt.Errorf(
			"final state of batch %s is unavailable (%v; follow process: %v): result unknown; check `nodeferry status --batch %s` first, then decide the next step",
			batchID, err, followErr, batchID))
	}
	a.emitReport(req.reportFile, newMoveReport(version.Version, final, resp.GetSkipped()))
	return a.reportMoveResult(batchID, final, out)
}

// followBatch 订阅 `Watch` 并把进度打成连续的行。
//
// 为什么用 Watch 而不是轮询：一次搬运是十几分钟里发生几十件事的过程，轮询只能给出
// "现在长什么样"，而人要看的是"刚刚发生了什么、卡在哪一步"（CLI 契约 §2 把连续进度
// 显示划给 move；`hub dispatch --wait` 那种轮询是排障入口的另一回事）。
func (a *App) followBatch(ctx context.Context, client wire.HubSubmitClient, batchID string, out io.Writer, timeout time.Duration) error {
	watchCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		watchCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	stream, err := client.Watch(watchCtx, &wire.StatusRequest{BatchId: batchID})
	if err != nil {
		return err
	}
	started := map[string]time.Time{}
	for {
		ev, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if ev.GetBatchId() != batchID {
			// 订阅模型允许推别的批次（batch_id 为空 = 全部）：不是本批次的事件
			// 就不混进这次搬运的输出里。
			continue
		}
		a.printEvent(ev, out, started)
		if isBatchDoneEvent(ev) && batchMayHaveEnded(ctx, client, batchID) {
			return nil
		}
	}
}

// printEvent 打印一条进度事件。
func (a *App) printEvent(ev *wire.Event, out io.Writer, started map[string]time.Time) {
	node := dashIfEmpty(ev.GetNode())
	action := ev.GetAction()
	key := node + "/" + action
	state := ev.GetState()
	when := time.Unix(ev.GetUnix(), 0).Format("15:04:05")
	if action == "" {
		// 批次级事件（结束）：单独一行，不跟动作名。
		fmt.Fprintf(out, "%s  batch %s\n", when, batchStateText(state))
		return
	}
	if state == string(contract.StateRunning) || state == string(contract.StatePending) {
		started[key] = time.Unix(ev.GetUnix(), 0)
		fmt.Fprintf(out, "%s  %s  %s …\n", when, node, action)
		return
	}
	elapsed := ""
	if t0, ok := started[key]; ok {
		elapsed = "（" + shortDuration(time.Unix(ev.GetUnix(), 0).Sub(t0)) + "）"
	}
	fmt.Fprintf(out, "%s  %s  %s %s%s\n", when, node, action, stateText(state), elapsed)
	if msg := ev.GetMessage(); msg != "" {
		fmt.Fprintf(out, "             ↳ %s\n", msg)
	}
}

// isBatchDoneEvent 判事件是不是"批次级终态"的候选（结论以 batchMayHaveEnded 的 Status 为准）。
//
// 批次级事件既无 node 也无 action（hub 的 finish 这么发）。节点级终态事件（setNodeState 的
// skipped / failed / done）同样无 action，但带节点名：只能更新逐台状态，不能当成整批结束——
// "一台被跳过、另一台还在搬"时那样判，命令就提前返回了（F1）。
func isBatchDoneEvent(ev *wire.Event) bool {
	return ev.GetAction() == "" && ev.GetNode() == "" && isTerminalBatchState(ev.GetState())
}

// batchMayHaveEnded 以 Status 确认批次是否已到终态。Status 明确说还在跑就不结束；
// 查不到则相信事件（之后的最终状态那一步会给出"结果未知"，不会把进行中的节点报成失败）。
func batchMayHaveEnded(ctx context.Context, client wire.HubSubmitClient, batchID string) bool {
	resp, err := client.Status(ctx, &wire.StatusRequest{BatchId: batchID})
	if err != nil {
		return true
	}
	b := findBatch(resp.GetBatches(), batchID)
	return b == nil || isTerminalBatchState(b.GetState())
}

// isTerminalBatchState 判批次状态字是不是契约 §3.4 的三个结束态之一。
func isTerminalBatchState(s string) bool {
	return s == "succeeded" || s == "failed" || s == "skipped"
}

// finalStatus 取批次的最终状态（退出码的唯一依据）。
func (a *App) finalStatus(ctx context.Context, client wire.HubSubmitClient, batchID string) (*wire.BatchStatus, error) {
	resp, err := client.Status(ctx, &wire.StatusRequest{BatchId: batchID})
	if err != nil {
		return nil, err
	}
	b := findBatch(resp.GetBatches(), batchID)
	if b == nil {
		return nil, fmt.Errorf("the hub batch registry has no %s (did the hub restart?)", batchID)
	}
	return b, nil
}

// reportMoveResult 按最终状态给结论与退出码，并逐台列出没成功的机器。
//
// 三分类（CLI 契约 §1 的 0 / 1 / 3）在这里落地：
//
//	0  全部成功
//	1  有节点失败——逐台原因必须打出来，运维照它去现场
//	3  全部未执行（都被跳过）——没有任何东西被改动
func (a *App) reportMoveResult(batchID string, b *wire.BatchStatus, out io.Writer) error {
	var done, failed, skipped int
	for _, n := range b.GetNodes() {
		switch n.GetState() {
		case "done":
			done++
		case "skipped":
			skipped++
		default:
			// 剩下的都按"没成"算并逐台打出来：报告要能直接回答"哪几台成了"。
			// state=unknown（窗口内结果未知）也落在这里——它更该被人看到，而不是
			// 被归进"跳过"那一栏当作没动手。
			failed++
		}
	}
	fmt.Fprintf(out, "\nbatch %s: %s (succeeded %d, failed %d, skipped %d)\n",
		batchID, batchStateText(b.GetState()), done, failed, skipped)
	for _, n := range b.GetNodes() {
		if n.GetState() == "done" {
			continue
		}
		fmt.Fprintf(a.ErrOut, "%s %s：%s\n", dashIfEmpty(n.GetNode()), nodeStateText(n.GetState()), n.GetReason())
	}
	fmt.Fprintf(out, "per-node detail: nodeferry status --batch %s\n", batchID)

	switch {
	case failed > 0:
		return exitcode.Wrap(exitcode.Failure, fmt.Errorf(
			"%d node(s) not moved (%d succeeded): per-node reasons are above. Rerunning the same command only processes the ones not yet done "+
				"(the hub continues from each node's current state; completed machines are only verified)", failed, done))
	case done == 0:
		return skipf(fmt.Errorf("all %d node(s) in this batch were skipped: no node was changed (reasons above)", skipped))
	default:
		return nil
	}
}
