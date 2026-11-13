// Package sshx 是节点侧动作的唯一通道（agentless）：**调用系统 ssh 命令**执行，
// 因此执行机上已有的 SSH 配置与互信就是全部凭据来源（~/.ssh/config、ssh-agent、
// known_hosts、证书、ProxyJump、主机别名都直接生效）。
//
// 工具**不管理任何信任**：不读私钥、不写 known_hosts、不改校验策略。
// SSH 互信是使用前提，没配好就立刻失败并说清怎么修（BatchMode 保证绝不交互）。
//
// 三条设计约束：
//  1. 库本身不读本地 stdin（否则会吞掉调用方的管道输入）：stdin 只透传给远端命令；
//  2. 参数逐个安全引用、永不拼接本地命令字符串（拼接会在远端被二次解析）；
//  3. 不分配 tty（-T）：脚本式调用必须有确定的行为，且不产生交互。
//
// 两种调用形态，语义必须分清：
//   - Run(argv...)：参数式。每个参数独立安全引用，调用方不要自己拼引号；
//   - RunScript(script)：脚本式。脚本原样交给远端 shell 执行（脚本是程序内嵌的可信代码）。
package sshx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/scclabs/nodeferry/internal/logging"
)

// maxErrStderr 限制错误信息里回显的 stderr 长度（否则远端脚本原文会把终端刷屏）。
const maxErrStderr = 600

// Config 是 SSH 连接参数（来自 config.SSH）。认证与主机密钥信任全部交给系统 ssh。
type Config struct {
	User           string
	Port           int
	ConnectTimeout time.Duration
	CommandTimeout time.Duration

	// ControlDir 是 nodeferry 私有的 SSH 连接复用 socket 目录（必须是绝对路径）。
	// 非空即启用 ControlMaster 复用：同一台主机的多次操作只做一次认证，避免大并发时的未认证连接风暴。
	// 留空则不启用复用。不写全局 ~/.ssh/config，因此不影响人工 ssh。
	ControlDir string

	// SSHPath 覆盖 ssh 可执行文件路径，留空则用 PATH 里的 ssh（测试用）。
	SSHPath string
}

// Result 是一次远程执行的完整记录：标准输出、标准错误、退出码、耗时。
// stderr 永不丢弃（曾把整个脚本的 fd2 重定向到 /dev/null，导致"该报错时不报错"）。
type Result struct {
	Host     string
	Desc     string
	Argv     []string
	Stdout   string
	Stderr   string
	ExitCode int
	Duration time.Duration
}

// ExitError 表示"命令跑到了，但退出码非 0"，用于区别于传输失败（连不上/认证失败）。
type ExitError struct {
	Host   string
	Desc   string
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	msg := fmt.Sprintf("命令在 %s 上以退出码 %d 结束: %s", e.Host, e.Code, e.Desc)
	// stderr 是远端原文，可能带 ANSI 颜色码（远端脚本/命令在 TTY 判断上并不总是可靠）。
	// 错误信息最终是人看的，这里先剥掉控制码，避免日志与终端里出现 "\x1b[31m" 乱码。
	if s := strings.TrimSpace(logging.StripANSI(e.Stderr)); s != "" {
		msg += "\n  stderr: " + truncate(s, maxErrStderr)
	}
	return msg
}

// IsExitError 判断错误是否来自远程命令的非 0 退出码。
func IsExitError(err error) bool {
	var ee *ExitError
	return errors.As(err, &ee)
}

// sshExitTransport 是 ssh 自身失败时的退出码（连不上、认证失败、主机密钥不受信任…）。
const sshExitTransport = 255

// Client 调用系统 ssh 执行远端命令（无状态，可并发复用）。
type Client struct {
	cfg     Config
	sshPath string
}

// New 定位系统 ssh 并准备参数。不读取任何密钥或 known_hosts。
//
// User 留空、Port 为 0 都是合法输入，含义是"不传 -l/-p"，由执行机自己的 ~/.ssh/config
// 决定连谁——工具只是调用系统 ssh，就不该替它规定用户名与端口。
func New(cfg Config) (*Client, error) {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 8 * time.Second
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 60 * time.Second
	}
	path := cfg.SSHPath
	if path == "" {
		found, err := exec.LookPath("ssh")
		if err != nil {
			return nil, errors.New("找不到系统 ssh 命令：nodeferry 复用执行机已有的 SSH 互信，不自行管理密钥")
		}
		path = found
	}
	if cfg.ControlDir != "" {
		if !filepath.IsAbs(cfg.ControlDir) {
			return nil, fmt.Errorf("ControlDir %q 必须是绝对路径", cfg.ControlDir)
		}
		// 目录仅对执行用户可访问：socket 等同于已认证会话的入口。
		if err := os.MkdirAll(cfg.ControlDir, 0o700); err != nil {
			return nil, fmt.Errorf("创建 SSH 连接复用目录 %s 失败: %w", cfg.ControlDir, err)
		}
		if err := os.Chmod(cfg.ControlDir, 0o700); err != nil {
			return nil, fmt.Errorf("设置 SSH 连接复用目录权限失败: %w", err)
		}
	}
	return &Client{cfg: cfg, sshPath: path}, nil
}

