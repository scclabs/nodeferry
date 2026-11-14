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
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/logging"
	"github.com/scclabs/nodeferry/internal/move"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
	"github.com/scclabs/nodeferry/internal/version"
)

// 构建信息（Version / Commit / Date）在 internal/version：hub 与 agent 也要报版本，
// 业务包不该反过来依赖命令行层，因此注入点（Makefile 的 -X）与读取点都在那里。

// flags 是全局命令行参数（优先级最高）。
type flags struct {
	configPath string
	logLevel   string
	logFormat  string
	quiet      bool
	sshUser    string
}

// App 承载一次命令执行所需的依赖；依赖按需构造（version 等命令不需要 SSH）。
type App struct {
	Flags  flags
	Cfg    config.Config
	Log    *slog.Logger
	Out    io.Writer
	ErrOut io.Writer

	sshClient *sshx.Client
	reg       *registry.Registry
}

// NewApp 构造应用（输出默认走 stdout/stderr，便于测试替换）。
func NewApp() *App {
	return &App{Out: os.Stdout, ErrOut: os.Stderr}
}

// newVersionCmd 打印版本与支持形态（构建时注入；见 Makefile）。
//
// 它**完全不碰配置**：没有配置文件、配置里没有集群、连 $HOME 都没有（容器里、systemd 单元里），
// version 都必须能跑——排查"我装的到底是哪个版本"时不该先被配置拦住。
func (a *App) newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "打印版本信息",
		Args:  noArgs,
		// 显式覆盖根命令的 setup：version 不加载配置。
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(*cobra.Command, []string) error {
			// 第一行是机器可读的（`nodeferry <x.y.z> (commit …)`）：发布工作流用 awk 取第二个字段
			// 与标签比对，改动这一行的形状会打断发版（单测钉着它）。
			fmt.Fprintln(a.Out, version.String())
			fmt.Fprintf(a.Out, "协议版本: %s（Hello 版本协商用它，见 docs/refactor/contract-identity-protocol.md §3.1）\n",
				version.Protocol)
			fmt.Fprintf(a.Out, "支持形态: %s，K8s %s（其他组合未验证，见 docs/compatibility.md）\n",
				move.SupportedFormText, move.SupportedK8sRangeText())
			return nil
		},
	}
}

// NewRootCmd 构造根命令。
func (a *App) NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "nodeferry",
		Short: "在独立 Kubernetes 集群之间摆渡计算节点（身份平移，不重装）",
		Long: `nodeferry 用于管理同一批物理 GPU 计算节点在多个独立 Kubernetes 集群之间的归属。

核心机制：节点上的集群"身份"只有有限的几处（kubelet.conf、ssl/ca.crt、客户端证书、
nginx-proxy 配置），因此跨集群迁移不需要重装组件，只需按正确顺序替换身份并重新 join。

命令：
  move      把节点搬到指定集群（--node 单台 / --nodes 列表批量；自动判定它当前在哪）
  config    从 kubeconfig 生成集群注册表（~/.nodeferry/config.yaml 与 hub.yaml）
  status    查看 hub 与批次状态（hub 提交面是否可达）
  hub       执行机侧常驻进程（唯一监听方：节点面 mTLS + 本机提交面 unix socket）
  agent     节点侧常驻进程（在节点上跑，只出站拨号到 hub）
  ca        证书工具（ca init 创建 hub 的 CA 与服务器证书）
  version   版本信息

节点当前属于哪套集群由工具自动判定（依据节点上的 CA 指纹与身份文件），不需要先选命令、
也不需要先声明源集群；--from 只在你想显式锁定时才需要写。

使用前提：执行机已与全部控制面、计算节点建立 SSH 互信。工具只调用系统 ssh，不管理密钥、
known_hosts 或校验策略。

工具不落任何状态：每一步都可安全重做，中断后重跑同一条命令即可；
观察现状用 move status（只读，现算现报）。`,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return a.setup(cmd)
		},
	}
	// cobra 自己产生的标志错误（unknown flag / 缺少参数值等）也属于用法错误：
	// 包成 usageError 后退出码才是 2，而不是混进业务失败(1)。
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usagef("%v", err) })

	pf := root.PersistentFlags()
	pf.StringVar(&a.Flags.configPath, "config", "", "配置文件路径（默认 ~/.nodeferry/config.yaml）")
	pf.StringVar(&a.Flags.logLevel, "log-level", "", "日志级别 debug|info|warn|error（覆盖配置文件）")
	pf.StringVar(&a.Flags.logFormat, "log-format", "", "日志格式 text|json（覆盖配置文件）")
	pf.BoolVar(&a.Flags.quiet, "quiet", false, "只输出 WARN 及以上日志")
	pf.StringVar(&a.Flags.sshUser, "ssh-user", "", "SSH 用户（覆盖配置；密钥与主机密钥信任走执行机自己的 ssh 配置）")

	root.AddCommand(
		a.newVersionCmd(),
		a.newMoveCmd(),
		a.newConfigCmd(),
		a.newStatusCmd(),
		a.newCACmd(),
		a.newAgentCmd(),
		a.newHubCmd(),
	)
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
//	3 = 本次未执行（跳过）：锁争用或整批被中断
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
			fmt.Fprintf(app.ErrOut, "跳过: %s\n", logging.StripANSI(err.Error()))
			return 3
		default:
			// 带码的错误（例如 status 连不上 hub）由产生它的那层决定退哪个码；
			// 没打过码的一律按真实失败处理——分类不出来时绝不能当成成功。
			code, ok := exitcode.Of(err)
			if !ok {
				code = exitcode.Failure
			}
			// 错误文本里常嵌远端原文（ssh stderr、kubelet 日志），先剥掉 ANSI 控制码：
			// 这条路径直接写终端、不走 slog，因此不经过 logging.New 的兜底。
			fmt.Fprintf(app.ErrOut, "错误: %s\n", logging.StripANSI(err.Error()))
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
func isSkipErr(err error) bool {
	var se *skipError
	if errors.As(err, &se) {
		return true
	}
	// 兼容来自业务包的原始哨兵：即便某条路径忘了包成 skipError，也不该退成 1。
	return errors.Is(err, move.ErrNodeBusy) || errors.Is(err, move.ErrBatchBusy)
}

