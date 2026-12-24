package lifecycle

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/scclabs/nodeferry/internal/identity"
	"github.com/scclabs/nodeferry/internal/payload"
	"github.com/scclabs/nodeferry/internal/rolecfg"
	"github.com/scclabs/nodeferry/internal/systemd"
)

// 本文件是 `agent install` 的**节点侧**一半（`agent install --local`）。
//
// 为什么节点侧要有一个"自己装自己"的入口，而不是让执行机用 scp + systemctl 拼出来：
// 设计稿 §6 定的是"SSH 只做传文件 + 起一条命令，**所有写入都由刚推过去的那份二进制在节点本机完成**"。
// 那样 agent.yaml、单元、权限、顺序只有一份实现，节点上出问题时也能直接跑同一条命令复现
// （执行机不在现场时，这一条就是排障手段）。
//
// 它与执行机侧的分工：
//   - 执行机：登记 machine-id → 重启 hub 一次 → 签/取入网凭据 → 推二进制 → 调本命令（凭据走 stdin）；
//   - 节点本机（本文件）：装二进制 → 落凭据与 agent.yaml → 装单元 → 接入自检 → 起服务。

// Probe 是节点现状（`agent install --local --dry-run` 的输出，也是执行机判断"要不要动手"的依据）。
//
// 它是一份**机器可读**的文本（kv 行），因为执行机是它的唯一消费者：`--node` 那条路上，
// 执行机需要知道"这台机器的 machine-id 是什么"才能把它登记进名单——那是本命令唯一无法
// 由执行机自己算出来的信息（它必须来自节点本身）。
type Probe struct {
	MachineID string
	Installed bool
	Enrolled  bool
	// Unit 是单元的现状：active / inactive / absent / unknown（这台机器上没有 systemctl）。
	Unit string
	// Changed 是**本轮有没有动过这台机器上的东西**（二进制 / 凭据 / agent.yaml / 单元）。
	//
	// 只有真的安装（`agent install --local`）才报这一项：--dry-run 不写任何文件，报它没有意义。
	// 用指针是为了区分"节点说没改动"（false）与"节点没有报这一项"（nil：更旧的二进制，
	// 或者这正是动手前的探测）——后者不能当成"没改动"，那会把一次真装了东西的安装说成"已是最新"。
	// 真机 2026-11-15 踩过：执行机因此永远报 `changed=false`，报告里看不出这次到底动没动过节点。
	Changed *bool
	// NodeName 是节点在集群里的真实名字（按 kubelet.conf 证书 CN > kubelet.env --hostname-override > hostname 采集）。
	// 空串表示未能采集或旧二进制未上报。
	NodeName string
	// ControlPlane 报告该机是否检测到 kube-apiserver 静态 Pod 清单（nil 表示旧二进制未上报）。
	ControlPlane *bool
}

// 单元现状的取值。
const (
	UnitActive   = "active"
	UnitInactive = "inactive"
	UnitAbsent   = "absent"
	UnitUnknown  = "unknown"
)

// Probe 输出的键名。**改动这里等于改动执行机与节点之间的协议**：两侧共用同一份常量，
// 因此拼错不会变成"解析失败"这种模糊错误，而是编译期就发现的引用错误。
const (
	probeKeyMachineID    = "machineId"
	probeKeyInstalled    = "installed"
	probeKeyEnrolled     = "enrolled"
	probeKeyUnit         = "unit"
	probeKeyChanged      = "changed"
	probeKeyNodeName     = "nodeName"
	probeKeyControlPlane = "controlPlane"
)

