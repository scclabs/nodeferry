package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/scclabs/nodeferry/internal/agent/state"
	"github.com/scclabs/nodeferry/internal/backoff"
	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/nodefacts"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/version"
	"github.com/scclabs/nodeferry/internal/wire"
)

// logger 是本包用到的最小日志面。
//
// 用接口而不是直接 *slog.Logger 只有一个原因：让测试能传一个真的什么都不做的 logger，
// 而不用把用例日志淹在 slog 输出里。生产路径注入的永远是 *slog.Logger（Options.Log）。
type logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

// Options 是 agent 的全部输入。
type Options struct {
	// Config 是 U0 提供的 agent 角色配置（hub 地址、信任锚、token 文件、PKI 路径、心跳）。
	Config rolecfg.Agent
	// MachineID 是本机 machine-id。空值时从 identity.DefaultPaths() 读（契约 §2.1：
	// 两个来源都取不到就拒绝启动，绝不生成随机值）。测试里显式给值，避免读到真机身份。
	MachineID string
	// StateDir 是本地进度目录：默认的进度账（internal/agent/state）就落在这里（契约 §3.3）。
	StateDir string
	// Journal 可注入别的进度账实现（测试接缝）。为零值时按 StateDir 打开**文件版**
	// （state.Open）——"先落盘、后回执"要的是真落盘，内存版只配当测试替身。
	Journal Journal
	// Log 是日志口。为 nil 时丢弃所有日志（测试用），生产路径由 CLI 注入。
	Log logger
	// Backoff 是断连重连的退避参数；零值 = backoff.Default()（契约 §3.2：1s→2s→…→30s，带抖动）。
	Backoff backoff.Config
	// Actions 是白名单动作在本节点的实现。没有实现的动作不会被静默跳过：
	// 分发器会回一个明确的错误（契约 §3.5：一条流上还有后续动作）。
	//
	// 生产路径用 NewActionHandlers 装配全部六个动作，并把 RequireAllActions 打开；
	// 测试常常只注册一两个动作来盯住某条路径，因此默认不强制齐全。
	Actions map[contract.Action]ActionFunc
	// RequireAllActions 为真时，白名单里的动作必须全部有实现，否则构造期报错。
	// 为什么要有这个开关：少接一个动作的后果是**运行时**才暴露（hub 收到"本机没有实现动作 X"），
	// 而这类部署事故完全可以在启动时拦住。
	RequireAllActions bool
	// Dial 是拨号函数，默认 Dial。测试注入一个返回 bufconn 上连接的实现。
	// 入网与后续会话共用它，只是带与不带客户端证书不同（见 dialConfig）。
	Dial DialFunc
	// Now 可注入，用于把续期判据钉在确定的时刻。
	Now func() time.Time
	// OnSessionReady 在每次「Hello 通过 + 本次 ReportState 发完」之后调用一次。
	// 它存在的理由只有一个：`agent run --once` 需要一个明确的"接入自检已完成"信号——
	// 没有它就只能靠日志或超时去猜，两者都会让自检变得不可靠。
	// 正常常驻运行不需要它（为 nil 时什么都不做）。
	OnSessionReady func()
	// ToolsDir 是节点工作目录（与动作层同一个值，由 CLI 传入 actionDeps.ToolsDir，
	// 即已展开 `~`）。它只用于一处判据：窗口凭据（join-spec.json）还在不在——
	// 那一条恰好决定"搬家中"与"未接入"的区别。
	ToolsDir string
	// NodeEnv 是节点环境（文件系统根 + 两个 OS 原语）。为 nil 时打真实操作系统；
	// 测试注入一个临时根目录，让身份摘要的采集变得确定（同一个接缝，见 nodefacts.Env）。
	NodeEnv *nodefacts.Env
}

// Agent 是节点侧的常驻进程。
type Agent struct {
	opts Options

	// mu 保护 pipe / invalidated / inspection：心跳循环、动作流循环与续期逻辑会并发碰它们。
	mu          sync.Mutex
	pipe        Pipe
	inspection  certInspection
	invalidated chan struct{}
	// cachedMachineID 是 machineID() 在 Run 里解析出来的那一份（/etc/machine-id 或注入值）。
	// 身份重新声明发生在动作流的 goroutine 上，因此与 pipe 一起用 mu 保护，
	// 而不是让两处各读一遍文件（两处解析就可能出现"证书里的"与"请求体里的"不一致）。
	cachedMachineID string
	// journal 是本地进度账（动作分发器与 ReportState 共用同一个来源）。
	journal Journal
	// ownedJournal 表示这份账是 New 打开的（Run 退出时由 agent 负责关闭）。
	ownedJournal bool
	// dispatcher 是动作分发器（动作实现由 Options.Actions 注入）。
	dispatcher *Dispatcher
	// renewOnce 保证续期检查循环只起一个：它在 Run 里启动一次，
	// 之后由 invalidated 信号与心跳节拍自行收敛。
	renewOnce sync.Once
}

