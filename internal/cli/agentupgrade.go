package cli

// `agent upgrade` 与 `agent uninstall`：一条命令把一批节点升上去 / 卸干净（设计稿 §6.3）。
//
// 两者的差别不在于"做多少事"，而在于**动不动 hub**：
//   - upgrade 不碰 hub（machine-id 没变，名单不用改），所以 hub 挂着也能升级；
//   - uninstall 要撤销预登记，改完名单要重启一次 hub（`--keep-registry` 可跳过）。
//
// 退役（undeploy）在这份设计里**不是**一个命令：先把机器卸干净、再用 `move` 把它挪走，
// 两步各自可查、可重跑；合成一条"退役"只会让"卸到一半"变成一个说不清的中间态。

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/lifecycle"
	"github.com/scclabs/nodeferry/internal/version"
)

// ---------------------------------------------------------------------------
// agent upgrade

func (a *App) newAgentUpgradeCmd() *cobra.Command {
	var (
		nodes      []string
		fromFile   string
		inCluster  string
		local      bool
		dryRun     bool
		reportFile string
		sshUser    string
		sshPort    int
		sshKey     string
	)
	cmd := &cobra.Command{
		Use:   "upgrade (--node <machine> | --in <cluster> | --from-file <list>)",
		Short: "replace nodeferry on the node with this run's binary (old version kept as .bak; untouched if identical)",
		Long: `Replace nodeferry on the node with this run's binary.

Order (design §6.3): push binary → compute sha256 on the node and compare with the exec host → replace only if equal (same-dir tmp + rename
atomic replace) → back up the old version as nodeferry.bak → restart the service and wait until it is really up.

Three rules:
  - When the content is identical, **do nothing**: no inode change, no service restart (rerunning an upgrade should not disturb a running agent);
  - **No automatic rollback**: nodeferry.bak is the rollback point; rolling back is a human decision, and the report states where it is;
  - Upgrading **does not touch the hub** (machine-id is unchanged, the roster need not change), so it works even if the hub is down.

If the machine is not installed yet, refuse outright ("upgrade" must not silently become an install without credentials) — use agent install for new machines.

Exit codes: 0 success (including "already latest"); 1 some FAIL; 2 usage error; 5 unreachable only.

Examples:
  nodeferry agent upgrade --node cn-192-168-3-50
  nodeferry agent upgrade --in maas --report upgrade.json
  nodeferry agent upgrade --from-file gpu-nodes.txt --dry-run`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if local {
				return a.runAgentUpgradeLocal(cmd.Context(), cmd, nodes, fromFile, inCluster, reportFile, sshUser, sshKey, dryRun)
			}
			targets, err := a.lifecycleTargets(cmd.Context(), nodes, fromFile, inCluster)
			if err != nil {
				return err
			}
			started := time.Now()
			res, err := lifecycle.AgentUpgrade(cmd.Context(), lifecycle.UpgradeRunOptions{
				Targets: targets,
				DryRun:  dryRun,
				SSH:     lifecycle.SSHOptions{User: sshUser, Port: sshPort, Key: sshKey},
			})
			a.emitReport(reportFile, newAgentUpgradeReport(res, err, started))
			a.printAgentUpgrade(a.humanOut(reportFile), res, err)
			return upgradeErr(res, err)
		},
	}
	cmd.Flags().StringArrayVar(&nodes, "node", nil,
		"target node: hostname or IP (repeatable; DNS and ~/.ssh/config aliases work)")
	cmd.Flags().StringVar(&fromFile, "from-file", "",
		"node list file (one node per line, # comments): same format as nodes --plain output")
	cmd.Flags().StringVar(&inCluster, "in", "",
		"all nodes in this cluster (roster taken from the hub online view)")
	cmd.Flags().BoolVar(&local, "local", false,
		"node-local mode (invoked by the exec host over SSH): replace itself with the running binary")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the steps that would run, without touching any node")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"write the machine-readable report as JSON to this file; - writes to stdout (human output then goes to stderr)")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH user (default root)")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "SSH port (default left to ssh itself: 22 or ~/.ssh/config)")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path (default left to the ssh agent and ~/.ssh/config)")
	return cmd
}