// Text 把现状渲染成机器可读的 kv 行（顺序固定：人读时也一眼能看全）。
func (p Probe) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s=%s\n", probeKeyMachineID, p.MachineID)
	fmt.Fprintf(&b, "%s=%t\n", probeKeyInstalled, p.Installed)
	fmt.Fprintf(&b, "%s=%t\n", probeKeyEnrolled, p.Enrolled)
	fmt.Fprintf(&b, "%s=%s\n", probeKeyUnit, p.Unit)
	if p.Changed != nil {
		fmt.Fprintf(&b, "%s=%t\n", probeKeyChanged, *p.Changed)
	}
	if p.NodeName != "" {
		fmt.Fprintf(&b, "%s=%s\n", probeKeyNodeName, p.NodeName)
	}
	if p.ControlPlane != nil {
		fmt.Fprintf(&b, "%s=%t\n", probeKeyControlPlane, *p.ControlPlane)
	}
	return b.String()
}

// ParseProbe 解析节点侧输出，缺键、多键、值非法都报错。
//
// 严格的原因与 rolecfg 的严格解析同一条：静默容忍一个空 machine-id，会让执行机把
// **别的机器**（或一条空条目）登记进名单；而名单是准入判据，写错的代价不是"这条命令失败"，
// 而是"某台没登记的机器连不上"或"一条没用的授权留在配置里"。
func ParseProbe(out string) (Probe, error) {
	var p Probe
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return Probe{}, fmt.Errorf("node printed an unparseable line %q: expected `key=value` (usually a version mismatch: the exec host and node binaries are not the same build)", line)
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if seen[key] {
			return Probe{}, fmt.Errorf("node output has %q twice: cannot tell which one to use", key)
		}
		seen[key] = true
		switch key {
		case probeKeyMachineID:
			id, err := identity.CanonicalMachineID(value)
			if err != nil {
				return Probe{}, fmt.Errorf("machine-id reported by the node is not usable: %w", err)
			}
			p.MachineID = id
		case probeKeyInstalled:
			b, err := strconv.ParseBool(value)
			if err != nil {
				return Probe{}, fmt.Errorf("node %s value %q is not a boolean: %w", key, value, err)
			}
			p.Installed = b
		case probeKeyEnrolled:
			b, err := strconv.ParseBool(value)
			if err != nil {
				return Probe{}, fmt.Errorf("node %s value %q is not a boolean: %w", key, value, err)
			}
			p.Enrolled = b
		case probeKeyChanged:
			b, err := strconv.ParseBool(value)
			if err != nil {
				return Probe{}, fmt.Errorf("node %s value %q is not a boolean: %w", key, value, err)
			}
			p.Changed = &b
		case probeKeyNodeName:
			if value == "" || strings.ContainsAny(value, " \t\r\n") {
				return Probe{}, fmt.Errorf("node %s value %q is empty or contains whitespace", key, value)
			}
			p.NodeName = value
		case probeKeyControlPlane:
			b, err := strconv.ParseBool(value)
			if err != nil {
				return Probe{}, fmt.Errorf("node %s value %q is not a boolean: %w", key, value, err)
			}
			p.ControlPlane = &b
		case probeKeyUnit:
			switch value {
			case UnitActive, UnitInactive, UnitAbsent, UnitUnknown:
				p.Unit = value
			default:
				return Probe{}, fmt.Errorf("node %s value %q is not one of %s / %s / %s / %s",
					key, value, UnitActive, UnitInactive, UnitAbsent, UnitUnknown)
			}
		default:
			return Probe{}, fmt.Errorf("node printed unknown key %q: exec host and node binary versions differ (do not ignore it: silently skipping unknown keys makes \"one thing unchecked\" look like \"all fine\")", key)
		}
	}
	for _, k := range []string{probeKeyMachineID, probeKeyInstalled, probeKeyEnrolled, probeKeyUnit} {
		if !seen[k] {
			return Probe{}, fmt.Errorf("node output is missing %q: the nodeferry on this machine may be older than the exec host", k)
		}
	}
	return p, nil
}

