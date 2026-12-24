package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
	"time"
)

// newHubCmd 是执行机侧常驻进程与它的本地运维入口。
//
// 三条子命令的分工：
//
//	serve   常驻：唯一监听方（节点面 mTLS + 提交面 unix socket）
//	token   签一枚入网凭据（投放给某台机器）；**这是入网凭据的唯一生产入口**
//	dispatch 排障用的单动作下发：一台机器一个动作，走的是与 move 完全相同的提交面
//
// 为什么把 token 与 dispatch 放在 hub 命令下而不是各立一条顶级命令：它们都是
// "在本机上对 hub 做什么"，而 hub 是执行机的中心角色；顶级命令越少，`--help`
// 越能回答"我该用哪一个"。
//
// 与 agent 同理：这几条命令的 PersistentPreRunE 只校验全局标志（prepare），不加载配置——
// 它们读的是 rolecfg 的 nodeferry.yaml，根命令不该再叠一层与它们无关的前置条件。
func (a *App) newHubCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hub",
		Short: "hub on the exec host (resident; the only listener and the only scheduler)",
		Long: `The hub is a resident process on the exec host: the only listener and the only decision maker.

Node plane: mTLS listener, six RPCs (Hello/Heartbeat/Enroll/Renew/ActionChannel/ReportState),
issues enrollment and renewal certificates online, and dispatches actions via ActionChannel.
Submit surface: unix socket (~/.nodeferry/hub.sock, 0600), providing Submit/Status/Watch to the same uid on this machine;
no remote submit entry point is provided.

Nodes are the only source of truth; the hub keeps no action ledger: after a restart, the view is restored by agents reconnecting and reporting.`,
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
	}
	cmd.AddCommand(a.newHubInitCmd())
	cmd.AddCommand(a.newHubServeCmd())
	cmd.AddCommand(a.newHubTokenCmd())
	cmd.AddCommand(a.newHubCertCmd())
	cmd.AddCommand(a.newHubDispatchCmd())
	return cmd
}

func (a *App) newHubServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "start the hub (resident, until interrupted)",
		Long: `Load ~/.nodeferry/nodeferry.yaml → create the submit-surface socket (with startup self-check) → listen on the node plane → serve.

Startup self-check: socket already exists and accepts connections → refuse to start (a hub is already running; two hubs would fight over one submit surface);
cannot connect = leftover from a previous crash → remove and recreate; socket 0600, directory 0700: nobody outside the same uid can connect.
On interrupt (Ctrl-C / SIGTERM) shut down gracefully: in-flight RPCs get a few seconds, then forced stop and the socket is removed.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runHubServe(cmd.Context())
		},
	}
}

// runHubServe 加载 hub 配置并把控制权交给 hub.Run。
func (a *App) runHubServe(ctx context.Context) error {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{})
	if err != nil {
		if !loaded.Exists {
			fmt.Fprintf(a.ErrOut, "hint: %s does not exist. First run `nodeferry ca init` to create the CA and server certificate, "+
				"then run `nodeferry config init <kubeconfig>` to register clusters and the listener\n", loaded.Path)
		}
		return err
	}
	// 日志：stderr（journal 兜底）+ <logs>/hub-YYYY-MM-DD.log（日常主出口）。
	// 全局的 --log-level/--log-format/--quiet 对两路输出同样生效。
	log, rot, err := a.daemonLogger(loaded.Config.Log, "hub")
	if err != nil {
		return err
	}
	defer func() { _ = rot.Close() }()
	srv, err := hub.New(hub.Options{
		Config:           loaded.Config,
		Log:              log,
		SubmitSocketPath: loaded.Config.Socket,
		ConfigPath:       loaded.Path,
	})
	if err != nil {
		return err
	}
	return srv.Run(ctx)
}

func (a *App) newHubTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "enrollment credentials (long-lived token + hub CA)",
		Long: `An enrollment credential is a long-lived token per machine (reusable for re-enrollment), delivered together with the hub address and the hub CA certificate (trust anchor) to the
node (cloud-init / platform metadata), stored at ~/.nodeferry/enroll.yaml on the node.