// runAgentUpgradeLocal 是节点本机形态：人读步骤走 stderr，stdout 只出 kv 行（执行机按它解析）。
func (a *App) runAgentUpgradeLocal(ctx context.Context, cmd *cobra.Command, nodes []string,
	fromFile, inCluster, reportFile, sshUser, sshKey string, dryRun bool) error {
	if len(nodes) > 0 || fromFile != "" || inCluster != "" {
		return usagef("--local is node-local mode: it does not accept --node / --in / --from-file (those are exec-host options)")
	}
	if reportFile != "" {
		return usagef("--local has no --report: its stdout is the key-value lines read by the exec host (--report on the exec host is the summary)")
	}
	if dryRun {
		return usagef("--local has no --dry-run: it always replaces for real on the node; use --dry-run on the exec host for the plan")
	}
	if sshUser != "" || sshKey != "" || cmd.Flags().Changed("ssh-port") {
		return usagef("--local does not use SSH: it runs on the node itself (--ssh-* belongs only to exec-host mode)")
	}
	res, err := lifecycle.AgentUpgradeLocal(ctx, lifecycle.UpgradeOptions{})
	if res != nil {
		for _, s := range res.Steps {
			fmt.Fprintf(a.ErrOut, "[%s] %s：%s\n", stepMark(s.State), s.Name, s.Reason)
		}
		fmt.Fprint(a.Out, res.Text())
	}
	return err
}

// printAgentUpgrade 逐台打印。
func (a *App) printAgentUpgrade(out io.Writer, res *lifecycle.UpgradeResult, err error) {
	if res == nil {
		if err != nil {
			fmt.Fprintf(out, "upgrade did not start: %v\n", err)
		}
		return
	}
	if res.DryRun {
		fmt.Fprintln(out, "node upgrade plan (dry-run: no node was touched)")
		for i := range res.Nodes {
			n := &res.Nodes[i]
			fmt.Fprintf(out, "  %s: push binary → verify sha256 → replace (old version kept as .bak) → restart service\n", n.Host)
		}
		return
	}
	ok, unchanged, failed, unreachable := 0, 0, 0, 0
	fmt.Fprintf(out, "node upgrade (exec host %s)\n", res.Target)
	for i := range res.Nodes {
		n := &res.Nodes[i]
		switch {
		case n.Err != nil && n.Unreachable:
			unreachable++
		case n.Err != nil:
			failed++
		case !n.Changed:
			unchanged++
		default:
			ok++
		}
		verdict := "ok  "
		switch {
		case n.Err != nil && n.Unreachable:
			verdict = "skip"
		case n.Err != nil:
			verdict = "fail"
		case !n.Changed:
			verdict = "same"
		}
		fmt.Fprintf(out, "  [%s] %s", verdict, n.Host)
		if n.MachineID != "" {
			fmt.Fprintf(out, "  machine-id %s", shortID(n.MachineID))
		}
		fmt.Fprintln(out)
		if n.Err != nil {
			fmt.Fprintf(out, "         · %v\n", n.Err)
		}
		if n.Changed {
			fmt.Fprintf(out, "         · replaced; rollback point %s (copy it back and restart)\n", n.Backup)
		} else if n.Err == nil {
			fmt.Fprintf(out, "         · already latest (unchanged)\n")
		}
		if n.Unit != "" {
			fmt.Fprintf(out, "         · service: %s\n", n.Unit)
		}
	}
	fmt.Fprintf(out, "summary: upgraded %d, already latest %d, failed %d, unreachable %d (total %d)\n",
		ok, unchanged, failed, unreachable, len(res.Nodes))
	if err != nil {
		fmt.Fprintf(out, "upgrade incomplete: %v\n", err)
	}
}

// upgradeErr 把结果翻成退出码：真实失败（1）> 连不上（5）。
func upgradeErr(res *lifecycle.UpgradeResult, err error) error {
	if err != nil {
		return err
	}
	if res == nil || !res.Failed() {
		return nil
	}
	real := false
	for i := range res.Nodes {
		if res.Nodes[i].Err != nil && !res.Nodes[i].Unreachable {
			real = true
			break
		}
	}
	if real || !res.Unreachable() {
		return fmt.Errorf("some nodes failed to upgrade (see the per-node output above and --report)")
	}
	return exitcode.Wrap(exitcode.NodeUnreachable,
		fmt.Errorf("some nodes are unreachable (SSH failed): those machines were not touched; fix the network or credentials and rerun the same command"))
}

