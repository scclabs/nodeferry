package lifecycle

// `agent upgrade` 与 `agent uninstall` 的**执行机**那一半。
//
// 两者在"要不要碰 hub"上刚好相反，这是它们最重要的差别：
//   - upgrade **不碰 hub**：它只换二进制并重启节点上的服务，登记名单一个字都不用改
//     （机器还是那台机器，machine-id 没变）——因此升级可以在 hub 挂掉的时候照做；
//   - uninstall **要碰 hub**：撤销预登记要写执行机的名单，而 hub 没有配置热重载，
//     所以改完必须重启一次（与 install 的登记同一套判据，`--keep-registry` 可跳过）。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/payload"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// UpgradeNode / UpgradeResult：与 install 的三件套同构（逐台结果 + 汇总 + 干跑）。
type UpgradeNode struct {
	Host      string
	MachineID string
	// Installed 是升级**之前**装没装（false = 这台还没装，upgrade 会拒绝它）。
	Installed bool
	Changed   bool
	// Backup 是回滚点（没换二进制时为空）：报告里必须写清它在哪，回滚是人的决定。
	Backup string
	Unit   string
	Steps  []Step
	Err    error
	// Unreachable：SSH 不可达（这台机器没有被碰过）。
	Unreachable bool
	Started     time.Time
	Finished    time.Time
}

// UpgradeResult 是一批节点的升级结果。
type UpgradeResult struct {
	Target string
	Nodes  []UpgradeNode
	DryRun bool
}

// Failed 报告有没有节点真的失败。
func (r *UpgradeResult) Failed() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Err != nil {
			return true
		}
	}
	return false
}

// Unreachable 报告有没有"连不上"的节点。
func (r *UpgradeResult) Unreachable() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Unreachable {
			return true
		}
	}
	return false
}

// UpgradeRunOptions 是执行机侧升级的输入。
type UpgradeRunOptions struct {
	Targets    []string
	DryRun     bool
	SSH        SSHOptions
	OpenNode   func(host string) NodeSession
	SelfPath   string
	NodeBinary string
}

// AgentUpgrade 逐台把节点上的 nodeferry 换成本次运行的那一份。
//
// 为什么用"推上去的那份新二进制"来执行升级（而不是用节点上那份旧的）：升级逻辑属于**要装上去的
// 那个版本**。让旧版本去解释新版本的升级动作，等于要求每一台旧机器都预知未来——而它连新版本里
// 多出来的参数都不认识。
func AgentUpgrade(ctx context.Context, opts UpgradeRunOptions) (*UpgradeResult, error) {
	if len(opts.Targets) == 0 {
		return nil, errors.New("agent upgrade needs at least one --node, --in <cluster> or a --from-file list")
	}
	sshOpts := opts.SSH
	for _, t := range opts.Targets {
		if err := sshOpts.Validate(t); err != nil {
			return nil, err
		}
	}
	res := &UpgradeResult{DryRun: opts.DryRun, Target: hostnameOr("(unknown host)")}
	started := time.Now()
	for _, t := range opts.Targets {
		res.Nodes = append(res.Nodes, UpgradeNode{Host: strings.TrimSpace(t), Started: started})
	}
	self := opts.SelfPath
	if self == "" {
		exe, err := os.Executable()
		if err != nil {
			return res, fmt.Errorf("failed to get the current binary path (needed to push it to the node): %w", err)
		}
		self = exe
	}
	localFP, err := payload.Fingerprint(self)
	if err != nil {
		return res, err
	}
	if opts.DryRun {
		for i := range res.Nodes {
			res.Nodes[i].Steps = append(res.Nodes[i].Steps,
				Step{Name: "push binary and verify sha256", State: StepSkipped, Reason: "dry-run: node untouched"},
				Step{Name: "replace binary (previous version kept as .bak)", State: StepSkipped,
					Reason: fmt.Sprintf("dry-run: push %s to a temporary path on the node, then run agent upgrade --local there", systemd.BinaryName)},
				Step{Name: "restart service", State: StepSkipped, Reason: "dry-run: no restart if content is identical (idempotent)"},
			)
		}
		return res, nil
	}
	open := opts.OpenNode
	if open == nil {
		open = func(host string) NodeSession { return NewSSHSession(host, sshOpts) }
	}
	bin := strings.TrimSpace(opts.NodeBinary)
	if bin == "" {
		bin = nodeBinaryPath()
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		sess := open(n.Host)
		// 私有临时目录：mktemp -d 建的，下面每条出口都删。理由见 makeRemoteWorkDir。
		dir, err := makeRemoteWorkDir(ctx, sess, "nodeferry-upgrade")
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			n.Finished = time.Now()
			continue
		}
		p, err := probeNodeRemote(ctx, sess, &NodeResult{Host: n.Host}, self, remoteBinary(dir), localFP)
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			n.Finished = time.Now()
			cleanupRemote(ctx, sess, nil, n.Host, dir)
			continue
		}
		n.MachineID = p.MachineID
		n.Installed = p.Installed
		if !p.Installed {
			// 没装的机器不是"升级失败"，但也不能当成功：这条命令的语义是"把已装的那一份换掉"。
			n.Err = fmt.Errorf("nodeferry is not installed on this machine: upgrade only replaces an existing install; for a fresh machine use "+
				"`agent install --node %s`", n.Host)
			n.Finished = time.Now()
			cleanupRemote(ctx, sess, nil, n.Host, dir)
			continue
		}
		out, err := sess.Run(ctx, []string{shellQuote(remoteBinary(dir)), "agent", "upgrade", "--local"})
		cleanupRemote(ctx, sess, nil, n.Host, dir)
		n.Finished = time.Now()
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			// 换二进制的那一步可能成功、重启可能失败：此时报告里必须留下回滚点。
			if up, perr := ParseUpgradeLocal(out); perr == nil {
				n.Changed, n.Backup, n.Unit = up.Changed, up.Backup, up.Unit
			}
			continue
		}
		up, err := ParseUpgradeLocal(out)
		if err != nil {
			n.Err = err
			continue
		}
		n.Changed, n.Backup, n.Unit = up.Changed, up.Backup, up.Unit
		n.Steps = append(n.Steps,
			Step{Name: "replace binary", State: stepFor(up.Changed), Reason: upgradeBinaryReason(up)},
			Step{Name: "restart service", State: StepDone, Reason: fmt.Sprintf("unit %s", up.Unit)},
		)
	}
	return res, nil
}