// LocalOptions 是节点侧安装的全部输入。
type LocalOptions struct {
	// Token 是入网凭据文件的内容（执行机经 stdin 送进来，不落节点磁盘）。
	// DryRun 时可以为空（探测不需要凭据）。
	Token []byte
	// DryRun 只探测并打印现状，不写任何文件、不动服务。
	DryRun bool
	// SelfPath 是"要装的那份二进制"，空表示 os.Executable()。
	SelfPath string
	// UnitDir 是 systemd 单元的落点，空表示 /etc/systemd/system；单测指向临时目录。
	UnitDir string
	// Paths 是 machine-id 的读取路径，零值表示真机路径（identity.DefaultPaths）。
	Paths identity.Paths
	// NodeRoot 是节点文件系统根前缀，空表示真实根（"/"）；单测指向临时目录。
	NodeRoot string
	// Hostname 是获取主机名的函数，空表示 os.Hostname；单测可注入固定值。
	Hostname func() (string, error)
	// Runner 是执行命令的接缝（systemctl、`agent run --once`），空表示本机执行。
	Runner Runner
	Log    *slog.Logger
}

// LocalResult 是一次节点侧安装的结果。
type LocalResult struct {
	MachineID     string
	TokenFile     string
	ConfigPath    string
	BinaryPath    string
	UnitPath      string
	BinaryChanged bool
	TokenChanged  bool
	ConfigChanged bool
	UnitChanged   bool
	Service       string
	ServiceReason string
	// SelfChecked 表示本轮真的跑过 `agent run --once` 且通过（而不是"服务已经在跑"）。
	SelfChecked bool
	// Enrolled 是**本轮结束时**这台机器是否已有客户端证书（入网成功）。
	Enrolled bool
	Steps    []Step
	DryRun   bool
	// Probe 是动手前的现状（--dry-run 时就是全部输出）。
	Probe Probe
}

// Changed 报告本次是否真的动了节点上的东西：false 就是"已是最新（未改动）"。
//
// 执行机那条路（installNodeRemote）拿到的是节点侧自己报的 changed（见 Probe.Changed）——
// 它才是**动过手的那一端**；本机那条路（AgentInstallLocal 直接跑）没有这一项，用四个标志位算。
func (r *LocalResult) Changed() bool {
	if r.Probe.Changed != nil {
		return *r.Probe.Changed
	}
	return r.BinaryChanged || r.TokenChanged || r.ConfigChanged || r.UnitChanged
}

