package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
)

// 设计稿 §7.1：生命周期通道**调系统 `ssh` / `scp`**，不引入 Go 侧 SSH 库。
//
// 为什么值得写这么长一段注释：这是本期唯一一处"把命令发到另一台机器上跑"的代码，
// 也是全仓唯一重新引入 SSH 的地方。它的安全边界不靠"参数是可信的"这种假设，而靠三件事——
//   1. argv 是**拼出来的**：没有 shell，没有字符串插入，远端看不到任何一条我们没写死的形态；
//   2. 远端命令只有白名单几种：`<推上去的二进制> agent …`、`rm -f <已校验路径>`；
//   3. 失败分类是显式的：连不上（OpenSSH 退出码 255）与节点上执行失败是两件不同的事，
//      前者没碰过机器（退 5，重跑即可），后者可能已经动过节点（退 1）。

// SSH 相关的默认值与固定选项。
const (
	// DefaultSSHUser 是生命周期命令的默认登录用户（设计稿 §3：默认 root）。
	DefaultSSHUser = "root"
	// DefaultSSHConnectTimeout 是建连超时。要有上限：一台关机的机器会让 ssh 挂在那里等 TCP 超时，
	// 而批量安装是串行的——一台挂住等于整批看起来"卡死了"。
	DefaultSSHConnectTimeout = 10 * time.Second
	// sshUnreachableCode 是 OpenSSH 自己报"连不上"时的退出码（约定 255：连接失败、认证失败、
	// 主机 key 变了都算）。节点上那条命令的退出码不可能撞上它——1 是我们自己的失败码，
	// 而 255 是 shell 保留的"命令找不到"之外的东西，OpenSSH 把它留给了自己。
	sshUnreachableCode = 255
)

// SSHOptions 是传给系统 ssh/scp 的连接参数（设计稿 §7.1 的 `--ssh-user` / `--ssh-port` / `--ssh-key`）。
//
// 没有值的项就**不传**：key 与跳板机、`~/.ssh/config` 里的别名都留给系统 ssh 自己解析——
// 这正是选系统 ssh 而不是 Go 库的理由，任何"我们替你决定"的默认值都会削弱它。
type SSHOptions struct {
	User    string
	Port    int
	Key     string
	Timeout time.Duration
	// Binary / SCP 是可执行文件路径，空 = 用 PATH 里的 `ssh` / `scp`。
	// 可替换是为了单测：CI 里没有可连的节点，也不该为了跑单测去起一个 sshd。
	Binary string
	SCP    string
}

func (o SSHOptions) user() string {
	if u := strings.TrimSpace(o.User); u != "" {
		return u
	}
	return DefaultSSHUser
}

func (o SSHOptions) sshBin() string {
	if o.Binary != "" {
		return o.Binary
	}
	return "ssh"
}

func (o SSHOptions) scpBin() string {
	if o.SCP != "" {
		return o.SCP
	}
	return "scp"
}

func (o SSHOptions) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return DefaultSSHConnectTimeout
}

// fixedOptions 是**每条** ssh/scp 都带的固定选项（设计稿 §7.1）。
//
// BatchMode=yes：远端没有 TTY，密码/口令提示会把命令永久挂住；必须"失败得干脆"。
// StrictHostKeyChecking=accept-new：首次连接的 key 记住，**变了立刻拒绝**——不静默接受换过的 key。
func fixedOptions() []string {
	return []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}
}

// Validate 校验连接参数里会进 argv 的三个值。
//
// 为什么连"以 - 开头"都要拦：ssh 的 host 位置在 `--` 之后是安全的，但把
// `--node -oProxyCommand=…` 这种东西当成主机名传下去，一旦哪天有人挪动了参数顺序，
// 它就变成了一个远程代码执行入口。拦在这里，代价是一句错误信息。
func (o SSHOptions) Validate(host string) error {
	h := strings.TrimSpace(host)
	switch {
	case h == "":
		return errors.New("node address is empty: --node must be the node hostname or IP (an alias from ~/.ssh/config is also fine)")
	case strings.HasPrefix(h, "-"):
		return fmt.Errorf("node address %q starts with -: ssh would treat it as an option; refusing to run", host)
	case strings.ContainsAny(h, " \t\r\n"):
		return fmt.Errorf("node address %q contains whitespace: not allowed as an ssh hostname argument", host)
	}
	if u := strings.TrimSpace(o.User); u != "" {
		switch {
		case strings.HasPrefix(u, "-"):
			return fmt.Errorf("SSH user %q starts with -: refusing to run", o.User)
		case strings.ContainsAny(u, " \t\r\n@:"):
			return fmt.Errorf("SSH user %q contains whitespace or @ / : : not allowed as an ssh username argument", o.User)
		}
	}
	if o.Port < 0 || o.Port > 65535 {
		return fmt.Errorf("SSH port %d is not in 1–65535", o.Port)
	}
	return nil
}