The hub-side copy is the original (~/.nodeferry/enroll-tokens/<machine-id>.yaml); the node-side copy is a duplicate, and validation reads the original,
so there is no second token ledger. The CA must travel with the file: on first enrollment the agent has no trusted root yet.`,
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
	}
	cmd.AddCommand(a.newHubTokenIssueCmd())
	cmd.AddCommand(a.newHubTokenListCmd())
	return cmd
}

func (a *App) newHubTokenIssueCmd() *cobra.Command {
	var (
		machineID string
		force     bool
	)
	cmd := &cobra.Command{
		Use:   "issue",
		Short: "issue an enrollment credential for a machine",
		Long: `Generate a token for the machine given by --machine-id and store it in the hub-side original directory.
Prerequisite: the machine-id must already be in identity.enrolled in nodeferry.yaml (otherwise admission is refused).
After issuing, deliver the file to the node; the node uses it to enroll on first start.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runHubTokenIssue(machineID, force)
		},
	}
	cmd.Flags().StringVar(&machineID, "machine-id", "", "machine-id of the target machine (run cat /etc/machine-id on the node) (required)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite if it exists (invalidates the old credential on the node; remember to redeliver after replacing)")
	return cmd
}

func (a *App) runHubTokenIssue(machineID string, force bool) error {
	if strings.TrimSpace(machineID) == "" {
		return usagef("missing --machine-id: enrollment credentials are issued per machine (machine-id is the authoritative identity key, see contract-identity-protocol.md §2.1)")
	}
	srv, loaded, err := a.loadHubForLocal()
	if err != nil {
		return err
	}
	tf, path, err := srv.IssueEnrollmentToken(machineID, force)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "enrollment credential issued: %s\n", path)
	fmt.Fprintf(a.Out, "  machine-id: %s\n", tf.MachineID)
	fmt.Fprintf(a.Out, "  hub address: %s (taken from listen in %s)\n", tf.Hub, loaded.Path)
	fmt.Fprintf(a.Out, "  hub CA fingerprint: %s\n", tf.CAFingerprint)
	fmt.Fprintln(a.Out, "next: deliver this file to the node, placing it at its ~/.nodeferry/enroll.yaml (cloud-init / platform metadata), ")
	fmt.Fprintln(a.Out, "       then start `nodeferry agent run` on that node to complete enrollment (the file already carries the trust anchor; the agent pins it on first connect).")
	return nil
}

func (a *App) newHubTokenListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "list machine-ids that have credentials issued",
		Long:  `List the machine-ids in the hub-side enrollment credential original directory (the token itself is not printed: it is a credential and should only exist in a 0600 file).`,
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			srv, _, err := a.loadHubForLocal()
			if err != nil {
				return err
			}
			ids, err := srv.EnrollmentTokens()
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				fmt.Fprintln(a.Out, "(no enrollment credential issued yet: `nodeferry hub token issue --machine-id <id>`)")
				return nil
			}
			for _, id := range ids {
				fmt.Fprintln(a.Out, id)
			}
			return nil
		},
	}
}

