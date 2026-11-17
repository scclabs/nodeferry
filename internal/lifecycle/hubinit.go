package lifecycle

// 本文件是 `hub init` 的编排：一条命令把执行机从"刚拿到 kubeconfig"推到"hub 在跑"。
//
// 它**不实现**任何一件事，只按顺序调用既有实现（这是设计稿 §6.1 的核心约束）：
// 集群推导与落盘在 internal/setup、CA 四件套在 internal/identity、二进制在 internal/payload、
// 单元与 systemctl 在 internal/systemd。因此 `config init` / `ca init` 仍然可用，
// 且与这条复合命令**行为完全一致**（它们调的是同一份代码）。
//
// 幂等：重跑等于"逐项确认已是最新"。任何内容一致的文件都不重写、不重启服务——
// 幂等不是"重跑不报错"，而是"重跑没有副作用"（设计稿 §6.1）。

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/payload"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/setup"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// Step 的 state 取值。与报告契约 §4 的 result 同语义（done/failed/skipped），
// 人读输出照抄同一份词汇，避免"打印一套、报告一套"。
const (
	StepDone    = "done"
	StepSkipped = "skipped"
	StepFailed  = "failed"
)

// Service 的取值（进报告与打印）。
const (
	// ServiceActive：单元在跑，且（本轮改动后）确认提交面能连上。
	ServiceActive = "active"
	// ServiceEnabledOnly：已 enable 但没 start——单元就绪条件还不满足（缺配置或缺证书）。
	ServiceEnabledOnly = "enabled-only"
	// ServiceSkipped：这台机器上没法用 systemd（不是 systemd 主机 / 没有 systemctl）。
	ServiceSkipped = "skipped"
)

// Step 是报告与人读输出共用的"这一步做了什么"。
//
// 同一份记录既进人读汇总、又进报告的 operations[].steps：两处各写一遍的结果一定是
// "打印说 A、报告说 B"，而排障时正是要对照这两处。
type Step struct {
	Name  string `json:"name"`
	State string `json:"state"`
	// Reason 说明这一步为什么是这个结果（跳过尤其需要："skipped"本身不是信息）。
	Reason string `json:"reason,omitempty"`
}

// servicePollTimeout 是"start/restart 之后等 hub 变成 active"的上限。
// 5 秒足够（进程启动 + 建 socket 是毫秒级），超过它基本就是真起不来了。
const servicePollTimeout = 5 * time.Second

// HubOptions 是 `hub init` 的全部输入。
type HubOptions struct {
	// Kubeconfigs 是集群身份的来源（至少一份）。
	Kubeconfigs []string
	// Listen 是 `--listen` 的值：本次要写的 listen.address。空表示沿用配置里已有的值——
	// 首次初始化两处都没有时是按用法错误拒绝（见 resolveListen），不猜、不推导。
	Listen string
	// DryRun 只确认并打印计划，不写任何文件、不动任何服务。
	DryRun bool
	// SelfPath 是"要装的那份二进制"，空表示 os.Executable()（正常路径：装自己）。
	// 可覆盖是为了让单测用一个小文件代替整个测试二进制（几十 MB）。
	SelfPath string
	// UnitDir 是 systemd 单元的落点，空表示 /etc/systemd/system；单测指向临时目录。
	UnitDir string
	// Runner 是执行命令的接缝，空表示本机执行。
	Runner Runner
	Log    *slog.Logger
}

// HubResult 是一次 `hub init` 的结果：cli 据此打印人读汇总与写报告。
type HubResult struct {
	Host          string
	Clusters      []string
	Listen        string
	ConfigPath    string
	KubeconfigDir string
	BinaryPath    string
	UnitPath      string
	CAFingerprint string
	CAReused      bool
	ConfigChanged bool
	BinaryChanged bool
	UnitChanged   bool
	Service       string
	ServiceReason string
	Steps         []Step
	DryRun        bool
	Socket        string
	// SocketProbed 表示"确实连上过提交面"（而不是只看 systemd 的 active）。
	SocketProbed bool
}

// Changed 报告本次是否真的动了执行机上的东西：false 就是"已是最新（未改动）"。
func (r *HubResult) Changed() bool {
	return r.ConfigChanged || r.BinaryChanged || r.UnitChanged
}

