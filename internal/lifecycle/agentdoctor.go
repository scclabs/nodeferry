package lifecycle

// `agent doctor`：只读体检——目录与权限、关键文件（0600）、配置校验、接入自检、单元与服务状态。
//
// 与 install 同一套两端形态（设计稿 §6、§7.1）：
//   - 节点本机 `agent doctor --local`：所有检查在本机跑，结论按 JSON 出在 stdout（人读行走 stderr）；
//   - 执行机 `agent doctor --node/--from-file`：经 SSH 调节点上**已经装好的**那份二进制，
//     把 JSON 解析成逐项结论。它**不推任何东西**——体检不该改变被测对象，装没装、坏没坏都在结论里。
//
// 为什么要 JSON 而不是 kv：检查项数量与原因文本都是可变的（不同机器缺的东西不一样），
// 而 kv 只适合字段固定的协议（install 的 probe 就是那种）。

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scclabs/nodeferry/internal/exitcode"
	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// Check 是一项体检结论。State 与报告里的 steps[].state 同词表（done/failed/skipped）：
// "没问题 / 有问题 / 这项没跑"三态必须分开——把 skip 记成 done 等于把没查的东西说成好的。
type Check struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// DoctorLocal 是节点本机体检的结论，也是 stdout 上的机器可读协议。
type DoctorLocal struct {
	MachineID string  `json:"machineId"`
	Checks    []Check `json:"checks"`
}

// Failed 报告有没有"有问题"的检查项（skip 不算失败）。
func (d *DoctorLocal) Failed() bool {
	for _, c := range d.Checks {
		if c.State == StepFailed {
			return true
		}
	}
	return false
}

// Text 是人读的逐项结论（节点本机时走 stderr，执行机上由执行机自己打印）。
func (d *DoctorLocal) Text() string {
	var b strings.Builder
	for _, c := range d.Checks {
		fmt.Fprintf(&b, "  [%s] %s：%s\n", stepMarkForReport(c.State), c.Name, c.Reason)
	}
	return b.String()
}

// JSON 渲染成 stdout 上的那份协议。
func (d *DoctorLocal) JSON() (string, error) {
	data, err := json.Marshal(d)
	if err != nil {
		return "", fmt.Errorf("failed to serialize doctor result: %w", err)
	}
	return string(data) + "\n", nil
}

// ParseDoctorLocal 解析节点报回来的体检结论。
//
// 严格："空输出 / 不是 JSON / 没有 checks"都算失败。宽松解析只会把"节点没跑起来"变成
// "体检全过"，那是最坏的一种假阴性。
func ParseDoctorLocal(out string) (*DoctorLocal, error) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil, fmt.Errorf("node produced no doctor result (stdout empty): it probably did not start at all")
	}
	var d DoctorLocal
	if err := json.Unmarshal([]byte(trimmed), &d); err != nil {
		return nil, fmt.Errorf("node doctor output is not JSON (%w); raw: %.200s", err, trimmed)
	}
	if len(d.Checks) == 0 {
		return nil, fmt.Errorf("doctor result contains no checks: this does not count as a pass (raw: %.200s)", trimmed)
	}
	for _, c := range d.Checks {
		switch c.State {
		case StepDone, StepFailed, StepSkipped:
		default:
			return nil, fmt.Errorf("doctor check %q has unknown state %q (only %s / %s / %s are accepted)",
				c.Name, c.State, StepDone, StepFailed, StepSkipped)
		}
	}
	return &d, nil
}

// stepMarkForReport 是三态的人读前缀（与本包 CLI 里那套一致；放在这里是为了 Text() 能独立用）。
func stepMarkForReport(state string) string {
	switch state {
	case StepDone:
		return "ok  "
	case StepSkipped:
		return "skip"
	default:
		return "fail"
	}
}

// DoctorOptions 是节点本机体检的输入。
type DoctorOptions struct {
	// Paths 覆盖 machine-id 的读取位置（测试与非常规系统用）。
	Paths identity.Paths
	// UnitDir 覆盖单元目录（测试用）。
	UnitDir string
	// SelfPath 是"节点上装好的那一份二进制"；空 = 取默认落点。
	SelfPath string
	Runner   Runner
	Log      *slog.Logger
}