// New 构造 agent。
func New(opts Options) (*Agent, error) {
	if strings.TrimSpace(opts.StateDir) == "" {
		// 没有进度目录就没有"先落盘、后回执"（契约 §3.3）：宁可现在报错，
		// 也不要在第一个破坏性动作上才发现结果无处可写。
		return nil, errors.New("agent stateDir is empty: action progress must be persisted before acknowledging, and the agent cannot start without a place to write it")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	hb := opts.Config.Heartbeat.Std()
	// 边界校验用 rolecfg 里的常量，而不是在这里另抄一组数：心跳 × 3 就是
	// "节点死了多久才被发现"（契约 §3.2），这个判断只该有一个口径。
	if hb < rolecfg.MinHeartbeat || hb > rolecfg.MaxHeartbeat {
		return nil, fmt.Errorf("heartbeat = %s is out of range (allowed %s-%s): heartbeat × 3 is how long a node stays offline before it is detected, "+
			"too frequent floods the logs, too sparse breaks offline detection", opts.Config.Heartbeat, rolecfg.MinHeartbeat, rolecfg.MaxHeartbeat)
	}
	if opts.Dial == nil {
		opts.Dial = Dial
	}
	// 动作表复制一份：调用方手里那份之后被改动（例如测试追加一个实现）不应该
	// 在运行中改变 agent 的行为——它改变的是「这台机器会做什么」，那是要重启才生效的事。
	actions := make(map[contract.Action]ActionFunc, len(opts.Actions))
	for a, fn := range opts.Actions {
		actions[a] = fn
	}
	if opts.RequireAllActions {
		if missing := MissingActionHandlers(actions); len(missing) > 0 {
			return nil, fmt.Errorf("these allowlisted actions are not implemented: %s (the hub dispatches them per contract; "+
				"a missing one would only surface at runtime as \"this node has no implementation for action X\", so it is blocked here)", describeActions(missing))
		}
	}

	// 进度账：默认**文件版**（state.Open），它才是"先落盘、后回执"（契约 §3.3）的实现。
	// 内存版只作为测试接缝由 Options.Journal 注入。
	journal := opts.Journal
	ownedJournal := false
	if journal == nil {
		fileJournal, err := state.Open(opts.StateDir)
		if err != nil {
			return nil, fmt.Errorf("failed to open local progress journal (stateDir %s): action results must be persisted before acknowledgement, "+
				"cannot start without the progress journal: %w", opts.StateDir, err)
		}
		journal = fileJournal
		ownedJournal = true
	}

	disp, err := NewDispatcher(journal, actions)
	if err != nil {
		if ownedJournal {
			closeJournal(journal)
		}
		return nil, err
	}
	ag := &Agent{
		opts:         opts,
		journal:      journal,
		ownedJournal: ownedJournal,
		dispatcher:   disp,
		invalidated:  make(chan struct{}),
	}
	// 身份被动作改写（cutover / join / reset）之后，agent 在**同一条连接上**重新声明一次。
	// 挂在这里而不是塞进各动作实现里："哪些动作会改身份"就只留一份判据（contract.IdentityChanging）。
	disp.onIdentityChange = ag.declareIdentity
	return ag, nil
}

// closeJournal 关闭我们自己打开的进度账（注入的账由调用方负责关闭）。
//
// 为什么把它收成一个小函数：Journal 接口刻意只有记账三件事（Record/Pending/Lookup），
// 关闭是**实现**的细节（文件版要关文件，内存版什么都不用做），
// 因此这里按可选接口处理，而不是往接口里塞一个 Close 逼所有实现都写一遍空方法。
func closeJournal(j Journal) {
	if c, ok := j.(interface{ Close() error }); ok {
		_ = c.Close()
	}
}

// Journal 返回本地进度账。动作实现与测试都要往它里面写/读（`agent recover` 也会用它）。
func (a *Agent) Journal() Journal { return a.journal }

// Run 是 agent 的主循环，直到 ctx 被取消。
//
// 次序照契约与任务书：确认身份（有证书→mTLS，无证书→入网）→ Hello → 被拒即退出 →
//
//	ReportState → 心跳循环 + 动作流循环（断了退避重连，重连后重新 Hello + ReportState）→ 证书到 70% 续期。
//
// 哪些失败会终止 Run：
//   - 拿不到 machine-id：没有身份就没法连（契约 §2.1）；
//   - 首次入网失败：连身份都没有，重试没有意义（下一次让运维/重启处理）；
//   - 第一次拨号失败：agent 启动时就够不着 hub 时应当让 systemd 看到"启动失败"，
//     而不是安静地留在退避循环里——后者会让"agent 到底起没起来"变成一个要看日志的问题；
//   - Hello 被拒：准入是 hub 的判断，重试只会得到同一个答案（拒绝不是断连）。
//
// 这些之外的连接类失败一律退避重试（契约 §3.2/§3.5）。
func (a *Agent) Run(ctx context.Context) error {
	// 自己打开的进度账由自己关：文件版要落盘收尾（Close 会 flush 并关文件），
	// 注入进来的账由注入方负责（见 New 的 ownedJournal）。
	if a.ownedJournal {
		defer closeJournal(a.journal)
	}
	// 注入进程级上下文给动作分发器：单次会话断连取消 sessionCtx 时，已受理的动作
	// 仍能跑到收尾并将真实结果落盘（契约 §3.5）；进程级 ctx 取消时动作照常立即中断。
	a.dispatcher.setActionBaseContext(ctx)
	defer a.dispatcher.setActionBaseContext(nil)
	machineID, err := a.machineID()
	if err != nil {
		return err
	}
	// 记下来：会话中途的"重新声明身份"（declareIdentity）要用同一个值，
	// 不能各自再读一次 /etc/machine-id（两处解析就可能出现"证书里的"与"请求体里的"不一致）。
	a.setMachineID(machineID)
	a.log().Info("agent starting", "machineId", machineID, "hub", a.opts.Config.Hub,
		"binaryVersion", version.Version, "protocolVersion", version.Protocol,
		"stateDir", a.opts.StateDir, "heartbeat", a.opts.Config.Heartbeat.String())

	inspection, err := a.ensureIdentity(ctx, machineID)
	if err != nil {
		return err
	}
	a.setInspection(inspection)
	// 续期检查循环与 ctx 同寿命，只起一次：它读的凭据与连接会在会话之间变化，
	// 因此判据在 renewIfDue 里现取（「该不该换」与当前是哪条会话无关）；
	// 而首次判定的触发点在 runSession 里（会话刚建立、手上就有管道可用）。
	a.renewOnce.Do(func() { go a.renewLoop(ctx, machineID) })
	cfg := backoffConfig(a.opts.Backoff)
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := a.runSession(ctx, machineID)
		switch {
		case err == nil:
			// 会话正常收尾：hub 关了流（或 ctx 被取消）。重启一次会话即可。
			a.log().Warn("session with hub ended, reconnecting")
		case ctx.Err() != nil:
			// 父 ctx 被取消（Ctrl-C / SIGTERM / `--once` 的自检完成）：安静收尾，
			// 退出码 0 是**这一刻**的正确结论，不是"连不上就当没事"。
			return ctx.Err()
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			// 会话内部的取消/超时（拨号 10s 未就绪、单次 RPC 超时）**不是**该退出的信号：
			// hub 暂时不可达正是要退避重连的情形。
			//
			// 这一条曾经与上面那条写在同一个 case 里、并 `return ctx.Err()`：拨号超时命中它时
			// 父 ctx 还活着，于是 Run 返回 **nil**，`agent run` 把它当成正常结束、退出码 0——
			// 现网表现是"hub 停掉十几秒后 agent 自己静默退了"，而日志里最后一句还写着
			// "将退避重连"（2026-11-14 真机验收，见 docs/archive/records/0.6.1-live.md）。
			a.log().Warn("connection to hub lost, reconnecting with backoff", "err", err, "attempt", attempt)
		case isFatal(err):
			// 准入被拒、协议不可用这类「重试也不会变」的失败：退出，
			// 让 systemd 与节点日志里留下一条明确的失败（而不是一片重连告警）。
			return err
		default:
			a.log().Warn("connection to hub lost, reconnecting with backoff", "err", err, "attempt", attempt)
		}
		if werr := cfg.Wait(ctx, attempt); werr != nil {
			return werr
		}
	}
}