// killProcessGroup 杀掉整个进程组（负号 = 进程组）。
//
// 子进程经 Setpgid 自成一组，因此既覆盖它派生的所有后代，也不会误伤本进程或调用方的其他子进程。
// 拿不到组号（进程已退出、被回收）时退回"杀直接子进程"，行为不比从前差。
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil || pgid != cmd.Process.Pid {
		_ = cmd.Process.Kill()
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

// CommandTimeout 返回单条命令的默认超时。
func (c *Client) CommandTimeout() time.Duration { return c.cfg.CommandTimeout }

// command 描述一次远程执行：参数式或脚本式，二者互斥。
type command struct {
	argv   []string
	script string
}

func (cmd command) describe() string {
	if cmd.script != "" {
		return fmt.Sprintf("<内嵌脚本 %d 字节>", len(cmd.script))
	}
	return strings.Join(cmd.argv, " ")
}

// remoteCommand 返回交给远端 shell 解析的那一个参数。
//
// 参数式用 ShellCmd 逐参引用；脚本式原样传递（ssh 会把远端命令拼成一行交给远端 shell，
// 因此整段脚本作为一个参数发送即可）。
func (cmd command) remoteCommand() string {
	if cmd.script != "" {
		return cmd.script
	}
	return ShellCmd(cmd.argv)
}

// argv 组装系统 ssh 的参数。
//
// 加三类选项：绝不交互（BatchMode）、连接超时，以及连接复用（仅当 ControlDir 非空）。
// **不碰**主机密钥校验策略；复用 socket 放在 nodeferry 自己的目录下，不写全局 ~/.ssh/config。
func (c *Client) argv(host string, cmd command) []string {
	secs := int(c.cfg.ConnectTimeout / time.Second)
	if secs < 1 {
		secs = 1
	}
	args := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=" + strconv.Itoa(secs),
	}
	if c.cfg.Port != 0 {
		args = append(args, "-p", strconv.Itoa(c.cfg.Port))
	}
	if c.cfg.User != "" {
		args = append(args, "-l", c.cfg.User)
	}
	if c.cfg.ControlDir != "" {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPath="+filepath.Join(c.cfg.ControlDir, "%C"),
			"-o", "ControlPersist=60s",
		)
	}
	return append(args, "--", host, cmd.remoteCommand())
}

// Run 在 host 上执行 argv（逐参安全引用，不经本地 shell）。
func (c *Client) Run(ctx context.Context, host string, argv ...string) (Result, error) {
	return c.exec(ctx, host, nil, command{argv: argv}, 0)
}

// RunArgs 与 Run 相同，便于把可变参数切片直接传入。
func (c *Client) RunArgs(ctx context.Context, host string, argv []string) (Result, error) {
	return c.exec(ctx, host, nil, command{argv: argv}, 0)
}

// RunScript 在 host 上执行一段 shell 脚本（原样发送；脚本必须来自程序内嵌的常量）。
func (c *Client) RunScript(ctx context.Context, host, script string) (Result, error) {
	return c.exec(ctx, host, nil, command{script: script}, 0)
}

// RunScriptStdin 执行脚本并把 stdin 内容喂给它（用于 tar 推送等，替代 scp）。
func (c *Client) RunScriptStdin(ctx context.Context, host string, stdin io.Reader, timeout time.Duration, script string) (Result, error) {
	return c.exec(ctx, host, stdin, command{script: script}, timeout)
}

// Probe 只测试连通性与认证。
func (c *Client) Probe(ctx context.Context, host string) error {
	_, err := c.Run(ctx, host, "true")
	return err
}