// AgentDoctorLocal 在**本机**做完一轮体检，返回逐项结论。
//
// 它只读（唯一的例外是接入自检里的 `agent run --once`，那是 agent 自己的正常行为），
// 因此可以在服务在跑的生产节点上随时跑：不重启、不改文件、不停服务。
func AgentDoctorLocal(ctx context.Context, opts DoctorOptions) (*DoctorLocal, error) {
	run := opts.Runner
	if run == nil {
		run = LocalRunner{}
	}
	root, err := rolecfg.Dir()
	if err != nil {
		return nil, err
	}
	out := &DoctorLocal{}

	// ① 机器身份：后面每一项的路径都可能由它决定（也不该在身份读不出来时继续说别的）。
	paths := opts.Paths
	if paths.MachineIDFile == "" && paths.ProductUUIDFile == "" {
		paths = identity.DefaultPaths()
	}
	machineID, idErr := paths.ReadMachineID()
	if idErr != nil {
		out.add(StepFailed, "machine identity", "%v", idErr)
	} else {
		out.MachineID = machineID
		out.add(StepDone, "machine identity", "%s", shortMachineID(machineID))
	}

	// ② 配置：能读出来才谈得上"按配置检查文件"。
	loaded, cfgErr := rolecfg.LoadAgent(rolecfg.Options{})
	if cfgErr != nil {
		out.add(StepFailed, "config", "%v (check %s first)", cfgErr, filepath.Join(root, rolecfg.AgentFileName))
	} else {
		out.add(StepDone, "config", "%s readable and passes runtime validation (hub=%s)", loaded.Path, loaded.Config.Hub)
	}

	// ③ 目录与权限：宽了就换人拿身份，缺了就装不起来。
	dirs := []dirCheck{
		{"project root", root, 0o700},
		{"binary directory", filepath.Join(root, "bin"), 0o755},
		{"certificate directory", filepath.Join(root, "pki"), 0o700},
		{"state directory", filepath.Join(root, "state"), 0o700},
	}
	for _, d := range dirs {
		out.checkDir(d.name, d.path, d.want)
	}

	// ④ 关键文件：**秘密 0600、证书 0644**。
	//
	// 这不是"松一点"：证书本来就是公开分发的（hub 的服务端证书要发给每个节点，agent 的客户端证书
	// 也只有配对的私钥才有用），identity 层就是这么写的（`fileModeCert = 0o644`，理由写在那一处）；
	// 真正必须锁死的是**私钥与一次性入网凭据**。真机 2026-11-15 踩过：doctor 起初一律要求 0600，
	// 于是每一台健康节点都报"agent 证书权限 0644，应为 0600"——一条永远修不掉的 FAIL 会训练人
	// 忽略体检输出，那比漏检更糟。
	files := []fileCheck{
		{"enrollment credential", filepath.Join(root, rolecfg.EnrollFileName), 0o600},
	}
	if cfgErr == nil {
		files = append(files,
			fileCheck{"agent certificate", loaded.Config.PKI.Cert, 0o644},
			fileCheck{"agent private key", loaded.Config.PKI.Key, 0o600},
			fileCheck{"trust anchor", loaded.Config.TrustAnchor.CACert, 0o644},
		)
	}
	for _, f := range files {
		out.checkFile(f.name, f.path, f.want)
	}

	// ⑤ 单元与服务。
	unitDir := opts.UnitDir
	if unitDir == "" {
		unitDir = systemd.UnitDir
	}
	unitPath := filepath.Join(unitDir, systemd.AgentUnit)
	switch state := unitState(ctx, run, unitPath, systemd.AgentUnit); state {
	case UnitActive:
		out.add(StepDone, "service", "%s running (%s)", systemd.AgentUnit, unitPath)
	case UnitInactive:
		out.add(StepFailed, "service", "%s installed but not running: check the cause with `systemctl status %s`", systemd.AgentUnit, systemd.AgentUnit)
	case UnitAbsent:
		out.add(StepFailed, "service", "no %s: this machine is not installed yet (run `agent install --node <address>` on the exec host)", unitPath)
	default:
		out.add(StepFailed, "service", "no usable systemd on this machine (systemctl cannot run); cannot determine the state of unit %s", unitPath)
	}

	// ⑥ 接入自检：真的连一次 hub。服务在跑时**不跑**它——那会与在跑的 agent 抢同一条会话，
	// 而体检绝不该扰动被测对象；此时的连通性由服务自身的心跳维持（结论记为 skip，不是 ok）。
	self := opts.SelfPath
	if self == "" {
		self = filepath.Join(root, "bin", systemd.BinaryName)
	}
	if !fileExists(self) {
		out.add(StepFailed, "enrollment self-check", "cannot find %s: install (or repair the service) before running the check", self)
	} else if isActive(ctx, run, systemd.AgentUnit) {
		out.add(StepSkipped, "enrollment self-check", "service is already running; not dialing again (to avoid competing for the same session); to verify enrollment alone, first run `systemctl stop %s`", systemd.AgentUnit)
	} else if err := selfCheck(ctx, run, self); err != nil {
		out.add(StepFailed, "enrollment self-check", "%v", err)
	} else {
		out.add(StepDone, "enrollment self-check", "`agent run --once` succeeded: hub reachable, credential usable")
	}
	return out, nil
}

