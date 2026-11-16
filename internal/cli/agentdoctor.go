package cli

// `agent doctor`：只读体检。
//
// 两种形态（与 `agent install` 同构）：
//   - 执行机上：`agent doctor --node <机器>` / `--from-file <清单>`——经 SSH 调节点上**已经装好的**
//     那份二进制（`agent doctor --local`），把它的 JSON 结论讲人话、出报告；
//   - 节点本机：`agent doctor --local`——人读行走 stderr，stdout 只出 JSON（执行机要解析它）。
//
// 它**不推任何东西、不改任何文件**：体检不该改变被测对象。"装没装"本身就是一条结论（退 1），
// 而不是工具故障。
//
// 退出码（契约 §1）：0 全部通过；1 有 FAIL（含"没装"）；2 用法错；5 只是连不上（那些机器没被碰过）。

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/lifecycle"
	"github.com/scclabs/nodeferry/internal/logfile"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
)

func (a *App) newAgentDoctorCmd() *cobra.Command {
	var (
		nodes      []string
		fromFile   string
		local      bool
		dryRun     bool
		reportFile string
		sshUser    string
		sshPort    int
		sshKey     string
	)
	cmd := &cobra.Command{
		Use:   "doctor (--node <machine> | --from-file <list>)",
		Short: "Read-only health check: directories and permissions, key files, config, enrollment self-check, unit and service state",
		Long: `Health-check one node (or a batch), reporting for each check: "ok / problem / not run".

Checks (all run on the node itself; the exec host only collects results):
  machine identity, config, directories and permissions (0700/0755), key files (credentials and private keys must be 0600),
  service (unit present, running), enrollment self-check (agent run --once really connects to the hub once).

Two rules:
  - Read-only: pushes no files, changes no config, restarts no service. Not installed is itself a result (exit 1, not a tool fault).
  - Non-disruptive: when the service is already running, the enrollment self-check is SKIPPED (dialing again would fight the running agent for the same session);
    it is recorded as skip, not ok (calling an unchecked item good is the most misleading outcome).

Exit codes: 0 all passed; 1 some FAIL (including "not installed on this machine"); 2 usage error; 5 only unreachable (those machines were not touched).

Examples:
  nodeferry agent doctor --node cn-192-168-3-50
  nodeferry agent doctor --from-file gpu-nodes.txt
  nodeferry agent doctor --from-file gpu-nodes.txt --report doctor.json`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if local {
				return a.runAgentDoctorLocal(cmd.Context(), cmd, nodes, fromFile, reportFile, sshUser, sshKey, dryRun)
			}
			targets, err := installTargets(nodes, fromFile)
			if err != nil {
				return err
			}
			started := time.Now()
			res, err := lifecycle.AgentDoctor(cmd.Context(), lifecycle.DoctorRunOptions{
				Targets: targets,
				DryRun:  dryRun,
				SSH:     lifecycle.SSHOptions{User: sshUser, Port: sshPort, Key: sshKey},
				Log:     a.Log,
			})
			a.emitReport(reportFile, newAgentDoctorReport(res, err, started))
			a.printAgentDoctor(a.humanOut(reportFile), res, err)
			return doctorErr(res, err)
		},
	}
	cmd.Flags().StringArrayVar(&nodes, "node", nil,
		"target node: hostname or IP (repeatable; DNS and ~/.ssh/config aliases work)")
	cmd.Flags().StringVar(&fromFile, "from-file", "",
		"node list file (one node per line, # comments): same format as nodes --plain output")
	cmd.Flags().BoolVar(&local, "local", false,
		"node-local mode (invoked by the exec host over SSH): result is printed as JSON on stdout")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the checks that would run, without touching any node")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"write the machine-readable report as JSON to this file; - writes to stdout (human output then goes to stderr)")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH user (default root)")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "SSH port (default left to ssh itself: 22 or ~/.ssh/config)")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path (default left to the ssh agent and ~/.ssh/config)")
	return cmd
}

