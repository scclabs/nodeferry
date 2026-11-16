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
		Use:   "doctor (--node <机器> | --from-file <清单>)",
		Short: "只读体检：目录与权限、关键文件、配置、接入自检、单元与服务状态",
		Long: `体检一台（或一批）节点，逐项给出"没问题 / 有问题 / 这项没跑"。

检查项（都在节点本机跑，执行机只收结论）：
  机器身份、配置、目录与权限（0700/0755）、关键文件（凭据与私钥必须 0600）、
  服务（单元在不在、在不在跑）、接入自检（agent run --once 真的连一次 hub）。

两条纪律：
  - 只读：不推文件、不改配置、不重启服务。装没装本身就是一条结论（"没装"退 1，不是工具故障）。
  - 不扰动：服务已经在跑时**跳过**接入自检（再拨一次会与在跑的 agent 抢同一条会话）——
    这一项记为 skip，而不是 ok（把没查的东西说成好的最误事）。

退出码：0 全部通过；1 有 FAIL（含"这台机器还没装"）；2 用法错；5 只是连不上（那些机器没有被碰过）。

示例：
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
		"目标节点：主机名或 IP（可重复；DNS 与 ~/.ssh/config 的别名都可用）")
	cmd.Flags().StringVar(&fromFile, "from-file", "",
		"节点清单文件（每行一台，# 注释）：与 nodes --plain 的输出同格式，可直接喂")
	cmd.Flags().BoolVar(&local, "local", false,
		"节点本机形态（由执行机经 SSH 调用）：结论按 JSON 出在 stdout")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "只打印将要执行的检查，不碰任何一台节点")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"机器可读报告写成 JSON 到该文件；给 - 则写 stdout（此时人读输出改走 stderr）")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH 用户（默认 root）")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "SSH 端口（默认交给 ssh 自己决定，即 22 或 ~/.ssh/config）")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH 私钥路径（默认交给 ssh agent 与 ~/.ssh/config）")
	return cmd
}

// runAgentDoctorLocal 是节点本机形态：结论走 stdout（JSON），人读行走 stderr。
func (a *App) runAgentDoctorLocal(ctx context.Context, cmd *cobra.Command, nodes []string,
	fromFile, reportFile, sshUser, sshKey string, dryRun bool) error {
	if len(nodes) > 0 || fromFile != "" {
		return usagef("--local 是节点本机形态：不接受 --node / --from-file（那是执行机上的用法）")
	}
	if reportFile != "" {
		return usagef("--local 没有 --report：它的 stdout 就是给执行机读的 JSON（执行机侧的 --report 才是汇总）")
	}
	if dryRun {
		return usagef("--local 没有 --dry-run：它本来就是“在节点上真查一遍”；执行机侧的计划用 --dry-run")
	}
	if sshUser != "" || sshKey != "" || cmd.Flags().Changed("ssh-port") {
		return usagef("--local 不涉及 SSH：它就跑在节点本机上（--ssh-* 只属于执行机形态）")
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
		return fmt.Errorf("体检发现 %d 项问题", countFailed(res.Checks))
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
			fmt.Errorf("有节点连不上（SSH 不可达）：那些机器没有被碰过，修好网络或凭据后重跑同一条命令即可"))
	}
	if res.Failed() {
		return fmt.Errorf("%s：体检发现问题（逐项明细见上面的输出与 --report）", res.Target)
	}
	return nil
}

// printAgentDoctor 逐台打印结论。
func (a *App) printAgentDoctor(out io.Writer, res *lifecycle.DoctorResult, err error) {
	if res == nil {
		if err != nil {
			fmt.Fprintf(out, "体检未开始：%v\n", err)
		}
		return
	}
	if res.DryRun {
		fmt.Fprintf(out, "节点体检计划（dry-run：没有碰任何一台节点）\n")
		for i := range res.Nodes {
			n := &res.Nodes[i]
			fmt.Fprintf(out, "  %s：%s\n", n.Host, n.Checks[0].Reason)
		}
		return
	}
	ok, failed, unreachable := 0, 0, 0
	fmt.Fprintf(out, "节点体检（执行机 %s）\n", res.Target)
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
	fmt.Fprintf(out, "汇总：通过 %d，有问题 %d，连不上 %d（共 %d）\n", ok, failed, unreachable, len(res.Nodes))
	if err != nil {
		fmt.Fprintf(out, "体检未通过：%v\n", err)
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
		Short: "节点本机形态的服务与日志（由执行机经 SSH 调用）",
		Long: `节点本机形态的服务与日志。这不是给人日常敲的命令：执行机上的
service status|restart|logs --node <机器> 就是这么调它的。

为什么要有这一层：远程命令必须只由 nodeferry 自己的子命令拼成（设计稿 §7.1）——
让执行机在节点上直接拼 systemctl，白名单就退化成了“任意命令”。

stdout 是 systemctl / journalctl 的原文，执行机原样转给人看。

退出码：0 成功；1 失败；2 用法错。`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !local {
				return usagef("agent service 只有节点本机形态：加 --local（由执行机经 SSH 调用）；" +
					"在执行机上要管节点或本机 hub，用 `nodeferry service status|restart|logs`")
			}
			switch action {
			case lifecycle.ServiceStatus, lifecycle.ServiceRestart, lifecycle.ServiceLogs:
			default:
				return usagef("--action 只认 %s / %s / %s（得到 %q）",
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
	cmd.Flags().BoolVar(&local, "local", false, "节点本机形态（由执行机经 SSH 调用）")
	cmd.Flags().StringVar(&action, "action", "", "服务动作：status | restart | logs")
	cmd.Flags().IntVar(&lines, "lines", 0, "只对 logs 有意义：取最近多少行（默认 50）")
	return cmd
}