// HubInit 执行一次 `hub init`。
//
// 出错时也返回已经填好的 res（走到哪一步、改了什么都在里面），让 cli 能把同样的报告写出去——
// 半途失败最需要知道的就是"已经改了什么"。
func HubInit(ctx context.Context, opts HubOptions) (*HubResult, error) {
	if len(opts.Kubeconfigs) == 0 {
		return nil, errors.New("hub init needs at least one kubeconfig (--kubeconfig)")
	}
	run := opts.Runner
	if run == nil {
		run = LocalRunner{}
	}
	unitDir := opts.UnitDir
	if unitDir == "" {
		unitDir = systemd.UnitDir
	}
	self := opts.SelfPath
	if self == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("failed to get the current binary path (hub init installs it under the project root): %w", err)
		}
		self = exe
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get HOME: %w", err)
	}
	root, err := rolecfg.Dir()
	if err != nil {
		return nil, err
	}
	res := &HubResult{
		Host:       hostnameOr("(unknown host)"),
		BinaryPath: filepath.Join(root, "bin", systemd.BinaryName),
		UnitPath:   filepath.Join(unitDir, systemd.HubUnit),
		DryRun:     opts.DryRun,
	}
	if sock, err := rolecfg.SocketPath(); err == nil {
		res.Socket = sock
	}

	// ① 集群身份：读 kubeconfig + 问 API 取控制面（只读，不改任何东西）。
	resolved, err := setup.Resolve(ctx, setup.Options{Log: opts.Log}, opts.Kubeconfigs)
	if err != nil {
		return res, err
	}
	for _, r := range resolved {
		res.Clusters = append(res.Clusters, r.Cluster.Name)
	}

	// ② listen.address：节点要连的那个 IP。**由人给**（--listen），不自动推导——
	// 执行机常有多张网卡，"哪一张节点能连到"只有人知道（设计稿 §5.1 已按此改写）。
	listen, listenFrom, err := resolveListen(opts.Listen)
	if err != nil {
		return res, err
	}
	res.Listen = listen
	res.step(StepDone, "confirm listen.address", "%s (%s; the IP nodes can reach, and the server certificate SAN)", listen, listenFrom)

	// 这台机器有没有 systemd：只影响"装完能不能 start"，不影响装。
	systemdUp, systemdWhy := systemdAvailable(ctx, run)

	if opts.DryRun {
		res.step(StepSkipped, "write config and certificates", "dry-run: only derive and print the plan, no files written")
		res.step(StepSkipped, "install binary and unit", "dry-run")
		res.step(StepSkipped, "start hub", "dry-run")
		return res, nil
	}

	// ③ 目录规范：沿用此前那套安装脚本定下的权限（root 0700、bin 0755、其余 0700）——
	// 单元里 systemd 以 root 起它，凭据目录不该被别人读到。
	if err := ensureLayout(root); err != nil {
		return res, err
	}
	res.step(StepDone, "prepare directories", "%s (bin 0755, others 0700)", root)

	// ④ 集群登记（复用 config init 的实现）。
	hubPath, kcDir, err := setup.LandArtifacts(resolved, opts.Log)
	if err != nil {
		return res, err
	}
	res.ConfigPath, res.KubeconfigDir = hubPath, kcDir
	res.step(StepDone, "register clusters", "%d cluster(s) (%s) → %s", len(resolved), strings.Join(res.Clusters, ", "), kcDir)

	// ⑤ 把推导出的 listen.address 写进配置（内容一致就不动文件）。
	cfg, cfgChanged, err := ensureListenAddress(listen)
	if err != nil {
		return res, err
	}
	if strings.TrimSpace(cfg.Socket) != "" {
		// 用**配置里的** socket（而不是默认路径）：hub 与 move 读的是同一份配置，
		// 自检必须连 hub 真正要监听的那个地址。
		res.Socket = cfg.Socket
	}
	res.ConfigChanged = cfgChanged
	if cfgChanged {
		res.step(StepDone, "write listen.address", "%s → %s", listen, hubPath)
	} else {
		res.step(StepSkipped, "write listen.address", "already latest (%s)", listen)
	}

	// ⑥ CA 与服务端证书四件套（复用 ca init 的实现；重跑绝不重建 CA）。
	fingerprint, reused, err := ensureCA(cfg, listen)
	if err != nil {
		return res, err
	}
	res.CAFingerprint, res.CAReused = fingerprint, reused
	if reused {
		res.step(StepSkipped, "confirm CA and server certificates", "reuse existing set of four (fingerprint %s)", shortFP(fingerprint))
	} else {
		res.step(StepDone, "generate CA and server certificates", "SAN includes %s; fingerprint %s", listen, shortFP(fingerprint))
	}

	// ⑦ 装二进制：内容一致就不换 inode（运行中的进程还开着旧的）。
	binChanged, err := payload.Install(self, res.BinaryPath)
	if err != nil {
		return res, err
	}
	res.BinaryChanged = binChanged
	if binChanged {
		res.step(StepDone, "install binary", "%s (previous version backed up as %s%s)", res.BinaryPath, res.BinaryPath, payload.BackupSuffix)
	} else {
		res.step(StepSkipped, "install binary", "already latest (content identical): %s", res.BinaryPath)
	}

	// ⑧ 单元文件：内容一致就不重写（写一次 daemon-reload 是白折腾）。
	unitChanged, err := installUnit(res.UnitPath, home, res.BinaryPath)
	switch {
	case err == nil:
		res.UnitChanged = unitChanged
		if unitChanged {
			res.step(StepDone, "install systemd unit", "%s", res.UnitPath)
		} else {
			res.step(StepSkipped, "install systemd unit", "already latest (content identical): %s", res.UnitPath)
		}
	case errors.Is(err, fs.ErrPermission) && !systemdUp:
		// 开发机（非 systemd 主机、且不是 root）：单元装不上也不该让这条命令失败——
		// 真正的前提（配置、证书、二进制）都已经就位，单元在目标主机上再装即可。
		res.step(StepSkipped, "install systemd unit", "%v; %s", err, systemdWhy)
	default:
		return res, err
	}

	// ⑨ 让 hub 跑起来。就绪条件就是 hubReady 那一份：配置能过校验 + CA + 服务端证书都在
	// （不满足时只 enable 不 start，见下面的说明）。
	ready := hubReady()
	service, serviceReason, err := activate(ctx, run, systemd.HubUnit, "hub", ready, res.Changed(), systemdUp, systemdWhy, notReadyReason())
	res.Service, res.ServiceReason = service, serviceReason
	res.step(serviceStepState(service), "start hub", "%s", serviceReason)
	if err != nil {
		return res, err
	}

	// ⑩ 自检：配置必须能被**运行期同一套校验**读出来，提交面必须真的能连上。
	// 这两条正是 hub serve 启动时会做的事，因此"init 成功"与"hub 能跑"不是两件事。
	if _, err := rolecfg.LoadHub(rolecfg.Options{}); err != nil {
		return res, fmt.Errorf("self-check failed: generated config fails runtime validation: %w", err)
	}
	res.step(StepDone, "self-check config", "rolecfg validation passed")
	if service == ServiceActive && res.Socket != "" {
		if err := probeSocket(ctx, res.Socket); err != nil {
			return res, exitcode.Wrap(exitcode.HubUnreachable, err)
		}
		res.SocketProbed = true
		res.step(StepDone, "self-check submit surface", "reachable: %s", res.Socket)
	}
	return res, nil
}

