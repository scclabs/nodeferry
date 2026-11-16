package cli

// `hub init`：把执行机从"刚拿到 kubeconfig"推到"hub 在跑"。
//
// 它是**复合命令**（设计稿 §6.1）：集群登记 + 推导并写入 listen.address + CA 与服务端证书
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
		Long: `把执行机从“刚拿到 kubeconfig”推到“hub 在跑”，过程中不需要人手工填任何配置。

它按顺序做这几件事（每一步都调与低层命令相同的那份实现）：
  1. 读 kubeconfig，推导集群注册表与控制面列表（不问集群要任何写权限）
  2. 推出 listen.address：本机到集群 apiserver 的路由源地址（= 节点能连到的那个 IP）
  3. 写 ~/.nodeferry/nodeferry.yaml（clusters + listen.address）与登记凭据
  4. 生成 CA 与 hub 服务端证书（四件套；已存在即复用，绝不重建）
  5. 把**当前这一份二进制**装到 ~/.nodeferry/bin/nodeferry（旧版备份为 .bak）
  6. 安装系统单元 /etc/systemd/system/nodeferry-hub.service 并启动
  7. 自检：配置能过运行期校验，且提交面 socket 真的连得上

幂等：重跑等于逐项确认“已是最新”。内容一致的文件不重写、不重启服务——重跑不会打断在跑的 hub。

与低层命令的关系：config init / ca init 仍然可用，且与本命令**行为一致**（同一份实现）；
需要精细控制（例如只要证书、先不装服务）时用它们。

退出码：0 成功；1 失败；2 用法错误；4 hub 起了但提交面连不上（见契约 §1）。

示例：
  nodeferry hub init --kubeconfig ~/.kube/a.conf
  nodeferry hub init --kubeconfig ~/.kube/a.conf --listen 10.0.0.12
  nodeferry hub init --kubeconfig ~/.kube/a.conf --dry-run`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(kubeconfigs) == 0 {
				return usagef("%s 需要至少一份 kubeconfig（用法：%s --kubeconfig <文件>...）",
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
		"集群身份的来源（可给多个；必填。合并过的 ~/.kube/config 直接给它也行）")
	cmd.Flags().StringVar(&listen, "listen", "",
		"本机对节点公布的地址；默认从到 apiserver 的路由推导（多张网卡推出不同结果时必须显式给）")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "只推导并打印计划，不写任何文件、不动任何服务")
	cmd.Flags().StringVar(&reportFile, "report", "",
		"机器可读报告写成 JSON 到该文件；给 - 则写 stdout（此时人读输出改走 stderr）")
	return cmd
}

// printHubInit 把结果讲成人话：每一步一行，最后一段汇总。
//
// 为什么失败时也要逐步打印：这类命令最要紧的信息是"已经改到哪一步了"——
// 半途失败（例如单元装不上）时，操作者需要知道配置与证书已经写好了，而不是从零再来一遍。
func (a *App) printHubInit(out io.Writer, res *lifecycle.HubResult, err error) {
	if res != nil {
		if res.DryRun {
			fmt.Fprintf(out, "执行机 %s（dry-run：只推导，未写任何文件）\n", res.Host)
		} else {
			fmt.Fprintf(out, "执行机 %s\n", res.Host)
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
		fmt.Fprintf(out, "初始化未完成：%v\n", err)
		return
	}
	if res == nil {
		return
	}
	if res.DryRun {
		fmt.Fprintf(out, "计划如上；去掉 --dry-run 即可执行。\n")
		return
	}
	fmt.Fprintf(out, "执行机 %s 初始化%s\n", res.Host, changedWord(res.Changed()))
	fmt.Fprintf(out, "  listen.address : %s\n", res.Listen)
	fmt.Fprintf(out, "  集群           : %s\n", joinOr(res.Clusters, "（无）"))
	fmt.Fprintf(out, "  配置           : %s\n", res.ConfigPath)
	fmt.Fprintf(out, "  二进制         : %s%s\n", res.BinaryPath, changedWord(res.BinaryChanged))
	fmt.Fprintf(out, "  systemd 单元   : %s%s\n", res.UnitPath, changedWord(res.UnitChanged))
	fmt.Fprintf(out, "  服务           : %s（%s）\n", res.Service, res.ServiceReason)
	if res.CAReused {
		fmt.Fprintf(out, "  CA 指纹        : %s（沿用既有 CA，未重新生成）\n", res.CAFingerprint)
	} else {
		fmt.Fprintf(out, "  CA 指纹        : %s（新生成；agent 的信任锚）\n", res.CAFingerprint)
	}
	fmt.Fprintf(out, "下一步：把 ca.crt 与一次性入网凭据投放到节点（契约 §2.2），再让节点上的 agent 入网\n")
}

// changedWord 把"有没有改动"说成一句人话；两个位置（整体与单项）共用。
func changedWord(changed bool) string {
	if changed {
		return "（本次有改动）"
	}
	return "（已是最新，未改动）"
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
	return "(未知主机)"
}
