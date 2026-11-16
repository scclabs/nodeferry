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
// 与 agent 同理：这几条命令的 PersistentPreRunE 是空的——它们读的是 rolecfg 的
// nodeferry.yaml，根命令不该再叠一层与它们无关的前置条件。
func (a *App) newHubCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hub",
		Short: "执行机侧 hub（常驻；唯一监听方与唯一调度者）",
		Long: `hub 是执行机上的常驻进程：唯一监听方、唯一决策者。

节点面：mTLS 监听，六个 RPC（Hello/Heartbeat/Enroll/Renew/ActionChannel/ReportState），
在线签发入网与续期证书，并经 ActionChannel 下发动作。
提交面：unix socket（~/.nodeferry/hub.sock，0600），对本机同一个 uid 提供 Submit/Status/Watch；
不提供远程提交入口。

节点是唯一事实源，hub 不落动作台账：重启后靠 agent 重连与补报恢复视图。`,
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
	}
	cmd.AddCommand(a.newHubInitCmd())
	cmd.AddCommand(a.newHubServeCmd())
	cmd.AddCommand(a.newHubTokenCmd())
	cmd.AddCommand(a.newHubDispatchCmd())
	return cmd
}

func (a *App) newHubServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "启动 hub（常驻，直到被中断）",
		Long: `加载 ~/.nodeferry/nodeferry.yaml → 建提交面 socket（含启动自检）→ 监听节点面 → 服务。

启动自检：socket 已存在且能连上 → 拒绝启动（已有 hub 在跑，两个 hub 抢一个提交面）；
连不上 = 上次崩溃的残留 → 清掉重建；socket 0600、目录 0700：同 uid 之外谁也连不上。
中断（Ctrl-C / SIGTERM）温和收尾：在途 RPC 最多等几秒，然后强停并删掉 socket。`,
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
			fmt.Fprintf(a.ErrOut, "提示：%s 还不存在。先跑 `nodeferry ca init` 建 CA 与服务器证书，"+
				"再跑 `nodeferry config init <kubeconfig>` 登记集群与 listener\n", loaded.Path)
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
	srv, err := hub.New(hub.Options{Config: loaded.Config, Log: log, SubmitSocketPath: loaded.Config.Socket})
	if err != nil {
		return err
	}
	return srv.Run(ctx)
}

func (a *App) newHubTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "入网凭据（一次性 token + hub CA）",
		Long: `入网凭据是每台机器一枚的一次性 token，连同 hub 地址与 hub CA 证书（信任锚）一起投放给
节点（cloud-init / 平台 metadata），落在节点的 ~/.nodeferry/enroll.yaml。

hub 侧那份是原件（~/.nodeferry/enroll-tokens/<machine-id>.yaml），节点侧是副本，校验读原件，
因此没有第二份 token 台账。必须随文件带 CA：首次入网时 agent 手里还没有任何可信根。`,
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
		Short: "为某台机器签一枚入网凭据",
		Long: `为 --machine-id 指定的机器生成一枚 token，落到 hub 侧的原件目录。
前提：该 machine-id 必须已在 nodeferry.yaml 的 identity.enrolled 名单里（否则会被准入拒绝）。
签发后把该文件投放给节点，节点首次启动会用它入网。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runHubTokenIssue(machineID, force)
		},
	}
	cmd.Flags().StringVar(&machineID, "machine-id", "", "目标机器的 machine-id（节点上执行 cat /etc/machine-id）（必填）")
	cmd.Flags().BoolVar(&force, "force", false, "已存在时覆盖（会让节点上那份旧凭据作废，换完记得重新投放）")
	return cmd
}

func (a *App) runHubTokenIssue(machineID string, force bool) error {
	if strings.TrimSpace(machineID) == "" {
		return usagef("缺 --machine-id：入网凭据是按机器签的（machine-id 是身份的权威键，见 contract-identity-protocol.md §2.1）")
	}
	srv, loaded, err := a.loadHubForLocal()
	if err != nil {
		return err
	}
	tf, path, err := srv.IssueEnrollmentToken(machineID, force)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "已签发入网凭据: %s\n", path)
	fmt.Fprintf(a.Out, "  机器 machine-id: %s\n", tf.MachineID)
	fmt.Fprintf(a.Out, "  hub 地址: %s（取自 %s 的 listen）\n", tf.Hub, loaded.Path)
	fmt.Fprintf(a.Out, "  hub CA 指纹: %s\n", tf.CAFingerprint)
	fmt.Fprintln(a.Out, "下一步：把这份文件投放给该节点，落到它的 ~/.nodeferry/enroll.yaml（cloud-init / 平台 metadata），")
	fmt.Fprintln(a.Out, "       然后在该节点上启动 `nodeferry agent run` 完成入网（文件里已带信任锚，agent 首次连接会把它钉死）。")
	return nil
}

func (a *App) newHubTokenListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "列出已经签出凭据的 machine-id",
		Long:  `列出 hub 侧入网凭据原件目录里的 machine-id（不打印 token 本身：它是凭据，只应存在于 0600 的文件里）。`,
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
				fmt.Fprintln(a.Out, "（还没有签出任何入网凭据：`nodeferry hub token issue --machine-id <id>`）")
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
		wait           bool
		waitTimeout    time.Duration
	)
	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "下发一个批次（排障入口，走提交面）",
		Long: `下发一个批次（排障入口）：一台机器 + 一个动作也是普通批次，走同一个提交面、同一个调度器、
同一条 ActionChannel。前提是目标机器在线且已建立动作流（nodeferry status 可见）。
本命令的 --nodes 是逗号列表；move 的 --nodes 是清单文件。

