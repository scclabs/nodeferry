package cli

// `hub init`：把执行机从"刚拿到 kubeconfig"推到"hub 在跑"。
//
// 它是**复合命令**（设计稿 §6.1）：集群登记 + 写入 listen.address（`--listen` 给） + CA 与服务端证书
// + 装二进制 + 装 systemd 单元 + 启动 + 自检。每一步都调既有实现（setup / identity /
// payload / systemd），所以 `config init` 与 `ca init` 仍然可用，且与这条命令行为一致。
//
// 本文件只做三件事：收参数、把结果讲成人话、决定退出码。编排在 internal/lifecycle。

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/scclabs/nodeferry/internal/lifecycle"
	"github.com/scclabs/nodeferry/internal/version"
)

func (a *App) newHubInitCmd() *cobra.Command {
	var (
		kubeconfigs []string
		listen      string
		dryRun      bool
		reportFile  string
	)
	cmd := &cobra.Command{
		Use:   "init --kubeconfig <kubeconfig>...",
		Short: "initialize the exec host to a usable state (one command)",
		Long: `Take the exec host from "just received a kubeconfig" to "hub running". The only thing you must decide is the IP the nodes can reach (--listen).

It does these steps in order (each step calls the same implementation as the low-level command):
  1. Read kubeconfig, derive the cluster registry and control-plane list (asks the cluster for no write permission)
  2. Confirm listen.address — the IP nodes can reach, given by --listen on the first initialization and reused from the config on reruns. It is never derived: an exec host usually has several NICs, and only a human knows which one the cluster nodes can reach
  3. Write ~/.nodeferry/nodeferry.yaml (clusters + listen.address) and the registered credentials
  4. Generate the CA and hub server certificate (four files; reused if present, never rebuilt)
  5. Install **this binary** to ~/.nodeferry/bin/nodeferry (old version backed up as .bak)
  6. Install the system unit /etc/systemd/system/nodeferry-hub.service and start it
  7. Self-check: the config passes runtime validation and the submit-surface socket really accepts connections

Idempotent: rerunning confirms each item as "already latest". Files with identical content are not rewritten and services are not restarted — rerunning will not interrupt the running hub.

Relation to the low-level commands: config init / ca init remain available and **behave identically** to this command (same implementation);
use them when you need fine control (e.g. only the certificate, without installing the service yet).

Exit codes: 0 success; 1 failure; 2 usage error; 4 hub started but the submit surface is unreachable (see contract §1).

Examples:
  nodeferry hub init --kubeconfig ~/.kube/a.conf --listen 10.0.0.12
  nodeferry hub init --kubeconfig ~/.kube/a.conf --kubeconfig ~/.kube/b.conf --listen 10.0.0.12
  nodeferry hub init --kubeconfig ~/.kube/a.conf --dry-run
  nodeferry hub init --kubeconfig ~/.kube/a.conf                      # rerun/upgrade: reuse the configured listen.address`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(kubeconfigs) == 0 {
				return usagef("%s needs at least one kubeconfig (usage: %s --kubeconfig <file>...)",
					cmd.CommandPath(), cmd.CommandPath())
			}
			started := time.Now()
			res, err := lifecycle.HubInit(cmd.Context(), lifecycle.HubOptions{
				Kubeconfigs: kubeconfigs,
				Listen:      listen,
				DryRun:      dryRun,
				Log:         a.Log,
			})
			// 报告**先写**：失败时它才是最有用的东西（走到哪一步、已经改了什么都在里面）。
			a.emitReport(reportFile, newHubInitReport(res, err, started))
			a.printHubInit(a.humanOut(reportFile), res, err)
			return err
		},
	}
	cmd.Flags().StringArrayVar(&kubeconfigs, "kubeconfig", nil,
		"source of cluster identity (repeatable; required. A merged ~/.kube/config can be given directly)")
	cmd.Flags().StringVar(&listen, "listen", "",
		"IP this machine advertises to nodes: a concrete IP the nodes can reach (no hostname, no 0.0.0.0, no loopback). Required on the first initialization; on a rerun the address already in the config is reused and a different value is refused")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "check and print the plan only; write no file, touch no service")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"write the machine-readable report as JSON to this file; - writes to stdout (human output then goes to stderr)")
	return cmd
}

