package cli

// `service status|restart|logs`：服务与日志。同一个命令管两种机器（设计稿 §3）：
//
//   - 不给 --node / --in = **本机 hub**：直接 systemctl / journalctl，不经 SSH；
//   - 给了 = **节点上的 agent**：经 SSH 跑节点本机的 `agent service --local`（远程命令仍然是
//     nodeferry 自己的子命令，不在节点上跑裸 systemctl）。
//
// 为什么两条路合在一条命令里：运维在一个故障现场问的是"这套东西现在怎么样"，
// 而"hub 在不在跑"与"节点上的 agent 在不在跑"是同一个问题的两半；分成两条命令只会让人记错名字。
//
// 输出就是交付物：自己不加工 status 的正文与日志行（只加一行"== 哪台 =="的头），
// 退出码按契约给（0 / 1 / 2 / 4 / 5）。

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/lifecycle"
	"github.com/scclabs/nodeferry/internal/logfile"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/systemd"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// serviceFlags 是三个子命令共用的旋钮。
type serviceFlags struct {
	nodes      []string
	inCluster  string
	lines      int
	reportFile string
	sshUser    string
	sshPort    int
	sshKey     string
}

func (a *App) newServiceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "service and logs: manages the local hub by default; with --node / --in, manages the agents on nodes",
		Long: `服务与日志。管哪台机器由参数决定（不猜）：

  nodeferry service status                     # 本机 hub：systemctl status（不经 SSH）
  nodeferry service restart                    # 本机 hub：重启并等它真的起来
  nodeferry service logs --lines 200           # 本机 hub：journalctl
  nodeferry service status --node 192.0.2.54   # 节点上的 agent（经 SSH）
  nodeferry service logs --in cluster-a --lines 100   # 该集群的全部节点

--node 与 --in 二选一。都不给 = 本机 hub（它就在这台机器上，没必要绕 SSH）。

退出码：0 成功；1 有机器失败；2 用法错；4 连不上 hub（--in 要问 hub 要名单）；5 连不上节点。`,
		Args: noArgs,
	}
	for _, spec := range []struct {
		name  string
		short string
		long  string
	}{
		{lifecycle.ServiceStatus, "看服务状态（本机 hub 或节点上的 agent）",
			"看现状。**现状不好也是成功回答**：单元没在跑时照样把它的状态原文打出来（那正是要看的），\n只有“查不出来”才算失败。"},
		{lifecycle.ServiceRestart, "重启服务并等它真的起来",
			"重启并等它变成 active。只报“命令返回 0”是不够的：单元起不来时 systemctl 也会返回 0，\n因此这里会轮询到超时，并把最近的日志一起打出来。"},
		{lifecycle.ServiceLogs, "看服务日志（journalctl）",
			"看最近 N 行日志（默认 50；--lines 0 也取默认）。"},
	} {
		cmd.AddCommand(a.newServiceActionCmd(spec.name, spec.short, spec.long))
	}
	return cmd
}

func (a *App) newServiceActionCmd(action, short, long string) *cobra.Command {
	var f serviceFlags
	cmd := &cobra.Command{
		Use:   action + " [--node <机器> | --in <集群>]",
		Short: short,
		Long:  long,
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 给了却没用的参数必须报错：静默忽略会让人以为"我按 200 行取的"，而日志是别处的。
			if action != lifecycle.ServiceLogs && cmd.Flags().Changed("lines") {
				return usagef("--lines 只对 logs 有意义（%s 不取日志）", action)
			}
			started := time.Now()
			targets, local, err := a.serviceTargets(cmd.Context(), f)
			if err != nil {
				a.emitReport(f.reportFile, newServiceReport(action, targets, nil, err, started))
				return err
			}
			if local {
				return a.runServiceLocal(cmd.Context(), action, f)
			}
			res, err := lifecycle.AgentService(cmd.Context(), lifecycle.ServiceRunOptions{
				Targets: targets,
				Action:  action,
				Lines:   f.lines,
				SSH:     lifecycle.SSHOptions{User: f.sshUser, Port: f.sshPort, Key: f.sshKey},
				Log:     a.Log,
			})
			a.emitReport(f.reportFile, newServiceReport(action, targets, res, err, started))
			a.printService(a.humanOut(f.reportFile), res, err)
			return serviceErr(res, err)
		},
	}
	cmd.Flags().StringArrayVar(&f.nodes, "node", nil,
		"目标节点：主机名或 IP（可重复；不给就是本机 hub）")
	cmd.Flags().StringVar(&f.inCluster, "in", "",
		"该集群的全部节点（经 hub 的在线视图取名单，逐个经 SSH）")
	cmd.Flags().IntVar(&f.lines, "lines", 0, "只对 logs 有意义：取最近多少行（默认 50）")
	cmd.Flags().StringVar(&f.reportFile, "report", "",
		"机器可读报告写成 JSON 到该文件；给 - 则写 stdout（此时人读输出改走 stderr）")
	cmd.Flags().StringVar(&f.sshUser, "ssh-user", "", "SSH 用户（默认 root）")
	cmd.Flags().IntVar(&f.sshPort, "ssh-port", 0, "SSH 端口（默认交给 ssh 自己决定，即 22 或 ~/.ssh/config）")
	cmd.Flags().StringVar(&f.sshKey, "ssh-key", "", "SSH 私钥路径（默认交给 ssh agent 与 ~/.ssh/config）")
	return cmd
}