// ensureLayout 建好并规范目录权限。
//
// 逐个 chmod（而不是只 MkdirAll）的理由：目录可能是上一版脚本建的（或人手建的），
// 权限是身份契约的一部分——pki 与 enroll-tokens 里是私钥与入网令牌，必须是 0700。
func ensureLayout(root string) error {
	dirs := []struct {
		path string
		mode fs.FileMode
	}{
		{root, 0o700},
		{filepath.Join(root, "bin"), 0o755},
		{filepath.Join(root, "pki"), 0o700},
		{filepath.Join(root, "kubeconfig"), 0o700},
		{filepath.Join(root, "enroll-tokens"), 0o700},
		{filepath.Join(root, "logs"), 0o700},
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d.path, d.mode); err != nil {
			return fmt.Errorf("create directory %s: %w", d.path, err)
		}
		if err := os.Chmod(d.path, d.mode); err != nil {
			return fmt.Errorf("set directory mode %s → %o: %w", d.path, d.mode, err)
		}
	}
	return nil
}

// resolveListen 决定这次要写进配置的 listen.address：**首次必须由 `--listen` 给出，重跑沿用配置里的值**。
//
// 为什么不自动推导：执行机经常有多张网卡，而"哪一张节点能连到"只有人知道；推错一次的代价是
// 证书 SAN 写错 → 所有 agent 握手失败（症状离原因很远）。`hub init` 是低频命令，多敲一个 IP
// 比猜错便宜。
//
// 三档规则（顺序即优先级）：
//  1. 给了 `--listen`：用它；已有值合格却不一致时**拒绝**（地址已经签进证书 SAN，改配置不改证书等于让
//     所有节点连不上）；
//  2. 没给、配置里已有合格的值：沿用（"重跑 hub init = 执行机升级"因此不必重敲任何参数）；
//  3. 配置里的值不合格：报错指路——`--listen` 能给一个合格的值顶掉它，但错的配置不该被静默沿用；
//  4. 两处都没有：用法错误（退出码 2），并说清这个 IP 该怎么挑。
//
// 第二个返回值是"这个值从哪来"，进人读输出与报告——运维最需要知道的就是"工具替我做主了什么"。
func resolveListen(explicit string) (address, from string, err error) {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return "", "", err
	}
	port := loaded.Config.Listen.Port
	given := strings.TrimSpace(explicit)
	existing := strings.TrimSpace(loaded.Config.Listen.Address)

	// 已有值合不合格要单独判：不合格时 `--listen` 是**修**它的手段，不能被下面的"地址冲突"挡住。
	existingErr := rolecfg.Listen{Address: existing, Port: port}.Validate()
	existingOK := existing != "" && existingErr == nil

	switch {
	case given != "" && existingOK && given != existing:
		files := identity.CAFiles{
			CACert: loaded.Config.PKI.CACert, CAKey: loaded.Config.PKI.CAKey,
			ServerCert: loaded.Config.PKI.ServerCert, ServerKey: loaded.Config.PKI.ServerKey,
		}
		return "", "", exitcode.Wrap(exitcode.Usage, fmt.Errorf(
			"refusing to change listen.address from %s (already in the config) to %s: the address is baked into the server certificate's SAN, "+
				"so the running hub would keep presenting the old address and every agent would fail the TLS handshake. "+
				"if the hub really has to move: stop the hub, back up and delete the four files (%s), then rerun with --listen %s "+
				"(the new CA means every agent must enroll again); if it does not have to move, keep %s",
			existing, given, strings.Join(files.Paths(), " "), given, existing))

	case given != "":
		if err := (rolecfg.Listen{Address: given, Port: port}).Validate(); err != nil {
			return "", "", exitcode.Wrap(exitcode.Usage, fmt.Errorf("--listen: %w", err))
		}
		return given, "set by --listen", nil

	case existingOK:
		return existing, "reused from the config (pass --listen to state it explicitly)", nil

	case existing != "":
		return "", "", fmt.Errorf("listen.address %q in %s is not usable: %w — fix it there, or pass a valid value with --listen <IP the nodes can reach>",
			existing, loaded.Path, existingErr)

	default:
		return "", "", exitcode.Wrap(exitcode.Usage, errors.New(
			"hub init needs --listen <the IP nodes can reach> on the first initialization: listen.address is not derived automatically "+
				"(an exec host usually has several NICs, and only a human knows which one the cluster nodes can reach), and this machine's config has none yet.\n"+
				"on the exec host, `ip route get <a control-plane IP>` prints the source address it would use (`src <IP>`) — take that one (or read `ip -4 addr`), then rerun:\n"+
				"  nodeferry hub init --kubeconfig <file>... --listen 192.0.2.10\n"+
				"it must be a concrete IP literal (no hostname, no 0.0.0.0/::, no loopback): the hub binds it and it goes into the server "+
				"certificate's SAN, so a wrong value means no node can connect"))
	}
}