// SSHArgv 拼一条 ssh 命令。导出是为了让单测直接钉住 argv 的构成（安全判据值得单独一条测试）。
//
// 形状固定为：ssh <固定选项> [-p 端口] [-i key] -l <用户> -- <主机> <远端 argv…>。
// `--` 之后的一切都只是参数，不再可能是 ssh 自己的选项——这是"远端命令只由白名单拼成"的第一道闸。
func SSHArgv(host string, o SSHOptions, remote ...string) []string {
	argv := append([]string{o.sshBin()}, fixedOptions()...)
	// ConnectTimeout 以秒为单位（ssh 只认整数秒）。不足一秒按 1 秒算：
	// 否则一个 500ms 的配置会被截断成 ConnectTimeout=0，而 0 在 ssh 里是"不超时"——
	// 恰好把"我设了超时"变成"永远不会超时"。
	secs := int(o.timeout().Seconds())
	if secs < 1 {
		secs = 1
	}
	argv = append(argv, "-o", "ConnectTimeout="+strconv.Itoa(secs))
	if o.Port > 0 {
		argv = append(argv, "-p", strconv.Itoa(o.Port))
	}
	if key := strings.TrimSpace(o.Key); key != "" {
		argv = append(argv, "-i", key)
	}
	argv = append(argv, "-l", o.user(), "--", strings.TrimSpace(host))
	return append(argv, remote...)
}

// SCPArgv 拼一条 scp 命令（推送方向：本机 → 节点）。
//
// 注意 scp 的端口是 `-P`（大写），与 ssh 的 `-p` 不同——这两个写反了不会报错，
// 只会静默用 22 端口，然后在"为什么连不上"上耗掉半小时。
//
// 参数中最后两项是（本机路径, 目标）——目标形如 `user@host:path`，用 remoteArg 拼。
// 拆成两个函数而不是在这里自己拼：目标字符串里既有用户又有路径，两个地方各拼一次，
// 早晚会有人只改了其中一处。
func SCPArgv(local, target string, o SSHOptions) []string {
	argv := append([]string{o.scpBin()}, fixedOptions()...)
	if o.Port > 0 {
		argv = append(argv, "-P", strconv.Itoa(o.Port))
	}
	if key := strings.TrimSpace(o.Key); key != "" {
		argv = append(argv, "-i", key)
	}
	return append(argv, "--", local, target)
}