// runSession 建立一次连接并把心跳与动作流都跑起来，直到任一侧结束。
//
// 为什么每次会话都重新 Hello + ReportState（契约 §3.5）：hub 侧只在内存里维护在线视图与
// 上次听到的进度；一条新建立的连接对 hub 来说是"一台刚上线的节点"，agent 必须先把身份与
// 本地进度讲一遍，否则 hub 会拿旧视图做决策。这也是"重连后补报"的唯一实现点。
func (a *Agent) runSession(ctx context.Context, machineID string) error {
	pipe, err := a.dialPipe(ctx, machineID)
	if err != nil {
		return err
	}
	a.setPipe(pipe)
	defer func() {
		a.clearPipe(pipe)
		_ = pipe.Close()
	}()

	// invalidated：本地凭据被换掉（续期成功）时关闭，用来结束这条旧连接的会话。
	invalidated := a.currentInvalidated()

	hub, err := a.hello(ctx, pipe, machineID)
	if err != nil {
		return err
	}
	a.reportState(ctx, pipe, machineID)
	// 续期判定的第一个触发点：会话刚建立、手上就有管道可用。
	// 放在这里而不是只靠 renewLoop 的节拍，是因为"证书已经过期/快到 70%"这种状态
	// 必须在**这一次**连接上就处理掉，不能等下一个心跳周期。
	if err := a.renewIfDue(ctx, pipe, machineID); err != nil {
		a.log().Warn("certificate renewal failed: keeping current certificate, will retry", "err", err)
	}
	if a.opts.OnSessionReady != nil {
		a.opts.OnSessionReady()
	}
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan error, 2)
	go func() { results <- a.runHeartbeat(sessionCtx, pipe, machineID, invalidated) }()
	go func() { results <- a.runActionStream(sessionCtx, pipe) }()

	first := <-results
	cancel() // 一侧结束，另一侧立刻停：心跳与动作流共用一条连接，留一半没有意义。
	a.clearPipe(pipe)
	second := <-results

	if first == nil {
		first = second
	} else if second != nil && !errors.Is(second, context.Canceled) {
		a.log().Warn("hub side of session also reported an error", "err", second)
	}
	select {
	case <-invalidated:
		// 证书已续期：这是"正常收尾"，不是断连——上面已经把它当成重连处理，
		// 重连会用新证书重新握一次手（Run 的循环负责）。
		a.log().Info("local credentials updated, reconnecting to use the new certificate", "hub", hub)
		return nil
	default:
	}
	return first
}