// serviceTargets 解析"管哪台机器"。
//
// 返回 local=true 表示本机 hub（不经 SSH）：这是**默认**，因为 hub 就在这台机器上。
func (a *App) serviceTargets(ctx context.Context, f serviceFlags) (targets []string, local bool, err error) {
	if len(f.nodes) > 0 && f.inCluster != "" {
		return nil, false, usagef("--node 与 --in 只能二选一：少量机器用 --node（可重复），整群用 --in <集群>")
	}
	if len(f.nodes) == 0 && f.inCluster == "" {
		return nil, true, nil
	}
	if f.inCluster != "" {
		hosts, err := a.clusterHosts(ctx, f.inCluster)
		if err != nil {
			return nil, false, err
		}
		if len(hosts) == 0 {
			return nil, false, fmt.Errorf("集群 %s 里没有任何在线节点：hub 的在线视图是空的（先确认节点在跑 `agent run`）", f.inCluster)
		}
		return hosts, false, nil
	}
	return f.nodes, false, nil
}

// clusterHosts 从 hub 的在线视图里取某集群的节点地址。
//
// 为什么问 hub 而不是读 kubeconfig：kubeconfig 里的 Node 列表包含**还没装 agent**的机器，
// 对着它们跑 service 只会得到一串“连不上”；而这里要的是“哪些机器上真的该有 agent”。
// 服务动作会直连这些机器，因此 hub 连不上时退 4（契约 §2）——与 move / status / nodes 同一句话。
func (a *App) clusterHosts(ctx context.Context, cluster string) ([]string, error) {
	loaded, err := rolecfg.LoadHubClient(rolecfg.Options{})
	if err != nil {
		return nil, err
	}
	conn, err := hub.DialSubmit(ctx, loaded.Config.Socket)
	if err != nil {
		return nil, exitcode.Wrap(exitcode.HubUnreachable, fmt.Errorf(
			"%w\n本次没有对任何机器执行服务动作。先确认 hub 在跑（`nodeferry hub serve`）；提交面 socket 只有一份"+
				"（hub 监听、本机连接，同一个值），本机读的是 %s", err, loaded.Path))
	}
	defer func() { _ = conn.Close() }()
	resp, err := wire.NewHubSubmitClient(conn).Status(ctx, &wire.StatusRequest{})
	if err != nil {
		return nil, submitError(err)
	}
	return clusterHostsFrom(nodeRows(resp.GetNodes()), cluster), nil
}