// AgentInstallLocal 在**节点本机**执行一次安装（`agent install --local`）。
//
// 出错时也返回已经填好的 res：走到哪一步、改了什么，是半途失败时最需要知道的事。
func AgentInstallLocal(ctx context.Context, opts LocalOptions) (*LocalResult, error) {
	run := opts.Runner
	if run == nil {
		run = LocalRunner{}
	}
	res := &LocalResult{DryRun: opts.DryRun}

	root, err := rolecfg.Dir()
	if err != nil {
		return res, err
	}
	res.BinaryPath = filepath.Join(root, "bin", systemd.BinaryName)
	res.ConfigPath, res.TokenFile = "", ""
	if p, err := rolecfg.AgentPath(); err == nil {
		res.ConfigPath = p
	}
	if p, err := rolecfg.EnrollPath(); err == nil {
		res.TokenFile = p
	}
	unitDir := opts.UnitDir
	if unitDir == "" {
		unitDir = systemd.UnitDir
	}
	res.UnitPath = filepath.Join(unitDir, systemd.AgentUnit)

	paths := opts.Paths
	if paths.MachineIDFile == "" && paths.ProductUUIDFile == "" {
		paths = identity.DefaultPaths()
	}
	machineID, err := paths.ReadMachineID()
	if err != nil {
		return res, err
	}
	res.MachineID = machineID

	// 现状：dry-run 时这就是全部输出；非 dry-run 时它是"这台机器之前是什么样"的基线——
	// 报告里的 changed 之所以可信，是因为每一步都与基线比过，而不是"我调用过写函数"。
	before, err := probeNode(ctx, run, res, opts)
	if err != nil {
		return res, err
	}
	res.Probe = before
	res.Enrolled = before.Enrolled

	if opts.DryRun {
		res.step(StepSkipped, "install binary", "dry-run: only probed the current state, no files written")
		res.step(StepSkipped, "deliver enrollment credential and config", "dry-run")
		res.step(StepSkipped, "install systemd unit and start service", "dry-run")
		return res, nil
	}

	// ① 入网凭据：执行机经 stdin 送来的那一份。它是"这台机器是谁"的凭据，
	// 因此先解析、后写盘——解析不过就一个字节都不该落地。
	if len(opts.Token) == 0 {
		return res, errors.New("no enrollment credential received: `agent install --local` receives the credential from the exec host over stdin, " +
			"when run directly on this machine, first work out where the credential comes from (it contains the hub address, token and hub CA)")
	}
	tf, err := identity.ParseTokenFile(opts.Token)
	if err != nil {
		return res, fmt.Errorf("enrollment credential unusable: %w", err)
	}
	if err := tf.Validate(); err != nil {
		return res, fmt.Errorf("enrollment credential unusable: %w", err)
	}

	// ② 目录：与执行机那套不同——节点上没有 kubeconfig，也不该有 enroll-tokens
	// （那是 hub 侧的凭据原件目录：一台节点没有理由持有别的机器的入网令牌）。
	if err := ensureNodeLayout(root); err != nil {
		return res, err
	}
	res.step(StepDone, "prepare directories", "%s (bin 0755, others 0700)", root)

	// ③ 二进制：内容一致就不换 inode（正在跑的 agent 还开着旧的）。
	self := opts.SelfPath
	if self == "" {
		exe, err := os.Executable()
		if err != nil {
			return res, fmt.Errorf("failed to get the current binary path: %w", err)
		}
		self = exe
	}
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

	// ④ 凭据落盘 0600：agent 首次入网时读它换正式证书（契约 §2.4：重装、丢私钥都走同一条路）。
	tokenChanged, err := writeFileIfChanged(res.TokenFile, opts.Token, 0o600)
	if err != nil {
		return res, err
	}
	res.TokenChanged = tokenChanged
	if tokenChanged {
		res.step(StepDone, "deliver enrollment credential", "%s (0600)", res.TokenFile)
	} else {
		res.step(StepSkipped, "deliver enrollment credential", "already latest (content identical): %s", res.TokenFile)
	}

	// ⑤ agent.yaml：hub 地址取凭据里那一个（**不另立一份**地址来源），其余用 rolecfg 的默认落点。
	cfgChanged, err := ensureAgentConfig(res.ConfigPath, tf.Hub)
	if err != nil {
		return res, err
	}
	res.ConfigChanged = cfgChanged
	if cfgChanged {
		res.step(StepDone, "write agent.yaml", "hub=%s → %s", tf.Hub, res.ConfigPath)
	} else {
		res.step(StepSkipped, "write agent.yaml", "already latest (content identical): hub=%s", tf.Hub)
	}

	// ⑥ 单元：内容一致就不重写（写一次 daemon-reload 是白折腾）。
	unitChanged, err := installAgentUnit(res.UnitPath, res.BinaryPath)
	systemdUp, systemdWhy := systemdAvailable(ctx, run)
	switch {
	case err == nil:
		res.UnitChanged = unitChanged
		if unitChanged {
			res.step(StepDone, "install systemd unit", "%s", res.UnitPath)
		} else {
			res.step(StepSkipped, "install systemd unit", "already latest (content identical): %s", res.UnitPath)
		}
	case errors.Is(err, fs.ErrPermission) && !systemdUp:
		res.step(StepSkipped, "install systemd unit", "%v; %s", err, systemdWhy)
	default:
		return res, err
	}

	// ⑦ 接入自检：**在服务没在跑的时候**做，这样它不会与在跑的那个 agent 抢同一条会话。
	// 它也是"装完到底通不通"的唯一硬证据：Hello + 建立动作流走的是与生产完全相同的路径。
	if !isActive(ctx, run, systemd.AgentUnit) {
		if err := selfCheck(ctx, run, res.BinaryPath); err != nil {
			return res, err
		}
		res.SelfChecked = true
		res.step(StepDone, "enrollment self-check", "`agent run --once` passed (Hello + action stream established)")
	} else {
		res.step(StepSkipped, "enrollment self-check", "service already running, skipped (the self-check would compete with the running agent for the session); the service itself is the evidence of enrollment")
	}

	// ⑧ 起服务（幂等：本轮无改动且服务在跑就不重启）。
	ready := fileExists(res.TokenFile) && fileExists(res.ConfigPath)
	service, reason, err := activate(ctx, run, systemd.AgentUnit, "agent", ready, res.Changed(), systemdUp, systemdWhy, agentNotReadyReason(res))
	res.Service, res.ServiceReason = service, reason
	res.step(serviceStepState(service), "start agent", "%s", reason)
	if err != nil {
		return res, err
	}

	// ⑨ 收尾探测：把"现在是什么样"报给执行机（报告里的 result/changed 与之一致）。
	after, err := probeNode(ctx, run, res, opts)
	if err != nil {
		return res, err
	}
	res.Enrolled = after.Enrolled
	if !opts.DryRun {
		// 把"本轮动没动过东西"一起报给执行机：动过手的是节点这一端，只有它能说准。
		// --dry-run 不报这一项：它什么都没写，报 changed 只会让人误读成"动过"。
		changed := res.Changed()
		after.Changed = &changed
	}
	res.Probe = after
	return res, nil
}