// dialPipe 建立一条连接：已入网用 mTLS，未入网带临时自签证书（信任锚来自 token 文件）。
func (a *Agent) dialPipe(ctx context.Context, machineID string) (Pipe, error) {
	cfg := a.opts.Config
	if !a.enrolled() {
		// 走到这里说明 ensureIdentity 认为已经入网，但文件又不见了（被手工删掉？）。
		// 报错而不是悄悄走未入网路径：那会让 agent 拿着一张临时证书去连正式 mTLS 端口。
		return nil, fmt.Errorf("local client certificate/key not in place (cert=%s key=%s): refusing to connect to the production port with a temporary identity, "+
			"re-enroll", cfg.PKI.Cert, cfg.PKI.Key)
	}
	anchor, err := readTrustAnchor(cfg.TrustAnchor.CACert)
	if err != nil {
		return nil, err
	}
	return a.opts.Dial(ctx, dialConfig{
		MachineID:   machineID,
		Hub:         cfg.Hub,
		ClientCert:  cfg.PKI.Cert,
		ClientKey:   cfg.PKI.Key,
		CACertPEM:   anchor,
		Fingerprint: cfg.TrustAnchor.Fingerprint,
	})
}

// hello 发连接首帧并判断准入（契约 §3.1）。
//
// 被拒时把 hub 给的 reason 与 min_supported_binary_version **带进错误**：节点侧日志要能
// 照抄这两句话，否则运维只知道"连不上"，不知道"该升到哪个版本"。
func (a *Agent) hello(ctx context.Context, pipe Pipe, machineID string) (string, error) {
	resp, err := pipe.Hello(ctx, helloRequest(machineID, a.nodeIdentity(ctx)))
	if err != nil {
		return "", fmt.Errorf("Hello failed (hub %s): %w", a.opts.Config.Hub, err)
	}
	if !resp.GetAccepted() {
		// 拒绝是一个**可判定**的错误类型（而不是一句拼好的文本）：Run 靠它决定
		//「这是 hub 的判断，重试没有意义」。若用错误文本去判断是不是拒绝，
		// 文案改动就会变成行为改动，而那种 bug 只会表现为「升级完 agent 一直在重连」。
		return "", &HelloRejectedError{
			Reason:                    reasonOrUnknown(resp.GetReason()),
			MinSupportedBinaryVersion: resp.GetMinSupportedBinaryVersion(),
			HubBinaryVersion:          resp.GetHubBinaryVersion(),
		}
	}
	a.log().Debug("Hello accepted", "hubBinaryVersion", resp.GetHubBinaryVersion(),
		"hubProtocol", fmt.Sprintf("%d.%d", resp.GetHubProtocolMajor(), resp.GetHubProtocolMinor()))
	return resp.GetHubBinaryVersion(), nil
}

// HelloRejectedError 是「hub 明确拒绝了本机接入」（契约 §3.1）。
//
// 为什么单独成类型：Run 必须区分「被拒」（不再重试）与「连不上」（退避重连），
// 而这两个错误都来自同一次 RPC 调用。用错误文本判断会把文案改动变成行为改动。
// 回执里那两句（reason / min_supported_binary_version）要能直接照抄进节点日志的告警。
type HelloRejectedError struct {
	Reason                    string
	MinSupportedBinaryVersion string
	HubBinaryVersion          string
}

