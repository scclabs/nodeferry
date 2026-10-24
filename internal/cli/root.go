// Package cli 组装命令行界面：解析参数 → 加载配置 → 构造依赖 → 调用业务包。
//
// 分层约定：
//   - 业务包（move/audit/registry/...）不感知 cobra、不打印、不决定退出码；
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

	"github.com/scclabs/nodeferry/internal/config"
	"github.com/scclabs/nodeferry/internal/registry"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// Version 由构建时注入（Makefile 从仓库根的 VERSION 文件读取，格式固定 x.y.z）。
// 默认值 0.0.0-dev 表示"未经 Makefile 构建"：它是语义化版本允许的预发布形式，
// 而 0.0.0 永远不会是真实发布号，因此一眼就能认出这是本地 go build 的产物。
var (
	Version = "0.0.0-dev"
	Commit  = "none"
	Date    = "unknown"
)

// flags 是全局命令行参数（优先级最高）。
type flags struct {
	configPath    string
	logLevel      string
	logFormat     string
	quiet         bool
	sshUser       string
	sshIdentity   string
	knownHosts    string
	concurrency   int
	insecureHosts bool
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

// NewRootCmd 构造根命令。
func (a *App) NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "nodeferry",
		Short: "在独立 Kubernetes 集群之间摆渡计算节点（身份平移，不重装）",
		Long: `nodeferry 用于管理同一批物理 GPU 计算节点在多个独立 Kubernetes 集群之间的归属。

核心机制：节点上的集群"身份"只有有限的几处（kubelet.conf、ssl/ca.crt、客户端证书、
nginx-proxy 配置），因此跨集群迁移不需要重装组件，只需按正确顺序替换身份并重新 join。

命令：
  audit     只读巡检（注册表漂移、CA 轮换、证书到期、代理指错集群、节点双归属…）
  move      把节点搬到指定集群（自动判定它当前在哪；也可只读验收既有成员）
  registry  查看并校验集群注册表
  ssh       管理 SSH 主机密钥（严格校验，未知主机需显式 scan）
  version   版本信息

节点当前属于哪套集群由工具自动判定（依据节点上的 CA 指纹与身份文件），不需要先选命令、
也不需要先声明源集群；--from 只在你想显式锁定时才需要写。

工具不落任何台账：每一步都可安全重做，中断后重跑同一条命令即可；
观察现状用 move status，整体巡检用 audit。`,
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
	pf.StringVar(&a.Flags.configPath, "config", "", "配置文件路径（默认搜索 ./nodeferry.yaml、/etc/nodeferry/config.yaml）")
	pf.StringVar(&a.Flags.logLevel, "log-level", "", "日志级别 debug|info|warn|error（覆盖配置文件）")
	pf.StringVar(&a.Flags.logFormat, "log-format", "", "日志格式 text|json（覆盖配置文件）")
	pf.BoolVar(&a.Flags.quiet, "quiet", false, "只输出问题（WARN/FAIL）")
	pf.StringVar(&a.Flags.sshUser, "ssh-user", "", "SSH 用户（覆盖配置）")
	pf.StringVar(&a.Flags.sshIdentity, "ssh-identity", "", "SSH 私钥路径（覆盖配置）")
	pf.StringVar(&a.Flags.knownHosts, "known-hosts", "", "known_hosts 路径（覆盖配置）")
	pf.IntVar(&a.Flags.concurrency, "concurrency", 0, "并发采集/执行数（覆盖配置）")
	pf.BoolVar(&a.Flags.insecureHosts, "insecure-host-key", false,
		"关闭主机密钥校验（仅限实验环境；生产禁用）")

	root.AddCommand(
		a.newVersionCmd(),
		a.newRegistryCmd(),
		a.newSSHCmd(),
		a.newAuditCmd(),
		a.newMoveCmd(),
	)
	return root
}

// Execute 是入口：返回进程退出码。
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
		case errors.Is(err, errFindings):
			// 结论已经打印过，这里只表达退出码（便于定时任务/CI 判失败）。
			return 1
		default:
			fmt.Fprintf(app.ErrOut, "错误: %v\n", err)
			return 1
		}
	}
	return 0
}

// isUsageErr 兜底识别 cobra 生成的用法类错误（这些错误不经过 FlagErrorFunc）。
func isUsageErr(err error) bool {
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

// noArgs / minArgs 替代 cobra 自带的参数校验器：cobra 的默认错误会被当成普通失败（退出码 1），
// 而"多给了参数/少给了参数"属于用法错误，应当是 2。
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usagef("%s 不接受位置参数（收到 %q）", cmd.CommandPath(), args)
	}
	return nil
}

func minArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < n {
			return usagef("%s 至少需要 %d 个参数（用法见 %s --help）", cmd.CommandPath(), n, cmd.CommandPath())
		}
		return nil
	}
}

// usageError 表示命令行用法错误（退出码 2，区别于业务失败）。
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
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
	if a.Flags.sshIdentity != "" {
		cfg.SSH.IdentityFile = config.Expand(a.Flags.sshIdentity)
	}
	if a.Flags.knownHosts != "" {
		cfg.SSH.KnownHostsFile = config.Expand(a.Flags.knownHosts)
	}
	if a.Flags.concurrency > 0 {
		cfg.SSH.Concurrency = a.Flags.concurrency
	}
	if a.Flags.insecureHosts {
		f := false
		cfg.SSH.StrictHostKeyChecking = &f
	}
	cfg.SSH.IdentityFile = config.Expand(cfg.SSH.IdentityFile)
	cfg.SSH.KnownHostsFile = config.Expand(cfg.SSH.KnownHostsFile)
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
	opts := &slog.HandlerOptions{Level: lvl}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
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
		return nil, errors.New("未配置任何集群：请创建 nodeferry.yaml（可参考 examples/nodeferry.yaml），或用 --config 指定")
	}
	a.reg = reg
	return reg, nil
}

// SSH 返回 SSH 客户端（按需构造并缓存）。
func (a *App) SSH() (*sshx.Client, error) {
	if a.sshClient != nil {
		return a.sshClient, nil
	}
	c, err := sshx.New(sshx.Config{
		User:           a.Cfg.SSH.User,
		Port:           a.Cfg.SSH.Port,
		IdentityFile:   a.Cfg.SSH.IdentityFile,
		KnownHostsFile: a.Cfg.SSH.KnownHostsFile,
		Strict:         a.Cfg.SSH.Strict(),
		ConnectTimeout: a.Cfg.SSH.ConnectTimeout.Std(),
		CommandTimeout: a.Cfg.SSH.CommandTimeout.Std(),
	})
	if err != nil {
		return nil, err
	}
	if c.Insecure() {
		a.Log.Warn("已关闭 SSH 主机密钥校验（--insecure-host-key）：生产环境不应使用")
	}
	a.sshClient = c
	return c, nil
}
