package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/hub"
	"github.com/scclabs/nodeferry/internal/payload"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/systemd"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// 本文件是 `agent install` 的**执行机侧**一半：把"一台全新节点零手工装完并接入"拆成四轮。
//
// 顺序不是随便排的，它由两条硬约束决定：
//   - **hub 没有配置热重载**（设计稿 §6.2）：machine-id 写进 identity.enrolled 之后，hub 必须
//     重新读一次配置才算数。所以"登记"必须发生在"入网"之前，而且**一批只重启一次**——
//     restart 会断掉所有在连的 agent（它们按退避重连），一台一次重启等于把批量安装变成
//     "反复制造抖动"。
//   - **写入发生在节点本机**（设计稿 §6）：执行机只做"推二进制 + 起一条命令 + 把凭据喂给
//     它的 stdin"，agent.yaml、单元、权限、起服务全部由刚推过去的那份二进制完成。
//
// 四轮：① 逐台探测（拿 machine-id）② 一次性登记 + 重启 hub ③ 逐台取凭据 ④ 逐台安装并验收。
// 一台失败不停：剩下的照做，末尾汇总（设计稿 §3）。失败分两类——连不上（退 5，没碰过机器）
// 与节点上执行失败（退 1，可能已经动过节点），分类在 ssh.go 里完成，这里只负责不让它们互相掩盖。

// HubAccess 是执行机上生命周期命令需要的那几件事（设计稿 §6.1/§6.2）：install 用
// Enroll / EnsureToken，uninstall 用 Revoke。
//
// 抽成接口不是为了"将来换实现"，而是为了能在单测里跑完整个四轮：真 SSH 在 CI 里没有目标机，
// 但"登记顺序、一批一次重启、失败分类、幂等"这些恰恰是最该被测到的逻辑。
type HubAccess interface {
	// Address 返回 hub 的 host:port：它会进凭据，节点按它拨号。
	Address() (string, error)
	// Enroll 把 machine-id 写进预登记名单，返回本次是否真的改了文件。
	Enroll(machineID, name string) (changed bool, err error)
	// EnsureToken 保证这台机器有一枚入网凭据，并返回文件内容（执行机把它喂给节点）。
	EnsureToken(machineID string) ([]byte, error)
	// Revoke 把 machine-id 从预登记名单里删掉，返回本次是否真的改了文件（uninstall 用）。
	Revoke(machineID string) (changed bool, err error)
	// Restart 重启一次 hub，等它重新读配置并把提交面建起来。
	Restart(ctx context.Context) error
}

// hubPolicyApplier 是 HubAccess 的可选扩展：让名单变更在运行中的 hub 上生效，
// 并返回本次是否真的重启了 hub（通过热加载生效时 restarted=false）。
type hubPolicyApplier interface {
	ApplyRegistry(ctx context.Context) (restarted bool, err error)
}

