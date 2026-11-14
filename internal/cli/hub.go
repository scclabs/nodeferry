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
// hub.yaml，不该先被 v0.6.x 的 config.yaml 拦住。
func (a *App) newHubCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hub",
		Short: "执行机侧 hub（常驻；唯一监听方与唯一调度者）",
		Long: `hub 是执行机上的常驻进程：唯一监听方、唯一决策者。

它做两件事：
  * 节点面：mTLS 监听，提供六个 RPC（Hello/Heartbeat/Enroll/Renew/ActionChannel/ReportState），
    在线签发入网与续期证书，并经 ActionChannel 下发动作；
  * 提交面：unix socket（~/.nodeferry/hub.sock，0600），对本机同一个 uid 的调用方
    提供 Submit/Status/Watch；**不提供远程提交入口**。

它不碰节点本地事实、不落动作台账：节点是唯一事实源，hub 重启后重连即恢复视图
（见 docs/refactor/contract-identity-protocol.md 与 contract-submit.md）。`,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	}
	cmd.AddCommand(a.newHubServeCmd())
	cmd.AddCommand(a.newHubTokenCmd())
	cmd.AddCommand(a.newHubDispatchCmd())
	return cmd
}

func (a *App) newHubServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "启动 hub（常驻，直到被中断）",
		Long: `加载 ~/.nodeferry/hub.yaml → 建提交面 socket（含启动自检）→ 监听节点面 → 服务。

启动自检（契约 contract-submit.md §1）：
  * socket 已存在且能连上 → **拒绝启动**（已有 hub 在跑，两个 hub 抢一个提交面
    会让 move 提交到其中一个却以为只有一个）；
  * socket 是上次崩溃的残留（连不上）→ 清掉重建；
  * socket 0600、所在目录 0700：同 uid 之外谁也连不上。

中断（Ctrl-C / SIGTERM）会温和收尾：在途 RPC 最多等几秒，然后强停并删掉 socket。`,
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
	log := loaded.Config.Log.Logger(a.ErrOut)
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
		Long: `入网凭据是每台机器一枚的一次性 token，连同 hub 地址与 hub CA 证书（信任锚）
一起投放给节点（cloud-init / 平台 metadata），落在节点的 ~/.nodeferry/enroll.yaml。

hub 侧那份是**原件**（~/.nodeferry/enroll-tokens/<machine-id>.yaml），节点侧那份是副本：
校验时读的就是原件，因此不存在第二份 token 台账要维护。

为什么必须随文件带 CA 证书：首次入网时 agent 手里还没有任何可信根，
只凭系统根证书去连，任何能签出一张"看起来像 hub"的证书的人都能收走这台机器的入网请求。`,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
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
		Long: `为 --machine-id 指定的机器生成一枚 token 并落到 hub 侧的原件目录。

前提：这台机器必须已经在 hub.yaml 的 identity.enrolled 名单里（否则凭据投到节点上
也会被准入拒绝——这里提前拦住，省掉一次"节点上失败、回 hub 查原因"的往返）。

签发后把该文件投放给节点（路径见输出），节点首次启动会用它入网。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runHubTokenIssue(machineID, force)
		},
	}
	cmd.Flags().StringVar(&machineID, "machine-id", "", "目标机器的 machine-id（节点上执行 cat /etc/machine-id）")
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
		node   string
		action string
		from   string
		to     string
	)
	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "对一台机器下发一个动作（排障入口，走提交面）",
		Long: `把一个动作下发给一台机器，用于单动作排障（acceptance runbook §1–§6 的逐动作验证）。

它**不是**第二条通路：内部就是"只有一台、只有一个动作"的批次，经同一个提交面、
同一个调度器、同一条 ActionChannel 下发——单台是批次的一种，而不是特例
（dev-plan-by-boundary.md §4 U4）。

前提：目标机器在线且已建立动作流（用 nodeferry status 可见）。

退出码：0 受理；3 未执行（就被绪核对拦下，原因逐条打印）；4 连不上 hub；2 用法错误。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runHubDispatch(cmd.Context(), node, action, from, to)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "目标机器：machine-id 或预登记名单里的名字（有哪些看 nodeferry status）")
	cmd.Flags().StringVar(&action, "action", "", "动作（facts / prep / cutover / join / verify / reset）")
	cmd.Flags().StringVar(&from, "from", "", "源集群名（注册表里的短名）")
	cmd.Flags().StringVar(&to, "to", "", "目标集群名（注册表里的短名）")
	return cmd
}

func (a *App) runHubDispatch(ctx context.Context, node, action, from, to string) error {
	if strings.TrimSpace(node) == "" {
		return usagef("缺 --node：要下发到哪台机器（machine-id 或预登记名字；用 `nodeferry status` 看有哪些）")
	}
	if strings.TrimSpace(action) == "" {
		return usagef("缺 --action：要下发哪个动作（facts/prep/cutover/join/verify/reset）")
	}
	parsed, err := contract.ParseAction(action)
	if err != nil {
		return usagef("%v", err)
	}
	if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
		return usagef("缺 --from/--to：批次记录方向（冷却判据要读源集群，切片2 起生效）；先写清楚，别让日志留下一个不知道从哪搬到哪的批次")
	}

	loadedMove, err := rolecfg.LoadMove(rolecfg.Options{})
	if err != nil {
		return err
	}
	sock := loadedMove.Config.Socket
	conn, err := hub.DialSubmit(ctx, sock)
	if err != nil {
		return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"%w\n本次没有提交任何任务。先确认 hub 在跑（`nodeferry hub serve`），且两边读的是同一个 socket（来自 %s）", err, loadedMove.Path))
	}
	defer func() { _ = conn.Close() }()

	resp, err := wire.NewHubSubmitClient(conn).Submit(ctx, &wire.SubmitRequest{
		FromCluster:     from,
		ToCluster:       to,
		Nodes:           []string{node},
		Actions:         []wire.Action{wireActionOf(parsed)},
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
	fmt.Fprintf(a.Out, "已受理: 批次 %s，节点 %s，动作 %s\n", resp.GetBatchId(), node, parsed)
	fmt.Fprintf(a.Out, "查看进度: nodeferry status（批次 %s）\n", resp.GetBatchId())
	return nil
}

// loadHubForLocal 加载 hub 配置并构造一个**不监听**的 hub 实例（本地运维命令用：
// 签凭据、列凭据；这些操作不需要 hub 正在跑）。
func (a *App) loadHubForLocal() (*hub.Server, rolecfg.Loaded[rolecfg.Hub], error) {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{})
	if err != nil {
		return nil, loaded, err
	}
	srv, err := hub.New(hub.Options{Config: loaded.Config, Log: loaded.Config.Log.Logger(a.ErrOut)})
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