// runAgentDoctorLocal 是节点本机形态：结论走 stdout（JSON），人读行走 stderr。
func (a *App) runAgentDoctorLocal(ctx context.Context, cmd *cobra.Command, nodes []string,
	fromFile, reportFile, sshUser, sshKey string, dryRun bool) error {
	if len(nodes) > 0 || fromFile != "" {
		return usagef("--local is node-local mode: it does not accept --node / --from-file (those are exec-host options)")
	}
	if reportFile != "" {
		return usagef("--local has no --report: its stdout is the JSON read by the exec host (--report on the exec host is the summary)")
	}
	if dryRun {
		return usagef("--local has no --dry-run: it always checks for real on the node; use --dry-run on the exec host for the plan")
	}
	if sshUser != "" || sshKey != "" || cmd.Flags().Changed("ssh-port") {
		return usagef("--local does not use SSH: it runs on the node itself (--ssh-* belongs only to exec-host mode)")
	}
	res, err := lifecycle.AgentDoctorLocal(ctx, lifecycle.DoctorOptions{Log: a.Log})
	if err != nil {
		return err
	}
	fmt.Fprint(a.ErrOut, res.Text())
	out, err := res.JSON()
	if err != nil {
		return err
	}
	fmt.Fprint(a.Out, out)
	if res.Failed() {
		// 退出码必须跟着结论走：否则执行机只看到"命令成功"，而节点其实有问题。
		return fmt.Errorf("health check found %d problem(s)", countFailed(res.Checks))
	}
	return nil
}

// doctorErr 把批量结论翻成退出码：真实问题（1）> 连不上（5）。
//
// "没装"算真实问题（1）而不是连不上：SSH 是通的、机器好好的，要人去装。
func doctorErr(res *lifecycle.DoctorResult, err error) error {
	if err != nil {
		return err
	}
	if res == nil {
		return nil
	}
	// “只是连不上”才退 5：只要有任何一台真的查出问题（含没装、结论解析不了），就是 1。
	realProblem := false
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if (n.Err != nil && !n.Unreachable) || hasFailedCheck(n.Checks) {
			realProblem = true
			break
		}
	}
	if !realProblem && res.Unreachable() {
		return exitcode.Wrap(exitcode.NodeUnreachable,
			fmt.Errorf("some nodes are unreachable (SSH failed): those machines were not touched; fix the network or credentials and rerun the same command"))
	}
	if res.Failed() {
		return fmt.Errorf("%s: health check found problems (see the per-check details above and --report)", res.Target)
	}
	return nil
}

// printAgentDoctor 逐台打印结论。
func (a *App) printAgentDoctor(out io.Writer, res *lifecycle.DoctorResult, err error) {
	if res == nil {
		if err != nil {
			fmt.Fprintf(out, "health check did not start: %v\n", err)
		}
		return
	}
	if res.DryRun {
		fmt.Fprintf(out, "node health check plan (dry-run: no node was touched)\n")
		for i := range res.Nodes {
			n := &res.Nodes[i]
			fmt.Fprintf(out, "  %s：%s\n", n.Host, n.Checks[0].Reason)
		}
		return
	}
	ok, failed, unreachable := 0, 0, 0
	fmt.Fprintf(out, "node health check (exec host %s)\n", res.Target)
	for i := range res.Nodes {
		n := &res.Nodes[i]
		switch {
		case n.Err != nil && n.Unreachable:
			unreachable++
		case n.Err != nil || hasFailedCheck(n.Checks):
			failed++
		default:
			ok++
		}
		verdict := "ok  "
		switch {
		case n.Err != nil && n.Unreachable:
			verdict = "skip"
		case n.Err != nil || hasFailedCheck(n.Checks):
			verdict = "fail"
		}
		fmt.Fprintf(out, "  [%s] %s", verdict, n.Host)
		if n.MachineID != "" {
			fmt.Fprintf(out, "  machine-id %s", shortID(n.MachineID))
		}
		fmt.Fprintln(out)
		if n.Err != nil {
			fmt.Fprintf(out, "         · %v\n", n.Err)
			continue
		}
		for _, c := range n.Checks {
			fmt.Fprintf(out, "         · [%s] %s：%s\n", stepMark(c.State), c.Name, c.Reason)
		}
	}
	fmt.Fprintf(out, "summary: passed %d, problems %d, unreachable %d (total %d)\n", ok, failed, unreachable, len(res.Nodes))
	if err != nil {
		fmt.Fprintf(out, "health check failed: %v\n", err)
	}
}

