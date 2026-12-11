// Command nodeferry 是跨集群节点摆渡工具。
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/scclabs/nodeferry/internal/cli"
)

func main() {
	// Ctrl-C / SIGTERM 只取消 ctx，不写任何"取消状态"：每一步都可安全重做，
	// 中断后重跑同一条命令即可（工具按节点现状重新选路）。已推送的远端临时目录由命令流程在取消后清理，
	// 每个节点的清理最多再等 30 秒。在信号处理里做半吊子回滚，
	// 恰恰是最危险的：它会在最没有信息的时候做破坏性动作。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(cli.Execute(ctx))
}