// newAgentUpgradeReport 造升级报告。
func newAgentUpgradeReport(res *lifecycle.UpgradeResult, err error, started time.Time) *Report {
	if res == nil {
		return lifecycleReport(ReportKindAgentUpgrade, ActionUpgrade, err, started, nil, 0)
	}
	return lifecycleReport(ReportKindAgentUpgrade, ActionUpgrade, err, started,
		func(i int) (host, machineID, result string, changed bool, reason, backup string, steps []lifecycle.Step, when time.Time) {
			n := &res.Nodes[i]
			result, reason = lifecycle.StepDone, ""
			if n.Err != nil {
				reason = n.Err.Error()
				result = lifecycle.StepFailed
				if n.Unreachable {
					result = lifecycle.StepSkipped
				}
			} else if !n.Changed {
				result, reason = lifecycle.StepDone, "already latest (unchanged)"
			}
			return n.Host, n.MachineID, result, n.Changed, reason, n.Backup, n.Steps, n.Finished
		}, len(res.Nodes))
}

// ---------------------------------------------------------------------------
// agent uninstall

func (a *App) newAgentUninstallCmd() *cobra.Command {
	var (
		nodes        []string
		fromFile     string
		local        bool
		keepRegistry bool
		dryRun       bool
		reportFile   string
		sshUser      string
		sshPort      int
		sshKey       string
	)
	cmd := &cobra.Command{
		Use:   "uninstall (--node <machine> | --from-file <list>)",
		Short: "fully uninstall nodes: stop services, remove units, clean ~/.nodeferry, and revoke the pre-registration on the exec host",
		Long: `Fully uninstall nodes. The order is the reverse of install: stop service → remove unit → daemon-reload → clean ~/.nodeferry.

Then (unless --keep-registry) remove these machines' machine-ids from identity.enrolled on the exec host,
and restart the hub once — the hub has no live config reload, so changing the roster without a restart changes nothing.

Two rules:
  - Idempotent: a machine that is already clean is not pretended to have done work, and is not a failure ("already absent" means "fully uninstalled");
  - Verify after deleting: before reporting "fully uninstalled", check again that the directory and unit are gone; if something cannot be deleted, say so.

Retirement is not this command's job: first uninstall to clean up, then move it away with move — each step can be checked and rerun on its own.

Exit codes: 0 success; 1 some FAIL; 2 usage error; 5 unreachable only.

Examples:
  nodeferry agent uninstall --node cn-192-168-3-50
  nodeferry agent uninstall --from-file retiring-nodes.txt --keep-registry`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if local {
				return a.runAgentUninstallLocal(cmd.Context(), cmd, nodes, fromFile, reportFile, sshUser, sshKey,
					keepRegistry, dryRun)
			}
			targets, err := a.lifecycleTargets(cmd.Context(), nodes, fromFile, "")
			if err != nil {
				return err
			}
			started := time.Now()
			res, err := lifecycle.AgentUninstall(cmd.Context(), lifecycle.UninstallRunOptions{
				Targets:      targets,
				DryRun:       dryRun,
				KeepRegistry: keepRegistry,
				SSH:          lifecycle.SSHOptions{User: sshUser, Port: sshPort, Key: sshKey},
			})
			a.emitReport(reportFile, newAgentUninstallReport(res, err, started, keepRegistry))
			a.printAgentUninstall(a.humanOut(reportFile), res, err)
			return uninstallErr(res, err)
		},
	}
	cmd.Flags().StringArrayVar(&nodes, "node", nil,
		"target node: hostname or IP (repeatable; DNS and ~/.ssh/config aliases work)")
	cmd.Flags().StringVar(&fromFile, "from-file", "",
		"node list file (one node per line, # comments): same format as nodes --plain output")
	cmd.Flags().BoolVar(&local, "local", false,
		"node-local mode (invoked by the exec host over SSH): stop service, remove unit, clean local directories")
	cmd.Flags().BoolVar(&keepRegistry, "keep-registry", false,
		"leave the exec host's pre-registration roster untouched (uninstall the machine first; prune the roster later)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the steps that would run, without touching any node or the roster")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"write the machine-readable report as JSON to this file; - writes to stdout (human output then goes to stderr)")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH user (default root)")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "SSH port (default left to ssh itself: 22 or ~/.ssh/config)")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path (default left to the ssh agent and ~/.ssh/config)")
	return cmd
}

