package lifecycle

// `service`：服务与日志。它管**两种机器**（设计稿 §3、契约 §2）：
//
//   - 不给 --node / --in = 本机 hub：直接 systemctl / journalctl，不经 SSH（cli 用 internal/systemd 执行）；
//   - 给了 = 节点上的 agent：经 SSH 调节点本机的 `agent service --local --action …`
//     （本文件的下半部分）。远程命令仍然只由 nodeferry 自己的子命令拼成——
//     "不接受任意远程命令"这条纪律不允许在节点上跑裸 systemctl。
//
// 输出就是交付物：`status` 的原文与 `logs` 的日志行是操作者要看的全部内容，因此这里**不做**加工，
// 只把"哪台失败、为什么"记进结论。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/systemd"
)

// 三个动作名（契约 §4 的 action 取值后缀：service-status / service-restart / service-logs）。
const (
	ServiceStatus  = "status"
	ServiceRestart = "restart"
	ServiceLogs    = "logs"
)

// ServiceOptions 是节点本机服务动作的输入。
type ServiceOptions struct {
	// Action 取 ServiceStatus / ServiceRestart / ServiceLogs。
	Action string
	// Lines 只对 logs 有意义（<=0 用默认行数）。
	Lines int
	// Wait 是 restart 等"真的起来"的最长时间（<=0 用默认值）。
	//
	// 可调是有原因的：慢机器上单元起来要十几秒，而体检/自动化不该因为等得不够就说"没起来"。
	Wait time.Duration
	// Unit 覆盖单元名（测试与"查别的单元"用）；空 = 节点上的 agent 单元。
	Unit string
	// LogFile 是 logs 动作读取的运行日志文件（当天的 <role>-YYYY-MM-DD.log）。
	// 空 = 不读文件，直接用 journal（仅 agent 远程路径与单测使用）。
	LogFile string
	Runner  Runner
}

// serviceLogsLocal 取服务日志。
//
// 日常主出口是 <logs>/<role>-YYYY-MM-DD.log（运维统一看的那个目录），所以优先读它的尾部；
// 文件不存在（服务从未成功启动过）时退回 journal——那正是此时唯一有内容的地方（启动失败的 systemd 报错）。
// 两种来源都会在输出前标明，避免运维误以为日志是空的。
func serviceLogsLocal(ctx context.Context, run Runner, unit string, lines int, logFile string) (string, error) {
	if lines <= 0 {
		lines = 50
	}
	if logFile != "" {
		out, err := run.Run(ctx, systemd.TailFile(logFile, lines))
		if err == nil && strings.TrimSpace(out) != "" {
			return fmt.Sprintf("# 来源：%s（最近 %d 行）\n%s", logFile, lines, strings.TrimSpace(out)), nil
		}
	}
	out, err := run.Run(ctx, systemd.Journal(unit, lines))
	if err != nil {
		return out, fmt.Errorf("取 %s 的日志失败（日志文件与 journalctl 都读不到）: %w", unit, err)
	}
	if strings.TrimSpace(out) == "" {
		return "（既没有运行日志文件，journal 里也没有这个单元的输出）", nil
	}
	return fmt.Sprintf("# 来源：journal（%s，最近 %d 行；运行日志文件尚不存在）\n%s", unit, lines, strings.TrimSpace(out)), nil
}

// AgentServiceLocal 在**本机**执行服务动作，返回要给人看的输出。
func AgentServiceLocal(ctx context.Context, opts ServiceOptions) (string, error) {
	run := opts.Runner
	if run == nil {
		run = LocalRunner{}
	}
	unit := strings.TrimSpace(opts.Unit)
	if unit == "" {
		unit = systemd.AgentUnit
	}
	switch opts.Action {
	case ServiceStatus:
		return serviceStatusLocal(ctx, run, unit)
	case ServiceRestart:
		return serviceRestartLocal(ctx, run, unit, opts.Wait)
	case ServiceLogs:
		return serviceLogsLocal(ctx, run, unit, opts.Lines, opts.LogFile)
	default:
		return "", fmt.Errorf("不认识的服务动作 %q（只认 %s / %s / %s）", opts.Action, ServiceStatus, ServiceRestart, ServiceLogs)
	}
}

// serviceStatusLocal 打印单元现状。
//
// `systemctl status` 对**没在跑**的单元退 3、对**不存在**的单元退 4——前者那一段输出正是我们要的
// 东西（为什么没起来），所以不能把非零退出当成"命令失败"。这正是 status 与 restart 的区别：
// 一个在报告现状（现状不好也是成功回答），一个在改变现状（没改成就是失败）。
func serviceStatusLocal(ctx context.Context, run Runner, unit string) (string, error) {
	out, err := run.Run(ctx, systemd.Status(unit))
	if err != nil {
		switch exitCode(err) {
		case 4:
			return "", fmt.Errorf("这台机器上没有 %s：它还没装（执行机上跑 `agent install --node <地址>`）", unit)
		case 3:
			// inactive：把输出原样带出去，并在头上写清"没在跑"。
		default:
			return out, fmt.Errorf("查 %s 的状态失败: %w", unit, err)
		}
	}
	active := "inactive"
	if isActive(ctx, run, unit) {
		active = "active"
	}
	enabled := "disabled"
	if isEnabled(ctx, run, unit) {
		enabled = "enabled"
	}
	head := fmt.Sprintf("单元 %s：%s / %s", unit, active, enabled)
	if body := strings.TrimSpace(out); body != "" {
		return head + "\n" + body, nil
	}
	return head, nil
}