// probeNode 读节点现状。
func probeNode(ctx context.Context, run Runner, res *LocalResult, opts LocalOptions) (Probe, error) {
	id, err := res.identityFor(opts)
	if err != nil {
		return Probe{}, err
	}
	cp := detectControlPlane(opts.NodeRoot)
	p := Probe{
		MachineID:    id,
		Installed:    fileExists(res.BinaryPath),
		Enrolled:     fileExists(agentCertPath()),
		Unit:         unitState(ctx, run, res.UnitPath, systemd.AgentUnit),
		NodeName:     detectNodeName(opts.NodeRoot, opts.Hostname),
		ControlPlane: &cp,
	}
	return p, nil
}

const (
	kubeletConfPath           = "/etc/kubernetes/kubelet.conf"
	kubeletEnvPath            = "/etc/kubernetes/kubelet.env"
	apiserverManifestYAMLPath = "/etc/kubernetes/manifests/kube-apiserver.yaml"
	apiserverManifestYMLPath  = "/etc/kubernetes/manifests/kube-apiserver.yml"
)

func nodePath(root, p string) string {
	if root == "" {
		return p
	}
	return filepath.Join(root, p)
}

func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// detectControlPlane 检查节点上是否存在 kube-apiserver 静态 Pod 清单（普通文件）。
func detectControlPlane(root string) bool {
	for _, p := range []string{apiserverManifestYAMLPath, apiserverManifestYMLPath} {
		if isRegularFile(nodePath(root, p)) {
			return true
		}
	}
	return false
}

// detectNodeName 按权威优先级采集节点在集群里的真实名称：
//  1. /etc/kubernetes/kubelet.conf 客户端证书 CN（system:node:<name>）；
//  2. /etc/kubernetes/kubelet.env 中的 --hostname-override 参数；
//  3. 主机名（非空且不等于 localhost）。
func detectNodeName(root string, hostnameFn func() (string, error)) string {
	if name := nodeNameFromKubeletConf(root); name != "" {
		return name
	}
	if name := nodeNameFromKubeletEnv(root); name != "" {
		return name
	}
	if hostnameFn == nil {
		hostnameFn = os.Hostname
	}
	if h, err := hostnameFn(); err == nil {
		h = strings.TrimSpace(h)
		if h != "" && !strings.EqualFold(h, "localhost") && !strings.ContainsAny(h, " \t\r\n") {
			return h
		}
	}
	return ""
}

