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
//   - 没有身份快照（没有可回去的地方）；
//   - 没有源集群摘除；
//   - 只在节点上已有旧身份/运行时残留且显式 --reset 时才清理（node-reset）。
//
// token 准备、代理渲染、kubeadm join、验收全部与平移复用同一份实现。

// stepNodeReset 清理节点上的旧身份与运行时残留（仅 --reset 时动作）。
//
// 干净节点上这一步是空操作：只做探测，不写任何东西。
func stepNodeReset(ctx context.Context, s *Session) error {
	needsReset := s.Opts.Reset
	if !needsReset {
		// 未显式 --reset：确认节点确实干净才放行，否则宁可停下。
		dirty := false
		if res, err := s.SSH.Run(ctx, s.NodeIP, "test", "-f", "/etc/kubernetes/kubelet.conf"); err == nil && res.ExitCode == 0 {
			dirty = true
		}
		if res, err := s.SSH.Run(ctx, s.NodeIP, "systemctl", "is-active", "kubelet"); err == nil && strings.TrimSpace(res.Stdout) == "active" {
			dirty = true
		}
		if dirty {
			return fmt.Errorf("节点上有残留身份/运行中的 kubelet，但未指定 --reset：请显式加 --reset（会归档旧身份到 backup 目录）后再执行")
		}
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
	if s.Opts.Reset {
		s.Log.Info("门禁：kubelet 已停止，旧身份已归档")
	} else {
		s.Log.Info("门禁：kubelet 未运行、无残留 kubelet.conf（未启用 --reset，本步未做任何清理）")
	}
	return nil
}