// shellQuote 把 s 变成一个 POSIX sh 的单词，供拼进远端命令字符串。
//
// ssh 不替我们转义：它把远端 argv 用空格拼起来，远端 shell 再去解释。安全字符集
// [A-Za-z0-9_@%+=:,./-] 原样返回（对它们恒等，所以既有的 argv 不变）；其余整体放进单引号，
// 串内的单引号按函数体内的注释转义。空串返回 ”，否则它会从 argv 里消失。
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for i := 0; i < len(s); i++ {
		if !isShellSafeByte(s[i]) {
			// 串内的单引号写成 '\''：闭合、写一个转义的单引号、再打开，三段拼接。
			// （注意：文档注释里的 '' 会被 gofmt 改成排版引号，所以示例放在这里。）
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// validScpRemotePath 判断 scp 的远端路径是否全部落在安全字符集内（与 isShellSafeByte 同一集合）。
func validScpRemotePath(p string) bool {
	for i := 0; i < len(p); i++ {
		if !isShellSafeByte(p[i]) {
			return false
		}
	}
	return true
}

func isShellSafeByte(c byte) bool {
	switch {
	case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte("_@%+=:,./-", c) >= 0
}

// remoteArg 拼一个 scp 目标：`user@host:path`。
func remoteArg(host, path string, o SSHOptions) string {
	return o.user() + "@" + strings.TrimSpace(host) + ":" + path
}

// joinOut 把两路输出拼成一段给人看的文本（只用在错误里）。
func joinOut(stdout, stderr string) string {
	switch {
	case stdout == "":
		return stderr
	case stderr == "":
		return stdout
	default:
		return stdout + "\n" + stderr
	}
}

// NodeSession 是"在一台节点上做事"的接缝：跑一条白名单命令、把二进制推上去。
//
// 为什么要 Push 而不是"让远端自己去取"：节点侧只有出站能力（业务面就是按这个前提设计的），
// 安装期也不该要求节点能访问执行机以外的任何东西。
type NodeSession interface {
	Runner
	StdinRunner
	// Push 把本机文件推到节点的指定路径（内容与权限由实现保证；执行机侧会再核对 sha256）。
	Push(ctx context.Context, local, remote string) error
}

// SSHSession 是用系统 ssh/scp 实现的 NodeSession。
type SSHSession struct {
	Host string
	SSHOptions
}

// NewSSHSession 建一条到 host 的 SSH 会话。
func NewSSHSession(host string, o SSHOptions) *SSHSession {
	return &SSHSession{Host: strings.TrimSpace(host), SSHOptions: o}
}

// Run 在节点上执行一条白名单命令。
func (s *SSHSession) Run(ctx context.Context, argv []string) (string, error) {
	return s.run(ctx, argv, nil)
}

// RunStdin 同上，并把 stdin 交给远端命令。
func (s *SSHSession) RunStdin(ctx context.Context, argv []string, stdin []byte) (string, error) {
	return s.run(ctx, argv, stdin)
}

func (s *SSHSession) run(ctx context.Context, argv []string, stdin []byte) (string, error) {
	if err := s.SSHOptions.Validate(s.Host); err != nil {
		return "", err
	}
	if len(argv) == 0 {
		return "", errors.New("remote command is empty: argv needs at least one element")
	}
	// 只把 stdout 当作这条命令的返回值：节点本机的数据（kv / JSON）都在 stdout，
	// 人读文本在 stderr（见 execOutSplit 的说明）。两条流合并会让所有解析器读到人话。
	stdout, stderr, err := execOutSplit(ctx, SSHArgv(s.Host, s.SSHOptions, argv...), stdin)
	if err == nil {
		return stdout, nil
	}
	full := commandError(SSHArgv(s.Host, s.SSHOptions, argv...), joinOut(stdout, stderr), err)
	if isUnreachable(err) {
		return stdout, exitcode.Wrap(exitcode.NodeUnreachable, fmt.Errorf(
			"cannot reach node %s (SSH connection or authentication failed): this machine was not touched; fix the network, key or known_hosts, then rerun. original error: %w",
			s.Host, err))
	}
	return stdout, full
}

// Push 把本机文件推到节点。
//
// 不用 `-p`：那会连源文件的模式一起带过去，而推上去的东西里有一份是入网凭据——
// 凭据走 stdin 给二进制（见 NodeSession），不落节点磁盘，因此这里只推二进制。
//
// remote 只能含安全字符集：scp 目标是 `user@host:path` 整体，不能像远端命令那样加引号，
// 所以这里拒绝，而不是转义。
func (s *SSHSession) Push(ctx context.Context, local, remote string) error {
	if err := s.SSHOptions.Validate(s.Host); err != nil {
		return err
	}
	if !validScpRemotePath(remote) {
		return fmt.Errorf("remote path %q has characters outside the safe set (letters, digits, and _@%%+=:,./-): refusing to push", remote)
	}
	argv := SCPArgv(local, remoteArg(s.Host, remote, s.SSHOptions), s.SSHOptions)
	// 推送成功的输出是进度条（`\r` 刷新的那一行），不进错误、也不进报告（见下）。
	stdout, stderr, err := execOutSplit(ctx, argv, nil)
	if err != nil {
		if isUnreachable(err) {
			return exitcode.Wrap(exitcode.NodeUnreachable, fmt.Errorf(
				"cannot reach node %s (SSH connection or authentication failed): this machine was not touched; rerun. original error: %w", s.Host, err))
		}
		return commandError(argv, joinOut(stdout, stderr), err)
	}
	return nil
}

// isUnreachable 判断一次 ssh/scp 失败是不是"根本没连上"。
func isUnreachable(err error) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode() == sshUnreachableCode
	}
	return false
}
