package cli

import (
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/audit"
	"github.com/scclabs/nodeferry/internal/move"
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