// printHubInit 把结果讲成人话：每一步一行，最后一段汇总。
//
// 为什么失败时也要逐步打印：这类命令最要紧的信息是"已经改到哪一步了"——
// 半途失败（例如单元装不上）时，操作者需要知道配置与证书已经写好了，而不是从零再来一遍。
func (a *App) printHubInit(out io.Writer, res *lifecycle.HubResult, err error) {
	if res != nil {
		if res.DryRun {
			fmt.Fprintf(out, "exec host %s (dry-run: derive only, no files written)\n", res.Host)
		} else {
			fmt.Fprintf(out, "exec host %s\n", res.Host)
		}
		for _, s := range res.Steps {
			mark := map[string]string{
				lifecycle.StepDone:    "ok  ",
				lifecycle.StepSkipped: "skip",
				lifecycle.StepFailed:  "fail",
			}[s.State]
			fmt.Fprintf(out, "  [%s] %s：%s\n", mark, s.Name, s.Reason)
		}
	}
	if err != nil {
		fmt.Fprintf(out, "initialization incomplete: %v\n", err)
		return
	}
	if res == nil {
		return
	}
	if res.DryRun {
		fmt.Fprintf(out, "plan above; remove --dry-run to execute.\n")
		return
	}
	fmt.Fprintf(out, "exec host %s initialized%s\n", res.Host, changedWord(res.Changed()))
	fmt.Fprintf(out, "  listen.address : %s\n", res.Listen)
	fmt.Fprintf(out, "  clusters       : %s\n", joinOr(res.Clusters, "(none)"))
	fmt.Fprintf(out, "  config         : %s\n", res.ConfigPath)
	fmt.Fprintf(out, "  binary         : %s%s\n", res.BinaryPath, changedWord(res.BinaryChanged))
	fmt.Fprintf(out, "  systemd unit   : %s%s\n", res.UnitPath, changedWord(res.UnitChanged))
	fmt.Fprintf(out, "  service        : %s (%s)\n", res.Service, res.ServiceReason)
	if res.CAReused {
		fmt.Fprintf(out, "  CA fingerprint : %s (existing CA reused, not regenerated)\n", res.CAFingerprint)
	} else {
		fmt.Fprintf(out, "  CA fingerprint : %s (newly generated; the agent's trust anchor)\n", res.CAFingerprint)
	}
	fmt.Fprintf(out, "next: deliver ca.crt and the long-lived enrollment credential to the node (contract §2.2), then let the agent on the node enroll\n")
}

// changedWord 把"有没有改动"说成一句人话；两个位置（整体与单项）共用。
func changedWord(changed bool) string {
	if changed {
		return "(changed in this run)"
	}
	return "(already latest, unchanged)"
}

func joinOr(items []string, fallback string) string {
	if len(items) == 0 {
		return fallback
	}
	out := items[0]
	for _, s := range items[1:] {
		out += "、" + s
	}
	return out
}

// newHubInitReport 造 `hub init` 的机器可读报告。
//
// 即使 res 为 nil（连推导都没开始，例如 kubeconfig 读不了）也要产出一份合法的报告：
// 读报告的人先看 schema，一份"文件存在但空"的 JSON 只会让告警脚本报解析错，
// 而不是报"这次 init 失败了"。
func newHubInitReport(res *lifecycle.HubResult, err error, started time.Time) *Report {
	rep := &Report{
		Schema:      ReportSchema,
		Kind:        ReportKindHubInit,
		Version:     version.Version,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}
	op := ReportOperation{
		Action:     ActionHubInit,
		Result:     lifecycle.StepDone,
		StartedAt:  started.Format(time.RFC3339),
		FinishedAt: time.Now().Format(time.RFC3339),
		Operator:   operatorName(),
	}
	if res != nil {
		op.Target = res.Host
		op.Changed = res.Changed()
		op.Steps = make([]ReportStep, 0, len(res.Steps))
		for _, s := range res.Steps {
			op.Steps = append(op.Steps, ReportStep{Name: s.Name, State: s.State, Reason: s.Reason})
		}
	}
	if res == nil {
		op.Target = hostnameOrFallback()
	}
	if err != nil {
		op.Result = lifecycle.StepFailed
		op.Reason = err.Error()
	}
	rep.Operations = append(rep.Operations, op)
	return rep
}

// operatorName 尽力回答"这次是谁动的"：报告要能回溯到人。
//
// 优先 SUDO_USER：这些命令多半用 sudo 跑，而 `USER` 那时是 root——"是 root 干的"
// 对事后追责没有信息量。
func operatorName() string {
	user := os.Getenv("SUDO_USER")
	if user == "" {
		user = os.Getenv("USER")
	}
	if user == "" {
		return hostnameOrFallback()
	}
	return user + "@" + hostnameOrFallback()
}

func hostnameOrFallback() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "(unknown host)"
}