退出码：0 受理（--wait 时还要求批次成功）；1 失败；2 用法错；3 未执行；4 连不上 hub`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runHubDispatch(cmd.Context(), dispatchRequest{
				nodes:        append(append([]string(nil), nodes...), splitList(nodeList)...),
				actionsText:  actionsText,
				action:       action,
				from:         from,
				to:           to,
				concurrency:  concurrency,
				forceCooling: forceCooling, keepSourceNode: keepSourceNode,
				wait:        wait,
				waitTimeout: waitTimeout,
			})
		},
	}
	cmd.Flags().StringArrayVar(&nodes, "node", nil, "目标机器：machine-id / 预登记名字 / IP / node 名（可重复）")
	cmd.Flags().StringVar(&nodeList, "nodes", "", "目标机器列表（逗号分隔，中英文逗号都认；等价于重复写 --node）")
	cmd.Flags().StringVar(&action, "action", "", "单个动作（facts / prep / cutover / join / verify / reset）；与 --actions 二选一")
	cmd.Flags().StringVar(&actionsText, "actions", "", "动作序列（逗号分隔，按给定顺序执行），例如 prep,cutover,join,verify")
	cmd.Flags().StringVar(&from, "from", "", "源集群名（注册表里的短名）；缺省按每台机器的当前归属推断（推不出来时会整批拒绝并说明）")
	cmd.Flags().StringVar(&to, "to", "", "目标集群名（注册表里的短名）（必填）")
	cmd.Flags().Int32Var(&concurrency, "concurrency", 0, "窗口宽度（只影响 cutover；0 = 用 hub 配置值，只能收窄）")
	cmd.Flags().BoolVar(&forceCooling, "force-cooling", false, "一次性放行被冷却拦下的节点（审计里会记下实测年龄）")
	cmd.Flags().BoolVar(&keepSourceNode, "keep-source-node", false,
		"保留源集群里的旧 Node 登记（默认搬完就清掉）")
	cmd.Flags().BoolVar(&wait, "wait", false, "留在前台等到批次结束（按 Status 轮询），并打印每台的动作进度")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 30*time.Minute, "等待批次结束的上限（配合 --wait）")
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
		return usagef("缺 --node/--nodes：要下发到哪台机器（machine-id / 预登记名字 / IP / node 名；用 `nodeferry status` 看有哪些）")
	}
	actions, err := dispatchActions(req.action, req.actionsText)
	if err != nil {
		return err
	}
	if strings.TrimSpace(req.to) == "" {
		return usagef("缺 --to：要下发到哪个集群（批次记录方向；`nodeferry config check` 能看到有哪些）")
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
			"%w\n本次没有提交任何任务。先确认 hub 在跑（`nodeferry hub serve`）；提交面 socket 只有一份，"+
				"写在本机执行机配置里（来自 %s）", err, loadedMove.Path))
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
		ClientVersion:   version.Version,
		ProtocolVersion: version.CurrentProtocol().String(),
	})
	if err != nil {
		return submitError(err)
	}
	if resp.GetAccepted() == 0 {
		// 整批拒绝 = 本次未执行：退出码 3，并把逐条原因打出来（那是运维照做的那句话）。
		for _, sk := range resp.GetSkipped() {
			fmt.Fprintf(a.ErrOut, "未执行：%s %s\n", entryLabel(sk), sk.GetReason())
		}
		return skipf(errors.New("就绪核对未通过：整批被拒绝，**没有下发任何动作**"))
	}
	direction := resp.GetFromCluster()
	if strings.TrimSpace(direction) == "" {
		direction = req.from
	}
	inferredNote := ""
	if strings.TrimSpace(req.from) == "" {
		inferredNote = "（源集群按机器归属推断）"
	}
	fmt.Fprintf(a.Out, "方向: %s → %s%s\n", direction, req.to, inferredNote)
	fmt.Fprintf(a.Out, "已受理: 批次 %s，节点 %s，动作 %s\n",
		resp.GetBatchId(), strings.Join(req.nodes, ","), actionsTextOf(actions))
	// 被按台跳过的（冷却）也要打出来：受理了但没跑的那几台，正是事后最容易被误读的地方。
	for _, sk := range resp.GetSkipped() {
		fmt.Fprintf(a.ErrOut, "本批跳过：%s %s\n", entryLabel(sk), sk.GetReason())
	}
	if !req.wait {
		fmt.Fprintf(a.Out, "查看进度: nodeferry status（批次 %s）\n", resp.GetBatchId())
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
		return nil, usagef("--action 与 --actions 只能给一个：前者是单动作排障，后者是动作序列")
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
		return nil, usagef("--actions 解析后是空的：例如 prep,cutover,join,verify")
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
		return "（默认流水线 prep,cutover,join,verify）"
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
				"批次 %s 不在 hub 的内存里了（hub 重启后批次运行态不保留）：去节点上看本地进度，"+
					"或重新提交一个新的批次", batchID))
		}
		a.printBatches([]*wire.BatchStatus{batch})
		switch batch.GetState() {
		case "succeeded":
			return nil
		case "failed":
			return exitcode.Wrap(exitcode.Failure, fmt.Errorf("批次 %s 失败：逐台原因见上表", batchID))
		}
		if time.Now().After(deadline) {
			return exitcode.Wrap(exitcode.Failure, fmt.Errorf(
				"等批次 %s 超过 %s 还没结束：窗口内只能向前，别在这里按 Ctrl-C 就以为停了——"+
					"去节点上看它走到哪一步，必要时用 `nodeferry status` 持续观察", batchID, timeout))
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
		node = "(清单)"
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
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf("提交面不可达: %s", msg))
	case codes.FailedPrecondition:
		return exitcode.Wrap(exitcode.Failure, fmt.Errorf("%s", msg))
	default:
		return fmt.Errorf("%s", msg)
	}
}
