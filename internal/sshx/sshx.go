// Package sshx 是节点侧动作的唯一通道（agentless）。
//
// 为什么不用 bash + ssh 命令：bash 版踩过的三个坑在这里从设计上消失——
//  1. ssh 会吞掉自己的 stdin（while read 循环只跑第一个节点）→ 库不会读本地 stdin；
//  2. 拼命令字符串会丢引号（jsonpath 被二次解析成空结果）→ 参数逐个安全引用，永不拼接；
//  3. 关闭主机密钥校验（StrictHostKeyChecking=no）在生产是 MITM 面 → 默认严格校验，
//     未知主机键时明确要求先 `nodeferry ssh scan`，而不是静默放行。
//
// 两种调用形态，语义必须分清：
//   - Run(argv...)：参数式。每个参数独立安全引用，调用方不要自己拼引号；
//   - RunScript(script)：脚本式。脚本原样交给远端 shell 执行（脚本是程序内嵌的可信代码）。
//     把脚本当参数去引用会变成"执行一个名字很长的文件"，远端报 127（真实踩过）。
package sshx

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// maxErrStderr 限制错误信息里回显的 stderr 长度（否则远端脚本原文会把终端刷屏）。
const maxErrStderr = 600

// Config 是 SSH 连接参数（来自 config.SSH）。
type Config struct {
	User           string
	Port           int
	IdentityFile   string
	KnownHostsFile string
	Strict         bool
	ConnectTimeout time.Duration
	CommandTimeout time.Duration
}

// Result 是一次远程执行的完整记录：标准输出、标准错误、退出码、耗时。
// stderr 永不丢弃（bash 版曾把整个脚本的 fd2 重定向到 /dev/null，导致"该报错时不报错"）。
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
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += "\n  stderr: " + truncate(s, maxErrStderr)
	}
	return msg
}

// IsExitError 判断错误是否来自远程命令的非 0 退出码。
func IsExitError(err error) bool {
	var ee *ExitError
	return errors.As(err, &ee)
}

// Client 复用一个签名密钥与一份 known_hosts。
type Client struct {
	cfg      Config
	signer   ssh.Signer
	hostKey  ssh.HostKeyCallback
	insecure bool
}

// New 载入私钥与 known_hosts。
func New(cfg Config) (*Client, error) {
	if cfg.User == "" {
		return nil, errors.New("sshx: user 不能为空")
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 8 * time.Second
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 60 * time.Second
	}
	data, err := os.ReadFile(cfg.IdentityFile)
	if err != nil {
		return nil, fmt.Errorf("读取 SSH 私钥 %s: %w", cfg.IdentityFile, err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("解析 SSH 私钥 %s（是否加密？请用 ssh-agent）: %w", cfg.IdentityFile, err)
	}
	c := &Client{cfg: cfg, signer: signer}
	if cfg.Strict {
		if cfg.KnownHostsFile == "" {
			return nil, errors.New("启用了严格主机密钥校验但未配置 knownHostsFile")
		}
		// known_hosts 不存在时自动创建空文件：首次使用时所有主机会被判定为"未知"，
		// 报错信息会引导用户执行 `nodeferry ssh scan`，而不是在这里因文件缺失而失败。
		if err := ensureFile(cfg.KnownHostsFile); err != nil {
			return nil, err
		}
		cb, err := knownhosts.New(cfg.KnownHostsFile)
		if err != nil {
			return nil, fmt.Errorf("加载 known_hosts %s: %w（可先执行 nodeferry ssh scan）", cfg.KnownHostsFile, err)
		}
		// 包一层热重载：`ssh scan --clusters` 会在同一次运行里陆续追加密钥，
		// 若沿用 knownhosts.New 一次性解析的回调，刚写入的密钥当次不生效（会误报"未知主机"）。
		c.hostKey = newReloadable(cfg.KnownHostsFile, cb).check
	} else {
		c.hostKey = ssh.InsecureIgnoreHostKey()
		c.insecure = true
	}
	return c, nil
}

// Insecure 表示当前未做主机密钥校验（调用方应打印显著警告）。
func (c *Client) Insecure() bool { return c.insecure }

// CommandTimeout 返回单条命令的默认超时。
func (c *Client) CommandTimeout() time.Duration { return c.cfg.CommandTimeout }

// User 返回登录用户。
func (c *Client) User() string { return c.cfg.User }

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

// payload 返回真正发给远端 shell 的命令字符串。
func (cmd command) payload() string {
	if cmd.script != "" {
		return cmd.script
	}
	return ShellCmd(cmd.argv)
}

func (c *Client) addr(host string) string {
	return net.JoinHostPort(host, strconv.Itoa(c.cfg.Port))
}

func (c *Client) clientConfig() *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            c.cfg.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(c.signer)},
		HostKeyCallback: c.hostKey,
		Timeout:         c.cfg.ConnectTimeout,
	}
}

