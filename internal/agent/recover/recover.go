// Package recover 是**带外收尾**：hub 不可达时，运维经带外通道（BMC/SOL、平台控制台）
// 在节点本地执行 `nodeferry agent recover`，把节点从"半路状态"推到某个稳定态。
//
// 三条纪律（决定了这个包为什么这么薄）：
//
//  1. **不联网、不碰 hub**。「hub 不可达」是它的前提，不是它的失败模式——所以它不拨号、
//     不等谁、不查集群 API。参数只能来自节点本地：窗口内的 join 凭据（`join-spec.json`）
//     与本地事实。
//  2. **只向前**。窗口一开，回退的代价比重建身份更高（动作契约 §3），所以本地有凭据、
//     节点又还没入网时，收尾动作就是"把 join 做完"；这件事的判断不在这里另写一遍，
//     而是调**同一个** `actions.Join`（它的幂等与判据就是正常路径那份，recover 只是换了个
//     参数来源）。"复用同一份动作代码，不是第二套逻辑"是开发计划里对 recover 的硬要求。
//  3. **不擅自改方向、不擅自清身份**。清身份（purge/reset）与改指（cutover）需要 hub 给出的
//     目标（`TargetRef`）与"来源"信息（`OldCP`），带外通道拿不到。凭空去掉身份等于替 hub 做了一个
//     它还没做的决定，而且不可逆——所以 recover 对这些动作**只报告、不执行**。
//
// 因此 recover 的净效果：有窗口内凭据 → 把节点带进集群；没有 → 什么都不动，明说"没有可收尾的东西"。
package recover

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/agent/actions"
	"github.com/scclabs/nodeferry/internal/agent/state"
	"github.com/scclabs/nodeferry/internal/contract"
)

// Options 是一次带外收尾的输入。
type Options struct {
	// StateDir 是本地进度账目录（与常驻 agent 同一个，StateDir）。
	StateDir string
	// Deps 是节点环境（读 + 写 + 跑命令共用同一套根前缀与命令注入）。
	Deps actions.Deps
	// DryRun 只出计划与结论，不执行动作、不写账本（只读打开进度账）。
	DryRun bool
	// Now 返回 unix 秒，便于测试固定进度账里的时间戳；为 nil 时取真实时间。
	Now func() int64
}

// Step 是收尾过程里的一步。
type Step struct {
	Action   contract.Action
	ActionID string
	OK       bool
	Detail   string
}

// Report 是一次收尾的结论，直接给运维看，也便于测试断言。
type Report struct {
	// JournalPath 是进度账路径（报告里带上，出问题时能立刻找到现场）。
	JournalPath string
	// Pending 是账上还没到终态的动作（原样上报，供人判断这台机器走到哪了）。
	Pending []contract.ActionState
	// Plan 是"打算做什么"的人话列表（DryRun 时只有它）。
	Plan []string
	// Steps 是真正执行过的步骤。
	Steps []Step
	// NeedsHub 列出**带外收尾不了**的待办（例如停在中间的 cutover），需要 hub 才能定方向。
	NeedsHub []string
	// Noop 为真表示这台节点没有可收尾的东西（契约要求的前提：没收到过动作的节点没有可收尾的东西）。
	Noop bool
	// NoopReason 说明为什么无事可做。
	NoopReason string
}