func upgradeBinaryReason(up UpgradeLocal) string {
	if !up.Changed {
		return "already latest (content identical; not changed, not restarted)"
	}
	return fmt.Sprintf("%s (rollback point %s)", up.BinaryPath, up.Backup)
}

func stepFor(changed bool) string {
	if changed {
		return StepDone
	}
	return StepSkipped
}

// ---------------------------------------------------------------------------
// 卸载

// UninstallNode / UninstallResult：与 install 同构。
type UninstallNode struct {
	Host      string
	MachineID string
	// Changed 是"这次真的删掉了东西"（重复卸载一台干净机器是 false，但那是成功）。
	Changed bool
	// RegistryRevoked 是"执行机的预登记名单里删掉了这台"（--keep-registry 时为 false）。
	RegistryRevoked bool
	Steps           []Step
	Err             error
	Unreachable     bool
	Started         time.Time
	Finished        time.Time
}

// UninstallResult 是一批节点的卸载结果。
type UninstallResult struct {
	Target string
	Nodes  []UninstallNode
	DryRun bool
	// RegistryChanged / HubRestarted / HubHotReloaded 与 install 同义：名单改没改、是否重启或热加载。
	RegistryChanged bool
	HubRestarted    bool
	HubHotReloaded  bool
}

// Failed 报告有没有节点真的失败。
func (r *UninstallResult) Failed() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Err != nil {
			return true
		}
	}
	return false
}

// Unreachable 报告有没有"连不上"的节点。
func (r *UninstallResult) Unreachable() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Unreachable {
			return true
		}
	}
	return false
}

// UninstallRunOptions 是执行机侧卸载的输入。
type UninstallRunOptions struct {
	Targets []string
	DryRun  bool
	// KeepRegistry 为真时不动执行机的预登记名单（"先卸机器、名单以后再收"）。
	KeepRegistry bool
	SSH          SSHOptions
	OpenNode     func(host string) NodeSession
	Hub          HubAccess
	NodeBinary   string
}