func (e *HelloRejectedError) Error() string {
	if e.MinSupportedBinaryVersion != "" {
		return fmt.Sprintf("hub rejected this node: %s (agent binary %s, hub binary %s; "+
			"the minimum version the hub supports is %s; upgrade order is hub first, then agent, see contract §3.1)",
			e.Reason, version.Version, e.HubBinaryVersion, e.MinSupportedBinaryVersion)
	}
	return fmt.Sprintf("hub rejected this node: %s (agent binary %s, hub binary %s)",
		e.Reason, version.Version, e.HubBinaryVersion)
}

// reasonOrUnknown 把空的 reason 换成人能看懂的一句（而不是沉默）。
func reasonOrUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "hub gave no reason"
	}
	return s
}

// helloRequest 组装连接首帧：协议版本 + 二进制版本 + machine-id + 身份摘要（契约 §3.1）。
//
// id 为 nil 表示没采到（或本机环境读不到）：hub 会把它当"没上报"，展示为"归属未知"。
// 摘要只喂展示，**不参与准入**——让它可以影响准入，等于给节点开了一条"自己声明自己属于谁"的路。
func helloRequest(machineID string, id *wire.NodeIdentity) *wire.HelloRequest {
	p := version.CurrentProtocol()
	return &wire.HelloRequest{
		ProtocolMajor: uint32(p.Major),
		ProtocolMinor: uint32(p.Minor),
		BinaryVersion: version.Version,
		MachineId:     machineID,
		Identity:      id,
	}
}

// nodeIdentity 采集本机的身份摘要（入网握手用）。
//
// 三个刻意的选择：
//
//	只读、极轻：几次文件读 + 一次 systemctl（见 nodefacts.CollectIdentity）——它跑在每次
//	连接/重连上，把完整 facts（kubelet/containerd/runc --version、df/du、nvidia-smi）
//	塞进握手是没道理的。
//	尽量而为：采不到就返回 nil（hub 显示"归属未知"），**绝不阻断连接**。把"看不到归属"
//	升级成"节点连不上"，等于让排障工具自己变成故障源。
//	超时自限：采集里的外部命令不能拖住握手（systemctl 卡住时 agent 仍要能连上 hub）。
func (a *Agent) nodeIdentity(ctx context.Context) *wire.NodeIdentity {
	env := a.opts.NodeEnv
	if env == nil {
		env = nodefacts.Local()
	}
	toolsDir := strings.TrimSpace(a.opts.ToolsDir)
	if toolsDir == "" {
		toolsDir = DefaultToolsDir
	}
	resolved, err := ExpandToolsDir(toolsDir)
	if err != nil {
		// 展不开就**整个不报**：窗口凭据（join-spec）那一条判据正靠这个目录，
		// 而它恰好决定"搬家中"与"未接入"的区别——宁可显示"归属未知"，
		// 也不给一个漏了一条判据的结论（与 Locate 的"判不了就不猜"同一纪律）。
		a.log().Debug("identity summary: cannot expand node work dir, not reporting ownership this time", "err", err)
		return nil
	}
	scope, cancel := context.WithTimeout(ctx, identityCollectTimeout)
	defer cancel()
	id, err := nodefacts.CollectIdentity(scope, env, nodefacts.Options{Host: a.opts.Config.Hub, ToolsDir: resolved})
	if err != nil {
		a.log().Debug("identity summary collection failed: not reporting ownership this time", "err", err)
		return nil
	}
	return &wire.NodeIdentity{
		CaFingerprint:   id.CAFingerprint,
		KubeletConf:     id.KubeletConf,
		ClientCertCn:    id.ClientCertCN,
		KubeletActive:   id.KubeletActive,
		ProxyUpstreams:  id.ProxyUpstreams,
		JoinSpecPresent: id.JoinSpecPresent,
		CollectedAtUnix: id.CollectedAt.Unix(),
	}
}

// identityCollectTimeout 是身份采集的时间上界（它挡在握手前面，必须有上界）。
const identityCollectTimeout = 10 * time.Second

// identityReportTimeout 是"重新声明身份"这次调用的时间上界：一次采集（identityCollectTimeout）
// 再加一次 unary RPC 的余量。它挡在动作回执前面，所以必须有上界——宁可少声明一次
// （下一次重连的 Hello 会兜底），也不能让一次声明把动作结果卡成"超时未知"。
const identityReportTimeout = identityCollectTimeout + 5*time.Second

