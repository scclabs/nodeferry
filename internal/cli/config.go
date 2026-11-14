package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/config"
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
（~/.nodeferry/config.yaml —— 工具只读这一个位置）。

工具负责所有能算出来的东西：集群短名、CA 指纹、完整控制面列表、apiServer。你只需要给出
kubeconfig——集群名与地址始终来自你的输入，工具不预设任何集群，也不会替某一套环境写死地址。`,
		Args: noArgs,
		// 只有本命令跳过"配置里必须有集群"这一条（AllowEmptyClusters）：其余形态校验照旧。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.setupNoClusters() },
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

生成到这三个位置（目录会自动创建）：
  ~/.nodeferry/config.yaml                v0.6.x 的旧配置（过渡期仍生成：move 启动时加载校验，config check 不读）
  ~/.nodeferry/hub.yaml 的 clusters        hub 的集群注册表（C/S 版从这里取集群身份）
  ~/.nodeferry/kubeconfig/<集群名>.conf    hub 按约定读的登记凭据（契约 §5.2）

config.yaml 与 hub.yaml 不含任何密钥（只有集群名、控制面 IP、CA 指纹），已存在时拒绝覆盖
——要重来就先删掉它。登记 kubeconfig 里含凭据，落盘权限 0600，内容与来源不同也不会覆盖
（那可能是运维手工换过的凭据，覆盖等于悄悄换掉「这份配置是谁的」）。

生成后还要做一件事：编辑 hub.yaml 填上 listen.address（**节点能连到的那个 IP**），
再跑 nodeferry config check --role hub 确认这份配置能跑。`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usagef("%s 需要至少一个 kubeconfig 文件（用法：%s <kubeconfig>...）",
					cmd.CommandPath(), cmd.CommandPath())
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// 写哪儿：--config 说了算，否则就是配置的唯一位置。
			out := a.Flags.configPath
			if out == "" {
				var err error
				if out, err = config.ConfigPath(); err != nil {
					return err
				}
			}
			resolved, err := setup.Resolve(cmd.Context(), setup.Options{Log: a.Log}, args)
			if err != nil {
				return err
			}
			if err := writeConfigFile(out, setup.Render(resolved)); err != nil {
				return err
			}
			hubPath, kcDir, err := a.landRoleArtifacts(resolved)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "已生成 %s（%d 套集群，不含任何密钥）\n", out, len(resolved))
			fmt.Fprintf(a.Out, "已写入 hub 配置 %s，登记 kubeconfig 复制到 %s/（每套集群一个 <集群名>.conf）\n",
				hubPath, kcDir)
			fmt.Fprintf(a.Out, "下一步：编辑 %s 填上 listen.address（节点能连到的那个 IP），再跑 %s config check --role hub\n",
				hubPath, cmd.Root().Name())
			fmt.Fprintf(a.Out, "（%s 仍然生成：v0.6.x 的命令读它，U5 删除 SSH 全链后只留 hub 那一侧）\n", out)
			return nil
		},
	}
	return cmd
}

// writeConfigFile 写配置文件（目录按需创建）：不覆盖已有文件——那可能正在被使用，
// 也可能是你自己手改过的；要重来就先删掉它。
func writeConfigFile(path, content string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s 已存在：要重新生成请先删掉它", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建目录 %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf("写 %s: %w", path, err)
	}
	return nil
}
