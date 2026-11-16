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
		Long: `Service and logs. Which machine is managed is decided by the arguments (never guessed):

  nodeferry service status                     # local hub: systemctl status (no SSH)
  nodeferry service restart                    # local hub: restart and wait until it is really up
  nodeferry service logs --lines 200           # local hub: journalctl
  nodeferry service status --node 192.0.2.54   # agent on a node (via SSH)
  nodeferry service logs --in cluster-a --lines 100   # all nodes in this cluster

--node and --in are mutually exclusive. Neither given = local hub (it is on this machine, no need to go via SSH).

Exit codes: 0 success; 1 some machine failed; 2 usage error; 4 cannot reach hub (--in asks the hub for the roster); 5 cannot reach a node.`,
		Args: noArgs,
	}
	for _, spec := range []struct {
		name  string
		short string
		long  string
	}{
		{lifecycle.ServiceStatus, "show service status (local hub or agent on a node)",
			"Show the current state. **A bad state is still a successful answer**: when the unit is not running its raw status is printed anyway (that is exactly what to look at),\nonly \"cannot be determined\" counts as a failure."},
		{lifecycle.ServiceRestart, "restart the service and wait until it is really up",
			"Restart and wait for it to become active. Reporting only \"command returned 0\" is not enough: systemctl also returns 0 when the unit fails to start,\nso this polls until timeout and prints the recent logs together."},
		{lifecycle.ServiceLogs, "show service logs (journalctl)",
			"Show the last N log lines (default 50; --lines 0 also uses the default)."},
	} {
		cmd.AddCommand(a.newServiceActionCmd(spec.name, spec.short, spec.long))
	}
	return cmd
}

func (a *App) newServiceActionCmd(action, short, long string) *cobra.Command {
	var f serviceFlags
	cmd := &cobra.Command{
		Use:   action + " [--node <machine> | --in <cluster>]",
		Short: short,
		Long:  long,
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 给了却没用的参数必须报错：静默忽略会让人以为"我按 200 行取的"，而日志是别处的。
			if action != lifecycle.ServiceLogs && cmd.Flags().Changed("lines") {
				return usagef("--lines only applies to logs (%s does not fetch logs)", action)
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
		"target node: hostname or IP (repeatable; omit for the local hub)")
	cmd.Flags().StringVar(&f.inCluster, "in", "",
		"all nodes in this cluster (roster from the hub online view, reached one by one via SSH)")
	cmd.Flags().IntVar(&f.lines, "lines", 0, "only meaningful for logs: how many recent lines (default 50)")
	cmd.Flags().StringVar(&f.reportFile, "report", "",
		"write the machine-readable report as JSON to this file; - writes to stdout (human output then goes to stderr)")
	cmd.Flags().StringVar(&f.sshUser, "ssh-user", "", "SSH user (default root)")
	cmd.Flags().IntVar(&f.sshPort, "ssh-port", 0, "SSH port (default left to ssh itself: 22 or ~/.ssh/config)")
	cmd.Flags().StringVar(&f.sshKey, "ssh-key", "", "SSH private key path (default left to the ssh agent and ~/.ssh/config)")
	return cmd
}

// serviceTargets 解析"管哪台机器"。
//
// 返回 local=true 表示本机 hub（不经 SSH）：这是**默认**，因为 hub 就在这台机器上。
func (a *App) serviceTargets(ctx context.Context, f serviceFlags) (targets []string, local bool, err error) {
	if len(f.nodes) > 0 && f.inCluster != "" {
		return nil, false, usagef("--node and --in are mutually exclusive: use --node (repeatable) for a few machines, --in <cluster> for a whole cluster")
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
			return nil, false, fmt.Errorf("no online node in cluster %s: the hub online view is empty (first confirm the nodes are running `agent run`)", f.inCluster)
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
			"%w\nno service action was run on any machine. First confirm the hub is running (`nodeferry hub serve`); there is only one submit-surface socket "+
				"(the hub listens and the local side connects; same value), the local one read is %s", err, loaded.Path))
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
	return usagef("unrecognised service action %q", action)
}

// printService 打印逐台结果。
func (a *App) printService(out io.Writer, res *lifecycle.ServiceResult, err error) {
	if res == nil {
		if err != nil {
			fmt.Fprintf(out, "service operation did not start: %v\n", err)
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
	fmt.Fprintf(out, "service %s (exec host %s, %d node(s))\n", res.Action, res.Target, len(res.Nodes))
	for i := range res.Nodes {
		n := &res.Nodes[i]
		fmt.Fprintf(out, "== %s ==\n", n.Host)
		if body := strings.TrimRight(n.Output, "\n"); body != "" {
			fmt.Fprintf(out, "%s\n", body)
		}
		switch {
		case n.Err != nil && n.Unreachable:
			fmt.Fprintf(out, "  [skip] unreachable (this machine was not touched): %v\n", n.Err)
		case n.Err != nil:
			fmt.Fprintf(out, "  [fail] %v\n", n.Err)
		}
	}
	if failed+unreachable > 0 {
		fmt.Fprintf(out, "summary: succeeded %d, failed %d, unreachable %d (total %d)\n",
			len(res.Nodes)-failed-unreachable, failed, unreachable, len(res.Nodes))
	}
	if err != nil {
		fmt.Fprintf(out, "service operation incomplete: %v\n", err)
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
		return fmt.Errorf("service operation failed on some machines (see the per-machine output above and --report)")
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
			return fmt.Errorf("service operation failed on some machines (including unreachable ones; see the output above)")
		}
		return exitcode.Wrap(exitcode.NodeUnreachable,
			fmt.Errorf("some nodes are unreachable (SSH failed): those machines were not touched; fix the network or credentials and rerun the same command"))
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