// usageError 表示命令行用法错误（退出码 2，区别于业务失败）。
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}

// setupNoClusters 加载配置但**不要求里面已经有集群**，只校验与集群无关的形态，
// 并沿用现有的日志级别/格式（配置、环境变量、标志都生效）。
// 两类命令用它：还没法有集群的 config init，和不依赖集群的 version。
func (a *App) setupNoClusters() error {
	cfg, err := config.Load(config.Options{Path: a.Flags.configPath, AllowEmptyClusters: true})
	if err != nil {
		return err
	}
	if a.Flags.logLevel != "" {
		cfg.LogLevel = a.Flags.logLevel
	}
	if a.Flags.logFormat != "" {
		cfg.LogFormat = a.Flags.logFormat
	}
	if err := cfg.ValidateShape(); err != nil {
		return err
	}
	a.Cfg = cfg
	a.Log = newLogger(a.ErrOut, cfg, a.Flags.quiet)
	return nil
}

// setup 加载配置、应用命令行覆盖、构造日志。
func (a *App) setup(cmd *cobra.Command) error {
	cfg, err := config.Load(config.Options{Path: a.Flags.configPath})
	if err != nil {
		return err
	}
	// 命令行 > 环境变量 > 配置文件 > 默认值
	if a.Flags.logLevel != "" {
		cfg.LogLevel = a.Flags.logLevel
	}
	if a.Flags.logFormat != "" {
		cfg.LogFormat = a.Flags.logFormat
	}
	if a.Flags.sshUser != "" {
		cfg.SSH.User = a.Flags.sshUser
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	a.Cfg = cfg
	// 日志一律走 stderr：stdout 要留给 --json 之类的机器可读输出。
	a.Log = newLogger(a.ErrOut, cfg, a.Flags.quiet)
	return nil
}

func newLogger(w io.Writer, cfg config.Config, quiet bool) *slog.Logger {
	lvl := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	if quiet {
		lvl = slog.LevelWarn
	}
	// 日志文本的清理策略（含 ANSI 颜色码剥离）统一在 logging 包里，
	// 免得每个调用点各写一遍、又各漏一处。
	return logging.New(w, cfg.LogFormat, lvl)
}

// Registry 返回集群注册表（按需构造并缓存）。
func (a *App) Registry() (*registry.Registry, error) {
	if a.reg != nil {
		return a.reg, nil
	}
	reg, err := a.Cfg.Registry()
	if err != nil {
		return nil, err
	}
	if reg.Len() == 0 {
		return nil, errors.New("未配置任何集群：先跑 `nodeferry config init <kubeconfig>...`" +
			"（配置只有一个位置：~/.nodeferry/config.yaml）")
	}
	a.reg = reg
	return reg, nil
}

// SSH 返回 SSH 客户端（按需构造并缓存）。
func (a *App) SSH() (*sshx.Client, error) {
	if a.sshClient != nil {
		return a.sshClient, nil
	}
	ctrlDir, err := controlDir()
	if err != nil {
		return nil, err
	}
	c, err := sshx.New(sshx.Config{
		User:           a.Cfg.SSH.User,
		Port:           a.Cfg.SSH.Port,
		ConnectTimeout: a.Cfg.SSH.ConnectTimeout.Std(),
		CommandTimeout: a.Cfg.SSH.CommandTimeout.Std(),
		ControlDir:     ctrlDir,
	})
	if err != nil {
		return nil, err
	}
	a.sshClient = c
	return c, nil
}

// controlDir 返回 nodeferry 私有的 SSH 连接复用目录 ~/.nodeferry/ssh（项目约定：所有相关内容都收在 ~/.nodeferry/ 下）。
// 取不到主目录就报错，不退化为无复用。
func controlDir() (string, error) {
	p, err := config.ConfigPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(p), "ssh"), nil
}
