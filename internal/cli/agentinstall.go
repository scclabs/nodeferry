package cli

// `agent install`：把一台（或一批）节点从"刚上电、只有一个 IP"推到"agent 在跑并接进 hub"。
//
// 两种形态，**同一份实现的两端**：
//   - 执行机上：`agent install --node <机器>` / `--from-file <清单>`——经 SSH 推二进制、登记 machine-id、
//     一批一次重启 hub、把凭据喂给节点、逐台安装并验收（编排在 internal/lifecycle）；
//   - 节点本机：`agent install --local`——由执行机经 SSH 调用，凭据走 stdin，所有写入在本机完成。
//
// 本文件只做三件事：收参数、把结果讲成人话、决定退出码。
//
// 退出码（契约 §1）：0 成功（含"已是最新"）；1 有节点在节点上执行失败；2 用法错；
// 4 连不上 hub（提交面）；5 有节点连不上（SSH 不可达，那台机器没有被碰过）。

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/lifecycle"
	"github.com/scclabs/nodeferry/internal/version"
)

func (a *App) newAgentInstallCmd() *cobra.Command {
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
		Use:   "install (--node <machine> | --from-file <list>)",
		Short: "install and enroll nodes (push binary → register → deliver credentials → install unit → self-check)",
		Long: `Install and enroll nodes; no manual step is needed on the node side.

The exec-host form (default) runs in four rounds; the order is set by two hard constraints:
  1. Push the binary to each node, verify sha256, and have the node report its own machine-id and current state;
  2. Register this batch of machine-ids **at once** in identity.enrolled in nodeferry.yaml, then **restart the hub once**
     (the hub has no live config reload: without a restart, newly registered machines will be refused on enrollment);
  3. Fetch or issue enrollment credentials per node (reuse if present, do not resend);
  4. Pass the credentials to the node's binary per node over stdin; it writes locally: install the binary,
     place agent.yaml and credentials (0600), install the systemd unit, run an agent run --once self-check, and start the service.

One failure does not stop the rest: the others proceed and a summary is printed at the end. Idempotent: rerunning reports "already latest" per item, does not rewrite files, restart services,
or resend credentials (entries already in the roster do not trigger a restart).

Node-local form: --local is invoked by the exec host over SSH (credentials come in on stdin, stdout prints only the
machineId/installed/enrolled/unit key-value lines read by the exec host); used to reproduce the same path by hand when troubleshooting.

Exit codes: 0 success (including "already latest"); 1 some node failed while running; 2 usage error; 4 cannot reach hub;
5 some nodes unreachable (SSH failed; that machine was not touched; rerun after fixing).

Examples:
  nodeferry agent install --node cn-192-168-3-50
  nodeferry agent install --from-file gpu-nodes.txt
  nodeferry agent install --from-file gpu-nodes.txt --dry-run
  cat enroll.yaml | nodeferry agent install --local      # on the node (troubleshooting)`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if local {
				return a.runAgentInstallLocal(cmd.Context(), cmd, dryRun, nodes, fromFile, reportFile, sshUser, sshKey)
			}
			targets, err := installTargets(nodes, fromFile)
			if err != nil {
				return err
			}
			started := time.Now()
			res, err := lifecycle.AgentInstall(cmd.Context(), lifecycle.InstallOptions{
				Targets: targets,
				DryRun:  dryRun,
				SSH:     lifecycle.SSHOptions{User: sshUser, Port: sshPort, Key: sshKey},
				Log:     a.Log,
			})
			// 报告**先写**：失败时它才是最有用的东西（哪几台到了哪一步）。
			a.emitReport(reportFile, newAgentInstallReport(res, err, started))
			a.printAgentInstall(a.humanOut(reportFile), res, err)
			return installErr(res, err)
		},
	}
	cmd.Flags().StringArrayVar(&nodes, "node", nil,
		"target node: hostname or IP (repeatable; DNS and ~/.ssh/config aliases work)")
	cmd.Flags().StringVar(&fromFile, "from-file", "",
		"node list file (one node per line, # comments): same format as nodes --plain output")
	cmd.Flags().BoolVar(&local, "local", false,
		"node-local mode (invoked by the exec host over SSH): read enrollment credentials from stdin and install locally")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the plan only; touch no node and write no file")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"write the machine-readable report as JSON to this file; - writes to stdout (human output then goes to stderr)")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH user (default root)")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "SSH port (default left to ssh itself: 22 or ~/.ssh/config)")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path (default left to the ssh agent and ~/.ssh/config)")
	return cmd
}

