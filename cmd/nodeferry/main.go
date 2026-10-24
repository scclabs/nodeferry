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
	// Ctrl-C / SIGTERM 只取消，不做清理：平移的状态机负责把"进行到哪一步"写进台账，
	// 中断后可以 resume 续跑，这比在信号处理里做半吊子回滚安全得多。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(cli.Execute(ctx))
}