// newAgentDoctorReport 造 `agent doctor` 的报告（每台一条 operations[]，检查项进 steps[]）。
func newAgentDoctorReport(res *lifecycle.DoctorResult, err error, started time.Time) *Report {
	rep := &Report{
		Schema:      ReportSchema,
		Kind:        ReportKindAgentDoctor,
		Version:     version.Version,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	if res == nil || len(res.Nodes) == 0 {
		rep.Operations = append(rep.Operations, ReportOperation{
			Target: hostnameOrFallback(), Action: ActionDoctor, Result: lifecycle.StepFailed,
			StartedAt: started.Format(time.RFC3339), FinishedAt: time.Now().Format(time.RFC3339),
			Operator: operatorName(), Reason: errText(err),
		})
		return rep
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		op := ReportOperation{
			Target:     n.Host,
			MachineID:  n.MachineID,
			Action:     ActionDoctor,
			Result:     lifecycle.StepDone,
			Changed:    false, // 体检永远不改东西：changed 恒为 false 是它的本质，不是"已是最新"
			StartedAt:  n.Started.Format(time.RFC3339),
			FinishedAt: finishTime(n.Finished),
			Operator:   operatorName(),
		}
		switch {
		case n.Err != nil && n.Unreachable:
			op.Result = lifecycle.StepSkipped
			op.Reason = n.Err.Error()
		case n.Err != nil:
			op.Result = lifecycle.StepFailed
			op.Reason = n.Err.Error()
		case hasFailedCheck(n.Checks):
			op.Result = lifecycle.StepFailed
			op.Reason = firstFailedReason(n.Checks)
		}
		op.Steps = make([]ReportStep, 0, len(n.Checks))
		for _, c := range n.Checks {
			op.Steps = append(op.Steps, ReportStep{Name: c.Name, State: c.State, Reason: c.Reason})
		}
		rep.Operations = append(rep.Operations, op)
	}
	return rep
}

func hasFailedCheck(checks []lifecycle.Check) bool {
	for _, c := range checks {
		if c.State == lifecycle.StepFailed {
			return true
		}
	}
	return false
}

func countFailed(checks []lifecycle.Check) int {
	n := 0
	for _, c := range checks {
		if c.State == lifecycle.StepFailed {
			n++
		}
	}
	return n
}

func firstFailedReason(checks []lifecycle.Check) string {
	for _, c := range checks {
		if c.State == lifecycle.StepFailed {
			return c.Name + "：" + c.Reason
		}
	}
	return ""
}

func finishTime(t time.Time) string {
	if t.IsZero() {
		return time.Now().Format(time.RFC3339)
	}
	return t.Format(time.RFC3339)
}

// `agent service --local`：节点本机形态的服务与日志——由执行机上的 `service status|restart|logs`
// 经 SSH 调用（设计稿 §3、§7.1）。
//
// 它存在的理由就是那条纪律：远程只跑 nodeferry 自己的子命令。若让执行机在节点上拼
// `systemctl ...`，白名单就退化成了"任意命令"（主机名与单元名只要有一个来自外部输入就完蛋）。
//
// stdout 是**原文**（status 正文、日志行），执行机原样转给人看。
func (a *App) newAgentServiceCmd() *cobra.Command {
	var (
		local  bool
		action string
		lines  int
	)
	cmd := &cobra.Command{
		Use:   "service --local --action status|restart|logs [--lines N]",
		Short: "service and logs in node-local mode (invoked by the exec host over SSH)",
		Long: `Service and logs in node-local mode. This is not a command for people to type: the exec host's
service status|restart|logs --node <machine> invokes it this way.

Why this layer exists: remote commands must be assembled only by nodeferry's own subcommands (design §7.1) —
if the exec host built systemctl calls on the node directly, the allowlist would degrade into "arbitrary command".

stdout is the raw systemctl / journalctl output, passed through to the operator unchanged by the exec host.

Exit codes: 0 success; 1 failure; 2 usage error.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !local {
				return usagef("agent service only has a node-local form: add --local (invoked by the exec host over SSH); " +
					"to manage nodes or the local hub from the exec host, use `nodeferry service status|restart|logs`")
			}
			switch action {
			case lifecycle.ServiceStatus, lifecycle.ServiceRestart, lifecycle.ServiceLogs:
			default:
				return usagef("--action accepts only %s / %s / %s (got %q)",
					lifecycle.ServiceStatus, lifecycle.ServiceRestart, lifecycle.ServiceLogs, action)
			}
			// 节点侧与执行机一致：主出口是 logs/ 下当天的 agent 运行日志，文件不在时退回 journal。
			logFile := ""
			if dir, derr := rolecfg.LogsDir(); derr == nil {
				logFile = filepath.Join(dir, logfile.FileName("agent", time.Now().Format("2006-01-02")))
			}
			out, err := lifecycle.AgentServiceLocal(cmd.Context(), lifecycle.ServiceOptions{
				Action:  action,
				Lines:   lines,
				LogFile: logFile,
			})
			if out != "" {
				fmt.Fprint(a.Out, out+"\n")
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&local, "local", false, "node-local mode (invoked by the exec host over SSH)")
	cmd.Flags().StringVar(&action, "action", "", "service action: status | restart | logs")
	cmd.Flags().IntVar(&lines, "lines", 0, "only meaningful for logs: how many recent lines (default 50)")
	return cmd
}