// ensureListenAddress 只在该键确实不同的时候写文件：配置内容不变就不产生写动作
// （报告里的 changed 必须反映"有没有真的改"，而不是"有没有调用过"）。
func ensureListenAddress(listen string) (rolecfg.Hub, bool, error) {
	loaded, err := rolecfg.LoadHub(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return rolecfg.Hub{}, false, err
	}
	cfg := loaded.Config
	if cfg.Listen.Address == listen {
		return cfg, false, nil
	}
	cfg.Listen.Address = listen
	if err := cfg.Save(loaded.Path); err != nil {
		return rolecfg.Hub{}, false, err
	}
	return cfg, true, nil
}

// ensureCA 保证四件套存在且**彼此匹配**：齐全即复用（绝不重建——换 CA 会让所有已签发证书失效），
// 缺一半直接报错（绝不留半套）。
//
// SAN 取 listen.address 与实际主机名：前者是节点要连的地址，后者让本机排障用
// `openssl s_client -connect localhost:端口` 也能验过。
func ensureCA(cfg rolecfg.Hub, listen string) (fingerprint string, reused bool, err error) {
	files := identity.CAFiles{
		CACert:     cfg.PKI.CACert,
		CAKey:      cfg.PKI.CAKey,
		ServerCert: cfg.PKI.ServerCert,
		ServerKey:  cfg.PKI.ServerKey,
	}
	hosts := []string{listen}
	if h, err := os.Hostname(); err == nil && h != "" && h != listen {
		hosts = append(hosts, h)
	}
	fp, err := identity.InitHubCA(files, "nodeferry-hub-ca", hosts)
	switch {
	case errors.Is(err, identity.ErrCAExists):
		if err := identity.VerifyHubCA(files); err != nil {
			return "", false, fmt.Errorf("existing certificate set unusable: %w", err)
		}
		// 四件套彼此匹配还不够：证书必须**覆盖本次要用的地址**。否则配置改成新 IP、证书还是老 SAN，
		// 服务起得来、自检也过，但每个 agent 都会因 ServerName 对不上握手失败。
		if err := identity.VerifyServerCoversHost(files, listen); err != nil {
			return "", false, err
		}
		caFP, err := identity.CAFingerprintFile(files.CACert)
		if err != nil {
			return "", false, err
		}
		return caFP, true, nil
	case err != nil:
		return "", false, err
	}
	return fp, false, nil
}