// declareIdentity 在**会话中途**重新声明本机身份（契约 §3.2 的补充，线格式见 wire.IdentityReport）。
//
// 为什么必须有它：身份会在动作里被改写（cutover 清身份、join 装新身份、reset 清场），而 Hello
// 只在连接建立时报一次。一条常驻连接可以跨越很多次搬运，于是 hub 手里的归属会停在搬之前——
// 真机 2026-11-15 的表现是"刚搬走的机器在 status/nodes 里仍属于旧集群、冷却判据因此没有输入"。
// 断开重连也能让 Hello 重报，但那条路会把动作流一起废掉，而搬运中途断流会让后续动作发不下去。
//
// 三个刻意的选择：
//   - **成败都声明**：cutover 停在半路时身份同样已经变了（旧身份已删、新身份还没装），
//     那正是最需要说真话的时候；
//   - 用**脱离动作 ctx 的独立超时**：动作失败常常就是因为它的 ctx 被取消，而"这次动作失败了"
//     恰恰是最该让 hub 知道现状的时刻；
//   - **同步**（不另起 goroutine）：这样"动作回执发出时，身份声明已经落地或已经明确失败"，
//     人看到批次报成功时视图就是对的；上界由 identityReportTimeout 兜住。
//
// 声明失败不影响动作本身的结论：只记一条日志，下一次重连的 Hello 会兜底。
func (a *Agent) declareIdentity(ctx context.Context) {
	pipe := a.pipeSnapshot()
	machineID := a.currentMachineID()
	if pipe == nil || machineID == "" {
		return // 没有会话（或还没解析出 machine-id）：没有可声明的通道
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), identityReportTimeout)
	defer cancel()
	id := a.nodeIdentity(callCtx)
	if id == nil {
		// 采不到就不声明：hub 会保留旧值（并且**绝不**拿一份空摘要去覆盖它）。
		a.log().Warn("identity re-declaration: no identity summary collected, hub may still hold the old ownership")
		return
	}
	resp, err := pipe.ReportIdentity(callCtx, &wire.IdentityReport{MachineId: machineID, Identity: id})
	if err != nil {
		a.log().Warn("identity re-declaration failed: hub may still hold the old ownership, retried on next reconnect", "err", err)
		return
	}
	if resp.GetAccepted() {
		a.log().Info("identity re-declared", "collectedAtUnix", id.GetCollectedAtUnix())
		return
	}
	// 没被采纳不是失败，但必须留痕：要么 hub 手里那份比这份新（乱序/重试），
	// 要么它视图里已经没有这个会话（hub 刚重启过，视图是空的）——两种都说明
	// "这次声明没起作用"，下一次重连的 Hello 会兜底。
	a.log().Warn("hub did not accept this identity declaration: it holds a newer copy, or has no such session (online view is empty after hub restart)",
		"collectedAtUnix", id.GetCollectedAtUnix())
}

// reportState 把本地进度补报给 hub（契约 §3.5：重连即报）。
//
// 补报的内容（选择规则见 contract.SelectReportable）：全部非终态，加上最近成功的 cutover（至多 contract.ReportCutoverCap 条）。
// 为什么终态里只补 cutover：hub 据它补删断连期间已完成搬迁留下的孤儿源 Node（F-4），且 hub 会先核对机器当前归属（见 internal/hub/reconcile.go 的 orphanPruneAllowed），
// 所以补报的成功结果不会误删现役 Node；其它终态不报，以免覆盖 hub 的验收判断。
// 时机不变：每次（重）连 Hello 之后、打开动作流之前补报一次。
func (a *Agent) reportState(ctx context.Context, pipe Pipe, machineID string) {
	states, err := a.journal.ToReport(ctx)
	if err != nil {
		a.log().Warn("failed to read local progress: not reporting this time, retried on next reconnect", "err", err)
		return
	}
	if len(states) == 0 {
		return
	}
	wireStates, err := contract.EncodeStates(states)
	if err != nil {
		a.log().Warn("local progress cannot be encoded for upload: not reporting this time", "err", err)
		return
	}
	resp, err := pipe.ReportState(ctx, &wire.ReportStateRequest{MachineId: machineID, States: wireStates})
	if err != nil {
		// 上报失败不算致命：它只是"补报"，动作本身的本地记录还在，下一次重连再报。
		a.log().Warn("failed to report local progress", "err", err, "count", len(states))
		return
	}
	if !resp.GetAccepted() {
		a.log().Warn("hub did not accept local progress report", "count", len(states))
		return
	}
	a.log().Info("reported local progress (unfinished actions and recent cutovers)", "count", len(states))
}

// runHeartbeat 周期心跳（契约 §3.2）：每隔 cfg.Heartbeat 发一次，hub 据此维护在线视图。
//
// 心跳失败**不**直接断会话（一次超时可能只是网络抖），但连续失败说明这条连接其实已经没了，
// 此时主动返回让上层重连——比留在这里每 15 秒报一次错更有用。
func (a *Agent) runHeartbeat(ctx context.Context, pipe Pipe, machineID string, invalidated <-chan struct{}) error {
	interval := a.opts.Config.Heartbeat.Std()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	consecutive := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-invalidated:
			return nil
		case <-ticker.C:
			resp, err := pipe.Heartbeat(ctx, &wire.HeartbeatRequest{MachineId: machineID})
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				consecutive++
				a.log().Warn("heartbeat failed", "err", err, "consecutive", consecutive)
				if consecutive >= heartbeatFailureLimit {
					return fmt.Errorf("%d consecutive heartbeat failures, connection considered unusable: %w", consecutive, err)
				}
				continue
			}
			consecutive = 0
			a.log().Debug("heartbeat ok", "hubBinaryVersion", resp.GetHubBinaryVersion())
		}
	}
}

