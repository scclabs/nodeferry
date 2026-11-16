// Package lifecycle 是"安装与生命周期管理"的编排层：`hub init` 与（P2 起）agent 一侧的
// install / doctor / upgrade / uninstall，以及 service（设计稿 §3）。
//
// 它与业务面（move / hub / agent 动作通道）没有任何关系：那边在搬节点，这边在装与养。
// 唯一的共同点是"都在某台机器上做本机操作"，因此这里只有一个接缝——Runner：
// 执行机上是本机 exec，节点上是 SSH（设计稿 §7.1）。
//
// 分层：本包不打印、不决定退出码（与其它业务包同一条规矩）。过程记在返回值的 Steps 里，
// 由 cli 决定怎么呈现、退几。
package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Runner 在**被操作的那台机器**上执行一条命令。
//
// 为什么是 argv 而不是一整条 shell 字符串：白名单的意义就在于"参数是拼出来的、不是解释出来的"——
// 传字符串等于把 shell 解释权交给调用方，设计稿 §7 那句"不接受任意远程命令"就落不了地。
type Runner interface {
	// Run 执行 argv，返回合并后的输出。
	//
	// 命令非零退出必须返回 error，且错误里带上命令与输出：远端失败时，操作者能拿到的
	// 全部信息就是这个返回值（节点上没有他会去看的终端）。
	Run(ctx context.Context, argv []string) (string, error)
}

// LocalRunner 在本机执行（执行机上的 hub 自己）。
type LocalRunner struct{}

// StdinRunner 是能把一段数据从 stdin 喂给命令的 Runner。
//
// SSH 传输需要它：节点的入网凭据走 stdin 交给刚推上去的二进制，
// 就不用在节点 /tmp 留一份 0644 的明文凭据（scp 不保留权限，见 ssh.go 的说明）。
// 本机执行不需要这一格，因此它不是 Runner 的一部分。
type StdinRunner interface {
	RunStdin(ctx context.Context, argv []string, stdin []byte) (string, error)
}

// Run 执行一条本机命令；stdout/stderr 合并返回（顺序即真实顺序，排障时有用）。
func (LocalRunner) Run(ctx context.Context, argv []string) (string, error) {
	out, err := execOut(ctx, argv, nil)
	if err != nil {
		return out, commandError(argv, out, err)
	}
	return out, nil
}

// execOutSplit 执行 argv 并把 stdout 与 stderr **分开**返回。
//
// 为什么必须分开：节点本机形态把"数据"放 stdout（`key=value` 或 JSON）、把"人读文本"放 stderr
// （设计稿 §6.4 / 契约 §2 的"节点本机形态只有五条"）。执行机要解析的是 stdout——两条流一合并，
// 人读的那几行就会混进数据里，让解析器以为"节点上跑的是另一份二进制"。
// 真机 2026-11-15 踩过：0.7.3 → 0.7.4 的 `agent upgrade --from-file` 全部解析失败，
// 报的却是"版本不一致"，离真相很远。
//
// 错误分支仍然要把两路输出都带上：远端失败时操作者能拿到的全部信息就是这个返回值。
func execOutSplit(ctx context.Context, argv []string, stdin []byte) (stdout, stderr string, err error) {
	if len(argv) == 0 {
		return "", "", errors.New("empty command: argv needs at least one element")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	err = cmd.Run()
	return strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), err
}

// execOut 执行 argv，返回合并输出与**原始**执行错误（`*exec.ExitError` 等）。
//
// 保留原始错误是为了让调用方分得清两件不同的事："命令跑了但退出码非零"与
// "根本没连上"（OpenSSH 用 255 说后者，设计稿 §7.1）。这两件在生命周期里一个退 1、一个退 5，
// 如果把错误包装到看不出退出码，这个区分就只能靠解析错误文本——那是错的。
func execOut(ctx context.Context, argv []string, stdin []byte) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("empty command: argv needs at least one element")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

// commandError 把原始执行错误包成给人看的错误（带命令与输出）。
//
// 带上 argv 而不是别的描述：节点上没有操作者会去看的终端，返回值就是全部信息；
// 而模糊的一句话（"远程命令失败"）会让每次排障都从"到底是哪一条"重新开始。
func commandError(argv []string, out string, err error) error {
	line := strings.Join(argv, " ")
	if out != "" {
		return fmt.Errorf("failed to run %s: %w\n%s", line, err, out)
	}
	return fmt.Errorf("failed to run %s: %w", line, err)
}
