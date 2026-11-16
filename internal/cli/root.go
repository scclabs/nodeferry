// Package cli 组装命令行界面：解析参数 → 加载配置 → 构造依赖 → 调用业务包。
//
// 分层约定：
//   - 业务包（move/registry/config/...）不感知 cobra、不打印、不决定退出码；
//   - 本包负责"最后一公里"：日志、输出格式、退出码。
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/gate"
	"github.com/scclabs/nodeferry/internal/logfile"
	"github.com/scclabs/nodeferry/internal/logging"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
)

// 构建信息（Version / Commit / Date）在 internal/version：hub 与 agent 也要报版本，
// 业务包不该反过来依赖命令行层，因此注入点（Makefile 的 -X）与读取点都在那里。

// flags 是全局命令行参数（优先级最高）。
type flags struct {
	logLevel  string
	logFormat string
	quiet     bool
}

// App 承载一次命令执行所需的依赖；依赖按需构造（version 等命令不需要任何配置）。
type App struct {
	Flags flags
	// Client 是执行机上本机客户端读到的那份配置（提交面 socket 与 move 段）与它的来源文件。
	// 只有 move / status / hub dispatch 会填它，见 setupClient。
	Client rolecfg.Loaded[rolecfg.HubClient]
	Log    *slog.Logger
	// In 是标准输入。只有 `agent install --local`（节点本机形态）读它：入网凭据经 stdin 进来，
	// 因此不必在节点 /tmp 留一份明文凭据（scp 不保留权限）。
	In     io.Reader
	Out    io.Writer
	ErrOut io.Writer
}

// NewApp 构造应用（输出默认走 stdout/stderr，便于测试替换）。
func NewApp() *App {
	return &App{In: os.Stdin, Out: os.Stdout, ErrOut: os.Stderr}
}

// newVersionCmd 打印版本与支持形态（构建时注入；见 Makefile）。
//
// 它**完全不碰配置**：没有配置文件、配置里没有集群、连 $HOME 都没有（容器里、systemd 单元里），
// version 都必须能跑——排查"我装的到底是哪个版本"时不该先被配置拦住。
func (a *App) newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "打印版本、协议版本与支持形态",
		Long: `打印版本、协议版本与支持的部署形态；不读任何配置。
第一行机器可读（nodeferry <x.y.z> (commit …, built …)），发布工作流用它比对标签。`,
		Args: noArgs,
		// 覆盖根命令的 pre-run：version 不加载配置，但仍要校验全局标志。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
		RunE: func(*cobra.Command, []string) error {
			// 第一行是机器可读的（`nodeferry <x.y.z> (commit …)`）：发布工作流用 awk 取第二个字段
			// 与标签比对，改动这一行的形状会打断发版（单测钉着它）。
			fmt.Fprintln(a.Out, version.String())
			fmt.Fprintf(a.Out, "协议版本 %s | 支持形态 %s\n", version.Protocol, gate.SupportedFormText)
			// 这个区间是**门禁放行**区间（下沿属灰区），不等于对外承诺的支持范围；
			// 承诺以 docs/compatibility.md 的支持矩阵为准，这里只指路、不复述。
			fmt.Fprintf(a.Out, "K8s 门禁放行 %s（声明支持与未验证形态见 docs/compatibility.md）\n",
				gate.SupportedK8sRangeText())
			return nil
		},
	}
}

