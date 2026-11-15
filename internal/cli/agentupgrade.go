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
		Use:   "upgrade (--node <机器> | --in <集群> | --from-file <清单>)",
		Short: "把节点上的 nodeferry 换成本次运行的那一份（旧版留 .bak，内容一致则不动）",
		Long: `把节点上的 nodeferry 换成本次运行的那一份。

顺序（设计稿 §6.3）：推二进制 → 节点侧算 sha256 与执行机比对 → 一致才替换（同目录 tmp + rename
原子替换）→ 旧版备份成 nodeferry.bak → 重启服务并等它真的起来。

三条判据：
  - 内容是同一份时**什么都不做**：不换 inode、不重启服务（重跑一次升级不该打扰在跑的 agent）；
  - **不自动回滚**：nodeferry.bak 是回滚点，回滚是人的决定，报告里会写清它在哪；
  - 升级**不碰 hub**（machine-id 没变，名单不用改），所以 hub 挂着也能升级。

这台机器还没装时直接拒绝（"升级"不该悄悄变成没有凭据的安装）——全新机器用 agent install。

退出码：0 成功（含"已是最新"）；1 有 FAIL；2 用法错；5 只是连不上。

示例：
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
		"目标节点：主机名或 IP（可重复；DNS 与 ~/.ssh/config 的别名都可用）")
	cmd.Flags().StringVar(&fromFile, "from-file", "",
		"节点清单文件（每行一台，# 注释）：与 nodes --plain 的输出同格式，可直接喂")
	cmd.Flags().StringVar(&inCluster, "in", "",
		"该集群的全部节点（经 hub 的在线视图取名单）")
	cmd.Flags().BoolVar(&local, "local", false,
		"节点本机形态（由执行机经 SSH 调用）：把自己换成正在跑的这一份")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "只打印将要执行的步骤，不碰任何一台节点")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"机器可读报告写成 JSON 到该文件；给 - 则写 stdout（此时人读输出改走 stderr）")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH 用户（默认 root）")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "SSH 端口（默认交给 ssh 自己决定，即 22 或 ~/.ssh/config）")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH 私钥路径（默认交给 ssh agent 与 ~/.ssh/config）")
	return cmd
}

// runAgentUpgradeLocal 是节点本机形态：人读步骤走 stderr，stdout 只出 kv 行（执行机按它解析）。
func (a *App) runAgentUpgradeLocal(ctx context.Context, cmd *cobra.Command, nodes []string,
	fromFile, inCluster, reportFile, sshUser, sshKey string, dryRun bool) error {
	if len(nodes) > 0 || fromFile != "" || inCluster != "" {
		return usagef("--local 是节点本机形态：不接受 --node / --in / --from-file（那是执行机上的用法）")
	}
	if reportFile != "" {
		return usagef("--local 没有 --report：它的 stdout 就是给执行机读的 kv 行（执行机侧的 --report 才是汇总）")
	}
	if dryRun {
		return usagef("--local 没有 --dry-run：它本来就是“在节点上真换一次”；执行机侧的计划用 --dry-run")
	}
	if sshUser != "" || sshKey != "" || cmd.Flags().Changed("ssh-port") {
		return usagef("--local 不涉及 SSH：它就跑在节点本机上（--ssh-* 只属于执行机形态）")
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
			fmt.Fprintf(out, "升级未开始：%v\n", err)
		}
		return
	}
	if res.DryRun {
		fmt.Fprintln(out, "节点升级计划（dry-run：没有碰任何一台节点）")
		for i := range res.Nodes {
			n := &res.Nodes[i]
			fmt.Fprintf(out, "  %s：推二进制 → 校验 sha256 → 替换（旧版留 .bak）→ 重启服务\n", n.Host)
		}
		return
	}
	ok, unchanged, failed, unreachable := 0, 0, 0, 0
	fmt.Fprintf(out, "节点升级（执行机 %s）\n", res.Target)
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
			fmt.Fprintf(out, "         · 已替换；回滚点 %s（cp 回去再重启即可）\n", n.Backup)
		} else if n.Err == nil {
			fmt.Fprintf(out, "         · 已是最新（未改动）\n")
		}
		if n.Unit != "" {
			fmt.Fprintf(out, "         · 服务：%s\n", n.Unit)
		}
	}
	fmt.Fprintf(out, "汇总：升级 %d，已是最新 %d，失败 %d，连不上 %d（共 %d）\n",
		ok, unchanged, failed, unreachable, len(res.Nodes))
	if err != nil {
		fmt.Fprintf(out, "升级未完成：%v\n", err)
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
		return fmt.Errorf("有节点升级失败（明细见上面的逐台输出与 --report）")
	}
	return exitcode.Wrap(exitcode.NodeUnreachable,
		fmt.Errorf("有节点连不上（SSH 不可达）：那些机器没有被碰过，修好网络或凭据后重跑同一条命令即可"))
}

// newAgentUpgradeReport 造升级报告。
func newAgentUpgradeReport(res *lifecycle.UpgradeResult, err error, started time.Time) *Report {
	if res == nil {
		return lifecycleReport(ReportKindAgentUpgrade, ActionUpgrade, err, started, nil, 0)
	}
	return lifecycleReport(ReportKindAgentUpgrade, ActionUpgrade, err, started,
		func(i int) (host, machineID, result, reason, backup string, steps []lifecycle.Step, when time.Time) {
			n := &res.Nodes[i]
			result, reason = lifecycle.StepDone, ""
			if n.Err != nil {
				reason = n.Err.Error()
				result = lifecycle.StepFailed
				if n.Unreachable {
					result = lifecycle.StepSkipped
				}
			} else if !n.Changed {
				result, reason = lifecycle.StepDone, "已是最新（未改动）"
			}
			return n.Host, n.MachineID, result, reason, n.Backup, n.Steps, n.Finished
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
		Use:   "uninstall (--node <机器> | --from-file <清单>)",
		Short: "把节点卸干净：停服务、删单元、清 ~/.nodeferry，并撤销执行机上的预登记",
		Long: `把节点卸干净。顺序与 install 刚好相反：停服务 → 删单元 → daemon-reload → 清 ~/.nodeferry。

