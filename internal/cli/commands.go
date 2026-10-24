package cli

import (
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/audit"
	"github.com/scclabs/nodeferry/internal/cluster"
	"github.com/scclabs/nodeferry/internal/move"
	"github.com/scclabs/nodeferry/internal/sshx"
)

// errFindings 表示巡检发现 FAIL（退出码 1，但不额外打印错误行）。
var errFindings = errors.New("存在 FAIL 结论")

func (a *App) newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "打印版本信息",
		Args:  noArgs,
		RunE: func(*cobra.Command, []string) error {
			fmt.Fprintf(a.Out, "nodeferry %s (commit %s, built %s, %s/%s)\n",
				Version, Commit, Date, runtime.GOOS, runtime.GOARCH)
			fmt.Fprintf(a.Out, "支持形态: %s，K8s %s（其他组合未验证，见 docs/compatibility.md）\n",
				move.SupportedFormText, move.SupportedK8sRangeText())
			return nil
		},
	}
}

func (a *App) newRegistryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "registry",
		Short: "查看并校验集群注册表",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "列出已配置集群",
		Args:  noArgs,
		RunE: func(*cobra.Command, []string) error {
			reg, err := a.Registry()
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "%-10s %-16s %-34s %s\n", "NAME", "API", "CONTROL-PLANES", "CA-FINGERPRINT")
			for _, c := range reg.All() {
				fmt.Fprintf(a.Out, "%-10s %-16s %-34s %s\n",
					c.Name, c.APIServer, strings.Join(c.ControlPlanes, ","), c.CAFingerprint)
			}
			fmt.Fprintf(a.Out, "\n来源: 配置文件（--config 或默认搜索路径）+ 环境变量 NODEFERRY_*\n")
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "validate",
		Short: "校验注册表与全部配置（适合放进 CI）",
		Args:  noArgs,
		RunE: func(*cobra.Command, []string) error {
			reg, err := a.Registry()
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "配置与注册表校验通过：%d 个集群（%s）\n",
				reg.Len(), strings.Join(reg.Names(), ", "))
			return nil
		},
	})
	return cmd
}

func (a *App) newSSHCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ssh",
		Short: "管理 SSH 主机密钥",
		Long: `严格主机密钥校验是默认行为：未知主机会直接拒绝连接（而不是像 ssh -o
StrictHostKeyChecking=no 那样静默接受）。首次接入一台机器时用 scan 记录其主机密钥。`,
	}
	var (
		yes      bool
		allNodes bool
		replace  bool
	)
	scan := &cobra.Command{
		Use:   "scan <host>...",
		Short: "读取并（可选）记录目标主机密钥",
		Args: func(_ *cobra.Command, hosts []string) error {
			if allNodes || len(hosts) > 0 {
				return nil
			}
			return usagef("至少提供一个主机，或使用 --clusters 信任注册表内的全部节点")
		},
		// 注意：必须用闭包自己的 cmd 参数。cobra 只为"被执行的那个命令"设置 ctx，
		// 引用外层的父命令会拿到 nil context（真实踩到的 panic）。
		RunE: func(cmd *cobra.Command, hosts []string) error {
			client, err := a.SSH()
			if err != nil {
				return err
			}
			if allNodes {
				// 先信任控制面（否则无法读取 kubeconfig 枚举节点），再枚举并信任全部计算节点。
				reg, err := a.Registry()
				if err != nil {
					return err
				}
				for _, c := range reg.All() {
					hosts = append(hosts, c.ControlPlanes...)
				}
			}
			seen := map[string]bool{}
			for _, h := range hosts {
				if seen[h] {
					continue
				}
				seen[h] = true
				key, err := client.HostKey(cmd.Context(), h)
				if err != nil {
					fmt.Fprintf(a.ErrOut, "  %-16s 读取主机密钥失败: %v\n", h, err)
					continue
				}
				fmt.Fprintf(a.Out, "  %-16s %s\n", h, sshx.Fingerprint(key))
				if yes {
					if replace {
						// 主机重装后密钥会变：严格校验会（正确地）拒连，此时要换掉过期条目而不是关掉校验。
						n, err := sshx.RemoveKnownHosts(a.Cfg.SSH.KnownHostsFile, h, a.Cfg.SSH.Port)
						if err != nil {
							return fmt.Errorf("清理 known_hosts 中的旧条目: %w", err)
						}
						if n > 0 {
							fmt.Fprintf(a.Out, "  %-16s 已删除 %d 条过期条目\n", h, n)
						}
					}
					if err := sshx.AppendKnownHosts(a.Cfg.SSH.KnownHostsFile, h, a.Cfg.SSH.Port, key); err != nil {
						return fmt.Errorf("写入 known_hosts: %w", err)
					}
					fmt.Fprintf(a.Out, "  %-16s 已记录到 %s\n", h, a.Cfg.SSH.KnownHostsFile)
				}
			}
			if allNodes && yes {
				if err := a.scanClusterNodes(cmd, seen); err != nil {
					return err
				}
			}
			if !yes {
				fmt.Fprintf(a.Out, "\n核对指纹无误后加 --yes 记录到 %s\n", a.Cfg.SSH.KnownHostsFile)
			}
			return nil
		},
	}
	scan.Flags().BoolVar(&yes, "yes", false, "确认并写入 known_hosts")
	scan.Flags().BoolVar(&allNodes, "clusters", false, "同时信任注册表内全部控制面与计算节点")
	scan.Flags().BoolVar(&replace, "replace", false,
		"先删除该主机在 known_hosts 中的旧条目再写入（主机重装、密钥变更后用；支持哈希化条目）")
	cmd.AddCommand(scan)

	cmd.AddCommand(&cobra.Command{
		Use:   "check <host>...",
		Short: "验证能否通过严格主机密钥校验连上（并测认证）",
		Args:  minArgs(1),
		RunE: func(cmd *cobra.Command, hosts []string) error {
			client, err := a.SSH()
			if err != nil {
				return err
			}
			failed := 0
			for _, h := range hosts {
				if err := client.Probe(cmd.Context(), h); err != nil {
					fmt.Fprintf(a.ErrOut, "  [FAIL] %-16s %v\n", h, err)
					failed++
					continue
				}
				fmt.Fprintf(a.Out, "  [ OK ] %-16s 连接与认证正常\n", h)
			}
			if failed > 0 {
				return errFindings
			}
			return nil
		},
	})
	return cmd
}