// applyHubRegistry 让刚写入 nodeferry.yaml 的名单变更生效：
// 若 hubAccess 实现了 hubPolicyApplier（如 LocalHub），优先走运行期热加载免重启；
// 否则回退到 Restart。
func applyHubRegistry(ctx context.Context, hubAccess HubAccess) (restarted bool, err error) {
	if applier, ok := hubAccess.(hubPolicyApplier); ok {
		return applier.ApplyRegistry(ctx)
	}
	if err := hubAccess.Restart(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// defaultPolicyReloadWait 略大于 hub 侧 2s 的 policyCheckInterval，确保节点随后的 Enroll
// 能命中更新后的 nodeferry.yaml 快照。
const defaultPolicyReloadWait = 2200 * time.Millisecond

// LocalHub 是 HubAccess 的真实实现：它读执行机上那一份 nodeferry.yaml 与同一套 CA。
type LocalHub struct {
	// Runner 是本机执行接缝（systemctl），空表示本机执行。
	Runner Runner
	Log    *slog.Logger
	// ReloadWait 覆盖热加载生效前的等待时长；<= 0 时使用 defaultPolicyReloadWait。
	ReloadWait time.Duration
}

func (h LocalHub) run() Runner {
	if h.Runner == nil {
		return LocalRunner{}
	}
	return h.Runner
}

func (h LocalHub) loaded() (rolecfg.Loaded[rolecfg.Hub], error) {
	return rolecfg.LoadHub(rolecfg.Options{})
}

// Address 取配置里的 listen 地址。
func (h LocalHub) Address() (string, error) {
	loaded, err := h.loaded()
	if err != nil {
		return "", err
	}
	return loaded.Config.Listen.Addr(), nil
}

// Enroll 写预登记名单（幂等：内容一致就不动文件）。
//
// 用 SkipValidate 读、写前自己 Validate：读的时候配置可能还没写完（例如第一次 install
// 之前只跑过 config init），而"因为配置暂时不完整就拒绝登记"会让用户陷入死循环。
// 写完的那一份必须能过校验——否则写进去的就是一份 hub 起不来的配置。
func (h LocalHub) Enroll(machineID, name string) (bool, error) {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return false, err
	}
	changed, err := loaded.Config.Enroll(machineID, name, "")
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	if err := loaded.Config.Validate(); err != nil {
		return false, fmt.Errorf("config fails validation after enrolling %s: %w", machineID, err)
	}
	if err := loaded.Config.Save(loaded.Path); err != nil {
		return false, err
	}
	return true, nil
}

// Revoke 从执行机的预登记名单里删掉一台机器。
//
// 与 Enroll 同样用 SkipValidate 读、写前自己 Validate：卸载可能发生在配置演进之后，
// 而"因为配置暂时不完整就拒绝撤销"会把一台不该再接入的机器永久留在名单里。
func (h LocalHub) Revoke(machineID string) (bool, error) {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return false, err
	}
	changed, err := loaded.Config.Revoke(machineID)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	if err := loaded.Config.Validate(); err != nil {
		return false, fmt.Errorf("config fails validation after revoking %s: %w", machineID, err)
	}
	if err := loaded.Config.Save(loaded.Path); err != nil {
		return false, err
	}
	return true, nil
}

// EnsureToken 取（或首次签发）这台机器的入网凭据。
//
// 日志器缺省用进程默认值而不是留 nil：这条路径是**进程内 hub**，签发凭据是安全动作，
// 出问题时至少要有一行日志；而 nil（哪怕是带类型的 nil）会让 hub 里第一次写日志就崩。
func (h LocalHub) EnsureToken(machineID string) ([]byte, error) {
	loaded, err := h.loaded()
	if err != nil {
		return nil, err
	}
	log := h.Log
	if log == nil {
		log = slog.Default()
	}
	srv, err := hub.New(hub.Options{Config: loaded.Config, Log: log})
	if err != nil {
		return nil, err
	}
	_, path, err := srv.EnsureEnrollmentToken(machineID)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// ApplyRegistry 优先利用运行中同版本 hub 的热加载能力免重启生效名单；
// 若 hub 未运行、提交面不可达或运行着不支持热加载的旧版二进制，则回退到 Restart。
func (h LocalHub) ApplyRegistry(ctx context.Context) (bool, error) {
	sock := h.socketPath()
	if sock != "" && h.hubSupportsHotReload(ctx, sock) {
		wait := h.ReloadWait
		if wait <= 0 {
			wait = defaultPolicyReloadWait
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
			return false, nil
		}
	}
	if err := h.Restart(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (h LocalHub) socketPath() string {
	if loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true}); err == nil && strings.TrimSpace(loaded.Config.Socket) != "" {
		return loaded.Config.Socket
	}
	if p, err := rolecfg.SocketPath(); err == nil {
		return p
	}
	return ""
}

func (h LocalHub) hubSupportsHotReload(ctx context.Context, sock string) bool {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := hub.DialSubmit(callCtx, sock)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	resp, err := wire.NewHubSubmitClient(conn).Status(callCtx, &wire.StatusRequest{})
	if err != nil {
		return false
	}
	return resp.GetHubVersion() == version.Version
}

// Restart 重启 hub 并等提交面回来。
//
// "重启成功"的判据刻意不是 systemctl 的返回码：命令返回 0 只说明进程被拉起来了，
// 而名单要生效需要它重新读完配置、把 unix socket 建起来——那是下一批 move 立刻会依赖的东西。
func (h LocalHub) Restart(ctx context.Context) error {
	run := h.run()
	if ok, why := systemdAvailable(ctx, run); !ok {
		return fmt.Errorf("a hub restart is needed for the newly enrolled machine-id to take effect (the hub has no config hot-reload), but %w. Restart it by hand, then rerun", errors.New(why))
	}
	if _, err := run.Run(ctx, systemd.Restart(systemd.HubUnit)); err != nil {
		return fmt.Errorf("hub restart failed (the newly enrolled machine-id is not in effect yet): %w", err)
	}
	sock := ""
	if loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true}); err == nil && strings.TrimSpace(loaded.Config.Socket) != "" {
		sock = loaded.Config.Socket
	} else if p, err := rolecfg.SocketPath(); err == nil {
		sock = p
	}
	if sock == "" {
		return nil
	}
	if err := probeSocket(ctx, sock); err != nil {
		// 重启命令成功了但提交面没回来：按契约这是**连不上 hub**（退 4），不是“节点上执行失败”。
		// 处置也不同：要去看的是 hub 进程与它的监听，而节点侧什么都还没开始装。
		return exitcode.Wrap(exitcode.HubUnreachable,
			fmt.Errorf("after restart the hub submit surface is not back (hub is not listening on %s): no node started installing this time; check the hub first: %w", sock, err))
	}
	return nil
}