func (a *App) newHubDispatchCmd() *cobra.Command {
	var (
		nodes          []string
		nodeList       string
		actionsText    string
		action         string
		from           string
		to             string
		concurrency    int32
		forceCooling   bool
		keepSourceNode bool
		allowWorkloads bool
		wait           bool
		waitTimeout    time.Duration
	)
	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "submit one batch (troubleshooting entry point, via the submit surface)",
		Long: `Submit one batch (troubleshooting entry point): even one machine + one action is an ordinary batch, going through the same submit surface, the same scheduler and the same
ActionChannel. Prerequisite: the target machine is online and its action stream is established (visible in nodeferry status).
In this command --nodes is a comma-separated list; for move, --nodes is a list file.

Exit codes: 0 accepted (with --wait, the batch must also succeed); 1 failure; 2 usage error; 3 not executed; 4 cannot reach hub`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runHubDispatch(cmd.Context(), dispatchRequest{
				nodes:        append(append([]string(nil), nodes...), splitList(nodeList)...),
				actionsText:  actionsText,
				action:       action,
				from:         from,
				to:           to,
				concurrency:  concurrency,
				forceCooling: forceCooling, keepSourceNode: keepSourceNode, allowWorkloads: allowWorkloads,
				wait:        wait,
				waitTimeout: waitTimeout,
			})
		},
	}
	cmd.Flags().StringArrayVar(&nodes, "node", nil, "target machine: machine-id / pre-registered name / IP / node name (repeatable)")
	cmd.Flags().StringVar(&nodeList, "nodes", "", "target machine list (comma-separated; both ASCII and full-width commas are accepted; same as repeating --node)")
	cmd.Flags().StringVar(&action, "action", "", "single action (facts / prep / cutover / join / verify / reset); mutually exclusive with --actions")
	cmd.Flags().StringVar(&actionsText, "actions", "", "action sequence (comma-separated, run in the given order), e.g. prep,cutover,join,verify")
	cmd.Flags().StringVar(&from, "from", "", "source cluster name (short name from the registry); defaults to each machine's current membership (if it cannot be inferred, the whole batch is refused with an explanation)")
	cmd.Flags().StringVar(&to, "to", "", "target cluster name (short name from the registry) (required)")
	cmd.Flags().Int32Var(&concurrency, "concurrency", 0, "window width (affects cutover only; 0 = use the hub config value, can only narrow)")
	cmd.Flags().BoolVar(&forceCooling, "force-cooling", false, "one-time override to let through nodes blocked by cooldown (the measured age is recorded in the audit)")
	cmd.Flags().BoolVar(&allowWorkloads, "allow-workloads", false, "move a node even if it still runs workload pods on the source cluster (default: skip it and list the pods)")
	cmd.Flags().BoolVar(&keepSourceNode, "keep-source-node", false,
		"keep the old Node registration in the source cluster (cleaned up after the move by default)")
	cmd.Flags().BoolVar(&wait, "wait", false, "stay in the foreground until the batch ends (polling Status), and print per-machine action progress")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 30*time.Minute, "maximum time to wait for the batch to end (used with --wait)")
	return cmd
}

// dispatchRequest 是 dispatch 的入参（参数太多，打包传）。
type dispatchRequest struct {
	nodes          []string
	action         string
	actionsText    string
	from           string
	to             string
	concurrency    int32
	forceCooling   bool
	keepSourceNode bool
	allowWorkloads bool
	wait           bool
	waitTimeout    time.Duration
}

// splitList 拆逗号分隔的列表（容忍中英文逗号与空白，忽略空项）。
//
// 运维的清单是从表格里粘出来的，"10.0.0.1, 10.0.0.2"（带空格）与
// "10.0.0.1，10.0.0.2"（中文逗号）都得能用——一个空格让整批拒绝是最没必要的那种失败。
func splitList(s string) []string {
	s = strings.ReplaceAll(s, "，", ",")
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (a *App) runHubDispatch(ctx context.Context, req dispatchRequest) error {
	if len(req.nodes) == 0 {
		return usagef("missing --node/--nodes: which machine(s) to submit to (machine-id / pre-registered name / IP / node name; use `nodeferry status` to list them)")
	}
	actions, err := dispatchActions(req.action, req.actionsText)
	if err != nil {
		return err
	}
	if strings.TrimSpace(req.to) == "" {
		return usagef("missing --to: which cluster to submit to (the batch records the direction; `nodeferry config check` shows the available ones)")
	}
	// --from 可省：与 `move` 同一条规则（hub 按机器归属推断；推不出来整批拒绝并说明）。
	// 这里不再拦"缺 --from"——那是**服务端的**判断，客户端说不了（它看不到在线视图）。

	loadedMove, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		return err
	}
	sock := loadedMove.Config.Socket
	conn, err := hub.DialSubmit(ctx, sock)
	if err != nil {
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"%w\nno task was submitted. First confirm the hub is running (`nodeferry hub serve`); there is only one submit-surface socket, "+
				"set in the local exec-host config (from %s)", err, loadedMove.Path))
	}
	defer func() { _ = conn.Close() }()

	client := wire.NewHubSubmitClient(conn)
	resp, err := client.Submit(ctx, &wire.SubmitRequest{
		FromCluster:     req.from,
		ToCluster:       req.to,
		Nodes:           req.nodes,
		Actions:         wireActionsOf(actions),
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
		// 整批拒绝 = 本次未执行：退出码 3，并把逐条原因打出来（那是运维照做的那句话）。
		for _, sk := range resp.GetSkipped() {
			fmt.Fprintf(a.ErrOut, "not executed: %s %s\n", entryLabel(sk), sk.GetReason())
		}
		return skipf(errors.New("readiness check failed: the whole batch was refused, **no action was submitted**"))
	}
	direction := resp.GetFromCluster()
	if strings.TrimSpace(direction) == "" {
		direction = req.from
	}
	inferredNote := ""
	if strings.TrimSpace(req.from) == "" {
		inferredNote = "(source cluster inferred from machine membership)"
	}
	fmt.Fprintf(a.Out, "direction: %s → %s%s\n", direction, req.to, inferredNote)
	fmt.Fprintf(a.Out, "accepted: batch %s, nodes %s, actions %s\n",
		resp.GetBatchId(), strings.Join(req.nodes, ","), actionsTextOf(actions))
	// 被按台跳过的（冷却）也要打出来：受理了但没跑的那几台，正是事后最容易被误读的地方。
	for _, sk := range resp.GetSkipped() {
		fmt.Fprintf(a.ErrOut, "skipped in this batch: %s %s\n", entryLabel(sk), sk.GetReason())
	}
	if !req.wait {
		fmt.Fprintf(a.Out, "check progress: nodeferry status (batch %s)\n", resp.GetBatchId())
		return nil
	}
	return a.waitBatch(ctx, client, resp.GetBatchId(), req.waitTimeout)
}

