package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/scclabs/nodeferry/internal/agent/actions"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodeio"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// 本文件是「动作实现」与「动作流」之间的**唯一适配层**：把 internal/agent/actions 里
// 六个强类型函数（func(ctx, actions.Deps, contract.XxxArgs) (contract.XxxResult, error)）
// 适配成 Dispatcher 认识的 ActionFunc（func(ctx, args any) (any, error)）。
//
// 为什么要单独一层而不是让 actions 直接返回 any：动作实现关心的是"节点上做了什么"，
// 它对动作流、编码、幂等账一无所知；这层负责的只有"解参数 → 调用 → 交出结果对象"。
// 编码（payload 是 protobuf 还是 JSON）由 dispatcher 通过 contract.EncodeResult 完成，
// 这里一个字都不碰。

// DefaultToolsDir 是节点工作目录的默认值。
//
// 它不是这里的第二个字面量：值与 rolecfg.DefaultToolsDir 同源（那边是唯一来源，理由见其注释）。
// facts 报的 staging、cutover 的备份、join 找的凭据都落在同一个目录下，拆成两个字面量会**静默**
// 对不上。agent 自己就运行在节点上，所以 `~` 由它本地展开即可（旧流程问远端 $HOME，是因为它在
// 别的机器上代远端展开）。
const DefaultToolsDir = rolecfg.DefaultToolsDir

// ActionDeps 是装配动作实现所需的输入。
//
// 单独成结构体而不是直接收 actions.Deps：这里多一个"未配置时怎么补默认值"的职责
// （ToolsDir / Host），而 actions.Deps 只表达"动作需要什么"。
type ActionDeps struct {
	// Node 是节点环境（读 + 写 + 跑命令共用同一个根与命令注入）。
	// 为空表示"真实节点"（nodeio.Local()，根为空字符串）。
	Node *nodeio.Env
	// Host 是报告里代表本节点的标识。为空时取本机 hostname。
	Host string
	// ToolsDir 是节点工作目录。为空时取 DefaultToolsDir（`~` 按本机 $HOME 展开）。
	ToolsDir string
	// LogsDir 是节点日志目录。为空时取 rolecfg.LogsDir（~/.nodeferry/logs）。
	LogsDir string
	// Logf 是可选的过程日志，原样透传给 actions.Deps（动作侧用它解释"正在做什么、为什么慢"）。
	// 为空表示不打：不需要它的调用方（例如测试）不用为这一格做任何事。
	Logf func(format string, args ...any)
}

// Resolve 把可选的注入值补成 actions.Deps：生产用零值即可，测试注入假节点。
//
// 为什么不在这里报错而是给默认值：这三项都有**唯一合理的默认**
// （真实节点 / 本机 hostname / ~/.nodeferry/tools），让"忘了配"变成"用默认"比
// 让 agent 起不来更符合它们的重要程度；真正不能猜的是身份与信任锚（那些在别处拒绝）。
func (d ActionDeps) Resolve() (actions.Deps, error) {
	node := d.Node
	if node == nil {
		node = nodeio.Local()
	}
	host := strings.TrimSpace(d.Host)
	if host == "" {
		h, err := os.Hostname()
		if err != nil {
			return actions.Deps{}, fmt.Errorf("failed to get local hostname (it is the node identifier in the facts report): %w", err)
		}
		host = h
	}
	toolsDir := strings.TrimSpace(d.ToolsDir)
	if toolsDir == "" {
		toolsDir = DefaultToolsDir
	}
	resolved, err := ExpandToolsDir(toolsDir)
	if err != nil {
		return actions.Deps{}, err
	}
	logsDir, err := resolveLogsDir(d.LogsDir)
	if err != nil {
		return actions.Deps{}, err
	}
	return actions.Deps{Node: node, Host: host, ToolsDir: resolved, LogsDir: logsDir, Logf: d.Logf}, nil
}

// resolveLogsDir 取节点日志目录：显式给了就展开 `~`，否则落在 ~/.nodeferry/logs。
func resolveLogsDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		p, err := rolecfg.LogsDir()
		if err != nil {
			return "", err
		}
		return p, nil
	}
	return ExpandToolsDir(dir)
}