// InstallOptions 是执行机侧 `agent install` 的全部输入。
type InstallOptions struct {
	// Targets 是目标节点（主机名或 IP，交给系统 ssh 解析：DNS 与 ~/.ssh/config 都算）。
	Targets []string
	// DryRun 只打印计划，不碰任何一台节点、也不写任何文件。
	DryRun bool
	SSH    SSHOptions
	// SelfPath 是要推给节点的那份二进制，空表示 os.Executable()（正常路径：推自己）。
	SelfPath string
	// OpenNode 是"到某台节点的会话"接缝，空表示真 SSH。
	OpenNode func(host string) NodeSession
	// Hub 是执行机侧的接缝，空表示 LocalHub。
	Hub HubAccess
	Log *slog.Logger
}

// NodeResult 是一台节点的结果（成功与失败都记在这里：一台失败不停，末尾汇总）。
type NodeResult struct {
	Host string
	// MachineID 是节点上报的 machine-id（探测失败时为空）。
	MachineID string
	Steps     []Step
	// Started / Finished 是这台机器上动作的开始与结束时刻（进报告的 operations[]）。
	Started  time.Time
	Finished time.Time
	// Changed 表示本次真的动了这台节点上的东西。
	Changed  bool
	Enrolled bool
	Service  string
	// Err 是这台节点自己的失败（nil = 成功）。
	Err error
	// Unreachable 表示失败发生在"连不上"这一步（这台机器没有被碰过，对应退 5）。
	Unreachable bool
	// Probe 是安装收尾时节点自己的复述（成功时才有意义）。
	Probe Probe
}

// InstallResult 是一次批量安装的汇总。
type InstallResult struct {
	Nodes []NodeResult
	// RegistryChanged 表示名单文件真的被改了（false = 这些机器本来就都登记过）。
	RegistryChanged bool
	// HubRestarted 表示本次真的重启过一次 hub。
	HubRestarted bool
	// HubHotReloaded 表示名单变更由运行中的 hub 热加载生效，无需重启。
	HubHotReloaded bool
	DryRun         bool
	// Target 是执行机（报告里的 operator/machineId 语境：写报告的人在哪台机器上）。
	Target string
}

// Failed 报告是否存在"节点上执行失败"（退 1）。
func (r *InstallResult) Failed() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Err != nil && !r.Nodes[i].Unreachable {
			return true
		}
	}
	return false
}

// Unreachable 报告是否存在连不上的节点（退 5）。
func (r *InstallResult) Unreachable() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Unreachable {
			return true
		}
	}
	return false
}