// NewRootCmd 构造根命令。
func (a *App) NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "nodeferry",
		Short: "在独立 Kubernetes 集群之间摆渡计算节点（身份平移，不重装）",
		Long: `nodeferry 在多个独立 Kubernetes 集群之间摆渡同一批物理 GPU 节点：换集群只替换节点上的
集群身份并重新 join，不重装组件。

hub 是唯一的监听方与唯一调度者（节点面 mTLS + 本机提交面 unix socket；并发、熔断、冷却、
限速、批次锁都在它一侧）。move 只提交并看进度，agent 只出站拨号并在本机执行动作。
节点当前属于哪套集群由 hub 判定；--from/--to 仍要显式写出（冷却判据读源集群里 Node 的年龄）。

退出码：0 成功；1 失败；2 用法错；3 未执行；4 连不上 hub

上手：ca init → config init <kubeconfig> → 填 listen.address → config check --role hub → hub serve
（细节见各子命令 --help 与 docs/）`,
		SilenceUsage:  true,
		SilenceErrors: true,
		// 全局标志的校验挂在根上：completion / help 这类没有自己 pre-run 的命令也走它。
		// 其余命令各自在 pre-run 里调 a.prepare()（见各命令构造）。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
	}
	// cobra 自己产生的标志错误（unknown flag / 缺少参数值等）也属于用法错误：
	// 包成 usageError 后退出码才是 2，而不是混进业务失败(1)。
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usagef("%v", err) })

	pf := root.PersistentFlags()
	pf.StringVar(&a.Flags.logLevel, "log-level", "", "日志级别 debug|info|warn|error（覆盖 $NODEFERRY_LOG_LEVEL 与配置文件）")
	pf.StringVar(&a.Flags.logFormat, "log-format", "", "日志格式 text|json（覆盖 $NODEFERRY_LOG_FORMAT 与配置文件）")
	pf.BoolVar(&a.Flags.quiet, "quiet", false, "只输出 WARN 及以上（优先于 --log-level）")

	root.AddCommand(
		a.newVersionCmd(),
		a.newMoveCmd(),
		a.newConfigCmd(),
		a.newStatusCmd(),
		a.newNodesCmd(),
		a.newCACmd(),
		a.newAgentCmd(),
		a.newHubCmd(),
		a.newServiceCmd(),
	)
	// 用法模板与内置命令文案在这里收口：cobra 的子命令继承父命令的模板，改一处覆盖整棵树。
	root.SetUsageTemplate(usageTemplate)
	localizeCmdTree(root)
	return root
}

// Execute 是入口：返回进程退出码。
//
// 退出码契约（唯一事实源见 docs/refactor/contract-cli-errors.md；旧输出契约
// docs/ferry/contract.md §1 是它的前身，只增新码、不改既有码的语义）：
//
//	0 = 全部执行成功（含"已在目标集群、只做验收"）
//	1 = 真实失败：至少一台在执行中失败；配置文件/注册表非法或缺失也退 1
//	2 = 用法错误
//	3 = 本次未执行（跳过）：批次锁争用、整批被就绪核对拒绝，或全部节点被跳过
//	4 = 连不上 hub（提交面不可达）：什么都没做，与「节点执行失败」必须分开
//
// 3 与 1 必须分开："没执行"不该计入成功率分母，也不该触发上层的熔断计数；
// 而外部只能拿到进程退出码，所以这一步是整个契约的最后一道关卡。
//
// 当一次批量里既有失败又有跳过时**退 1**——失败更紧急，别让"跳过"把真问题盖住；
// 具体明细（哪几台失败、哪几台跳过）看 --report 或结果表。
func Execute(ctx context.Context) int {
	app := NewApp()
	root := app.NewRootCmd()
	if err := root.ExecuteContext(ctx); err != nil {
		var ue *usageError
		switch {
		case errors.As(err, &ue):
			fmt.Fprintf(app.ErrOut, "参数错误: %v\n", ue.err)
			return 2
		case isUsageErr(err):
			fmt.Fprintf(app.ErrOut, "参数错误: %v（更多用法见 --help）\n", err)
			return 2
		case isSkipErr(err):
			// 跳过不是失败：单独一个码，让脚本/告警能把它从失败里摘出来。
			// 文案也刻意与"错误"区分，避免运维把它当成要排查的故障。
			fmt.Fprintf(app.ErrOut, "skipped: %s\n", logging.StripANSI(err.Error()))
			return 3
		default:
			// 带码的错误（例如 status 连不上 hub）由产生它的那层决定退哪个码；
			// 没打过码的一律按真实失败处理——分类不出来时绝不能当成成功。
			code, ok := exitcode.Of(err)
			if !ok {
				code = exitcode.Failure
			}
			// 错误文本里常嵌远端原文（kubeadm/kubelet 日志），先剥掉 ANSI 控制码：
			// 这条路径直接写终端、不走 slog，因此不经过 logging.New 的兜底。
			fmt.Fprintf(app.ErrOut, "error: %s\n", logging.StripANSI(err.Error()))
			return code
		}
	}
	return 0
}

