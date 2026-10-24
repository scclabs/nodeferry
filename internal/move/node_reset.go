package move

import (
	"context"
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/sshx"
)

// join 相关步骤：单集群接入（没有源集群）。
//
// 与 move 的区别只有"少了源集群"这一件事：
//   - 没有源集群摘除；
//   - 身份归档仍由脚本的 detach 完成（所以即使本来就没有可回去的地方，旧身份也不会被直接删掉）；
//   - 只在需要时才清理：干净节点空操作，半成品残留自动清理，**活的完整外来身份**要 --reset。
//
// token 准备、代理渲染、kubeadm join、验收全部与平移复用同一份实现。

// stepNodeReset 清理节点上的旧身份与运行时残留。
//
// 是否需要动作完全由节点现状决定（不靠“上次跑到哪一步”这类记忆）：
//   - 干净节点：空操作，只做探测；
//   - 上一次搬运没做完留下的残留（只有 CA、只剩 bootstrap-kubelet.conf、kubelet 空转）：
//     自动归档清理后重做——这是恢复而不是破坏，不该让操作者去判断该加什么参数；
//   - **完整的**外来身份（CA + kubelet.conf）：那意味着这台机器正活在另一套集群里，
//     清它会串集群，必须显式 --reset 确认。
func stepNodeReset(ctx context.Context, s *Session) error {
	facts, err := s.nodeFacts(ctx)
	if err != nil {
		return err
	}
	if needsExplicitReset(facts, s.To, s.Opts.Reset) {
		return fmt.Errorf("节点上有完整的旧身份（CA %s，带 kubelet.conf）：这是另一套集群的活节点，"+
			"确认要归档清理再加 --reset（工具会把旧身份归档到 backup 目录，不是直接删）", short(facts.CAFingerprint))
	}
	if !s.Opts.Reset && !hasResidue(facts) {
		s.Log.Info("节点干净，无需清理")
		return nil
	}

	script, err := EnsureNodeScript(ctx, s.SSH, s.NodeIP, s.Cfg.ToolsDir)
	if err != nil {
		return err
	}
	// MASTER 显式传：脚本默认值是某台真机 IP，不能让它决定归档/快照的位置。
	res, err := s.SSH.RunScript(ctx, s.NodeIP, fmt.Sprintf("MASTER=%s%s %s detach",
		sshx.ShellQuote(s.To.APIServer), s.backupRootEnv(), sshx.ShellQuote(script)))
	if err != nil {
		if res.Stdout != "" {
			s.Log.Error("节点清理输出", "stdout", strings.TrimSpace(res.Stdout))
		}
		return fmt.Errorf("节点旧身份清理失败: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			s.Log.Info("node-reset: " + line)
		}
	}
	if ds := parseSnapshotDir(res.Stdout); ds != "" {
		s.Log.Info("旧身份已归档到节点（人工恢复入口）", "restore", ds+"/restore.sh")
	}
	return nil
}

// verifyNodeReset 确认节点确实干净了：kubelet 停止、旧身份消失。
func verifyNodeReset(ctx context.Context, s *Session) error {
	// 无论有没有 --reset，这一步的终态要求都一样：kubelet 不在跑、没有残留 kubelet.conf。
	// 没有 --reset 时 Do 已确认节点本来就干净，这里再验一次是刻意的重复：
	// 风险门禁不做"未启用就跳过"的软路径，否则"跳过"和"通过"在日志里长得一样。
	if res, err := s.SSH.Run(ctx, s.NodeIP, "systemctl", "is-active", "kubelet"); err == nil {
		if strings.TrimSpace(res.Stdout) == "active" {
			return fmt.Errorf("kubelet 仍在运行，节点未清理干净")
		}
	}
	if _, err := s.SSH.Run(ctx, s.NodeIP, "test", "!", "-f", "/etc/kubernetes/kubelet.conf"); err != nil {
		return fmt.Errorf("旧身份 /etc/kubernetes/kubelet.conf 仍在")
	}
	s.Log.Info("门禁：kubelet 未运行、无残留 kubelet.conf，节点处于可接入状态")
	return nil
}