// installTargets 把 --node / --from-file 合成一份目标清单。
func installTargets(nodes []string, fromFile string) ([]string, error) {
	if len(nodes) > 0 && fromFile != "" {
		return nil, usagef("--node and --from-file are mutually exclusive: use --node (repeatable) for a few machines, --from-file <file> for a batch")
	}
	if fromFile != "" {
		// 与 move --nodes 用同一个解析器：清单格式只该有一处实现（每行一台、# 注释）。
		return readNodeList(fromFile)
	}
	if len(nodes) == 0 {
		return nil, usagef("which machine to install? give --node <machine> (repeatable) or --from-file <list>")
	}
	return nodes, nil
}

// runAgentInstallLocal 是节点本机形态：所有写入发生在这台机器上。
func (a *App) runAgentInstallLocal(ctx context.Context, cmd *cobra.Command, dryRun bool,
	nodes []string, fromFile, reportFile, sshUser, sshKey string) error {
	if len(nodes) > 0 || fromFile != "" {
		return usagef("--local is node-local mode: it does not accept --node / --from-file (those are exec-host options)")
	}
	if reportFile != "" {
		return usagef("--local has no --report: its stdout is the machineId/installed/enrolled/unit lines read by the exec host (a real install adds one changed line), " +
			"writing a report would pollute this protocol (--report on the exec host is the human-readable summary)")
	}
	if sshUser != "" || sshKey != "" || cmd.Flags().Changed("ssh-port") {
		return usagef("--local does not use SSH: it runs on the node itself (--ssh-* belongs only to exec-host mode)")
	}
	token, err := io.ReadAll(a.In)
	if err != nil {
		return fmt.Errorf("failed to read stdin (enrollment credentials): %w", err)
	}
	if !dryRun && len(token) == 0 {
		return usagef("node-local mode needs enrollment credentials piped in on stdin (this is how `agent install --node` on the exec host does it); " +
			"when run by hand, use `cat ~/.nodeferry/enroll.yaml | nodeferry agent install --local`")
	}
	res, err := lifecycle.AgentInstallLocal(ctx, lifecycle.LocalOptions{
		Token:  token,
		DryRun: dryRun,
		Log:    a.Log,
	})
	// 人读步骤走 stderr，stdout 只留机器可读的 kv 行（执行机要解析它）。
	if res != nil {
		for _, s := range res.Steps {
			fmt.Fprintf(a.ErrOut, "  [%s] %s：%s\n", stepMark(s.State), s.Name, s.Reason)
		}
	}
	if err != nil {
		return err
	}
	if res != nil {
		fmt.Fprint(a.Out, res.Probe.Text())
	}
	return nil
}

// installErr 把批量结果翻成退出码：真实失败（1）> 连不上节点（5）> 连不上 hub（4）。
//
// 顺序不能反：有人被碰过（退 1）比“整批都没碰过”（退 5 / 4）更需要人去现场核对；
// 而“hub 没起来”要单独报——它要看的是 hub 进程，不是节点（退 1 会把人送错地方）。
func installErr(res *lifecycle.InstallResult, err error) error {
	if err != nil {
		return err
	}
	if res == nil {
		return nil
	}
	failed, hubDown := false, false
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if n.Err == nil {
			continue
		}
		if code, ok := exitcode.Of(n.Err); ok && code == exitcode.HubUnreachable {
			hubDown = true
			continue
		}
		if !n.Unreachable {
			failed = true
		}
	}
	switch {
	case failed:
		return fmt.Errorf("%s: some nodes failed while running on the node (see the per-node output above and --report)", res.Target)
	case res.Unreachable():
		return exitcode.Wrap(exitcode.NodeUnreachable,
			fmt.Errorf("some nodes are unreachable (SSH failed): those machines were not touched; fix the network or credentials and rerun the same command"))
	case hubDown:
		return exitcode.Wrap(exitcode.HubUnreachable,
			fmt.Errorf("the submit surface did not come back after the hub restart: no node started installing. First check the hub (process and listener), then rerun the same command"))
	}
	return nil
}

