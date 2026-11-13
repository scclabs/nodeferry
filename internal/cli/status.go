package cli

import (
	"fmt"
	"net"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/rolecfg"
)

// dialTimeout 是"hub 在不在"这个问题的等待上限。
//
// 两秒足够本地 unix socket 应答（没人监听时几乎立刻返回 ENOENT/ECONNREFUSED）；
// 再长只会让"hub 没起来"看起来像卡住，而运维此刻要的是立刻知道该去看哪台机器。
const dialTimeout = 2 * time.Second

// newStatusCmd 查看 hub 与批次状态。
//
// 当前阶段它回答的只有一个问题：**hub 的提交面在不在**。
// 这不是权宜之计，而是退出码契约要求的一件事（docs/refactor/contract-cli-errors.md）：
// 「hub 未监听」必须能与「节点执行失败」分开——前者什么都没做，重跑即可；
// 后者可能已经动过节点，处置方式完全不同。
func (a *App) newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "查看 hub 与批次状态",
		Long: `检查 hub 的提交面（unix socket）是否可达。

退出码：
  0  hub 在监听，可以提交任务
  4  连不上 hub（hub 没启动或没监听）——什么都**没有**提交，重跑即可
  1  move 配置本身不可用（socket 路径非法等）

为什么单列退出码 4：它与"节点执行失败"必须分开。前者没进入任何破坏性步骤，
告警该去看 hub 进程；后者可能已经动了节点，要去看节点。
（批次与节点级状态由 U4 接上真正的提交面协议。）`,
		Args: noArgs,
		// 与 version 同理：这条命令恰恰用在"环境可能有问题"的时候，
		// 不该先被 v0.6.x 的 config.yaml 拦住（新角色配置由 rolecfg 自己读）。
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			loaded, err := rolecfg.LoadMove(rolecfg.Options{})
			if err != nil {
				return err
			}
			sock := loaded.Config.Socket
			conn, err := net.DialTimeout("unix", sock, dialTimeout)
			if err != nil {
				return exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
					"连不上 hub 的提交面 %s: %w\n"+
						"hub 没在跑（或没监听这个 socket）——本次没有提交任何任务。\n"+
						"排查顺序：hub 进程是否在跑；提交面路径与 hub 侧是否一致（来自 %s）",
					sock, err, loaded.Path))
			}
			_ = conn.Close()
			fmt.Fprintf(a.Out, "hub 提交面可达: %s\n", sock)
			fmt.Fprintln(a.Out, "（当前只判可达性：批次与节点状态由 U4 接上，见 docs/refactor/dev-plan-by-boundary.md）")
			return nil
		},
	}
}