type kubeletConfUser struct {
	ClientCertificateData string `yaml:"client-certificate-data"`
	ClientCertificate     string `yaml:"client-certificate"`
}

type kubeletConfFile struct {
	CurrentContext string `yaml:"current-context"`
	Contexts       []struct {
		Name    string `yaml:"name"`
		Context struct {
			User string `yaml:"user"`
		} `yaml:"context"`
	} `yaml:"contexts"`
	Users []struct {
		Name string          `yaml:"name"`
		User kubeletConfUser `yaml:"user"`
	} `yaml:"users"`
	ClientCertificateData string `yaml:"client-certificate-data"`
	ClientCertificate     string `yaml:"client-certificate"`
}

func nodeNameFromKubeletConf(root string) string {
	confPath := nodePath(root, kubeletConfPath)
	raw, err := os.ReadFile(confPath)
	if err != nil {
		return ""
	}
	var cfg kubeletConfFile
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return ""
	}
	var candidates []kubeletConfUser
	if cfg.CurrentContext != "" {
		for _, ctx := range cfg.Contexts {
			if ctx.Name == cfg.CurrentContext && ctx.Context.User != "" {
				for _, u := range cfg.Users {
					if u.Name == ctx.Context.User {
						candidates = append(candidates, u.User)
					}
				}
			}
		}
	}
	for _, u := range cfg.Users {
		candidates = append(candidates, u.User)
	}
	if cfg.ClientCertificateData != "" || cfg.ClientCertificate != "" {
		candidates = append(candidates, kubeletConfUser{
			ClientCertificateData: cfg.ClientCertificateData,
			ClientCertificate:     cfg.ClientCertificate,
		})
	}
	for _, u := range candidates {
		if b64 := strings.Join(strings.Fields(u.ClientCertificateData), ""); b64 != "" {
			if pemData, err := base64.StdEncoding.DecodeString(b64); err == nil {
				if name := extractNodeNameFromCertPEM(pemData); name != "" {
					return name
				}
			}
		}
		if certFile := strings.TrimSpace(u.ClientCertificate); certFile != "" {
			var resolved string
			if filepath.IsAbs(certFile) {
				resolved = nodePath(root, certFile)
			} else {
				resolved = filepath.Join(filepath.Dir(confPath), certFile)
			}
			if pemData, err := os.ReadFile(resolved); err == nil {
				if name := extractNodeNameFromCertPEM(pemData); name != "" {
					return name
				}
			}
		}
	}
	return ""
}

func extractNodeNameFromCertPEM(pemData []byte) string {
	rest := pemData
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		name, ok := strings.CutPrefix(strings.TrimSpace(cert.Subject.CommonName), "system:node:")
		name = strings.TrimSpace(name)
		if ok && name != "" && !strings.ContainsAny(name, " \t\r\n") {
			return name
		}
		return ""
	}
	return ""
}

func nodeNameFromKubeletEnv(root string) string {
	raw, err := os.ReadFile(nodePath(root, kubeletEnvPath))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		val := extractEnvValue(line)
		tokens := splitEnvArgs(val)
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			var name string
			switch {
			case strings.HasPrefix(tok, "--hostname-override="):
				name = strings.TrimPrefix(tok, "--hostname-override=")
			case tok == "--hostname-override" && i+1 < len(tokens):
				if !strings.HasPrefix(tokens[i+1], "-") {
					name = tokens[i+1]
				}
			}
			name = strings.TrimSpace(strings.Trim(name, `"'`))
			if name != "" && !strings.ContainsAny(name, " \t\r\n") {
				return name
			}
		}
	}
	return ""
}