// dial 建立到 target 的连接（显式传参与 Client 无状态，故可并发复用）。
func (c *Client) dial(ctx context.Context, target string) (*ssh.Client, error) {
	// 先用带超时的 TCP 拨号，保证 ConnectTimeout 生效（ssh.Dial 的 Timeout 不覆盖 TCP 阶段）。
	d := net.Dialer{Timeout: c.cfg.ConnectTimeout}
	conn, err := d.DialContext(ctx, "tcp", target)
	if err != nil {
		return nil, err
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, target, c.clientConfig())
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return ssh.NewClient(cc, chans, reqs), nil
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
	target := c.addr(host)
	res := Result{Host: host, Desc: cmd.describe(), Argv: cmd.argv}
	start := time.Now()

	// 命令超时 + 上游取消，二者取先到者。
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client, err := c.dial(runCtx, target)
	if err != nil {
		res.Duration = time.Since(start)
		if isHostKeyError(err) {
			if isHostKeyMismatch(err) {
				return res, fmt.Errorf("连接 %s 失败：主机密钥与 known_hosts 不一致（主机可能重装过）。核对新指纹后用 `nodeferry ssh scan %s --yes --replace` 更新: %w", host, host, err)
			}
			return res, fmt.Errorf("连接 %s 失败：主机密钥未受信任。确认无误后执行 `nodeferry ssh scan %s` 记录主机密钥: %w", host, host, err)
		}
		return res, fmt.Errorf("连接 %s 失败: %w", host, err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		res.Duration = time.Since(start)
		return res, fmt.Errorf("%s 上创建会话失败: %w", host, err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr
	if stdin != nil {
		session.Stdin = stdin
	}

	done := make(chan error, 1)
	go func() { done <- session.Run(cmd.payload()) }()

	select {
	case <-runCtx.Done():
		_ = session.Signal(ssh.SIGKILL) // 尽力而为：远端可能已不可达
		_ = client.Close()
		res.Stdout, res.Stderr = stdout.String(), stderr.String()
		res.Duration = time.Since(start)
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return res, fmt.Errorf("命令在 %s 上超时（%s）: %s", host, timeout, res.Desc)
		}
		return res, runCtx.Err()
	case err = <-done:
	}

	res.Stdout, res.Stderr = stdout.String(), stderr.String()
	res.Duration = time.Since(start)
	if err != nil {
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			res.ExitCode = ee.ExitStatus()
			return res, &ExitError{Host: host, Desc: res.Desc, Code: res.ExitCode, Stderr: res.Stderr}
		}
		return res, fmt.Errorf("在 %s 上执行失败（%s）: %w", host, res.Desc, err)
	}
	return res, nil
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

// HostKey 收集目标主机密钥（TOFU 流程的第一步：只读取，不校验）。
func (c *Client) HostKey(ctx context.Context, host string) (ssh.PublicKey, error) {
	var captured ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User: c.cfg.User,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(c.signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			captured = key
			return nil
		},
		Timeout: c.cfg.ConnectTimeout,
	}
	target := c.addr(host)
	d := net.Dialer{Timeout: c.cfg.ConnectTimeout}
	conn, err := d.DialContext(ctx, "tcp", target)
	if err != nil {
		return nil, err
	}
	cc, _, _, err := ssh.NewClientConn(conn, target, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = cc.Close()
	if captured == nil {
		return nil, fmt.Errorf("%s 未返回主机密钥", host)
	}
	return captured, nil
}

// Fingerprint 返回 OpenSSH 风格的 SHA256 指纹。
func Fingerprint(key ssh.PublicKey) string { return ssh.FingerprintSHA256(key) }

// KnownHostsLine 生成 known_hosts 行（端口非 22 时使用 [host]:port 形式）。
func KnownHostsLine(host string, port int, key ssh.PublicKey) string {
	addr := host
	if port != 22 {
		addr = net.JoinHostPort(host, strconv.Itoa(port))
	}
	return knownhosts.Line([]string{addr}, key)
}

// AppendKnownHosts 把主机密钥追加到 known_hosts（0600）。
func AppendKnownHosts(path, host string, port int, key ssh.PublicKey) error {
	if err := ensureFile(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, KnownHostsLine(host, port, key))
	return err
}

// reloadable 让 known_hosts 在文件变化后自动重载。
type reloadable struct {
	mu      sync.Mutex
	path    string
	cb      ssh.HostKeyCallback
	modTime time.Time
	size    int64
}

func newReloadable(path string, cb ssh.HostKeyCallback) *reloadable {
	r := &reloadable{path: path, cb: cb}
	if fi, err := os.Stat(path); err == nil {
		r.modTime, r.size = fi.ModTime(), fi.Size()
	}
	return r
}

func (r *reloadable) check(hostname string, remote net.Addr, key ssh.PublicKey) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fi, err := os.Stat(r.path); err == nil && (!fi.ModTime().Equal(r.modTime) || fi.Size() != r.size) {
		if cb, err := knownhosts.New(r.path); err == nil {
			r.cb, r.modTime, r.size = cb, fi.ModTime(), fi.Size()
		}
	}
	return r.cb(hostname, remote, key)
}

// ensureFile 确保文件存在（不存在则创建，权限 0600）。
func ensureFile(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// isHostKeyMismatch 判断是否是"密钥变了"（而不是"未知主机"）。
func isHostKeyMismatch(err error) bool {
	if err == nil {
		return false
	}
	var ke *knownhosts.KeyError
	if errors.As(err, &ke) {
		return len(ke.Want) > 0
	}
	return strings.Contains(err.Error(), "host key mismatch") ||
		strings.Contains(err.Error(), "REMOTE HOST IDENTIFICATION HAS CHANGED")
}

func isHostKeyError(err error) bool {
	var ke *knownhosts.KeyError
	return errors.As(err, &ke)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("…（还有 %d 字节）", len(s)-n)
}

// ---------------- known_hosts 维护 ----------------

// hostPatterns 返回某个 host:port 在 known_hosts 里可能出现的写法。
func hostPatterns(host string, port int) []string {
	host = strings.TrimSpace(host)
	if port == 0 || port == 22 {
		return []string{host, "[" + host + "]:22"}
	}
	return []string{"[" + host + "]:22", fmt.Sprintf("[%s]:%d", host, port)}
}

// hashedHostMatches 判断 known_hosts 的哈希条目（|1|salt|hash）是否指向该 host。
// 格式：hash = base64(HMAC-SHA1(salt, hostname))，salt 为 base64 随机值。
func hashedHostMatches(entry, host string) bool {
	parts := strings.Split(entry, "|")
	// 形如 ["", "1", salt, hash]
	if len(parts) != 4 || parts[1] != "1" {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(host))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil)) == parts[3]
}