// AgentUninstall 逐台卸干净，并在最后撤销执行机上的预登记。
//
// 顺序刻意是"先机器、后名单"：节点先干净了，名单里那条才不再指向一台还活着的机器。
// 若中途 hub 重启失败，机器已经卸完了——报告会说清"名单改了但 hub 没重启"，
// 重跑同一条命令即可（名单操作是幂等的）。
func AgentUninstall(ctx context.Context, opts UninstallRunOptions) (*UninstallResult, error) {
	if len(opts.Targets) == 0 {
		return nil, errors.New("agent uninstall needs at least one --node or a --from-file list")
	}
	sshOpts := opts.SSH
	for _, t := range opts.Targets {
		if err := sshOpts.Validate(t); err != nil {
			return nil, err
		}
	}
	res := &UninstallResult{DryRun: opts.DryRun, Target: hostnameOr("(unknown host)")}
	started := time.Now()
	for _, t := range opts.Targets {
		res.Nodes = append(res.Nodes, UninstallNode{Host: strings.TrimSpace(t), Started: started})
	}
	bin := strings.TrimSpace(opts.NodeBinary)
	if bin == "" {
		bin = nodeBinaryPath()
	}
	if opts.DryRun {
		reason := fmt.Sprintf("dry-run: run %s agent uninstall --local on the node (stop service, delete unit, clear ~/.nodeferry)", systemd.BinaryName)
		regReason := "dry-run: remove these machine-ids from the exec host identity.enrolled, then restart the hub once"
		if opts.KeepRegistry {
			regReason = "dry-run: --keep-registry, registry left untouched"
		}
		for i := range res.Nodes {
			res.Nodes[i].Steps = append(res.Nodes[i].Steps,
				Step{Name: "stop and remove the install on the node", State: StepSkipped, Reason: reason},
				Step{Name: "revoke pre-enrollment", State: StepSkipped, Reason: regReason},
			)
		}
		return res, nil
	}
	open := opts.OpenNode
	if open == nil {
		open = func(host string) NodeSession { return NewSSHSession(host, sshOpts) }
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		sess := open(n.Host)
		// 卸载不推任何东西：节点上那份二进制自己会把安装反过来做（这也是它最后能被删掉的原因）。
		out, err := sess.Run(ctx, []string{shellQuote(bin), "agent", "install", "--local", "--dry-run"})
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			n.Finished = time.Now()
			continue
		}
		p, err := ParseProbe(out)
		if err != nil {
			n.Err = err
			n.Finished = time.Now()
			continue
		}
		n.MachineID = p.MachineID
		if !p.Installed && p.Unit == UnitAbsent {
			// 已经干净了：不装作做了事，也不当成失败（幂等）。
			n.Steps = append(n.Steps, Step{Name: "stop and remove the install on the node", State: StepSkipped,
				Reason: "no nodeferry traces on this machine: nothing to uninstall"})
			n.Finished = time.Now()
			continue
		}
		out, err = sess.Run(ctx, []string{shellQuote(bin), "agent", "uninstall", "--local"})
		n.Finished = time.Now()
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			if un, perr := ParseUninstallLocal(out); perr == nil {
				n.Changed = un.Changed
			}
			continue
		}
		un, err := ParseUninstallLocal(out)
		if err != nil {
			n.Err = err
			continue
		}
		n.Changed = un.Changed
		n.Steps = append(n.Steps, Step{Name: "stop and remove the install on the node", State: stepFor(un.Changed),
			Reason: fmt.Sprintf("directory cleared %v, unit deleted %v", un.RootGone, un.UnitGone)})
	}
	if opts.KeepRegistry {
		for i := range res.Nodes {
			res.Nodes[i].Steps = append(res.Nodes[i].Steps, Step{Name: "revoke pre-enrollment", State: StepSkipped,
				Reason: "--keep-registry: registry left untouched (to revoke it, rerun without this flag)"})
		}
		return res, nil
	}
	hubAccess := opts.Hub
	if hubAccess == nil {
		hubAccess = LocalHub{}
	}
	// 撤销登记：一批一次重启（设计稿 §6.2），与 install 的登记同一条判据。
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if n.Err != nil || n.MachineID == "" {
			continue
		}
		changed, err := hubAccess.Revoke(n.MachineID)
		if err != nil {
			n.Err = err
			continue
		}
		n.RegistryRevoked = changed
		res.RegistryChanged = res.RegistryChanged || changed
	}
	if !res.RegistryChanged {
		for i := range res.Nodes {
			if res.Nodes[i].Err == nil {
				res.Nodes[i].Steps = append(res.Nodes[i].Steps, Step{Name: "revoke pre-enrollment", State: StepSkipped,
					Reason: "it was not in the registry to begin with"})
			}
		}
		return res, nil
	}
	restarted, err := applyHubRegistry(ctx, hubAccess)
	if err != nil {
		// 与 install 同一条：名单不回滚（多写一次没用、回滚会让重跑再写一遍），
		// 但必须说清"改了名单、hub 还没读到"。
		for i := range res.Nodes {
			if res.Nodes[i].Err == nil && res.Nodes[i].MachineID != "" {
				res.Nodes[i].Err = err
			}
		}
		return res, nil
	}
	res.HubRestarted = restarted
	res.HubHotReloaded = !restarted
	reason := "removed from the exec host identity.enrolled and the hub restarted once"
	if res.HubHotReloaded {
		reason = "removed from the exec host identity.enrolled (hot-reloaded by running hub, no restart needed)"
	}
	for i := range res.Nodes {
		if res.Nodes[i].Err == nil && res.Nodes[i].RegistryRevoked {
			res.Nodes[i].Steps = append(res.Nodes[i].Steps, Step{Name: "revoke pre-enrollment", State: StepDone,
				Reason: reason})
		}
	}
	return res, nil
}