然后（除非 --keep-registry）把这几台的 machine-id 从执行机的 identity.enrolled 里删掉，
并重启一次 hub——hub 没有配置热重载，改完名单不重启等于没改。

两条纪律：
  - 幂等：已经干净的机器不装作做了事，也不算失败（"本来就没有"就是"卸干净了"）；
  - 删完要复核：报"卸干净了"之前再看一眼目录与单元在不在，删不掉就说删不掉。

退役不是这条命令的事：先 uninstall 卸干净、再用 move 把它挪走——两步各自可查、可重跑。

退出码：0 成功；1 有 FAIL；2 用法错；5 只是连不上。

示例：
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
		"目标节点：主机名或 IP（可重复；DNS 与 ~/.ssh/config 的别名都可用）")
	cmd.Flags().StringVar(&fromFile, "from-file", "",
		"节点清单文件（每行一台，# 注释）：与 nodes --plain 的输出同格式，可直接喂")
	cmd.Flags().BoolVar(&local, "local", false,
		"节点本机形态（由执行机经 SSH 调用）：停服务、删单元、清本机目录")
	cmd.Flags().BoolVar(&keepRegistry, "keep-registry", false,
		"不动执行机的预登记名单（先卸机器、名单以后再收）")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "只打印将要执行的步骤，不碰任何一台节点与名单")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"机器可读报告写成 JSON 到该文件；给 - 则写 stdout（此时人读输出改走 stderr）")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH 用户（默认 root）")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "SSH 端口（默认交给 ssh 自己决定，即 22 或 ~/.ssh/config）")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH 私钥路径（默认交给 ssh agent 与 ~/.ssh/config）")
	return cmd
}