// lineMatchesHost 判断一行 known_hosts 是否指向给定 host:port（支持明文与哈希写法）。
func lineMatchesHost(line, host string, port int) bool {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return false
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	spec := fields[0]
	// 去掉 @cert-authority / @revoked 标记后才是主机部分
	if strings.HasPrefix(spec, "@") {
		if len(fields) < 2 {
			return false
		}
		spec = fields[1]
	}
	if strings.HasPrefix(spec, "|") {
		for _, p := range hostPatterns(host, port) {
			if hashedHostMatches(spec, p) {
				return true
			}
		}
		return false
	}
	// known_hosts 的否定语义：!host 表示"本条目不适用于该主机"。
	// 因此 !host 命中即返回 false，而不是把它当成普通模式。
	matched := false
	for _, pattern := range strings.Split(spec, ",") {
		pattern = strings.TrimSpace(pattern)
		negated := strings.HasPrefix(pattern, "!")
		pattern = strings.TrimPrefix(pattern, "!")
		for _, p := range hostPatterns(host, port) {
			if pattern != p {
				continue
			}
			if negated {
				return false
			}
			matched = true
		}
	}
	return matched
}

// RemoveKnownHosts 删除 known_hosts 中指向 host:port 的条目，返回删除条数。
//
// 存在的意义：主机重装后密钥会变，严格校验会（正确地）拒绝连接。此时需要的不是关掉校验，
// 而是把过期条目换掉——真实案例：某控制面自身 known_hosts 里留着一条哈希化的旧密钥
// （SHA256:KAP2I8Y… vs 实际 evufDpvx…），旧 bash 工具用 StrictHostKeyChecking=no 掩盖了它。
// 文件不存在视为"无条目"，返回 0 而非报错。
func RemoveKnownHosts(path, host string, port int) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var kept []string
	removed := 0
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if lineMatchesHost(line, host, port) {
			removed++
			continue
		}
		kept = append(kept, line)
	}
	if removed == 0 {
		return 0, nil
	}
	out := ""
	if len(kept) > 0 {
		out = strings.Join(kept, "\n") + "\n"
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(out), 0o600); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, err
	}
	return removed, nil
}
