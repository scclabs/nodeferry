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
		Short: "配置工具（从 kubeconfig 生成集群注册表）",
		Long: `从 kubeconfig 推导集群注册表，生成一份可以直接用的配置文件
（~/.nodeferry/nodeferry.yaml —— 位置固定，没有第二个开关）。

工具负责所有能算出来的东西：集群短名、CA 指纹、完整控制面列表、apiServer。你只需要给出
kubeconfig——集群名与地址始终来自你的输入，工具不预设任何集群，也不会替某一套环境写死地址。`,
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
		Short: "从 kubeconfig 生成集群注册表",
		Long: `把 kubeconfig 变成一份配置文件。输入只有一种：kubeconfig 文件（一个或多个；
一个文件里有多个集群也能用，合并过的 ~/.kube/config 直接给它就行）。

工具替你推导全部其余信息：
  集群短名      ← kubeconfig 里的 cluster 名（缺失、重复或过于通用时用文件路径推导，仍冲突则加序号）
  caFingerprint ← kubeconfig 的 CA 公钥 DER 的 sha256（离线算出，不碰集群）
  controlPlanes ← API 里带控制面角色的节点 InternalIP（**完整列表**，节点代理 upstream 的期望值）
  apiServer     ← 控制面列表的第一个

注意 kubeconfig 里的 server 常常是 LB VIP 或域名，而控制面列表是给节点的代理 upstream 用的
（节点连的必须是真实的控制面地址）；server 只用来访问 API，不会被当成控制面。

示例：
  nodeferry config init ~/.kube/a.conf ~/.kube/b.conf

手边没有 kubeconfig 时，先从任一控制面取一份（工具访问 API 与读 CA 都靠它）：
  scp root@192.0.2.21:/etc/kubernetes/admin.conf ./cluster-b.conf

生成到这两个位置（目录会自动创建）：
  ~/.nodeferry/nodeferry.yaml 的 clusters  执行机的集群注册表（hub 从这里取集群身份）
  ~/.nodeferry/kubeconfig/<集群名>.conf    hub 按约定读的登记凭据（契约 §5.2）

nodeferry.yaml 不含任何密钥（只有集群名、控制面 IP、CA 指纹），已存在的 clusters 会被这份登记覆盖
——它的内容全部来自你给的 kubeconfig；登记 kubeconfig 里含凭据，落盘权限 0600，内容与来源不同也不会覆盖
（那可能是运维手工换过的凭据，覆盖等于悄悄换掉「这份配置是谁的」）。

生成后还要做一件事：编辑 nodeferry.yaml 填上 listen.address（**节点能连到的那个 IP**），
再跑 nodeferry config check --role hub 确认这份配置能跑。`,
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
			hubPath, kcDir, err := a.landRoleArtifacts(resolved)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "已把 %d 套集群写进执行机配置 %s（不含任何密钥）\n", len(resolved), hubPath)
			fmt.Fprintf(a.Out, "登记 kubeconfig 复制到 %s/（每套集群一个 <集群名>.conf，含凭据，0600）\n", kcDir)
			fmt.Fprintf(a.Out, "下一步：编辑 %s 填上 listen.address（节点能连到的那个 IP），再跑 %s config check --role hub\n",
				hubPath, cmd.Root().Name())
			return nil
		},
	}
	return cmd
}