// Changed 报告本次是否动过任何一台机器或名单。
func (r *InstallResult) Changed() bool {
	if r.RegistryChanged {
		return true
	}
	for i := range r.Nodes {
		if r.Nodes[i].Changed {
			return true
		}
	}
	return false
}

// AgentInstall 执行一次（批量）节点安装。
func AgentInstall(ctx context.Context, opts InstallOptions) (*InstallResult, error) {
	if len(opts.Targets) == 0 {
		return nil, errors.New("agent install needs at least one --node or a --from-file list")
	}
	sshOpts := opts.SSH
	for _, t := range opts.Targets {
		if err := sshOpts.Validate(t); err != nil {
			return nil, err
		}
	}
	res := &InstallResult{DryRun: opts.DryRun, Target: hostnameOr("(unknown host)")}
	started := time.Now()
	for _, t := range opts.Targets {
		// Started 在开工前就定下：逐台报告里的 startedAt 要能对得上“这次命令什么时候开始碰这台”，
		// 否则探测就失败的那台会留下零值时间（报告里会写成 0001-01-01）。
		res.Nodes = append(res.Nodes, NodeResult{Host: strings.TrimSpace(t), Started: started})
	}

	hubAccess := opts.Hub
	if hubAccess == nil {
		hubAccess = LocalHub{Log: opts.Log}
	}
	addr, err := hubAccess.Address()
	if err != nil {
		return res, err
	}

	if opts.DryRun {
		for i := range res.Nodes {
			n := &res.Nodes[i]
			n.Steps = append(n.Steps,
				Step{Name: "push binary and probe", State: StepSkipped, Reason: "dry-run: node untouched"},
				Step{Name: "enroll machine-id and restart hub", State: StepSkipped, Reason: "dry-run: enrolls only the machines probed this round, then restarts the hub once"},
				Step{Name: "deliver enrollment credential and install", State: StepSkipped, Reason: fmt.Sprintf("dry-run: push %s, run agent install --local on the node (hub=%s)", systemd.BinaryName, addr)},
				Step{Name: "enrollment self-check", State: StepSkipped, Reason: "dry-run"},
			)
		}
		return res, nil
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
	open := opts.OpenNode
	if open == nil {
		open = func(host string) NodeSession { return NewSSHSession(host, sshOpts) }
	}

	// ① 探测轮：推二进制 → 校验 sha256 → 让节点报 machine-id 与现状。
	// workDirs[i] 是第 i 台在节点上的私有目录（mktemp -d 建的）；空串 = 没有目录或已经删了。
	// 删除一律走 cleanup，每条出口都会调到它。
	workDirs := make([]string, len(res.Nodes))
	probed := make([]Probe, len(res.Nodes))
	cleanup := func(i int) {
		if workDirs[i] == "" {
			return
		}
		cleanupRemote(ctx, open(res.Nodes[i].Host), opts.Log, res.Nodes[i].Host, workDirs[i])
		workDirs[i] = ""
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		sess := open(n.Host)
		dir, err := makeRemoteWorkDir(ctx, sess, "nodeferry-install")
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			n.Finished = time.Now()
			continue
		}
		workDirs[i] = dir
		p, err := probeNodeRemote(ctx, sess, n, self, remoteBinary(dir), localFP)
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			n.Finished = time.Now()
			cleanup(i)
			continue
		}
		if p.ControlPlane != nil && *p.ControlPlane {
			n.Err = fmt.Errorf("refusing to install agent on control-plane node %s (kube-apiserver static pod manifest detected)", n.Host)
			n.Finished = time.Now()
			cleanup(i)
			continue
		}
		n.MachineID = p.MachineID
		probed[i] = p
	}

	// ② 登记轮：一批一次重启（设计稿 §6.2）。已登记过的不改文件、也就不会触发重启。
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if n.Err != nil || n.MachineID == "" {
			continue
		}
		enrollName := strings.TrimSpace(probed[i].NodeName)
		if enrollName == "" {
			enrollName = n.Host
		}
		changed, err := hubAccess.Enroll(n.MachineID, enrollName)
		if err != nil {
			n.Err = err
			continue
		}
		res.RegistryChanged = res.RegistryChanged || changed
	}
	if res.RegistryChanged {
		restarted, err := applyHubRegistry(ctx, hubAccess)
		if err != nil {
			// 生效失败 = 本次失败，但**已写进名单的条目不回滚**（设计稿 §6.2）：
			// 它只表示"允许入网"，多一条不会触发任何动作，而回滚会让下次重跑再写一遍。
			res.HubRestarted = false
			res.HubHotReloaded = false
			for i := range res.Nodes {
				n := &res.Nodes[i]
				if n.Err == nil && n.MachineID != "" {
					n.Err = err
				}
				n.Finished = time.Now()
				cleanup(i)
			}
			return res, nil
		}
		res.HubRestarted = restarted
		res.HubHotReloaded = !restarted
	}

	// ③④ 凭据与安装轮。每台的私有目录在这一轮的每条出口上都删（成功、失败、凭据取不到）。
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if n.Err != nil || n.MachineID == "" {
			cleanup(i)
			n.Finished = time.Now()
			continue
		}
		token, err := hubAccess.EnsureToken(n.MachineID)
		if err != nil {
			n.Err = err
			cleanup(i)
			n.Finished = time.Now()
			continue
		}
		sess := open(n.Host)
		local, err := installNodeRemote(ctx, sess, remoteBinary(workDirs[i]), token)
		cleanup(i)
		n.Finished = time.Now()
		if err != nil {
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			continue
		}
		n.Changed = local.Changed()
		n.Enrolled = local.Enrolled
		n.Service = local.Service
		n.Probe = local.Probe
		n.Steps = append(n.Steps, local.Steps...)
	}
	return res, nil
}