// dispatchActions 解析"要跑哪些动作"，并保证调用方只给了两种写法之一。
//
// 默认（两个都没给）是完整流水线——这是最常见的一次调用，让人必须手打四个动作
// 只会让"少打一个"变成常态。
func dispatchActions(action, actionsText string) ([]contract.Action, error) {
	if action != "" && actionsText != "" {
		return nil, usagef("--action and --actions are mutually exclusive: the former is single-action troubleshooting, the latter an action sequence")
	}
	if action != "" {
		parsed, err := contract.ParseAction(action)
		if err != nil {
			return nil, usagef("%v", err)
		}
		return []contract.Action{parsed}, nil
	}
	if actionsText == "" {
		return nil, nil // 空 = hub 侧按默认流水线 prep/cutover/join/verify 执行
	}
	var out []contract.Action
	for _, name := range splitList(actionsText) {
		parsed, err := contract.ParseAction(name)
		if err != nil {
			return nil, usagef("%v", err)
		}
		out = append(out, parsed)
	}
	if len(out) == 0 {
		return nil, usagef("--actions is empty after parsing: e.g. prep,cutover,join,verify")
	}
	return out, nil
}

// wireActionsOf 把动作列表搬到线格式。
func wireActionsOf(actions []contract.Action) []wire.Action {
	out := make([]wire.Action, 0, len(actions))
	for _, act := range actions {
		out = append(out, wireActionOf(act))
	}
	return out
}

// actionsTextOf 把动作列表印成人读的一行。
//
// 空列表不是"什么都没做"，而是"hub 的默认流水线"——必须印出来，
// 否则运维会以为自己漏写了动作。
func actionsTextOf(actions []contract.Action) string {
	if len(actions) == 0 {
		return "(default pipeline prep,cutover,join,verify)"
	}
	parts := make([]string, 0, len(actions))
	for _, act := range actions {
		parts = append(parts, string(act))
	}
	return strings.Join(parts, ",")
}