// runAgentUninstallLocal 是节点本机形态。
//
// 它**不**碰执行机的名单（那是执行机那一半的事）：节点只知道"把自己清干净"。
func (a *App) runAgentUninstallLocal(ctx context.Context, cmd *cobra.Command, nodes []string,
	fromFile, reportFile, sshUser, sshKey string, keepRegistry, dryRun bool) error {
	if len(nodes) > 0 || fromFile != "" {
		return usagef("--local is node-local mode: it does not accept --node / --from-file (those are exec-host options)")
	}
	if reportFile != "" {
		return usagef("--local has no --report: its stdout is the key-value lines read by the exec host (--report on the exec host is the summary)")
	}
	if keepRegistry {
		return usagef("--local has no --keep-registry: the roster is on the exec host, the node half does not touch it")
	}
	if dryRun {
		return usagef("--local has no --dry-run: it always uninstalls for real on the node; use --dry-run on the exec host for the plan")
	}
	if sshUser != "" || sshKey != "" || cmd.Flags().Changed("ssh-port") {
		return usagef("--local does not use SSH: it runs on the node itself (--ssh-* belongs only to exec-host mode)")
	}
	res, err := lifecycle.AgentUninstallLocal(ctx, lifecycle.UninstallOptions{})
	if res != nil {
		for _, s := range res.Steps {
			fmt.Fprintf(a.ErrOut, "[%s] %s：%s\n", stepMark(s.State), s.Name, s.Reason)
		}
		fmt.Fprint(a.Out, res.Text())
	}
	return err
}

// printAgentUninstall 逐台打印。
func (a *App) printAgentUninstall(out io.Writer, res *lifecycle.UninstallResult, err error) {
	if res == nil {
		if err != nil {
			fmt.Fprintf(out, "uninstall did not start: %v\n", err)
		}
		return
	}
	if res.DryRun {
		fmt.Fprintln(out, "node uninstall plan (dry-run: no node touched, roster unchanged)")
		for i := range res.Nodes {
			fmt.Fprintf(out, "  %s: stop service → remove unit → clean ~/.nodeferry → revoke pre-registration (or --keep-registry)\n", res.Nodes[i].Host)
		}
		return
	}
	removed, clean, failed, unreachable := 0, 0, 0, 0
	fmt.Fprintf(out, "node uninstall (exec host %s)\n", res.Target)
	for i := range res.Nodes {
		n := &res.Nodes[i]
		switch {
		case n.Err != nil && n.Unreachable:
			unreachable++
		case n.Err != nil:
			failed++
		case n.Changed:
			removed++
		default:
			clean++
		}
		verdict := "ok  "
		switch {
		case n.Err != nil && n.Unreachable:
			verdict = "skip"
		case n.Err != nil:
			verdict = "fail"
		case !n.Changed:
			verdict = "none"
		}
		fmt.Fprintf(out, "  [%s] %s", verdict, n.Host)
		if n.MachineID != "" {
			fmt.Fprintf(out, "  machine-id %s", shortID(n.MachineID))
		}
		fmt.Fprintln(out)
		if n.Err != nil {
			fmt.Fprintf(out, "         · %v\n", n.Err)
		} else if !n.Changed {
			fmt.Fprintf(out, "         · no traces present (nothing to uninstall)\n")
		}
	}
	fmt.Fprintf(out, "summary: uninstalled %d, already absent %d, failed %d, unreachable %d (total %d)\n",
		removed, clean, failed, unreachable, len(res.Nodes))
	if res.RegistryChanged {
		if res.HubHotReloaded {
			fmt.Fprintf(out, "exec-host roster: these machine-ids revoked (hot-reloaded by running hub, no restart needed)\n")
		} else {
			fmt.Fprintf(out, "exec-host roster: these machine-ids revoked; hub restarted %v\n", res.HubRestarted)
		}
	}
	if err != nil {
		fmt.Fprintf(out, "uninstall incomplete: %v\n", err)
	}
}

// uninstallErr 把结果翻成退出码：真实失败（1）> 连不上（5）。
func uninstallErr(res *lifecycle.UninstallResult, err error) error {
	if err != nil {
		return err
	}
	if res == nil || !res.Failed() {
		return nil
	}
	real := false
	for i := range res.Nodes {
		if res.Nodes[i].Err != nil && !res.Nodes[i].Unreachable {
			real = true
			break
		}
	}
	if real || !res.Unreachable() {
		return fmt.Errorf("some nodes failed to uninstall (see the per-node output above and --report)")
	}
	return exitcode.Wrap(exitcode.NodeUnreachable,
		fmt.Errorf("some nodes are unreachable (SSH failed): those machines were not touched; fix the network or credentials and rerun the same command"))
}