// probeNodeRemote 把二进制推上去并让节点报现状。
func probeNodeRemote(ctx context.Context, sess NodeSession, n *NodeResult, self, tmp, localFP string) (Probe, error) {
	if err := sess.Push(ctx, self, tmp); err != nil {
		return Probe{}, err
	}
	if _, err := sess.Run(ctx, []string{"chmod", "0755", shellQuote(tmp)}); err != nil {
		return Probe{}, err
	}
	// 校验 sha256 之后才允许执行：传过去的半个二进制如果被执行，报出来的错误会离真相很远
	// （"exec format error" 或莫名其妙的段错误），而"传坏了"这件事本身是可以一句话说清的。
	out, err := sess.Run(ctx, []string{"sha256sum", shellQuote(tmp)})
	if err != nil {
		return Probe{}, err
	}
	got, _, _ := strings.Cut(strings.TrimSpace(out), " ")
	if !strings.EqualFold(strings.TrimSpace(got), localFP) {
		return Probe{}, fmt.Errorf("binary pushed to node %s differs from the exec host copy (node sha256 %s, exec host %s): transfer was truncated or changed in transit; refusing to run it",
			n.Host, strings.TrimSpace(got), localFP)
	}
	n.Steps = append(n.Steps, Step{Name: "push binary and verify sha256", State: StepDone, Reason: tmp})
	out, err = sess.Run(ctx, []string{shellQuote(tmp), "agent", "install", "--local", "--dry-run"})
	if err != nil {
		return Probe{}, err
	}
	p, err := ParseProbe(out)
	if err != nil {
		return Probe{}, err
	}
	n.Steps = append(n.Steps, Step{Name: "probe node state", State: StepDone,
		Reason: fmt.Sprintf("machine-id %s; installed %v, enrolled %v, unit %s", p.MachineID, p.Installed, p.Enrolled, p.Unit)})
	return p, nil
}