// dirCheck / fileCheck 是上面那两张检查表的行。
type dirCheck struct {
	name string
	path string
	want fs.FileMode
}

type fileCheck struct {
	name string
	path string
	want fs.FileMode
}

func (d *DoctorLocal) add(state, name, format string, args ...any) {
	d.Checks = append(d.Checks, Check{Name: name, State: state, Reason: fmt.Sprintf(format, args...)})
}

// checkDir 检查目录存在且权限正好是 want。
//
// 为什么"正好"而不是"不比 want 宽"：目录权限是运维一眼要能看懂的约定（0700/0755），
// 报"0666 也行"只会让人以为这套约定是随便定的；宽了窄了都写清楚该改成什么。
func (d *DoctorLocal) checkDir(name, path string, want fs.FileMode) {
	info, err := os.Stat(path)
	if err != nil {
		d.add(StepFailed, name, "%s missing or unreadable: %v", path, err)
		return
	}
	if !info.IsDir() {
		d.add(StepFailed, name, "%s is not a directory", path)
		return
	}
	if got := info.Mode().Perm(); got != want {
		d.add(StepFailed, name, "%s mode %#o, expected %#o (`chmod %#o %s`)", path, got, want, want, path)
		return
	}
	d.add(StepDone, name, "%s（%#o）", path, want)
}

// checkFile 检查文件存在且权限正好是 want。
func (d *DoctorLocal) checkFile(name, path string, want fs.FileMode) {
	info, err := os.Stat(path)
	if err != nil {
		d.add(StepFailed, name, "%s missing or unreadable: %v", path, err)
		return
	}
	if info.IsDir() {
		d.add(StepFailed, name, "%s is a directory, not a file", path)
		return
	}
	if got := info.Mode().Perm(); got != want {
		d.add(StepFailed, name, "%s mode %#o, expected %#o (`chmod %#o %s`)", path, got, want, want, path)
		return
	}
	d.add(StepDone, name, "%s（%#o）", path, want)
}

func shortMachineID(id string) string {
	if len(id) > 12 {
		return id[:12] + "…"
	}
	return id
}

// ---------------------------------------------------------------------------
// 执行机侧

// DoctorNode 是一台节点的体检结论。
type DoctorNode struct {
	Host      string
	MachineID string
	Checks    []Check
	Err       error
	// Unreachable：SSH 不可达（这台机器没有被碰过）。
	Unreachable bool
	// NotInstalled：节点上那份二进制不在（体检的结论是"没装"，而不是"命令失败"）。
	NotInstalled bool
	Started      time.Time
	Finished     time.Time
}

// DoctorResult 是一批节点的体检结论。
type DoctorResult struct {
	Target string
	Nodes  []DoctorNode
	DryRun bool
}

// Failed 报告"有节点真的查出问题"（含连不上与没装——那些都需要人去处理）。
func (r *DoctorResult) Failed() bool {
	for i := range r.Nodes {
		n := &r.Nodes[i]
		if n.Err != nil {
			return true
		}
		for _, c := range n.Checks {
			if c.State == StepFailed {
				return true
			}
		}
	}
	return false
}