// waitBatch 轮询 Status 直到批次结束。
//
// 为什么用轮询而不是 Watch 流：这条命令是**排障入口**，它的全部价值是"打出来的东西
// 与 status 看到的完全一致"。轮询复用的是同一个 Status（U4 的 move 才需要 Watch
// 那种连续进度）。间隔 2 秒：人盯得住的刷新率，又不至于把 hub 打满。
func (a *App) waitBatch(ctx context.Context, client wire.HubSubmitClient, batchID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		resp, err := client.Status(ctx, &wire.StatusRequest{})
		if err != nil {
			return submitError(err)
		}
		batch := findBatch(resp.GetBatches(), batchID)
		if batch == nil {
			// 批次不在内存里：hub 重启过（运行态不保留），此时真相只在节点上。
			return exitcode.Wrap(exitcode.Failure, fmt.Errorf(
				"batch %s is no longer in hub memory (batch runtime state is not kept across hub restarts): check local progress on the node, "+
					"or submit a new batch", batchID))
		}
		a.printBatches([]*wire.BatchStatus{batch})
		switch batch.GetState() {
		case "succeeded":
			return nil
		case "failed":
			return exitcode.Wrap(exitcode.Failure, fmt.Errorf("batch %s failed: per-machine reasons are in the table above", batchID))
		case "skipped":
			// 全部节点被熔断/冷却拦下：什么都没执行，立即返回未执行（退 3），不等超时。
			// 文案与格式同 move（move.go reportMoveResult 的 skipped 分支）。
			for _, n := range batch.GetNodes() {
				fmt.Fprintf(a.ErrOut, "%s %s：%s\n", dashIfEmpty(n.GetNode()), nodeStateText(n.GetState()), n.GetReason())
			}
			return skipf(fmt.Errorf("not executed (未执行): batch %s, all %d node(s) were skipped (circuit breaker / cooldown): no action was executed (reasons above)", batchID, len(batch.GetNodes())))
		}
		if time.Now().After(deadline) {
			return exitcode.Wrap(exitcode.Failure, fmt.Errorf(
				"batch %s has not ended after %s: inside the window it can only move forward; pressing Ctrl-C here does not stop it——"+
					"check on the node how far it got, and if needed watch with `nodeferry status`", batchID, timeout))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func findBatch(batches []*wire.BatchStatus, id string) *wire.BatchStatus {
	for _, b := range batches {
		if b.GetBatchId() == id {
			return b
		}
	}
	return nil
}

// loadHubForLocal 加载 hub 配置并构造一个**不监听**的 hub 实例（本地运维命令用：
// 签凭据、列凭据；这些操作不需要 hub 正在跑）。
func (a *App) loadHubForLocal() (*hub.Server, rolecfg.Loaded[rolecfg.Hub], error) {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{})
	if err != nil {
		return nil, loaded, err
	}
	// 日志经 a.logger：全局的 --log-level/--log-format/--quiet 必须对所有命令生效。
	log, err := a.logger(loaded.Config.Log)
	if err != nil {
		return nil, loaded, err
	}
	srv, err := hub.New(hub.Options{Config: loaded.Config, Log: log})
	if err != nil {
		return nil, loaded, err
	}
	return srv, loaded, nil
}

// wireActionOf 把领域动作搬回线格式枚举。
//
// 走的是 proto 里的枚举名（与 contract.ParseAction 同一张白名单），因此不存在
// "CLI 认得的动作"与"hub 认得的动作"两份清单。
func wireActionOf(a contract.Action) wire.Action {
	switch a {
	case contract.ActionFacts:
		return wire.Action_FACTS
	case contract.ActionPrep:
		return wire.Action_PREP
	case contract.ActionCutover:
		return wire.Action_CUTOVER
	case contract.ActionJoin:
		return wire.Action_JOIN
	case contract.ActionVerify:
		return wire.Action_VERIFY
	case contract.ActionReset:
		return wire.Action_RESET
	default:
		return wire.Action_UNSPECIFIED
	}
}

func entryLabel(sk *wire.NodeSkip) string {
	node := sk.GetNode()
	if node == "" {
		node = "(manifest)"
	}
	if id := sk.GetMachineId(); id != "" {
		return node + " (" + id + ")"
	}
	return node
}

// submitError 把提交面的 gRPC 错误翻成退出码。
//
// 翻译规则（契约 contract-submit.md §6）：
//
//	FailedPrecondition（版本不等 / 协议不一致）→ 1：这是"去换二进制"的真实失败，
//	  不是"这次没跑成"——把它算成 3 会让人以为重跑就好；
//	Unavailable / 连接类错误 → 4：提交面本身不可达；
//	其余 → 1（分类不出来时绝不能当成成功）。
func submitError(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	msg := st.Message()
	switch st.Code() {
	case codes.Unavailable:
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf("submit surface unreachable: %s", msg))
	case codes.FailedPrecondition:
		return exitcode.Wrap(exitcode.Failure, fmt.Errorf("%s", msg))
	default:
		return fmt.Errorf("%s", msg)
	}
}