// isUsageErr 兜底识别 cobra 生成的用法类错误（这些错误不经过 FlagErrorFunc）。
func isUsageErr(err error) bool {
	// 我们自己造的用法错误（usagef）与 cobra 的标志错误应当被同样对待，
	// 否则"参数写错"会一会是 2、一会是 1。
	var ue *usageError
	if errors.As(err, &ue) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{
		"unknown flag", "unknown command", "unknown shorthand flag",
		"required flag", "flag needs an argument", "invalid argument",
		"accepts ", "requires at least", "requires exactly",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// noArgs 替代 cobra 自带的参数校验器：cobra 的默认错误会被当成普通失败（退出码 1），
// 而"多给了参数"属于用法错误，应当是 2。
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usagef("%s 不接受位置参数（收到 %q）", cmd.CommandPath(), args)
	}
	return nil
}

// skipError 表示"本次因为抢不到锁或整批被中断而没执行"（退出码 3）。
//
// 它**不是**失败：被跳过的节点没有被碰过，重跑即可。把它与普通错误分开，
// 是为了让退出码能忠实表达"跳过"——外部只有退出码可用（见 Execute 的契约）。
type skipError struct{ err error }

func (e *skipError) Error() string { return e.err.Error() }
func (e *skipError) Unwrap() error { return e.err }

func skipf(err error) error { return &skipError{err: err} }

// isSkipErr 判定这次运行是否"根本没执行"。
//
// 判据只有一条：错误必须被 skipf 包过。旧实现还兼容两个业务包哨兵
// （move.ErrNodeBusy / move.ErrBatchBusy）——那是"本地 flock 抢锁失败"的产物，
// 而批次锁已经归 hub（U2 切片2），哨兵随执行链在 U5 一起删除。
func isSkipErr(err error) bool {
	var se *skipError
	return errors.As(err, &se)
}

// usageError 表示命令行用法错误（退出码 2，区别于业务失败）。
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}

// setupClient 读执行机配置里**本机客户端**需要的那部分（提交面 socket 与等待超时），并建好日志器。
//
// move / status / hub dispatch 用它：这三条命令与 hub 同机，读的是同一份
// ~/.nodeferry/nodeferry.yaml，所以不再有"两端各写一个 socket"的现场（见 internal/rolecfg 包注释）。
func (a *App) setupClient() error {
	// 先校验全局标志再读配置：写错参数的人不该先撞上"配置读不到"那种环境问题。
	if err := a.prepare(); err != nil {
		return err
	}
	loaded, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		return err
	}
	a.Client = loaded
	lg, err := a.logger(loaded.Config.Log)
	if err != nil {
		return err
	}
	a.Log = lg
	return nil
}

// logger 按"命令行 > 环境变量 > 文件 > 默认值"建日志器：文件与环境变量那两层已经由
// rolecfg 的加载函数做完（applyLogEnv），这里补命令行那一层。
func (a *App) logger(lg rolecfg.Log) (*slog.Logger, error) {
	resolved, err := a.resolveLog(lg)
	if err != nil {
		return nil, err
	}
	// 日志一律走 stderr：stdout 要留给 --json 之类的机器可读输出。
	return resolved.Logger(a.ErrOut), nil
}

// resolveLog 按"命令行 > 配置"合并日志设置并校验；logger 与 daemonLogger 共用，保证两条路径的级别/格式一致。
func (a *App) resolveLog(lg rolecfg.Log) (rolecfg.Log, error) {
	// 先单独校验命令行给的值：写错的是参数（退出码 2），不该和"配置文件本身坏了"（1）混成一个码。
	if err := a.Flags.validateLog(); err != nil {
		return rolecfg.Log{}, err
	}
	if v := strings.TrimSpace(a.Flags.logLevel); v != "" {
		lg.Level = v
	}
	if v := strings.TrimSpace(a.Flags.logFormat); v != "" {
		lg.Format = v
	}
	if a.Flags.quiet {
		lg.Level = "warn"
	}
	if err := lg.Validate(); err != nil {
		return rolecfg.Log{}, err
	}
	return lg, nil
}