// heartbeatFailureLimit 是"多久算断连"。
//
// 取 3 是因为 hub 侧判离线用的也是 3 次未收到（契约 §3.2）：两侧同口径，
// 不会出现"hub 认为节点在线、节点却认为连接已死"的错位。
const heartbeatFailureLimit = 3

// runActionStream 开一条 ActionChannel 并把流交给分发器（契约 §3.4：串行消费）。
//
// 这里不重试：流断了返回错误，由 Run 的会话循环退避重连并重新 Hello + ReportState。
func (a *Agent) runActionStream(ctx context.Context, pipe Pipe) error {
	raw, err := pipe.ActionChannel(ctx)
	if err != nil {
		return fmt.Errorf("failed to open action stream: %w", err)
	}
	a.log().Info("action stream established")
	err = a.dispatcher.ServeChannel(ctx, streamAdapter{raw})
	if err == nil || errors.Is(err, io.EOF) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// 对端正常收流：不是错误，但会话已经结束（由上层重连）。
		return nil
	}
	return fmt.Errorf("action stream interrupted: %w", err)
}

// ensureIdentity 确认身份：本地证书可用就用它，否则走首次入网。
//
// 【关于 already_enrolled 与续期的一处取舍】契约 §2.2 第 4 条要求"already_enrolled 为真时
// agent 改走 Renew"。这里的落法是：
//   - 入网响应照常处理（回放上次签发的证书 + CA，落盘、校验指纹），因为它同样是**可用的一套凭据**；
//   - 然后**立刻通知会话重连一次**——重连时走的是正式 mTLS 路径，而续期在同一轮 Run 里
//     由"证书用到 70%"这条判据统一触发（见 renewIfDue）。
//
// 之所以不在这里直接开一条 Renew：本函数手里那条连接是**未入网模式**的连接（临时自签证书），
// 契约 §2.3 明确要求在"已建立的 mTLS"上续期。为了硬凑"立刻 Renew"而在这条临时连接上发 Renew，
// 等于绕开了 mTLS 这道前提；而先重连再按 70% 规则判断，既不绕前提，也不会漏掉续期
// （already_enrolled 的场景下旧证书通常已经很旧，重连后第一次判据就会触发）。
func (a *Agent) ensureIdentity(ctx context.Context, machineID string) (certInspection, error) {
	if inspection := inspectIdentity(a.opts.Config, machineID); inspection.Enrolled {
		a.log().Info("local identity present, using mTLS", "cert", a.opts.Config.PKI.Cert, "machineId", machineID)
		return inspection, nil
	}
	a.log().Info("no usable local identity, starting first enrollment", "tokenFile", a.opts.Config.TokenFile)
	fresh, err := enroll(ctx, a.opts.Dial, a.opts.Config, machineID, a.log())
	if err != nil {
		return certInspection{}, err
	}
	return *fresh, nil
}

// renewIfDue 按契约 §2.3 的 70% 规则续期。
//
// 失败**不**终止 Run：一次续期没成不该让节点停止工作（证书还没过期），
// 下一次会话（心跳/动作流断开后重连）会再判一次。返回的 error 只用于日志。
func (a *Agent) renewIfDue(ctx context.Context, pipe Pipe, machineID string) error {
	inspection := a.inspectionSnapshot()
	if !inspection.Enrolled || !renewalDue(inspection.Leaf, a.opts.Now()) {
		return nil
	}
	a.log().Info("certificate reached 70% of lifetime, renewing", "notAfter", inspection.Leaf.NotAfter)
	fresh, err := renewIdentity(ctx, pipe, a.opts.Config, machineID, a.log())
	if err != nil {
		return err
	}
	a.setInspection(*fresh)
	// 通知会话结束：新证书已经落盘，而这条旧连接是用旧证书建立的；
	// 重连后 hub 看到的才是新证书（也避免「续期成功但一直用旧会话」这种看不见的状态）。
	a.invalidate()
	return nil
}

