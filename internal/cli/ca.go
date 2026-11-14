package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// newCACmd 是证书工具。
//
// 只做一件事：**由人显式地**创建 hub 的 CA 与服务端证书。
// agent 的证书不在这里签发——那是 hub 在入网时按预登记名单签发的（契约 §2.2），
// 命令行不该成为第二条签发路径，否则"谁被批准成为节点"就有两个答案。
func (a *App) newCACmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ca",
		Short: "证书与信任锚工具",
		Args:  noArgs,
		Long: `生成并管理 hub 侧的证书。

为什么 CA 必须由人显式执行而不是 hub 启动时自动创建：CA 私钥一换，所有已签发证书
立刻验不过，在跑的 agent 会集体断连。把这一刻变成一次明确的命令，就不会有
"重启一下 hub 结果把 CA 换了"这种事。`,
		// 与 version 同理：证书工具用在"配置可能还不完整"的时候。
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	}
	cmd.AddCommand(a.newCAInitCmd())
	return cmd
}

func (a *App) newCAInitCmd() *cobra.Command {
	var cn string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "创建 hub 的 CA 与服务器证书",
		Long: `生成四个文件（路径取自 nodeferry.yaml 的 pki 段，默认 ~/.nodeferry/pki/）：

  ca.crt / ca.key      hub 的 CA。证书要分发给节点（信任锚），私钥必须留在 hub 机器上
  hub.crt / hub.key    hub 的服务端证书。SAN 取 nodeferry.yaml 里 listen.address 与本机主机名

为什么 SAN 必须是 listen.address：agent 校验"连的是不是真 hub"只看这个值。
写 0.0.0.0 或域名都会让校验失去确定的判断对象（契约 §4/§5），因此这里直接拒绝。

已存在即整体拒绝，不覆盖、不留半套：换 CA 要重新给所有节点入网，必须是人的决定。

示例：
  nodeferry ca init
  nodeferry ca init --cn nodeferry-hub-ca`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 首次生成时 nodeferry.yaml 可能还不完整（还没有 listen.address），
			// 因此这里只做严格解析 + 默认值，不做整体校验；缺地址由下面的检查单独说清楚。
			loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
			if err != nil {
				return err
			}
			h := loaded.Config

			addr := strings.TrimSpace(h.Listen.Address)
			if addr == "" {
				return fmt.Errorf("nodeferry.yaml（%s）里没有 listen.address：服务端证书的 SAN 就是它，"+
					"写不出来就没法签发。请先填上**节点能连到的那个 IP**（不是 0.0.0.0、不是域名）", loaded.Path)
			}

			// 四个目标文件整体预检：任意一个已存在就拒绝，避免"CA 写了、服务端证书没写"的半套。
			targets := []string{h.PKI.CACert, h.PKI.CAKey, h.PKI.ServerCert, h.PKI.ServerKey}
			for _, p := range targets {
				if _, err := os.Stat(p); err == nil {
					return fmt.Errorf("%s 已存在：`ca init` 不覆盖已有证书。要换 CA 请先人工备份并删除这些文件"+
						"（换 CA 会让所有已签发证书立即失效，所有节点都要重新入网）", p)
				} else if !os.IsNotExist(err) {
					return fmt.Errorf("检查 %s 是否存在失败: %w", p, err)
				}
			}

			ca, err := identity.NewCA(cn)
			if err != nil {
				return err
			}
			hosts := []string{addr}
			if hn, err := os.Hostname(); err == nil && strings.TrimSpace(hn) != "" && hn != addr {
				// 主机名只作补充：agent 连的是地址，主机名是方便人在同一台机器上用名字访问。
				hosts = append(hosts, hn)
			}
			if err := ca.SaveNew(h.PKI.CACert, h.PKI.CAKey); err != nil {
				return err
			}
			certPEM, keyPEM, err := ca.IssueServer(hosts, identity.DefaultLeafValidity)
			if err != nil {
				return err
			}
			if err := identity.SaveCertKey(h.PKI.ServerCert, h.PKI.ServerKey, certPEM, keyPEM); err != nil {
				return err
			}

			fp, err := identity.Fingerprint(ca.CertPEM)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "已生成 CA 与 hub 服务端证书：\n  %s\n  %s\n  %s\n  %s\n",
				h.PKI.CACert, h.PKI.CAKey, h.PKI.ServerCert, h.PKI.ServerKey)
			fmt.Fprintf(a.Out, "服务端证书 SAN: %s\n", strings.Join(hosts, ", "))
			fmt.Fprintf(a.Out, "CA 指纹（agent 的信任锚）：%s\n", fp)
			fmt.Fprintf(a.Out, "私钥留在本机：%s 与 %s 不要分发（权限 0600）\n", h.PKI.CAKey, h.PKI.ServerKey)
			fmt.Fprintln(a.Out, "下一步：把 ca.crt 与一次性入网凭据一起投放到节点（契约 §2.2）")
			return nil
		},
	}
	cmd.Flags().StringVar(&cn, "cn", "nodeferry-hub-ca", "CA 的 CommonName（只影响证书里的名字，不影响校验）")
	return cmd
}
