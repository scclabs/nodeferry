package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/notify"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// newNotifyCmd 是批次结束通知的命令组（契约 contract-notify.md）。
func (a *App) newNotifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "notify",
		Short: "batch notifications to WeCom / Feishu group bots",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "test",
		Short: "send a test message to every configured channel",
		Long: `Send one test message to every notify.channels entry of nodeferry.yaml and report each result.
Run it on the executor host: it needs the webhook files and network access to the bot endpoint.
It sends directly, without the retry queue, and does not need a running hub.

Exit codes: 0 all delivered; 1 a channel failed or none is configured; 2 usage error`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 只校验 notify 段：发测试消息不该要求整份 hub 配置已经能起服务。
			loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
			if err != nil {
				return err
			}
			cfg := loaded.Config.Notify
			if len(cfg.Channels) == 0 {
				return fmt.Errorf("no notify.channels configured in %s", loaded.Path)
			}
			if err := errors.Join(cfg.Validate(), cfg.CheckFiles()); err != nil {
				return err
			}
			now := time.Now()
			ev := notify.NewTestEvent(now)
			var failed []error
			for _, c := range cfg.Targets() {
				if err := notify.Send(cmd.Context(), c, ev, now); err != nil {
					fmt.Fprintf(a.Out, "%s: failed: %v\n", c.Type, err)
					failed = append(failed, fmt.Errorf("%s: not delivered", c.Type))
					continue
				}
				fmt.Fprintf(a.Out, "%s: delivered\n", c.Type)
			}
			return errors.Join(failed...)
		},
	})
	return cmd
}