// newAgentUninstallReport 造卸载报告。
func newAgentUninstallReport(res *lifecycle.UninstallResult, err error, started time.Time, keepRegistry bool) *Report {
	reason := ""
	if keepRegistry {
		reason = "--keep-registry: the executor pre-registered list is left untouched"
	}
	if res == nil {
		return lifecycleReport(ReportKindAgentUninstall, ActionUninstall, err, started, nil, 0)
	}
	return lifecycleReport(ReportKindAgentUninstall, ActionUninstall, err, started,
		func(i int) (host, machineID, result string, changed bool, why, backup string, steps []lifecycle.Step, when time.Time) {
			n := &res.Nodes[i]
			result, why = lifecycle.StepDone, reason
			if n.Err != nil {
				why = n.Err.Error()
				result = lifecycle.StepFailed
				if n.Unreachable {
					result = lifecycle.StepSkipped
				}
			} else if !n.Changed && why == "" {
				why = "no nodeferry traces were present (nothing to uninstall)"
			}
			return n.Host, n.MachineID, result, n.Changed, why, "", n.Steps, n.Finished
		}, len(res.Nodes))
}

// ---------------------------------------------------------------------------
// 两份报告共用的骨架

// lifecycleReport 把"逐台结果 + 汇总"装成报告：upgrade 与 uninstall 的差异只在取哪几个字段，
// 骨架（schema/kind/时间/操作者/失败兜底）必须逐字一致，否则消费方要为每条命令各写一遍解析。
func lifecycleReport(kind, action string, err error, started time.Time,
	node func(int) (string, string, string, bool, string, string, []lifecycle.Step, time.Time), count int) *Report {
	rep := &Report{
		Schema:      ReportSchema,
		Kind:        kind,
		Version:     version.Version,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	if count == 0 {
		rep.Operations = append(rep.Operations, ReportOperation{
			Target: hostnameOrFallback(), Action: action, Result: resultOr(err),
			StartedAt: started.Format(time.RFC3339), FinishedAt: time.Now().Format(time.RFC3339),
			Operator: operatorName(), Reason: errText(err),
		})
		return rep
	}
	for i := 0; i < count; i++ {
		host, machineID, result, changed, reason, backup, steps, when := node(i)
		op := ReportOperation{
			Target:     host,
			MachineID:  machineID,
			Action:     action,
			Result:     result,
			Changed:    changed,
			Reason:     reason,
			Backup:     backup,
			StartedAt:  started.Format(time.RFC3339),
			FinishedAt: finishTime(when),
			Operator:   operatorName(),
		}
		for _, s := range steps {
			op.Steps = append(op.Steps, ReportStep{Name: s.Name, State: s.State, Reason: s.Reason})
		}
		rep.Operations = append(rep.Operations, op)
	}
	return rep
}

// lifecycleTargets 解析批量目标：`--node` / `--from-file` / `--in <集群>` **三选一**（设计稿 §3）。
//
// 为什么是"三选一"而不是"取并集"：三种给法背后是三份不同的名单（命令行、人工清单、hub 的在线视图），
// 悄悄合并会让"我明明只升级了 maas"变成"另外几台也被升了"——工具的猜测不该有这种后果。
// 要合起来用，就先 `nodes --plain > f` 落成一份清单再 `--from-file`，那是可复核的做法。
func (a *App) lifecycleTargets(ctx context.Context, nodes []string, fromFile, inCluster string) ([]string, error) {
	given := 0
	for _, on := range []bool{len(nodes) > 0, fromFile != "", inCluster != ""} {
		if on {
			given++
		}
	}
	if given > 1 {
		return nil, usagef("--node / --from-file / --in are mutually exclusive: to merge rosters, first run nodes --plain > f, then --from-file f")
	}
	if given == 0 {
		return nil, usagef("at least one target is required: --node <machine> (repeatable), --from-file <list> or --in <cluster>")
	}
	if inCluster == "" {
		return installTargets(nodes, fromFile)
	}
	hosts, err := a.clusterHosts(ctx, inCluster)
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no online node in cluster %s: the hub online view is empty (first confirm the nodes are running `agent run`)", inCluster)
	}
	return hosts, nil
}