func extractEnvValue(line string) string {
	s := strings.TrimPrefix(line, "export ")
	s = strings.TrimSpace(s)
	if eq := strings.IndexByte(s, '='); eq > 0 {
		key := s[:eq]
		if !strings.HasPrefix(key, "-") && !strings.ContainsAny(key, " \t\"'") {
			s = strings.TrimSpace(s[eq+1:])
		}
	}
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') {
		q := s[0]
		end := -1
		for i := 1; i < len(s); i++ {
			if q == '"' && s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == q {
				end = i
				break
			}
		}
		if end > 0 {
			rest := strings.TrimSpace(s[end+1:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				inner := s[1:end]
				if q == '"' {
					inner = strings.ReplaceAll(inner, `\"`, `"`)
					inner = strings.ReplaceAll(inner, `\\`, `\`)
				}
				return inner
			}
		}
	}
	return s
}

func splitEnvArgs(s string) []string {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
			inToken = true
		case ' ', '\t', '\r', '\n':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		case '#':
			if !inToken {
				return tokens
			}
			cur.WriteByte(c)
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// identityFor 复用前面读到的 machine-id（避免 dry-run 之外的路径读两遍）。
func (r *LocalResult) identityFor(opts LocalOptions) (string, error) {
	if r.MachineID != "" {
		return r.MachineID, nil
	}
	paths := opts.Paths
	if paths.MachineIDFile == "" && paths.ProductUUIDFile == "" {
		paths = identity.DefaultPaths()
	}
	return paths.ReadMachineID()
}

// agentCertPath 是入网成功后才存在的那个文件：它比"服务在跑"更能说明"这台机器接进来了"。
func agentCertPath() string {
	pki, err := rolecfg.PKIDir()
	if err != nil {
		return ""
	}
	return filepath.Join(pki, "agent.crt")
}

// unitState 报单元的现状：文件在不在、在跑没有。
func unitState(ctx context.Context, run Runner, unitPath, unit string) string {
	if !fileExists(unitPath) {
		return UnitAbsent
	}
	if _, err := run.Run(ctx, []string{"systemctl", "--version"}); err != nil {
		return UnitUnknown
	}
	if isActive(ctx, run, unit) {
		return UnitActive
	}
	return UnitInactive
}

// ensureNodeLayout 建好节点上的目录并规范权限。
//
// 与执行机那套（ensureLayout）刻意不同：节点上不需要 kubeconfig 目录（它不读集群凭据），
// 更不该有 enroll-tokens（那是 hub 侧的入网凭据原件目录——一台节点持有别的机器的令牌，
// 等于把"每人一枚"这条规矩作废）。
func ensureNodeLayout(root string) error {
	return ensureDirs([]dirSpec{
		{root, 0o700},
		{filepath.Join(root, "bin"), 0o755},
		{filepath.Join(root, "pki"), 0o700},
		{filepath.Join(root, "state"), 0o700},
		{filepath.Join(root, "tools"), 0o700},
		{filepath.Join(root, "logs"), 0o700},
	})
}

// dirSpec 是一个要建好并钉住权限的目录。
type dirSpec struct {
	path string
	mode fs.FileMode
}

// ensureDirs 逐个建目录并 chmod：MkdirAll 受 umask 影响，权限必须再钉一次。
func ensureDirs(dirs []dirSpec) error {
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

// ensureAgentConfig 只在内容确实不同的时候写 agent.yaml。
//
// 只改**魔法值来源**那几个键（hub / tokenFile）与默认落点，其余保持文件里原样：
// 现场可能手工调过 heartbeat 或 toolsDir，重跑 install 不该把它们抹掉。
func ensureAgentConfig(path, hub string) (bool, error) {
	loaded, err := rolecfg.LoadAgent(rolecfg.Options{SkipValidate: true})
	if err != nil {
		return false, err
	}
	cfg := loaded.Config
	enroll, err := rolecfg.EnrollPath()
	if err != nil {
		return false, err
	}
	changed := false
	if cfg.Hub != hub {
		cfg.Hub = hub
		changed = true
	}
	if cfg.TokenFile != enroll {
		cfg.TokenFile = enroll
		changed = true
	}
	if !changed {
		return false, nil
	}
	if err := cfg.Validate(); err != nil {
		return false, fmt.Errorf("generated agent.yaml fails validation: %w", err)
	}
	if err := cfg.Save(path); err != nil {
		return false, err
	}
	return true, nil
}

// installAgentUnit 写节点上的单元文件（内容一致就不动）。
func installAgentUnit(path, binary string) (bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, fmt.Errorf("failed to get HOME (the unit must hard-code an absolute path): %w", err)
	}
	text, err := systemd.RenderAgent(systemd.UnitOptions{Home: home, Binary: binary})
	if err != nil {
		return false, err
	}
	return installUnitText(path, text)
}

// selfCheck 跑一次 `agent run --once`：建立会话即退出，是"这台机器能不能接进来"的最小判据。
//
// 它用的是**刚装好的那一份**二进制（而不是当前进程）：当前进程可能是执行机通过 SSH 起的
// 临时副本，而单元将来跑的是装好的那一份；用装好的那一份自检，才算验证了真正会长期运行的东西。
func selfCheck(ctx context.Context, run Runner, binary string) error {
	out, err := run.Run(ctx, []string{binary, "agent", "run", "--once"})
	if err != nil {
		return fmt.Errorf("enrollment self-check failed (`agent run --once`): this machine could not enroll with the hub yet. "+
			"check the hub address and CA in the credential, whether the hub is running, and whether the port is reachable; node output:\n%s\n%w", out, err)
	}
	return nil
}

// agentNotReadyReason 复述 agent 的就绪条件。
func agentNotReadyReason(res *LocalResult) string {
	var missing []string
	if !fileExists(res.TokenFile) {
		missing = append(missing, res.TokenFile)
	}
	if !fileExists(res.ConfigPath) {
		missing = append(missing, res.ConfigPath)
	}
	if len(missing) == 0 {
		return "config and credential both present"
	}
	return "missing " + strings.Join(missing, ", ")
}

// writeFileIfChanged 内容一致就不写（幂等：报告里的 changed 要反映"真的改了吗"）。
func writeFileIfChanged(path string, data []byte, mode fs.FileMode) (bool, error) {
	if old, err := os.ReadFile(path); err == nil {
		if string(old) == string(data) {
			// 权限也要对：文件是上一版脚本（或人手）建的，0600 是凭据契约的一部分。
			if info, serr := os.Stat(path); serr == nil && info.Mode().Perm() != mode {
				if cerr := os.Chmod(path, mode); cerr != nil {
					return false, fmt.Errorf("set mode %s → %o: %w", path, mode, cerr)
				}
				return true, nil
			}
			return false, nil
		}
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("create directory %s: %w", filepath.Dir(path), err)
	}
	// 同目录 CreateTemp（随机名、O_EXCL、创建即 0600）：不跟随预置的符号链接，也不继承旧 .tmp 的属主与模式。
	out, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return false, fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmp := out.Name()
	defer func() { _ = os.Remove(tmp) }() // 成功 rename 后 tmp 已不存在；凭据不留下临时副本。
	_, writeErr := out.Write(data)
	if err := errors.Join(writeErr, out.Chmod(mode), out.Sync(), out.Close()); err != nil {
		return false, fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, fmt.Errorf("install %s: %w", path, err)
	}
	return true, nil
}

// fileExists 只回答"在不在"（权限、内容由各自的检查负责）。
func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// step 记一步（与 hub init 同一份记录、同一套词汇）。
func (r *LocalResult) step(state, name, format string, args ...any) {
	s := Step{Name: name, State: state}
	if format != "" {
		s.Reason = fmt.Sprintf(format, args...)
	}
	r.Steps = append(r.Steps, s)
}