// hubReady 判"单元起来之后能不能真的服务"：条件是那两个文件在不在、配置能不能过校验
// （配置过校验 + ca.crt + hub.crt 都在）。条件不满足时只 enable 不 start——
// 那正是"二进制与单元已就位，等人补配置"的中间状态，比让单元反复重启要诚实。
// 到底缺什么由 notReadyReason 复述，免得这里再造一份"证书清单"。
func hubReady() bool {
	if _, err := rolecfg.LoadHub(rolecfg.Options{}); err != nil {
		return false
	}
	pki, err := rolecfg.PKIDir()
	if err != nil {
		return false
	}
	for _, p := range []string{filepath.Join(pki, "ca.crt"), filepath.Join(pki, "hub.crt")} {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

// installUnit 写单元文件：内容一致就不动（幂等）。
func installUnit(path, home, binary string) (bool, error) {
	text, err := systemd.RenderHub(systemd.UnitOptions{Home: home, Binary: binary})
	if err != nil {
		return false, err
	}
	return installUnitText(path, text)
}

// installUnitText 写一份单元：内容一致就不动（幂等），目录 0755、文件 0644。
//
// hub 与 agent 的两份单元内容不同，但"怎么装一份单元"必须只有一处实现——
// 里面有一半是权限与原子替换，写两遍就会有一遍写错。
func installUnitText(path, text string) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && string(old) == text {
		return false, nil
	} else if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read existing unit %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("create unit directory %s: %w", filepath.Dir(path), err)
	}
	tmp := path + ".tmp"
	// 0644：单元里没有秘密，但只该由 root 改。
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return false, fmt.Errorf("write %s: %w (writing the systemd unit directory needs root)", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("install unit %s: %w", path, err)
	}
	return true, nil
}

// systemdAvailable 判这台机器能不能用 systemd。
func systemdAvailable(ctx context.Context, run Runner) (bool, string) {
	if _, err := run.Run(ctx, []string{"systemctl", "--version"}); err != nil {
		return false, "no usable systemctl on this machine (not a systemd host): unit is in place, but services are not started or stopped this time"
	}
	return true, ""
}