// printAgentInstall 打印逐台结论与汇总。
func (a *App) printAgentInstall(out io.Writer, res *lifecycle.InstallResult, err error) {
	if res == nil {
		if err != nil {
			fmt.Fprintf(out, "install did not start: %v\n", err)
		}
		return
	}
	if res.DryRun {
		fmt.Fprintf(out, "node install plan (dry-run: no node was touched)\n")
		fmt.Fprintf(out, "  targets: %d (%s)\n", len(res.Nodes), joinOr(hostsOf(res), "(none)"))
		for _, s := range res.Nodes[0].Steps {
			fmt.Fprintf(out, "  [%s] %s：%s\n", stepMark(s.State), s.Name, s.Reason)
		}
		fmt.Fprintf(out, "remove --dry-run to execute.\n")
		return
	}

	ok, failed, unreachable := 0, 0, 0
	fmt.Fprintf(out, "node install (exec host %s)\n", res.Target)
	for i := range res.Nodes {
		n := &res.Nodes[i]
		switch {
		case n.Err == nil:
			ok++
			fmt.Fprintf(out, "  [ok  ] %s  machine-id %s  enrolled %v  service %s%s\n",
				n.Host, shortID(n.MachineID), n.Enrolled, orDash(n.Service), changedWord(n.Changed))
		case n.Unreachable:
			unreachable++
			fmt.Fprintf(out, "  [skip] %s  unreachable (this machine was not touched): %v\n", n.Host, n.Err)
		default:
			failed++
			fmt.Fprintf(out, "  [fail] %s：%v\n", n.Host, n.Err)
		}
		if n.Err != nil {
			for _, s := range n.Steps {
				fmt.Fprintf(out, "         · [%s] %s：%s\n", stepMark(s.State), s.Name, s.Reason)
			}
		}
	}
	switch {
	case res.RegistryChanged && res.HubHotReloaded:
		fmt.Fprintf(out, "  roster: registered new machine-ids → hot-reloaded by running hub (no restart needed)\n")
	case res.RegistryChanged && res.HubRestarted:
		fmt.Fprintf(out, "  roster: registered new machine-ids → hub restarted once (so it reloads config)\n")
	case res.RegistryChanged:
		fmt.Fprintf(out, "  roster: registered new machine-ids; the hub could not be restarted this time — new entries take effect only after the hub restarts\n")
	default:
		fmt.Fprintf(out, "  roster: these machine-ids were already registered (config unchanged, hub not restarted)\n")
	}
	fmt.Fprintf(out, "summary: succeeded %d, failed %d, unreachable %d (total %d)\n", ok, failed, unreachable, len(res.Nodes))
	if err != nil {
		fmt.Fprintf(out, "install incomplete: %v\n", err)
	}
}

// newAgentInstallReport 造 `agent install` 的机器可读报告（每台一条 operations[]）。
func newAgentInstallReport(res *lifecycle.InstallResult, err error, started time.Time) *Report {
	rep := &Report{
		Schema:      ReportSchema,
		Kind:        ReportKindAgentInstall,
		Version:     version.Version,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	if res == nil || len(res.Nodes) == 0 {
		// 连目标都没解析出来（用法错/配置读不了）：也要产出一份合法报告，
		// 否则读报告的人看到的是"文件不存在"，而不是"这次没开始"。
		rep.Operations = append(rep.Operations, ReportOperation{
			Target: hostnameOrFallback(), Action: ActionInstall, Result: lifecycle.StepFailed,
			StartedAt: started.Format(time.RFC3339), FinishedAt: time.Now().Format(time.RFC3339),
			Operator: operatorName(), Reason: errText(err),
		})
		return rep
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		op := ReportOperation{
			Target:    n.Host,
			MachineID: n.MachineID,
			Action:    ActionInstall,
			Result:    lifecycle.StepDone,
			Changed:   n.Changed,
			StartedAt: n.Started.Format(time.RFC3339),
			FinishedAt: func() string {
				if n.Finished.IsZero() {
					return time.Now().Format(time.RFC3339)
				}
				return n.Finished.Format(time.RFC3339)
			}(),
			Operator: operatorName(),
		}
		if n.Err != nil {
			if n.Unreachable {
				// “未执行”与“失败”严格分开（契约 §4）：连不上的机器没有被碰过，重跑即可。
				op.Result = lifecycle.StepSkipped
			} else if code, ok := exitcode.Of(n.Err); ok && code == exitcode.HubUnreachable {
				// hub 没回来：节点侧同样什么都没开始，也是“未执行”（退出码 4，不是 1）。
				op.Result = lifecycle.StepSkipped
			} else {
				op.Result = lifecycle.StepFailed
			}
			op.Reason = n.Err.Error()
		}
		op.Steps = make([]ReportStep, 0, len(n.Steps))
		for _, s := range n.Steps {
			op.Steps = append(op.Steps, ReportStep{Name: s.Name, State: s.State, Reason: s.Reason})
		}
		rep.Operations = append(rep.Operations, op)
	}
	if res.DryRun {
		// dry-run 的报告也是报告：它要说清"什么都没做"。
		for i := range rep.Operations {
			rep.Operations[i].Result = lifecycle.StepSkipped
			rep.Operations[i].Reason = "dry-run: not executed"
		}
	}
	return rep
}

func hostsOf(res *lifecycle.InstallResult) []string {
	out := make([]string, 0, len(res.Nodes))
	for i := range res.Nodes {
		out = append(out, res.Nodes[i].Host)
	}
	return out
}

// stepMark 是人读输出的前缀（与 hub init 同一套词汇）。
func stepMark(state string) string {
	switch state {
	case lifecycle.StepDone:
		return "ok  "
	case lifecycle.StepSkipped:
		return "skip"
	default:
		return "fail"
	}
}

// shortID 只印 machine-id 的前 12 位：人读输出里够定位了，完整值在报告里。
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12] + "…"
	}
	if id == "" {
		return "(unknown)"
	}
	return id
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