// serviceRestartLocal 重启并**等它真的起来**。
//
// 只报"restart 命令返回 0"是不够的：单元起不来时 systemctl 也会返回 0（它只是提交了一次重启），
// 而那正是运维最需要知道的情况。
func serviceRestartLocal(ctx context.Context, run Runner, unit string, wait time.Duration) (string, error) {
	out, err := run.Run(ctx, systemd.Restart(unit))
	if err != nil {
		if exitCode(err) == 4 {
			return "", fmt.Errorf("这台机器上没有 %s：它还没装（执行机上跑 `agent install --node <地址>`）", unit)
		}
		return out, fmt.Errorf("重启 %s 失败: %w", unit, err)
	}
	if waitActive(ctx, run, unit, wait) {
		return fmt.Sprintf("已重启 %s：现在 active", unit), nil
	}
	// 起来没成功：把 journalctl 的尾巴带上，否则操作者还得再跑一条命令才能看到原因。
	tail, _ := run.Run(ctx, systemd.Journal(unit, 20))
	msg := fmt.Sprintf("重启 %s 后它没有变成 active：它起来了但没活下来（配置或 socket 有问题），最近日志见下", unit)
	if strings.TrimSpace(tail) != "" {
		return fmt.Sprintf("%s：\n%s", msg, strings.TrimSpace(tail)), errors.New(msg)
	}
	return "", errors.New(msg)
}

// isEnabled 报单元是否开机自启。
//
// `systemctl is-enabled` 对 disabled 的单元**退非零**（那只是它的回答方式），因此这里
// 不能把 error 当失败：答案就是"没自启"。
func isEnabled(ctx context.Context, run Runner, unit string) bool {
	out, err := run.Run(ctx, systemd.IsEnabled(unit))
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "enabled"
}

// waitActive 轮询到单元 active（最多 wait，<=0 用默认值）。
func waitActive(ctx context.Context, run Runner, unit string, wait time.Duration) bool {
	if wait <= 0 {
		wait = servicePollTimeout
	}
	deadline := time.Now().Add(wait)
	for {
		if isActive(ctx, run, unit) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// exitCode 取一条失败命令的退出码（拿不到时返回 -1）。
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// ---------------------------------------------------------------------------
// 执行机侧

// ServiceNodeResult 是一台节点的服务动作结果。
type ServiceNodeResult struct {
	Host string
	// Output 是节点上那条命令的原文（status 的正文、日志行）——这就是交付物。
	Output string
	Err    error
	// Unreachable：SSH 不可达（这台机器没有被碰过）。
	Unreachable bool
	Started     time.Time
	Finished    time.Time
}

// ServiceResult 是一批节点的服务动作结果。
type ServiceResult struct {
	Target string
	Action string
	Nodes  []ServiceNodeResult
}

// Failed 报告有没有节点真的失败。
func (r *ServiceResult) Failed() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Err != nil {
			return true
		}
	}
	return false
}

// Unreachable 报告有没有"连不上"的节点。
func (r *ServiceResult) Unreachable() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Unreachable {
			return true
		}
	}
	return false
}

// ServiceRunOptions 是执行机侧服务动作的输入。
type ServiceRunOptions struct {
	Targets    []string
	Action     string
	Lines      int
	SSH        SSHOptions
	OpenNode   func(host string) NodeSession
	NodeBinary string
	Log        *slog.Logger
}

// AgentService 逐台在**节点本机**执行服务动作，并把输出带回来。
func AgentService(ctx context.Context, opts ServiceRunOptions) (*ServiceResult, error) {
	if len(opts.Targets) == 0 {
		return nil, errors.New("service 需要至少一个 --node 或 --in <集群>（都不给就是本机 hub）")
	}
	switch opts.Action {
	case ServiceStatus, ServiceRestart, ServiceLogs:
	default:
		return nil, fmt.Errorf("不认识的服务动作 %q（只认 %s / %s / %s）", opts.Action, ServiceStatus, ServiceRestart, ServiceLogs)
	}
	sshOpts := opts.SSH
	for _, t := range opts.Targets {
		if err := sshOpts.Validate(t); err != nil {
			return nil, err
		}
	}
	open := opts.OpenNode
	if open == nil {
		open = func(host string) NodeSession { return NewSSHSession(host, sshOpts) }
	}
	bin := strings.TrimSpace(opts.NodeBinary)
	if bin == "" {
		bin = nodeBinaryPath()
	}
	remote := []string{bin, "agent", "service", "--local", "--action", opts.Action}
	if opts.Action == ServiceLogs && opts.Lines > 0 {
		remote = append(remote, "--lines", fmt.Sprint(opts.Lines))
	}
	res := &ServiceResult{Target: hostnameOr("(未知主机)"), Action: opts.Action}
	for _, t := range opts.Targets {
		host := strings.TrimSpace(t)
		n := ServiceNodeResult{Host: host, Started: time.Now()}
		out, err := open(host).Run(ctx, remote)
		n.Finished = time.Now()
		n.Output = out
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
		}
		res.Nodes = append(res.Nodes, n)
	}
	return res, nil
}