// activate 把单元带到运行态，返回 (服务状态, 人读说明, error)。
//
// 两条与"幂等"有关的规则：
//
//   - 本轮**什么都没改**（changed=false）且服务已经在跑 → 不重启。重跑 init 不该打断在跑的 hub；
//   - 其余情况（改了东西、或服务没在跑）→ restart，然后轮询 is-active 拿到确定结论。
//
// 为什么 restart 而不是 start：改了二进制之后 start 是空操作（进程还开着旧的 inode），
// 而 init 的目的就是让新装的东西生效。
func activate(ctx context.Context, run Runner, unit, label string, ready, changed, systemdUp bool, why, notReady string) (string, string, error) {
	if !systemdUp {
		return ServiceSkipped, why, nil
	}
	if _, err := run.Run(ctx, systemd.DaemonReload()); err != nil {
		return ServiceSkipped, "", err
	}
	if _, err := run.Run(ctx, systemd.Enable(unit)); err != nil {
		return ServiceSkipped, "", err
	}
	if !ready {
		return ServiceEnabledOnly, "enabled but not started: unit readiness conditions not yet met (" + notReady + ")", nil
	}
	if !changed && isActive(ctx, run, unit) {
		return ServiceActive, "already running, no changes this round so not restarted", nil
	}
	if _, err := run.Run(ctx, systemd.Restart(unit)); err != nil {
		return ServiceSkipped, "", err
	}
	deadline := time.Now().Add(servicePollTimeout)
	for {
		if isActive(ctx, run, unit) {
			if changed {
				return ServiceActive, "restarted and active", nil
			}
			return ServiceActive, "started and active", nil
		}
		if time.Now().After(deadline) {
			return ServiceSkipped, "", fmt.Errorf("%s did not come up: systemctl is-active %s was never active within %s."+
				"check `systemctl status %s` and `journalctl -u %s -n 50` (usually a config file or certificate problem)",
				label, unit, servicePollTimeout, unit, unit)
		}
		select {
		case <-ctx.Done():
			return ServiceSkipped, "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// isActive 问单元是不是 active。命令失败（单元不存在等）也算"不是 active"。
func isActive(ctx context.Context, run Runner, unit string) bool {
	out, err := run.Run(ctx, systemd.IsActive(unit))
	return err == nil && strings.TrimSpace(out) == "active"
}

// notReadyReason 复述就绪条件，让人知道该补什么。
func notReadyReason() string {
	if _, err := rolecfg.LoadHub(rolecfg.Options{}); err != nil {
		return fmt.Sprintf("config fails validation: %v", err)
	}
	return "missing pki/ca.crt or pki/hub.crt"
}

// probeSocket 确认 hub 真的在监听提交面。
//
// 为什么不能只看 systemd 的 active：进程活着但 socket 还没建好（或端口/路径配错）时
// systemd 一样报 active，而 move 立刻会以退出码 4 失败。
func probeSocket(ctx context.Context, sock string) error {
	deadline := time.Now().Add(servicePollTimeout)
	var last error
	for {
		d := net.Dialer{Timeout: 500 * time.Millisecond}
		conn, err := d.DialContext(ctx, "unix", sock)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		last = err
		if time.Now().After(deadline) {
			return fmt.Errorf("hub process is running but submit surface %s is unreachable (%v): check `systemctl status %s` and `journalctl -u %s -n 50`",
				sock, last, systemd.HubUnit, systemd.HubUnit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// step 记一步。人读输出与报告共用这一份记录，避免"打印一套、报告另一套"。
func (r *HubResult) step(state, name, format string, args ...any) {
	s := Step{Name: name, State: state}
	if format != "" {
		s.Reason = fmt.Sprintf(format, args...)
	}
	r.Steps = append(r.Steps, s)
}

// serviceStepState 把服务状态映射成步骤状态：跳过是 skipped，其余都是 done
// （失败由 activate 返回 error，调用方会在错误里看到原因）。
func serviceStepState(service string) string {
	switch service {
	case ServiceSkipped:
		return StepSkipped
	default:
		return StepDone
	}
}

// shortFP 只打印指纹前 16 位：人读输出里够用了，完整值在报告里。
func shortFP(fp string) string {
	if len(fp) > 16 {
		return fp[:16] + "…"
	}
	return fp
}

// hostnameOr 取主机名，取不到时用兜底值（报告里这一栏不能是空的）。
func hostnameOr(fallback string) string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return fallback
}
