package move

import (
	"context"
	"fmt"

	"github.com/scclabs/nodeferry/internal/sshx"
)

// 无源接入：节点不属于任何已注册集群（新机上线 / 孤儿节点 / 上一次搬运没做完）。
//
// 与平移共用同一份实现，区别只有"没有源集群可摘除"：
//   - 没有源集群记录要删；
//   - 旧身份由脚本的 detach 直接删除（不留副本）：撤销靠反向 move，不靠节点本地回滚；
//   - 只在需要时才清理：干净节点空操作，半成品残留自动清理，**活的完整外来身份**要 --reset；
//   - 最后同样把本机代理指向目标控制面（join 走 localhost:6443，代理不先改就会连错集群）。

// stepNodePrep 把节点收拾成"可以接入目标集群"的状态：
//
//	① 旧身份与运行时残留（只在需要时动作）
//	② 本机代理指向目标控制面
//
// 是否需要 ① 完全由节点现状决定（不靠"上次跑到哪一步"这类记忆）：
//   - 干净节点：空操作，只做探测；
//   - 上一次搬运没做完留下的残留（只有 CA、只剩 bootstrap-kubelet.conf、kubelet 空转）：
//     自动清掉后重做——这是恢复而不是破坏，不该让操作者去判断该加什么参数；
//   - **完整的**外来身份（CA + kubelet.conf）：那意味着这台机器正活在另一套集群里，
//     清它会串集群，必须显式 --reset 确认。
func stepNodePrep(ctx context.Context, s *Session) error {
	facts, err := s.nodeFacts(ctx)
	if err != nil {
		return err
	}
	if needsExplicitReset(facts, s.To, s.Opts.Reset) {
		return fmt.Errorf("节点上有完整的旧身份（CA %s，带 kubelet.conf）：这是另一套集群的活节点，"+
			"确认要清理再加 --reset（工具会直接删除旧身份，节点上不留副本）", short(facts.CAFingerprint))
	}
	if !s.Opts.Reset && !hasResidue(facts) {
		s.Log.Info("节点干净，无需清理")
	} else {
		toolsDir, err := s.nodeToolsDir(ctx)
		if err != nil {
			return err
		}
		script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, toolsDir)
		if err != nil {
			return err
		}
		// MASTER 显式传：脚本没有内置默认值，去哪个集群取配置由我们决定。
		if err := s.runNodeScript(ctx, script, "detach", "detach",
			"MASTER="+sshx.ShellQuote(s.To.APIServer)); err != nil {
			return fmt.Errorf("节点旧身份清理失败: %w", err)
		}
		s.Log.Info("旧身份已删除（节点上不留任何副本）")
	}
	// ② 代理指向目标控制面。此时 kubelet 一定不在运行：要么本来就停着，要么 ① 刚停掉。
	return renderProxyToTarget(ctx, s)
}

// verifyNodePrep 确认节点已处于"可接入目标集群"的状态：kubelet 停止、无旧身份、代理指向目标。
func verifyNodePrep(ctx context.Context, s *Session) error {
	// 无论有没有 --reset，这一步的终态要求都一样：kubelet 不在跑、没有残留 kubelet.conf。
	// 没有 --reset 时 Do 已确认节点本来就干净，这里再验一次是刻意的重复：
	// 风险门禁不做"未启用就跳过"的软路径，否则"跳过"和"通过"在日志里长得一样。
	if err := verifyNodeDetached(ctx, s); err != nil {
		return err
	}
	return verifyProxyUpstreams(ctx, s)
}