// renewLoop 在会话存续期间周期检查续期判据。
//
// 频率取心跳间隔：它是本进程里唯一现成的"我们还活着"的节拍，再引入一个定时器只会多一个
// 需要调的东西；而续期检查本身极便宜（读一个内存里的 NotAfter）。
func (a *Agent) renewLoop(ctx context.Context, machineID string) {
	interval := a.opts.Config.Heartbeat.Std()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pipe := a.pipeSnapshot()
			if pipe == nil || !a.enrolled() {
				// 还没有可用的 mTLS 会话（如首次拨号尚未完成或正处于断连退避重连中）：
				// 等待下一轮 tick，绝不提前退出循环（renewOnce 只会启动一次）。
				continue
			}
			if a.dispatcher.Busy() {
				// 当前有在途动作：暂缓本轮续期，避免 invalidate 主动掐断正在传输回执的动作流，
				// 等动作收尾后的下一轮 tick 再续期并重连。
				continue
			}
			if err := a.renewIfDue(ctx, pipe, machineID); err != nil {
				a.log().Warn("certificate renewal failed: keeping current certificate, will retry", "err", err)
			}
		}
	}
}

// machineID 取本机 machine-id。
func (a *Agent) machineID() (string, error) {
	if strings.TrimSpace(a.opts.MachineID) != "" {
		// 注入值也要走 CanonicalMachineID：身份锚点只有一种形态（32 位小写 hex），
		// 否则同一个值会因为大小写/空白被当成两台机器。
		id, err := identity.CanonicalMachineID(a.opts.MachineID)
		if err != nil {
			return "", fmt.Errorf("injected machine-id is unusable: %w", err)
		}
		return id, nil
	}
	// 读不到就报错退出，绝不生成随机值（契约 §2.1：一台机器两个身份比"起不来"糟得多）。
	return identity.DefaultPaths().ReadMachineID()
}

// log 返回日志口；未注入时返回一个丢弃全部输出的 logger。
func (a *Agent) log() logger {
	if a.opts.Log != nil {
		return a.opts.Log
	}
	return discardLogger{}
}

// discardLogger 什么都不做（Options.Log 为 nil 时用，便于测试静默）。
type discardLogger struct{}

func (discardLogger) Debug(string, ...any) {}
func (discardLogger) Info(string, ...any)  {}
func (discardLogger) Warn(string, ...any)  {}

// SlogLogger 把 *slog.Logger 接到本包的日志口上（CLI 用）。
func SlogLogger(l *slog.Logger) logger { return l }

// ---- 并发状态 ----

func (a *Agent) enrolled() bool { return a.inspectionSnapshot().Enrolled }

func (a *Agent) setInspection(i certInspection) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inspection = i
}

func (a *Agent) inspectionSnapshot() certInspection {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inspection
}

func (a *Agent) setPipe(p Pipe) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pipe = p
}

// clearPipe 在会话结束时清理当前 pipe 引用，避免断连退避期间 renewLoop 对已关闭连接发 RPC。
func (a *Agent) clearPipe(p Pipe) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pipe == p {
		a.pipe = nil
	}
}

func (a *Agent) pipeSnapshot() Pipe {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pipe
}

// setMachineID 在 Run 里记下本机 machine-id（解析一次，之后谁要都能拿到同一份）。
func (a *Agent) setMachineID(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cachedMachineID = id
}

// currentMachineID 返回 Run 解析出来的 machine-id（还没解析时为空）。
func (a *Agent) currentMachineID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cachedMachineID
}

func (a *Agent) currentInvalidated() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.invalidated
}

// invalidate 换掉"凭据已更新"信号：关掉旧的（唤醒正在等它的会话），换一个新的。
func (a *Agent) invalidate() {
	a.mu.Lock()
	defer a.mu.Unlock()
	close(a.invalidated)
	a.invalidated = make(chan struct{})
}

// backoffConfig 补齐退避参数（零值 = 契约默认：1s→2s→…→30s，±20% 抖动）。
func backoffConfig(c backoff.Config) backoff.Config {
	if c.Base == 0 && c.Max == 0 && c.Factor == 0 {
		return backoff.Default()
	}
	return c
}

// isFatal 判定「重试也不会变」的错误：准入被拒、协议不兼容、地址/配置根本不对。
//
// 两类判据，各自看自己那份事实：
//   - **应用层**的明确拒绝（HelloRejectedError）：hub 已经给了结论，重试只会拿到同一句；
//   - **gRPC 状态码**（PermissionDenied / Unauthenticated / InvalidArgument /
//     FailedPrecondition / Unimplemented）：同样属于「不是网络问题」。
//
// 刻意不匹配错误文本：文本会随文案改动而变，状态码与错误类型才是协议的一部分。
// 其余情况（Unavailable、DeadlineExceeded…）都交给退避重连。
func isFatal(err error) bool {
	var rejected *HelloRejectedError
	if errors.As(err, &rejected) {
		return true
	}
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.PermissionDenied, codes.Unauthenticated, codes.InvalidArgument,
		codes.FailedPrecondition, codes.Unimplemented:
		return true
	default:
		return false
	}
}
