package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/setup"
)

// newConfigCmd 是配置工具：把"我手里有哪几套集群"变成一份配置文件。
//
// 它是唯一不要求配置里已经有集群的命令——生成配置这件事，本来就发生在配置还不存在的时候。
func (a *App) newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "config tools (generate the cluster registry from kubeconfig)",
		Long: `Derive the cluster registry from kubeconfig and generate a ready-to-use config file (~/.nodeferry/nodeferry.yaml, fixed location).

The cluster short name, CA fingerprint, full control-plane list and apiServer are all derived by the tool; cluster names and addresses always come from your input,
the tool presets no cluster and hard-codes no address for any environment.`,
		Args: noArgs,
		// 只读到"提交面 socket 与日志"这一层：config init 恰恰发生在集群还没登记的时候，
		// 要求配置里已经有集群等于让生成配置这件事无法从零开始（见 setupClient）。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.setupClient() },
	}
	cmd.AddCommand(a.newConfigInitCmd())
	cmd.AddCommand(a.newConfigCheckCmd())
	return cmd
}

func (a *App) newConfigInitCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init <kubeconfig>...",
		Short: "generate the cluster registry from kubeconfig",
		Long: `Turn kubeconfig into a config file (several files can be given; a merged ~/.kube/config can be given directly).

The tool derives all the rest:
  cluster short name ← cluster name in kubeconfig (derived from the file path when missing/duplicate/too generic; a sequence number is added if still conflicting)
  caFingerprint      ← sha256 of the kubeconfig CA public key DER (computed offline, cluster not contacted)
  controlPlanes      ← InternalIP of nodes with the control-plane role in the API (full list; the expected node-proxy upstream)
  apiServer          ← first entry of the control-plane list
Note: the kubeconfig server is often an LB VIP or a domain name; it is used only to reach the API and is never treated as a control plane.

Written to two places (directories created automatically):
  clusters in ~/.nodeferry/nodeferry.yaml  cluster registry, no secrets; existing clusters are overwritten
  ~/.nodeferry/kubeconfig/<cluster>.conf   registered credentials, contains secrets, 0600; not overwritten if the source differs
(registered credentials may have been swapped by operations by hand; overwriting would silently change whose config this is.)

One more step after generation: edit nodeferry.yaml to set listen.address (the IP nodes can reach),
then run nodeferry config check --role hub to confirm the config can run.

Example: nodeferry config init ~/.kube/a.conf ~/.kube/b.conf`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usagef("%s needs at least one kubeconfig file (usage: %s <kubeconfig>...)",
					cmd.CommandPath(), cmd.CommandPath())
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := setup.Resolve(cmd.Context(), setup.Options{Log: a.Log}, args)
			if err != nil {
				return err
			}
			hubPath, kcDir, err := setup.LandArtifacts(resolved, a.Log)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "wrote %d cluster(s) into exec-host config %s (no secrets included)\n", len(resolved), hubPath)
			fmt.Fprintf(a.Out, "registered kubeconfig copied to %s/ (one <cluster>.conf per cluster, contains credentials, 0600)\n", kcDir)
			// 生成配置只是第一步：listen.address、证书、二进制与单元由 hub init 负责。
			// 这里不顺手替用户做（那是另一个命令的职责，也是另一个退出码的故事），
			// 但必须把"下一步跑什么"说清楚——手工填 listen.address 这条老路仍然有效。
			fmt.Fprintf(a.Out, "next: run %s hub init --kubeconfig <same kubeconfig> to finish the remaining steps "+
				"(listen.address, certificates, binary, systemd unit and startup); or set listen.address in %s by hand and then run %s ca init\n",
				cmd.Root().Name(), hubPath, cmd.Root().Name())
			return nil
		},
	}
	return cmd
}