// ExpandToolsDir 展开节点工作目录里的 `~` 前缀。
//
// 为什么只处理前缀：`~user/...` 与中间出现的 `~` 都不是"我的家目录"的意思，
// 猜错会静默把文件写到另一个目录里。宁可原样返回，让上层拿到的路径一眼能看出没展开。
func ExpandToolsDir(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", fmt.Errorf("node work directory is empty: it must be a definite directory (default %s)", DefaultToolsDir)
	}
	if trimmed != "~" && !strings.HasPrefix(trimmed, "~/") {
		return trimmed, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to expand node work directory %q (using local $HOME): %w", dir, err)
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(trimmed, "~"), "/")
	if rest == "" {
		return home, nil
	}
	return filepath.Join(home, rest), nil
}

// NewActionHandlers 装配全部六个动作的实现。
//
// 六个一起给，不是"能接几个接几个"：hub 会按契约下发其中任何一个，
// 少接一个的后果是**运行时**才暴露（hub 收到一句"本机没有实现动作 X"），
// 而那是可以避免的部署事故。缺哪一个由 MissingActionHandlers 报出来。
func NewActionHandlers(deps actions.Deps) map[contract.Action]ActionFunc {
	return map[contract.Action]ActionFunc{
		contract.ActionFacts: func(ctx context.Context, _ any) (any, error) {
			// facts 的参数是空 message（FactsArgs{}），解出来也没内容可用：
			// 这里刻意不校验"参数是不是 FactsArgs"，因为 proto3 里全默认值的 message
			// 序列化就是 0 字节，任何形态检查都只在制造假失败。
			return actions.Facts(ctx, deps)
		},
		contract.ActionPrep: func(ctx context.Context, args any) (any, error) {
			a, ok := args.(contract.PrepArgs)
			if !ok {
				return nil, fmt.Errorf("prep argument type is %T, expected %T", args, contract.PrepArgs{})
			}
			return actions.Prep(ctx, deps, a)
		},
		contract.ActionCutover: func(ctx context.Context, args any) (any, error) {
			a, ok := args.(contract.CutoverArgs)
			if !ok {
				return nil, fmt.Errorf("cutover argument type is %T, expected %T", args, contract.CutoverArgs{})
			}
			return actions.Cutover(ctx, deps, a)
		},
		contract.ActionJoin: func(ctx context.Context, args any) (any, error) {
			a, ok := args.(contract.JoinArgs)
			if !ok {
				return nil, fmt.Errorf("join argument type is %T, expected %T", args, contract.JoinArgs{})
			}
			return actions.Join(ctx, deps, a)
		},
		contract.ActionVerify: func(ctx context.Context, args any) (any, error) {
			a, ok := args.(contract.VerifyArgs)
			if !ok {
				return nil, fmt.Errorf("verify argument type is %T, expected %T", args, contract.VerifyArgs{})
			}
			return actions.Verify(ctx, deps, a)
		},
		contract.ActionReset: func(ctx context.Context, args any) (any, error) {
			a, ok := args.(contract.ResetArgs)
			if !ok {
				return nil, fmt.Errorf("reset argument type is %T, expected %T", args, contract.ResetArgs{})
			}
			return actions.Reset(ctx, deps, a)
		},
	}
}

// MissingActionHandlers 返回白名单里**没有实现**的动作（按契约顺序）。
//
// 生产启动路径必须拿它做断言（见 Options.RequireAllActions）：让"少接一个动作"
// 在启动时变成一句明确的错误，而不是等 hub 下发到那一个时才发现。
func MissingActionHandlers(handlers map[contract.Action]ActionFunc) []contract.Action {
	var missing []contract.Action
	for _, a := range contract.AllActions {
		if _, ok := handlers[a]; !ok {
			missing = append(missing, a)
		}
	}
	return missing
}

// describeActions 把动作清单写成一行，供错误信息照抄。
func describeActions(list []contract.Action) string {
	if len(list) == 0 {
		return "(none)"
	}
	parts := make([]string, 0, len(list))
	for _, a := range list {
		parts = append(parts, string(a))
	}
	return strings.Join(parts, " / ")
}
