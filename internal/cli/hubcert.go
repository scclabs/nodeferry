package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// newHubCertCmd 是 hub 服务端证书的运维入口。组本身可运行：拼错的子命令以用法错误退出，
// 而不是 cobra 默认的"打印帮助、退出 0"（那会让人以为续期已经做了）。
func (a *App) newHubCertCmd() *cobra.Command {
	var addSANs []string
	renew := &cobra.Command{
		Use:   "renew",
		Short: "re-issue the hub server certificate with the existing CA (CA untouched, hot-loaded, no restart)",
		Args:  noArgs,
		RunE:  func(*cobra.Command, []string) error { return a.runHubCertRenew(addSANs) },
	}
	renew.Flags().StringArrayVar(&addSANs, "add-san", nil, "additional SAN: IP or domain name (repeatable; the existing names are kept)")
	cmd := &cobra.Command{
		Use:   "cert",
		Short: "hub server certificate maintenance",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(renew)
	return cmd
}

func (a *App) runHubCertRenew(addSANs []string) error {
	for _, h := range addSANs {
		if strings.TrimSpace(h) == "" { // identity 会静默跳过空项，这里必须自己拦成用法错误（退出码 2）
			return usagef("--add-san must not be empty: give an IP or domain name, e.g. --add-san 192.0.2.10")
		}
	}
	loaded, err := rolecfg.LoadHub(rolecfg.Options{}) // 与 hub token 同一条配置路径
	if err != nil {
		return err
	}
	pki := loaded.Config.PKI // 落盘规则全在 identity.RenewServerCert
	leaf, err := identity.RenewServerCert(identity.CAFiles{CACert: pki.CACert, CAKey: pki.CAKey, ServerCert: pki.ServerCert, ServerKey: pki.ServerKey}, addSANs...)
	if err != nil {
		return err
	}
	names := append([]string{}, leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		names = append(names, ip.String())
	}
	fmt.Fprintf(a.Out, "server certificate renewed: %s\n  serial: %s\n  not after: %s\n  SAN: %s\n"+
		"a running hub loads the new certificate within about 5 seconds (no restart needed); enrolled nodes need no action\n",
		pki.ServerCert, leaf.SerialNumber.String(), leaf.NotAfter.UTC().Format(time.RFC3339), strings.Join(names, ", "))
	return nil
}
