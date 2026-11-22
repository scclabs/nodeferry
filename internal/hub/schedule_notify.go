package hub

import (
	"bytes"
	"context"
	"os/exec"
	"time"

	"github.com/scclabs/nodeferry/internal/schedule"
)

// cmdNotifier 把告警事件发给配置的外部命令（schedule.notifyCmd）。
//
// 形态（研究底稿 §四选项 1，运维已确认接受 root 执行固定命令）：
//   - argv 形式 exec，不经 shell，无参数替换——命令路径在配置校验时已固定为
//     绝对路径且可执行（rolecfg.Schedule.validate）；
//   - 事件是一行 JSON，从 stdin 传给命令；
//   - 5 秒超时：告警是旁路，卡住的告警命令不能拖住调度循环；
//   - 失败只记 hub 日志：尽力而为，绝不影响评估与搬动。
type cmdNotifier struct {
	cmd string
	log logger
}

// newCmdNotifier 返回执行 notifyCmd 的 Notifier。cmd 为空时返回 nil（不告警）。
func newCmdNotifier(cmd string, log logger) schedule.Notifier {
	if cmd == "" {
		return nil
	}
	return cmdNotifier{cmd: cmd, log: log}
}

func (n cmdNotifier) Notify(e schedule.Event) {
	payload, err := schedule.MarshalEvent(e)
	if err != nil {
		n.log.Error("schedule: encode notify event failed", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, n.cmd)
	c.Stdin = bytes.NewReader(payload)
	// WaitDelay：CommandContext 只杀直接子进程；脚本再 fork 出的孙进程（如
	// `sh -c 'sleep 30'`）继承的管道写端还开着，Wait 会一直读到管道关闭才返回。
	// 给等待也戴上期限——超时后强制断开，读到的部分输出照常返回。
	c.WaitDelay = 5 * time.Second
	if out, err := c.CombinedOutput(); err != nil {
		n.log.Error("schedule: notify command failed (scheduling continues)", "cmd", n.cmd, "err", err, "output", string(out))
	}
}