func (c *Client) exec(ctx context.Context, host string, stdin io.Reader, cmd command, timeout time.Duration) (Result, error) {
	if len(cmd.argv) == 0 && cmd.script == "" {
		return Result{Host: host}, errors.New("sshx: 空命令")
	}
	if timeout <= 0 {
		timeout = c.cfg.CommandTimeout
	}
	res := Result{Host: host, Desc: cmd.describe(), Argv: cmd.argv}
	start := time.Now()

	// 命令超时 + 上游取消，二者取先到者。
	//
	// 注意：`exec.CommandContext` 只杀**直接子进程**。它若派生了继承 stdout/stderr 的后代，
	// 管道就要等最后一个后代退出才关闭，`Wait` 会被一起拖住——"超时"就成了空话
	// （Linux 上 `sh` 不会 exec 脚本里最后一条命令，这一差别会在 CI 上显形：超时设了 200ms，
	// 却被 `sleep 5` 的后代拖满 5s）。因此把子进程放进**独立进程组**，超时/取消时杀整组。
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	proc := exec.CommandContext(runCtx, c.sshPath, c.argv(host, cmd)...)
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if stdin != nil {
		proc.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	proc.Stdout, proc.Stderr = &stdout, &stderr

	if err := proc.Start(); err != nil {
		// 预算在 ssh 启动完成前就用光了：这时 Start 返回的是 context.DeadlineExceeded。
		// 报成“启动 ssh 失败”会把“时间不够”说成“命令/ssh 有问题”，排查方向直接被带偏
		// （超时预算比一次 fork/exec 还短时可稳定复现）。
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return res, fmt.Errorf("命令在 %s 上超时（%s，ssh 尚未启动完成）: %s", host, timeout, res.Desc)
		}
		return res, fmt.Errorf("启动 ssh 失败（%s）: %w", c.sshPath, err)
	}
	// 看门狗：只负责"到点杀整组"，正常退出时它什么都不做。
	watchDone := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			killProcessGroup(proc)
		case <-watchDone:
		}
	}()
	err := proc.Wait()
	close(watchDone)
	res.Stdout, res.Stderr = stdout.String(), stderr.String()
	res.Duration = time.Since(start)

	switch {
	case err == nil:
		return res, nil
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return res, fmt.Errorf("命令在 %s 上超时（%s）: %s", host, timeout, res.Desc)
	case ctx.Err() != nil:
		return res, ctx.Err()
	}

	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return res, fmt.Errorf("在 %s 上执行失败（%s）: %w", host, res.Desc, err)
	}
	res.ExitCode = ee.ExitCode()
	if res.ExitCode == sshExitTransport {
		// 255 是 ssh 自己的失败（连不上/认证失败/主机密钥不受信任），不是远端命令的结论。
		// 给出"下一步怎么做"，并保留 ssh 的 stderr（它才是真正的原因）。
		stderr := strings.TrimSpace(logging.StripANSI(res.Stderr))
		msg := fmt.Sprintf("连接 %s 失败：%s", host, transportHint(host, stderr))
		if stderr != "" {
			msg += "\n  stderr: " + truncate(stderr, maxErrStderr)
		}
		return res, errors.New(msg)
	}
	return res, &ExitError{Host: host, Desc: res.Desc, Code: res.ExitCode, Stderr: res.Stderr}
}

// transportHint 把 ssh 的常见失败翻译成"下一步该做什么"。
//
// 这一步只做事后解释，工具不去修：SSH 互信是使用前提（执行机的密钥/agent、known_hosts、
// ~/.ssh/config 都是现成的），配置工作应该由既有的运维流程一次做好。
func transportHint(host, stderr string) string {
	s := strings.ToLower(stderr)
	switch {
	case strings.Contains(s, "host key verification failed"),
		strings.Contains(s, "remote host identification has changed"):
		return "主机密钥不在执行机的 known_hosts 里或已变化：先人工 ssh " + host +
			" 核对指纹并记录（或按你们的运维流程刷新），本工具不管理 known_hosts"
	case strings.Contains(s, "permission denied"), strings.Contains(s, "no supported authentication"):
		return "免密登录不可用：确认执行机到 " + host + " 的 SSH 互信（密钥或 ssh-agent）已就绪"
	case strings.Contains(s, "connection refused"):
		return host + " 的 SSH 端口未监听（确认端口与 sshd 状态）"
	case strings.Contains(s, "no route to host"), strings.Contains(s, "connection timed out"):
		return host + " 网络不可达"
	case strings.Contains(s, "could not resolve hostname"):
		return "无法解析主机名 " + host
	}
	return "ssh 自身失败（退出码 255）"
}

// ShellCmd 把 argv 拼成远程 shell 可执行的单行命令：每个参数独立引用，
// 参数里的引号/空格/通配符/中文都不会被远程 shell 二次解释。
func ShellCmd(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = ShellQuote(a)
	}
	return strings.Join(parts, " ")
}

// ShellQuote 使用单引号引用；单引号本身用 '\” 转义。
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\r\"'\\$`&|;<>()*?[]{}#~!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…（已截断）"
}