// clusterHostsFrom 从在线视图挑出该集群的机器，并给出**可作 SSH 目标**的地址。
//
// 这里必须取主机部分：在线视图的 Address 是 hub 看到的对端地址，带着 agent 拨号时的临时端口
// （真机 2026-11-15 踩过：`agent upgrade --in maas` 把 `192.168.3.50:57300` 当 SSH 目标，
// scp 报 "dest open \"57300:/tmp/...\": No such file or directory"）。没有 Address 时退回名字
// （DNS 与 ~/.ssh/config 的别名都可用）。
func clusterHostsFrom(rows []nodeRow, cluster string) []string {
	var hosts []string
	for _, row := range rows {
		if row.ClusterKey != cluster {
			continue
		}
		host := hostOnlyAddr(row.Address)
		if host == "" {
			host = strings.TrimSpace(row.Name)
		}
		if host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// runServiceLocal 是"本机 hub"那一半：直接 systemctl / journalctl。
func (a *App) runServiceLocal(ctx context.Context, action string, f serviceFlags) error {
	unit := systemd.HubUnit
	switch action {
	case lifecycle.ServiceStatus:
		out, err := lifecycle.AgentServiceLocal(ctx, lifecycle.ServiceOptions{Action: action, Unit: unit})
		fmt.Fprint(a.Out, out+"\n")
		return err
	case lifecycle.ServiceRestart:
		out, err := lifecycle.AgentServiceLocal(ctx, lifecycle.ServiceOptions{Action: action, Unit: unit})
		if out != "" {
			fmt.Fprint(a.Out, out+"\n")
		}
		return err
	case lifecycle.ServiceLogs:
		// 主出口是 logs/ 下当天的 hub 运行日志；文件不在时 AgentServiceLocal 退回 journal 并标明来源。
		logFile := ""
		if dir, err := rolecfg.LogsDir(); err == nil {
			logFile = filepath.Join(dir, logfile.FileName("hub", time.Now().Format("2006-01-02")))
		}
		out, err := lifecycle.AgentServiceLocal(ctx, lifecycle.ServiceOptions{Action: action, Unit: unit, Lines: f.lines, LogFile: logFile})
		if out != "" {
			fmt.Fprint(a.Out, out+"\n")
		}
		return err
	}
	return usagef("不认识的服务动作 %q", action)
}

// printService 打印逐台结果。
func (a *App) printService(out io.Writer, res *lifecycle.ServiceResult, err error) {
	if res == nil {
		if err != nil {
			fmt.Fprintf(out, "服务操作未开始：%v\n", err)
		}
		return
	}
	failed, unreachable := 0, 0
	for i := range res.Nodes {
		n := &res.Nodes[i]
		switch {
		case n.Err != nil && n.Unreachable:
			unreachable++
		case n.Err != nil:
			failed++
		}
	}
	fmt.Fprintf(out, "服务 %s（执行机 %s，%d 台）\n", res.Action, res.Target, len(res.Nodes))
	for i := range res.Nodes {
		n := &res.Nodes[i]
		fmt.Fprintf(out, "== %s ==\n", n.Host)
		if body := strings.TrimRight(n.Output, "\n"); body != "" {
			fmt.Fprintf(out, "%s\n", body)
		}
		switch {
		case n.Err != nil && n.Unreachable:
			fmt.Fprintf(out, "  [skip] 连不上（这台没有被碰过）：%v\n", n.Err)
		case n.Err != nil:
			fmt.Fprintf(out, "  [fail] %v\n", n.Err)
		}
	}
	if failed+unreachable > 0 {
		fmt.Fprintf(out, "汇总：成功 %d，失败 %d，连不上 %d（共 %d）\n",
			len(res.Nodes)-failed-unreachable, failed, unreachable, len(res.Nodes))
	}
	if err != nil {
		fmt.Fprintf(out, "服务操作未完成：%v\n", err)
	}
}

// serviceErr 把结果翻成退出码：真实失败（1）> 连不上节点（5）。
func serviceErr(res *lifecycle.ServiceResult, err error) error {
	if err != nil {
		return err
	}
	if res == nil {
		return nil
	}
	if res.Failed() && !res.Unreachable() {
		return fmt.Errorf("有机器上的服务操作失败（明细见上面的逐台输出与 --report）")
	}
	if res.Failed() {
		real := false
		for i := range res.Nodes {
			if res.Nodes[i].Err != nil && !res.Nodes[i].Unreachable {
				real = true
				break
			}
		}
		if real {
			return fmt.Errorf("有机器上的服务操作失败（含连不上的那几台，明细见上面的输出）")
		}
		return exitcode.Wrap(exitcode.NodeUnreachable,
			fmt.Errorf("有节点连不上（SSH 不可达）：那些机器没有被碰过，修好网络或凭据后重跑同一条命令即可"))
	}
	return nil
}

// newServiceReport 造服务操作的报告（每台一条 operations[]）。
func newServiceReport(action string, targets []string, res *lifecycle.ServiceResult, err error, started time.Time) *Report {
	rep := &Report{
		Schema:      ReportSchema,
		Kind:        ReportKindService,
		Version:     version.Version,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	actionName := map[string]string{
		lifecycle.ServiceStatus:  ActionServiceStatus,
		lifecycle.ServiceRestart: ActionServiceRestart,
		lifecycle.ServiceLogs:    ActionServiceLogs,
	}[action]
	if res == nil {
		names := targets
		if len(names) == 0 {
			names = []string{hostnameOrFallback()}
		}
		for _, name := range names {
			rep.Operations = append(rep.Operations, ReportOperation{
				Target: name, Action: actionName,
				Result:    resultOr(err),
				StartedAt: started.Format(time.RFC3339), FinishedAt: time.Now().Format(time.RFC3339),
				Operator: operatorName(), Reason: errText(err),
			})
		}
		return rep
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		op := ReportOperation{
			Target:     n.Host,
			Action:     actionName,
			Result:     lifecycle.StepDone,
			StartedAt:  n.Started.Format(time.RFC3339),
			FinishedAt: finishTime(n.Finished),
			Operator:   operatorName(),
		}
		if n.Err != nil {
			op.Reason = n.Err.Error()
			if n.Unreachable {
				op.Result = lifecycle.StepSkipped
			} else {
				op.Result = lifecycle.StepFailed
			}
		}
		rep.Operations = append(rep.Operations, op)
	}
	return rep
}

func resultOr(err error) string {
	if err != nil {
		return lifecycle.StepFailed
	}
	return lifecycle.StepDone
}