// Unreachable 报告有没有"连不上"的节点。
func (r *DoctorResult) Unreachable() bool {
	for i := range r.Nodes {
		if r.Nodes[i].Unreachable {
			return true
		}
	}
	return false
}

// DoctorRunOptions 是执行机侧体检的输入。
type DoctorRunOptions struct {
	Targets []string
	SSH     SSHOptions
	DryRun  bool
	// OpenNode 是传输接缝（生产用 SSH，测试注入假会话）。
	OpenNode func(host string) NodeSession
	// NodeBinary 覆盖"节点上那份二进制"的路径；空 = 取约定落点。
	NodeBinary string
	Log        *slog.Logger
}

// nodeBinaryPath 是节点上那份二进制的约定落点。
//
// 约定：以 root 经 SSH 执行，HOME=/root；执行机装出来的二进制位置与它一致
// （`<home>/.nodeferry/bin/nodeferry`）。这里是执行机的猜测，因此**猜错也要能说清楚**：
// 找不到时结论是"这台机器没装"（NotInstalled），而不是一个看不懂的 127。
func nodeBinaryPath() string {
	home := os.Getenv("HOME")
	if strings.TrimSpace(home) == "" {
		home = "/root"
	}
	return filepath.Join(home, rolecfg.DirName, "bin", systemd.BinaryName)
}

// AgentDoctor 逐台体检：调节点上已经装好的那份二进制，解析它的 JSON 结论。
func AgentDoctor(ctx context.Context, opts DoctorRunOptions) (*DoctorResult, error) {
	if len(opts.Targets) == 0 {
		return nil, fmt.Errorf("agent doctor needs at least one --node or a --from-file list")
	}
	sshOpts := opts.SSH
	for _, t := range opts.Targets {
		if err := sshOpts.Validate(t); err != nil {
			return nil, err
		}
	}
	open := opts.OpenNode
	if open == nil {
		open = func(host string) NodeSession { return NewSSHSession(host, sshOpts) }
	}
	bin := strings.TrimSpace(opts.NodeBinary)
	if bin == "" {
		bin = nodeBinaryPath()
	}
	res := &DoctorResult{Target: hostnameOr("(unknown host)"), DryRun: opts.DryRun}
	started := time.Now()
	for _, t := range opts.Targets {
		res.Nodes = append(res.Nodes, DoctorNode{Host: strings.TrimSpace(t), Started: started})
	}
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if opts.DryRun {
			n.Checks = []Check{{Name: "doctor", State: StepSkipped, Reason: fmt.Sprintf("dry-run: would run %s agent doctor --local on the node", bin)}}
			n.Finished = time.Now()
			continue
		}
		out, err := open(n.Host).Run(ctx, []string{shellQuote(bin), "agent", "doctor", "--local"})
		n.Finished = time.Now()
		if err != nil {
			if isNotInstalled(err) {
				// 这是体检的**结论**（没装），不是工具故障：报告里要一眼看得出来。
				n.NotInstalled = true
				n.Err = fmt.Errorf("no executable %s on the node: this machine is not installed (install it on the node, or run `agent install --node %s`)", bin, n.Host)
				continue
			}
			n.Err = err
			n.Unreachable = isUnreachableErr(err)
			continue
		}
		parsed, perr := ParseDoctorLocal(out)
		if perr != nil {
			n.Err = perr
			continue
		}
		n.MachineID = parsed.MachineID
		n.Checks = parsed.Checks
	}
	return res, nil
}

// isNotInstalled 判定"节点上没有那份二进制"：shell 找不到命令时退 126/127。
//
// 不把这种情况并进"连不上"（5）：SSH 是通的、机器好好的，只是没装——
// 处置是"去装"，而不是"去看网络"。
func isNotInstalled(err error) bool {
	if _, ok := exitcode.Of(err); ok {
		// 带码的错误是我们自己包过的（只用于"连不上节点"）：它不是本机 shell 的 127。
		return false
	}
	return strings.Contains(err.Error(), "exit status 127") || strings.Contains(err.Error(), "exit status 126") ||
		strings.Contains(err.Error(), "not found")
}
