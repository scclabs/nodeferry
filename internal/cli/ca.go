package cli

import (
	"errors"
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
		Short: "certificate and trust-anchor tools",
		Args:  noArgs,
		Long: `Generate and manage the hub-side certificates.

The CA must be created explicitly by a person and cannot be auto-created at hub start: changing the CA private key invalidates every issued certificate at once,
and all running agents disconnect together. Making it an explicit command means "restart the hub and the CA got replaced" cannot happen.`,
		// 与 version 同理：证书工具用在"配置可能还不完整"的时候；只校验全局标志。
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.prepare() },
	}
	cmd.AddCommand(a.newCAInitCmd())
	return cmd
}

func (a *App) newCAInitCmd() *cobra.Command {
	var cn string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "create the hub CA and server certificate",
		Long: `Generate four files (paths come from the pki section of nodeferry.yaml; default ~/.nodeferry/pki/):
  ca.crt / ca.key      hub CA: the certificate is distributed to nodes as the trust anchor; the private key must stay on the hub machine
  hub.crt / hub.key    hub server certificate: SAN taken from listen.address and the local hostname

The SAN must be listen.address (0.0.0.0 or a domain name would leave the agent's verification without a definite target, so it is refused outright).
If they already exist, the whole command is refused: nothing is overwritten and no half set is left; changing the CA requires re-enrolling all nodes, which must be a human decision.

Example: nodeferry ca init --cn nodeferry-hub-ca`,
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
				return fmt.Errorf("nodeferry.yaml (%s) has no listen.address: it is the server certificate SAN, "+
					"the certificate cannot be issued without it. First set **the IP nodes can reach** (not 0.0.0.0, not a domain name)", loaded.Path)
			}
			// 非空之外还要合格，判据只有一份实现（`hub init --listen` 走的是同一个方法）：
			// 0.0.0.0 / 回环 / 域名都不能进 SAN——证书签出去就改不了，而症状是所有 agent 握手失败。
			// 这一段本命令的帮助文本早就写过（"refused outright"），就该由它自己兑现。
			if err := (rolecfg.Listen{Address: addr, Port: h.Listen.Port}).Validate(); err != nil {
				return fmt.Errorf("listen.address in %s cannot be the server certificate SAN: %w", loaded.Path, err)
			}

			// 生成规则全在 identity.InitHubCA 里（与 `hub init` 共用同一份实现）：
			// 四件套齐全即 ErrCAExists（不覆盖），只齐一部分直接报错（不留半套）。
			files := identity.CAFiles{
				CACert:     h.PKI.CACert,
				CAKey:      h.PKI.CAKey,
				ServerCert: h.PKI.ServerCert,
				ServerKey:  h.PKI.ServerKey,
			}
			hosts := []string{addr}
			if hn, err := os.Hostname(); err == nil && strings.TrimSpace(hn) != "" && hn != addr {
				// 主机名只作补充：agent 连的是地址，主机名是方便人在同一台机器上用名字访问。
				hosts = append(hosts, hn)
			}
			fp, err := identity.InitHubCA(files, cn, hosts)
			if errors.Is(err, identity.ErrCAExists) {
				return fmt.Errorf("the four certificate files already exist (%v): `ca init` does not overwrite existing certificates and does not fill in half a set — "+
					"changing the CA invalidates all issued certificates immediately and every node must re-enroll; this must be a human decision. "+
					"to start over, first back up and delete these four files manually", files.Paths())
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "generated the CA and hub server certificate:\n  %s\n  %s\n  %s\n  %s\n",
				h.PKI.CACert, h.PKI.CAKey, h.PKI.ServerCert, h.PKI.ServerKey)
			fmt.Fprintf(a.Out, "server certificate SAN: %s\n", strings.Join(hosts, ", "))
			fmt.Fprintf(a.Out, "CA fingerprint (the agent's trust anchor): %s\n", fp)
			fmt.Fprintf(a.Out, "private keys stay on this machine: do not distribute %s and %s (mode 0600)\n", h.PKI.CAKey, h.PKI.ServerKey)
			fmt.Fprintln(a.Out, "next: deliver ca.crt together with a long-lived enrollment credential to the node (contract §2.2)")
			return nil
		},
	}
	cmd.Flags().StringVar(&cn, "cn", "nodeferry-hub-ca", "CA CommonName (affects only the name in the certificate, not verification)")
	return cmd
}
