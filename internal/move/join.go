package move

import (
	"context"
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// join 相关步骤：单集群接入（没有源集群）。
//
// 与 move 的区别只有"少了源集群"这一件事：
//   - 没有身份快照（没有可回去的地方）；
//   - 没有源集群摘除；
//   - 只在节点上已有旧身份/运行时残留且显式 --reset 时才清理（node-reset）。
//
// token 准备、代理渲染、kubeadm join、验收全部与 move 复用同一份实现。

// stepJoinPreflight 是接入模式的预检：不碰节点，只回答"能不能接进来"。
func stepJoinPreflight(ctx context.Context, s *Session) error {
	if err := s.resolve(ctx); err != nil {
		return err
	}
	var problems []string
	ok := func(format string, args ...any) { s.Log.Info("预检通过 " + fmt.Sprintf(format, args...)) }
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	resuming := s.Opts.Resume || s.Opts.JobID != ""

	facts, err := nodefacts.Collect(ctx, s.SSH, s.NodeIP)
	if err != nil {
		return fmt.Errorf("无法采集节点 %s 的事实: %w", s.NodeIP, err)
	}
	s.nodeCA = facts.CAFingerprint

	// 1) 节点当前身份归属
	switch {
	case facts.CAFingerprint == "":
		ok("节点 %s 上没有 /etc/kubernetes/ssl/ca.crt（干净节点）", s.label())
	case facts.CAFingerprint == s.To.CAFingerprint:
		if resuming {
			ok("resume：节点 %s 已在目标集群 %s", s.label(), s.To.Name)
		} else {
			fail("节点 %s 已经在目标集群 %s 里，无需再接入", s.label(), s.To.Name)
		}
	default:
		if s.Opts.Reset || resuming {
			s.Log.Warn("节点上已有其它集群的身份，将在 node-reset 步骤归档清理",
				"ca", short(facts.CAFingerprint))
		} else {
			fail("节点 %s 上已有其它集群的身份（CA %s）：直接接入会串集群，确认后加 --reset（工具会归档旧身份并清运行时残留），或改用 move",
				s.label(), short(facts.CAFingerprint))
		}
	}

	// 2) kubelet 与 kubelet.conf：用明确的探测而不是"读不到就当没有"
	if res, err := s.SSH.Run(ctx, s.NodeIP, "systemctl", "is-active", "kubelet"); err == nil {
		if strings.TrimSpace(res.Stdout) == "active" {
			if s.Opts.Reset || resuming {
				s.Log.Warn("kubelet 正在运行，node-reset 会先停掉它")
			} else {
				fail("节点 kubelet 正在运行：接入前必须停止（或加 --reset 由工具归档并清理）")
			}
		} else {
			ok("节点 kubelet 未运行")
		}
	} else {
		fail("无法确认 kubelet 状态: %v", err)
	}
	if _, err := s.SSH.Run(ctx, s.NodeIP, "test", "!", "-f", "/etc/kubernetes/kubelet.conf"); err != nil {
		if s.Opts.Reset || resuming {
			s.Log.Warn("节点上存在 /etc/kubernetes/kubelet.conf，node-reset 会归档它")
		} else {
			fail("节点上已有 /etc/kubernetes/kubelet.conf（旧集群身份）：请先 kubeadm reset，或加 --reset 由工具归档清理")
		}
	} else {
		ok("节点上没有残留的 /etc/kubernetes/kubelet.conf")
	}

	if facts.DiskFreeMB < minNodeDiskMB {
		fail("节点根分区余量 %dMB < %dMB", facts.DiskFreeMB, minNodeDiskMB)
	}

	// 3) 目标集群是否可接入（与 move 共用判据）
	checkTargetReady(ctx, s, ok, fail)

	// 4) 目标集群同名对象：按集群事实判定，不需要操作者预先授权（见 residue.go）
	d, err := assessResidue(ctx, s)
	switch {
	case err != nil:
		fail("检查目标集群残留对象失败: %v", err)
	case d.Action == ResidueNone:
		ok("目标集群无同名残留对象（将全新分配 podCIDR）")
	case d.Action == ResidueClean:
		ok("目标集群有这台节点的旧记录（%s）：将在 target-prep 自动清理，按全新节点加入", d.Detail)
	default:
		fail("%s", d.Reason)
	}

	// 5) 节点环境类前提：与 move 共用同一份判据（环境类硬失败，形态偏离只警告）
	for _, n := range checkNodePreconditions(facts, hostOf(s.From.APIServer), ok, fail) {
		s.Log.Warn("前提偏离（未验证形态）: " + n)
	}

	if len(problems) > 0 {
		return fmt.Errorf("预检未通过（未做任何改动）:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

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
		s.Log.Info("旧身份已归档（如需人工恢复请用该目录）", "archive", ds)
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