// Run 执行一次带外收尾。
func Run(ctx context.Context, opts Options) (Report, error) {
	if strings.TrimSpace(opts.StateDir) == "" {
		return Report{}, fmt.Errorf("out-of-band wrap-up needs to know where the local progress ledger is (StateDir is empty)")
	}
	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().Unix() }
	}

	var (
		journal *state.Journal
		err     error
	)
	if opts.DryRun {
		// 只读打开：DryRun 的承诺是"一个字节都不写"，包括进度账。
		journal, err = state.OpenReadOnly(opts.StateDir)
	} else {
		journal, err = state.Open(opts.StateDir)
	}
	if err != nil {
		return Report{}, err
	}
	defer journal.Close()

	rep := Report{JournalPath: journal.Path()}
	pending, err := journal.Pending(ctx)
	if err != nil {
		return rep, err
	}
	rep.Pending = pending

	// 带外收尾不了的那些：逐个说清"为什么需要 hub"。
	for _, st := range pending {
		if st.Action == contract.ActionJoin {
			continue
		}
		rep.NeedsHub = append(rep.NeedsHub, fmt.Sprintf(
			"%s (action %s, state %s): changing direction or clearing identity needs the target and source info from the hub, which the out-of-band channel cannot obtain",
			st.ActionID, st.Action, st.State))
	}

	// 该不该把 join 做完，只看一件事：节点本地有没有窗口内的凭据。
	spec, hasSpec, err := actions.JoinSpecOnNode(opts.Deps)
	if err != nil {
		return rep, err
	}
	if !hasSpec {
		rep.Noop = true
		rep.NoopReason = "the node has no in-window join credential locally (it never received the credential issued by cutover), so there is nothing to wrap up"
		if len(rep.NeedsHub) > 0 {
			rep.NoopReason += "; the progress ledger still has unfinished actions, but they need the hub to decide their direction"
		}
		return rep, nil
	}

	joinID := localJoinActionID(opts, pending)
	rep.Plan = append(rep.Plan,
		fmt.Sprintf("finish the in-window join (credential from node-local %s, target %s)", actions.JoinSpecFile, spec.URL),
		fmt.Sprintf("write the result back to the local progress ledger (actionId=%s)", joinID),
	)
	if opts.DryRun {
		return rep, nil
	}

	res, err := actions.Join(ctx, opts.Deps, contract.JoinArgs{Spec: spec})
	payload, encErr := contract.EncodeResult(contract.ActionJoin, res)
	if encErr != nil {
		// 结果编码不了是编程错误（契约里 join 的结果类型已冻结），但不能因此把失败吞掉。
		return rep, fmt.Errorf("encode join result failed: %w", encErr)
	}

	st := contract.ActionState{ActionID: joinID, Action: contract.ActionJoin, UpdatedAtUnix: int(now())}
	if err != nil {
		st.State = contract.StateFailed
		st.Result = []byte(err.Error())
		rep.Steps = append(rep.Steps, Step{Action: contract.ActionJoin, ActionID: joinID, OK: false, Detail: err.Error()})
		// 先落盘、后回执（契约 §3.3）：失败也要记，否则下次带外进来会以为这台机器没动过。
		if recErr := journal.Record(ctx, st); recErr != nil {
			return rep, fmt.Errorf("join failed (%w), and writing the failure record to the progress ledger also failed: %v", err, recErr)
		}
		return rep, err
	}

	st.State = contract.StateSucceeded
	st.Result = payload
	rep.Steps = append(rep.Steps, Step{
		Action: contract.ActionJoin, ActionID: joinID, OK: true,
		Detail: fmt.Sprintf("kubelet.conf generated=%v, node registered (local check)=%v", res.KubeletConfGenerated, res.NodeRegistered),
	})
	if err := journal.Record(ctx, st); err != nil {
		return rep, fmt.Errorf("join succeeded, but writing the result to the progress ledger failed (the next out-of-band run will re-join; the action itself is idempotent): %w", err)
	}
	return rep, nil
}

// localJoinActionID 选一个 actionId 记账。
//
// 优先复用进度账里那条 join 的 id：它是 hub 给的幂等键，复用之后 hub 恢复连接、看到这条
// 上报就能对上号，不会把同一个动作再做一遍。只有账上没有 join 记录时（例如 hub 在 cutover
// 之后、下发 join 之前就失联了）才造一个本地 id，并用 `local-recover/` 前缀把它与 hub 的
// 命名空间分开——两种来源不能混在一个不透明的字符串里。
func localJoinActionID(opts Options, pending []contract.ActionState) string {
	for _, st := range pending {
		if st.Action == contract.ActionJoin {
			return st.ActionID
		}
	}
	host := opts.Deps.Host
	if strings.TrimSpace(host) == "" {
		host = "node"
	}
	return filepath.Join("local-recover", host, "join")
}