// daemonLogger 是守护进程（hub serve / agent run）的日志器：同时写 stderr 与
// <logs>/<role>-YYYY-MM-DD.log。stderr 保留是为了 systemd 启动失败时仍能在 journal 里看到原因；
// 文件才是日常运维的主出口。文件打不开只报错，不退化成"只写 stderr"悄悄丢掉落盘。
func (a *App) daemonLogger(lg rolecfg.Log, role string) (*slog.Logger, *logfile.Rotator, error) {
	resolved, err := a.resolveLog(lg)
	if err != nil {
		return nil, nil, err
	}
	dir, err := rolecfg.LogsDir()
	if err != nil {
		return nil, nil, err
	}
	rot, err := logfile.Open(dir, role, logfile.DefaultKeepDays)
	if err != nil {
		return nil, nil, err
	}
	return resolved.Logger(logfile.Tee(a.ErrOut, rot)), rot, nil
}

// prepare 是"自己不加载配置"的命令的 pre-run：只校验全局标志。
//
// 每条命令都要挂它（或 setupClient）：不挂就没人校验——同一个 --log-level 写错，
// 在 move 上退 2、在别处被静默吞掉，比不提供这个开关更糟。
func (a *App) prepare() error { return a.Flags.validateLog() }

// validateLog 只校验命令行给的那两个值（空 = 没给），返回用法错误（退出码 2）。
//
// 合法性判据复用 rolecfg.Log.Validate：白名单只有一份，两处各写一遍必然漂移。
// 先补默认值再校验，否则"什么都没给"会被误判成非法。
func (f flags) validateLog() error {
	lg := rolecfg.DefaultLog()
	if v := strings.TrimSpace(f.logLevel); v != "" {
		lg.Level = v
	}
	if v := strings.TrimSpace(f.logFormat); v != "" {
		lg.Format = v
	}
	if err := lg.Validate(); err != nil {
		return usagef("%v", err)
	}
	return nil
}

// usageTemplate 是中文版的用法模板（cobra 默认模板的逐项翻译）。
//
// 为什么用模板而不是给每条命令写一份帮助：cobra 的子命令**继承父命令的模板**
// （Command.UsageTemplate 会向上找），一处就覆盖整棵树，也不会随命令增减而漂移。
const usageTemplate = `用法：{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

别名：
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

示例：
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

可用命令：{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

附加命令：{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

标志：
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

全局标志：
{{.InheritedFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasHelpSubCommands}}

附加帮助主题：{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

用 "{{.CommandPath}} [command] --help" 查看某条命令的详细用法。{{end}}
`

// localizeCmdTree 把 cobra 自动生成的英文元素换成中文：-h/--help 的说明，以及 help 与
// completion 两条内置命令的文案。
//
// 必须是"命令树建完之后"的最后一步：这两条命令是 cobra 懒加载的（Execute 时才加），
// 不先显式初始化就找不到它们。
func localizeCmdTree(root *cobra.Command) {
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()

	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		c.InitDefaultHelpFlag()
		if f := c.Flags().Lookup("help"); f != nil {
			if c.HasParent() {
				f.Usage = "显示 " + c.Name() + " 的帮助"
			} else {
				f.Usage = "显示帮助"
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)

	for _, c := range root.Commands() {
		switch c.Name() {
		case "help":
			c.Short = "查看任意命令的帮助"
			c.Long = "查看任意命令的帮助：nodeferry help [命令]。"
		case "completion":
			c.Short = "生成 shell 补全脚本"
			c.Long = "生成 nodeferry 的 shell 补全脚本。"
			for _, sub := range c.Commands() {
				sub.Short = "生成 " + sub.Name() + " 补全脚本"
				sub.Long = "把 " + sub.Name() + " 补全脚本写到 stdout，由 shell 加载。"
				if f := sub.Flags().Lookup("no-descriptions"); f != nil {
					f.Usage = "不生成描述文本"
				}
			}
		}
	}
}