// installNodeRemote 把凭据喂给节点上的二进制，让它在本机完成安装。
func installNodeRemote(ctx context.Context, sess NodeSession, tmp string, token []byte) (*LocalResult, error) {
	out, err := sess.RunStdin(ctx, []string{shellQuote(tmp), "agent", "install", "--local"}, token)
	if err != nil {
		return nil, err
	}
	p, err := ParseProbe(out)
	if err != nil {
		return nil, err
	}
	// 节点侧的人读步骤走 stderr（stdout 只放 kv 行），因此这里生成的步骤是执行机视角的：
	// 它要说清"做了什么、现在是什么样"，明细在节点侧那条命令的输出里。
	// 节点侧自己报的 changed 决定这句话：说"已是最新"还是"装了什么"。
	// （执行机看不到节点上的文件，凭猜测写"已就位"会在重跑时骗人。）
	installed := "binary, credential, agent.yaml and unit in place"
	if p.Changed != nil && !*p.Changed {
		installed = "already latest on the node (unchanged)"
	} else if p.Changed == nil {
		installed = "binary, credential, agent.yaml and unit in place (node reported no change flag)"
	}
	steps := []Step{
		{Name: "enroll machine-id", State: StepDone, Reason: p.MachineID},
		{Name: "install on the node", State: StepDone,
			Reason: fmt.Sprintf("%s; service %s", installed, p.Unit)},
	}
	if p.Enrolled {
		steps = append(steps, Step{Name: "enrollment self-check", State: StepDone, Reason: "node already has a client certificate: enrollment succeeded"})
	}
	return &LocalResult{MachineID: p.MachineID, Enrolled: p.Enrolled, Service: p.Unit, Probe: p, Steps: steps}, nil
}

// makeRemoteWorkDir 在节点上用 mktemp -d 建私有目录（0700，随机名，原子创建），返回绝对路径。
// 不用纳秒时间戳路径：它可猜，同机其它用户能抢先放符号链接，而二进制要以 root 执行。
// 远端回答必须是 /tmp/<name>.<字母数字>，否则拒绝：它之后会被拼进远端命令并 rm -rf。
func makeRemoteWorkDir(ctx context.Context, sess NodeSession, name string) (string, error) {
	out, err := sess.Run(ctx, []string{"mktemp", "-d", "/tmp/" + name + ".XXXXXX"})
	if err != nil {
		return "", fmt.Errorf("cannot create a private temporary directory on the node (mktemp -d): %w", err)
	}
	dir := strings.TrimSpace(out)
	if !validRemoteWorkDir(dir, name) {
		return "", fmt.Errorf("node answered %q to mktemp -d, not /tmp/%s.<random>; refusing to use it", dir, name)
	}
	return dir, nil
}

// validRemoteWorkDir 判断 mktemp 的回答是不是 /tmp/<name>.<随机字母数字>。
func validRemoteWorkDir(dir, name string) bool {
	rest, ok := strings.CutPrefix(dir, "/tmp/"+name+".")
	if !ok || rest == "" {
		return false
	}
	for _, c := range []byte(rest) {
		if !(('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')) {
			return false
		}
	}
	return true
}

// remoteBinary 是私有目录里那份二进制的路径。
func remoteBinary(dir string) string {
	return path.Join(dir, systemd.BinaryName)
}

// remoteCleanupTimeout 是清理动作自己的上限（与调用方的取消无关，见 cleanupRemote）。
const remoteCleanupTimeout = 30 * time.Second

// cleanupRemote 删掉节点上的私有目录（best effort：清不掉不该让一次成功的安装变成失败，但要留日志，让人知道目录还在）。
// dir 只能是 makeRemoteWorkDir 校验过的路径；空串 = 没有目录可删。logger 为 nil 时用 slog.Default()。
//
// 清理跑在脱离调用方取消的 ctx 上：调用方被取消（Ctrl-C、上层超时）时，私有目录里的二进制仍要删，
// 否则它留在节点上。清理自己有超时，不会因此无限期阻塞。
func cleanupRemote(ctx context.Context, sess NodeSession, logger *slog.Logger, host, dir string) {
	if dir == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteCleanupTimeout)
	defer cancel()
	if _, err := sess.Run(cctx, []string{"rm", "-rf", shellQuote(dir)}); err != nil {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("could not remove the temporary directory on the node; remove it by hand", "node", host, "dir", dir, "err", err)
	}
}

// isUnreachableErr 判一次失败是否属于"连不上节点"（exitcode 里存的退出码 5）。
//
// 只看退出码而不是看错误文本：文本是给人读的，随时会改；而"这台机器有没被碰过"是控制流。
func isUnreachableErr(err error) bool {
	code, ok := exitcode.Of(err)
	return ok && code == exitcode.NodeUnreachable
}
