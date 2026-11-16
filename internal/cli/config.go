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
		Long: `从 kubeconfig 推导集群注册表，生成一份可直接用的配置文件（~/.nodeferry/nodeferry.yaml，位置固定）。

集群短名、CA 指纹、完整控制面列表、apiServer 全部由工具推导；集群名与地址始终来自你的输入，
工具不预设任何集群，也不替某一套环境写死地址。`,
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
		Long: `把 kubeconfig 变成一份配置文件（可给多个文件；合并过的 ~/.kube/config 直接给它就行）。

工具推导全部其余信息：
  集群短名      ← kubeconfig 里的 cluster 名（缺失/重复/过于通用时用文件路径推导，仍冲突则加序号）
  caFingerprint ← kubeconfig 的 CA 公钥 DER 的 sha256（离线算出，不碰集群）
  controlPlanes ← API 里带控制面角色的节点 InternalIP（完整列表，节点代理 upstream 的期望值）
  apiServer     ← 控制面列表的第一个
注意：kubeconfig 的 server 常是 LB VIP 或域名，只用来访问 API，不会被当成控制面。

写到两处（目录自动创建）：
  ~/.nodeferry/nodeferry.yaml 的 clusters  集群注册表，不含密钥；已存在的 clusters 会被覆盖
  ~/.nodeferry/kubeconfig/<集群名>.conf    登记凭据，含凭据、0600；来源不同则不覆盖
（登记凭据可能是运维手工换过的，覆盖等于悄悄换掉“这份配置是谁的”。）

生成后还要做一件事：编辑 nodeferry.yaml 填上 listen.address（节点能连到的那个 IP），
再跑 nodeferry config check --role hub 确认这份配置能跑。

示例：nodeferry config init ~/.kube/a.conf ~/.kube/b.conf`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usagef("%s 需要至少一个 kubeconfig 文件（用法：%s <kubeconfig>...）",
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
			fmt.Fprintf(a.Out, "已把 %d 套集群写进执行机配置 %s（不含任何密钥）\n", len(resolved), hubPath)
			fmt.Fprintf(a.Out, "登记 kubeconfig 复制到 %s/（每套集群一个 <集群名>.conf，含凭据，0600）\n", kcDir)
			// 生成配置只是第一步：listen.address、证书、二进制与单元由 hub init 负责。
			// 这里不顺手替用户做（那是另一个命令的职责，也是另一个退出码的故事），
			// 但必须把"下一步跑什么"说清楚——手工填 listen.address 这条老路仍然有效。
			fmt.Fprintf(a.Out, "下一步：跑 %s hub init --kubeconfig <同一份 kubeconfig> 完成剩余步骤"+
				"（listen.address、证书、二进制、systemd 单元与启动）；也可以只手工填 %s 里的 listen.address 再跑 %s ca init\n",
				cmd.Root().Name(), hubPath, cmd.Root().Name())
			return nil
		},
	}
	return cmd
}
