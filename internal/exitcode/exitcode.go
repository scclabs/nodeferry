// Package exitcode 冻结 nodeferry 的**进程退出码契约**（唯一事实源：docs/contracts/contract-cli-errors.md）。
//
// 为什么值得单独一个包：退出码是**运维接口**——cron、告警、上层脚本只看得到它。
// 旧代码里退出码散在 `internal/cli` 的几处 `return N` 与业务包的哨兵错误之间，
// 谁都能顺手加一个码；这里把它变成一组有名字的常量与一个分类函数，新增必须走契约文档。
//
// 三条纪律：
//
//  1. **只增新码，不改既有码的语义**。0/1/2/3 的含义来自随 v0.6.x 一起发布的输出契约，
//     改了就是破坏既有的告警规则；新情形（例如"hub 未监听"）**新增**一个码。
//  2. **"没执行"必须与"失败了"分开**：跳过不该计入成功率分母，也不该触发上层熔断。
//  3. 退出码只由命令行组装层决定；业务包只描述"发生了什么"（用 Error 携带码即可）。
package exitcode

import (
	"errors"
	"fmt"
)

// 退出码取值。数值是契约的一部分，重排等于毁约。
const (
	// OK：全部执行成功（含"已经在目标集群、本次只做验收"）。
	OK = 0
	// Failure：真实失败——至少一台在执行中失败；配置文件/注册表非法或缺失也退这个码
	// （那是"要人去修"的失败，不是"命令敲错了"）。
	Failure = 1
	// Usage：用法错误——参数/标志写错，什么都没做。
	Usage = 2
	// NotRun：本次**未执行**（跳过）——批次锁被别的作业占着、整批被就绪核对拒绝，
	// 或全部节点都被跳过（冷却/熔断）。被跳过的节点没有被碰过，重跑即可，因此它不是失败。
	NotRun = 3
	// HubUnreachable：提交面不可用——`move` 连不上 hub 的 unix socket（hub 没启动 / 没监听）。
	// 单列的理由：它与"节点失败"是两件事（前者没进入任何破坏性步骤，后者可能已经动了节点），
	// 告警处置完全不同（一个去看 hub 进程，一个去看节点）。
	HubUnreachable = 4
	// NodeUnreachable：**连不上节点**（SSH 连接或认证失败）——生命周期命令（agent / service）
	// 专用的码。单列的理由与 4 同源：这台机器**没有被碰过**（重跑即可），而"节点上执行失败"
	// 可能已经动过节点（要去看节点）。`move` 永远不直连节点，因此它不会退 5。
	NodeUnreachable = 5
)

// Text returns a one-line description of the code (for logs, `--help`, and the "exitCode is N" hint).
// An unknown code returns an empty string: callers use that to decide between "quote the description" and "print the bare number".
func Text(code int) string {
	switch code {
	case OK:
		return "all nodes succeeded"
	case Failure:
		return "real failure (a node or batch failed to execute, or the configuration is invalid)"
	case Usage:
		return "usage error (wrong argument or flag; nothing was done)"
	case NotRun:
		return "not run (skipped): batch lock contention, the whole batch was rejected by the readiness check, or all nodes were skipped (cooldown/circuit breaker)"
	case HubUnreachable:
		return "cannot reach hub (hub is not running or is not listening on the submit socket): nothing was done"
	case NodeUnreachable:
		return "cannot reach node (SSH connection or authentication failed): this machine was not touched; rerun is safe"
	default:
		return ""
	}
}

// Known 报告该码是否由本契约定义。
func Known(code int) bool { return Text(code) != "" }

// Error 把"该退哪个码"与错误本身绑在一起。
//
// 为什么不用哨兵错误逐个 `errors.Is`：类别会越来越多（未执行、连不上 hub、……），
// 而"这个错误属于哪一类"只有产生它的那层知道。用 Error 携带，命令行组装层只做一次判定。
type Error struct {
	Code int
	Err  error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return Text(e.Code)
	}
	return e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// Wrap 给错误打上退出码。code 非法属于编程错误，直接 panic——退出码是契约，不接受"随手写个 9"。
func Wrap(code int, err error) error {
	if !Known(code) {
		panic(fmt.Sprintf("exitcode.Wrap: undefined exit code %d (a new code must first be written into docs/contracts/contract-cli-errors.md)", code))
	}
	if err == nil {
		return &Error{Code: code}
	}
	return &Error{Code: code, Err: err}
}

// Of 从错误链里取退出码。取不到时返回 (Failure, false)：
// **默认是失败而不是成功**——分类不出来的错误绝不能被当成"没事"。
func Of(err error) (int, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Code, true
	}
	return Failure, false
}