// runAgentUninstallLocal 是节点本机形态。
//
// 它**不**碰执行机的名单（那是执行机那一半的事）：节点只知道"把自己清干净"。
func (a *App) runAgentUninstallLocal(ctx context.Context, cmd *cobra.Command, nodes []string,
	fromFile, reportFile, sshUser, sshKey string, keepRegistry, dryRun bool) error {
	if len(nodes) > 0 || fromFile != "" {
		return usagef("--local 是节点本机形态：不接受 --node / --from-file（那是执行机上的用法）")
	}
	if reportFile != "" {
		return usagef("--local 没有 --report：它的 stdout 就是给执行机读的 kv 行（执行机侧的 --report 才是汇总）")
	}
	if keepRegistry {
		return usagef("--local 没有 --keep-registry：名单在执行机上，节点这一半不碰它")
	}
	if dryRun {
		return usagef("--local 没有 --dry-run：它本来就是“在节点上真卸一次”；执行机侧的计划用 --dry-run")
	}
	if sshUser != "" || sshKey != "" || cmd.Flags().Changed("ssh-port") {
		return usagef("--local 不涉及 SSH：它就跑在节点本机上（--ssh-* 只属于执行机形态）")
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
			fmt.Fprintf(out, "卸载未开始：%v\n", err)
		}
		return
	}
	if res.DryRun {
		fmt.Fprintln(out, "节点卸载计划（dry-run：没有碰任何一台节点，也没有改名单）")
		for i := range res.Nodes {
			fmt.Fprintf(out, "  %s：停服务 → 删单元 → 清 ~/.nodeferry → 撤销预登记（可 --keep-registry）\n", res.Nodes[i].Host)
		}
		return
	}
	removed, clean, failed, unreachable := 0, 0, 0, 0
	fmt.Fprintf(out, "节点卸载（执行机 %s）\n", res.Target)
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
			fmt.Fprintf(out, "         · 本来就没有痕迹（不用卸）\n")
		}
	}
	fmt.Fprintf(out, "汇总：已卸载 %d，本来就没有 %d，失败 %d，连不上 %d（共 %d）\n",
		removed, clean, failed, unreachable, len(res.Nodes))
	if res.RegistryChanged {
		fmt.Fprintf(out, "执行机名单：已撤销这些 machine-id；hub 重启 %v\n", res.HubRestarted)
	}
	if err != nil {
		fmt.Fprintf(out, "卸载未完成：%v\n", err)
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
		return fmt.Errorf("有节点卸载失败（明细见上面的逐台输出与 --report）")
	}
	return exitcode.Wrap(exitcode.NodeUnreachable,
		fmt.Errorf("有节点连不上（SSH 不可达）：那些机器没有被碰过，修好网络或凭据后重跑同一条命令即可"))
}

// newAgentUninstallReport 造卸载报告。
func newAgentUninstallReport(res *lifecycle.UninstallResult, err error, started time.Time, keepRegistry bool) *Report {
	reason := ""
	if keepRegistry {
		reason = "--keep-registry：执行机的预登记名单保持不动"
	}
	if res == nil {
		return lifecycleReport(ReportKindAgentUninstall, ActionUninstall, err, started, nil, 0)
	}
	return lifecycleReport(ReportKindAgentUninstall, ActionUninstall, err, started,
		func(i int) (host, machineID, result, why, backup string, steps []lifecycle.Step, when time.Time) {
			n := &res.Nodes[i]
			result, why = lifecycle.StepDone, reason
			if n.Err != nil {
				why = n.Err.Error()
				result = lifecycle.StepFailed
				if n.Unreachable {
					result = lifecycle.StepSkipped
				}
			} else if !n.Changed && why == "" {
				why = "本来就没有 nodeferry 的痕迹（不用卸）"
			}
			return n.Host, n.MachineID, result, why, "", n.Steps, n.Finished
		}, len(res.Nodes))
}

// ---------------------------------------------------------------------------
// 两份报告共用的骨架

// lifecycleReport 把"逐台结果 + 汇总"装成报告：upgrade 与 uninstall 的差异只在取哪几个字段，
// 骨架（schema/kind/时间/操作者/失败兜底）必须逐字一致，否则消费方要为每条命令各写一遍解析。
func lifecycleReport(kind, action string, err error, started time.Time,
	node func(int) (string, string, string, string, string, []lifecycle.Step, time.Time), count int) *Report {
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
		host, machineID, result, reason, backup, steps, when := node(i)
		op := ReportOperation{
			Target:     host,
			MachineID:  machineID,
			Action:     action,
			Result:     result,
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
		return nil, usagef("--node / --from-file / --in 只能三选一：要合并名单就先 nodes --plain > f 再 --from-file f")
	}
	if given == 0 {
		return nil, usagef("至少要给一个目标：--node <机器>（可重复）、--from-file <清单> 或 --in <集群>")
	}
	if inCluster == "" {
		return installTargets(nodes, fromFile)
	}
	hosts, err := a.clusterHosts(ctx, inCluster)
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("集群 %s 里没有任何在线节点：hub 的在线视图是空的（先确认节点在跑 `agent run`）", inCluster)
	}
	return hosts, nil
}