// scanClusterNodes 枚举各集群的计算节点并记录其主机密钥（已在 seen 里的跳过）。
func (a *App) scanClusterNodes(cmd *cobra.Command, seen map[string]bool) error {
	reg, err := a.Registry()
	if err != nil {
		return err
	}
	client, err := a.SSH()
	if err != nil {
		return err
	}
	for _, c := range reg.All() {
		kc, err := cluster.FromControlPlane(cmd.Context(), client, c.Name, c.APIServer, a.Cfg.SSH.CommandTimeout.Std())
		if err != nil {
			fmt.Fprintf(a.ErrOut, "  %s: 枚举节点失败（控制面主机密钥是否已信任？）: %v\n", c.Name, err)
			continue
		}
		nodes, err := kc.Nodes(cmd.Context())
		if err != nil {
			fmt.Fprintf(a.ErrOut, "  %s: 列取节点失败: %v\n", c.Name, err)
			continue
		}
		for _, n := range nodes {
			if _, isCP := n.Labels[audit.ControlPlaneRoleLabel]; isCP {
				continue
			}
			ip := cluster.NodeInternalIP(n)
			if ip == "" || seen[ip] {
				continue
			}
			seen[ip] = true
			key, err := client.HostKey(cmd.Context(), ip)
			if err != nil {
				fmt.Fprintf(a.ErrOut, "  %-16s 读取主机密钥失败: %v\n", ip, err)
				continue
			}
			fmt.Fprintf(a.Out, "  %-16s %s\n", ip, sshx.Fingerprint(key))
			if err := sshx.AppendKnownHosts(a.Cfg.SSH.KnownHostsFile, ip, a.Cfg.SSH.Port, key); err != nil {
				return fmt.Errorf("写入 known_hosts: %w", err)
			}
			fmt.Fprintf(a.Out, "  %-16s 已记录到 %s\n", ip, a.Cfg.SSH.KnownHostsFile)
		}
	}
	return nil
}

func (a *App) newAuditCmd() *cobra.Command {
	var (
		asJSON     bool
		noNodeSSH  bool
		onlyNodes  []string
		checkIDs   []string
		formatName string
	)
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "只读巡检：注册表漂移、CA 轮换、证书到期、代理指错集群、节点双归属",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reg, err := a.Registry()
			if err != nil {
				return err
			}
			client, err := a.SSH()
			if err != nil {
				return err
			}
			format := audit.Format(formatName)
			if asJSON {
				format = audit.FormatJSON
			}
			switch format {
			case audit.FormatText, audit.FormatJSON:
			default:
				return usagef("--format 只支持 text/json")
			}

			checks := audit.DefaultChecks()
			if len(checkIDs) > 0 {
				filtered, err := selectChecks(checks, checkIDs)
				if err != nil {
					return err
				}
				checks = filtered
			}

			st := audit.Collect(cmd.Context(), audit.CollectOptions{
				Config:    a.Cfg,
				Registry:  reg,
				SSH:       client,
				Log:       a.Log,
				SkipNodes: noNodeSSH || a.Cfg.Audit.SkipNodeSSH,
				OnlyNodes: onlyNodes,
			})
			rep := audit.RunChecks(st, checks)
			if err := audit.Render(a.Out, st, rep, format, a.Flags.quiet); err != nil {
				return err
			}
			if rep.HasFailure() {
				return errFindings
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "等价于 --format json")
	cmd.Flags().StringVar(&formatName, "format", "text", "输出格式 text|json")
	cmd.Flags().BoolVar(&noNodeSSH, "no-node-ssh", false, "只巡检集群侧，不连计算节点")
	cmd.Flags().StringSliceVar(&onlyNodes, "node", nil, "只巡检指定节点 IP（可重复）")
	cmd.Flags().StringSliceVar(&checkIDs, "check", nil, "只运行指定规则 ID（可重复）")
	return cmd
}

func selectChecks(all []audit.Check, ids []string) ([]audit.Check, error) {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var out []audit.Check
	known := make([]string, 0, len(all))
	for _, c := range all {
		known = append(known, c.ID())
		if want[c.ID()] {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		sort.Strings(known)
		return nil, usagef("--check 未匹配任何规则（可用: %s）", strings.Join(known, ", "))
	}
	return out, nil
}
