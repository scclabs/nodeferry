package rolecfg

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// 心跳相关默认值与边界（契约 §3.2）。
const (
	// DefaultHeartbeat 是 agent 的心跳间隔：15s 一跳，连续 3 跳未到即判离线。
	DefaultHeartbeat = 15 * time.Second
	// MinHeartbeat 是对"心跳风暴"的下界：几十台 agent 每秒一次心跳只会淹没日志。
	MinHeartbeat = time.Second
	// MaxHeartbeat 的上界取"离线判定不能太迟钝"：心跳 × 3 就是"节点死了多久才被发现"。
	MaxHeartbeat = 5 * time.Minute
)

// DefaultToolsDir 是节点工作目录的默认值。
//
// 它是**唯一来源**：facts 报的 staging 大小、cutover 的代理备份、join 找的凭据、reset 的保留
// 清单都落在这个目录下（internal/nodefacts 与 internal/agent/actions），任何一处再写一个字面量
// 就会长出"facts 看 A、join 写 B"这种**静默**不一致。agent.yaml 的 toolsDir 是显式覆盖它的
// 唯一入口；要改默认值就改这里。
const DefaultToolsDir = "~/.nodeferry/tools"

// Agent 是 agent 角色的配置：节点侧执行所需的全部输入。
//
// 它**不含**任何凭据内容：一次性入网凭据在 tokenFile 里（首次入网后由 hub 签发的证书
// 承担身份），因此这份文件可以安全地随镜像/配置管理分发。
type Agent struct {
	Log Log `yaml:"log"`
	// Hub 是 hub 的 `host:port`（默认端口 27443）。
	Hub         string      `yaml:"hub"`
	TrustAnchor TrustAnchor `yaml:"trustAnchor"`
	// TokenFile 是随 agent 一起投放的一次性入网凭据（含 hub 地址与 CA 证书/指纹）。
	TokenFile string `yaml:"tokenFile"`
	// StateDir 是本地进度目录：执行结果先落盘、后回执（契约 §3.3）。
	StateDir string `yaml:"stateDir"`
	// ToolsDir 是节点工作目录：staging、动作日志、窗口内 join 凭据都收在这里。
	// `~` 由 agent **自己**展开（它就跑在节点上），不需要像旧流程那样问远端 $HOME。
	ToolsDir string `yaml:"toolsDir"`
	// PKI 是入网成功后落地的客户端证书与私钥。
	PKI AgentPKI `yaml:"pki"`
	// Heartbeat 是心跳间隔。
	Heartbeat Duration `yaml:"heartbeat"`
}

// TrustAnchor 是 agent 用来确认"对面确实是 hub"的信任锚。
//
// 它是必需项：没有它就只剩"不校验"这一条路，而"连上了就信"正是这轮重构要消灭的东西。
type TrustAnchor struct {
	// CACert 是 hub CA 证书的路径（首次入网时由 tokenFile 里的证书写入这里）。
	CACert string `yaml:"caCert"`
	// Fingerprint 是可选的冗余锚：填了就必须与 CACert 一致（防止读到错的 CA 文件）。
	Fingerprint string `yaml:"fingerprint"`
}

// AgentPKI 是 agent 侧的证书路径。
type AgentPKI struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// DefaultAgent 返回 agent 配置的默认值。
func DefaultAgent() (Agent, error) {
	pki, err := PKIDir()
	if err != nil {
		return Agent{}, err
	}
	enroll, err := EnrollPath()
	if err != nil {
		return Agent{}, err
	}
	state, err := StateDir()
	if err != nil {
		return Agent{}, err
	}
	return Agent{
		Log: DefaultLog(),
		// Hub 没有默认值：agent 必须知道去连谁，猜不出来。
		TrustAnchor: TrustAnchor{CACert: filepath.Join(pki, "hub-ca.crt")},
		TokenFile:   enroll,
		StateDir:    state,
		ToolsDir:    DefaultToolsDir,
		PKI: AgentPKI{
			Cert: filepath.Join(pki, "agent.crt"),
			Key:  filepath.Join(pki, "agent.key"),
		},
		Heartbeat: Duration(DefaultHeartbeat),
	}, nil
}

// Validate 校验整份 agent 配置。
func (a Agent) Validate() error {
	var errs []error
	errs = append(errs, a.Log.Validate())
	if err := validateHostPort("hub", a.Hub); err != nil {
		errs = append(errs, fmt.Errorf("%w (the hub address comes from agent.yaml, or from tokenFile before first enrollment)", err))
	}
	for _, p := range []struct{ field, path string }{
		{"trustAnchor.caCert", a.TrustAnchor.CACert},
		{"tokenFile", a.TokenFile},
		{"stateDir", a.StateDir},
		{"toolsDir", a.ToolsDir},
		{"pki.cert", a.PKI.Cert},
		{"pki.key", a.PKI.Key},
	} {
		if err := validatePathLike(p.field, p.path); err != nil {
			errs = append(errs, err)
		}
	}
	// 指纹是可选项，但填了就必须是合法形态：它是"防止读到错的 CA 文件"的冗余锚，
	// 形态不对时必须在启动时失败，而不是等到 TLS 握手才报一句看不太懂的错。
	if fp := strings.TrimSpace(a.TrustAnchor.Fingerprint); fp != "" && !isLowerHex64(fp) {
		errs = append(errs, fmt.Errorf("trustAnchor.fingerprint %q is not 64 lowercase hex characters (sha256 of the CA public key SPKI DER, see contract §5)", a.TrustAnchor.Fingerprint))
	}
	hb := a.Heartbeat.Std()
	if hb < MinHeartbeat || hb > MaxHeartbeat {
		errs = append(errs, fmt.Errorf("heartbeat = %s out of range (%s-%s): heartbeat × 3 is how long a dead node takes to be detected",
			a.Heartbeat, MinHeartbeat, MaxHeartbeat))
	}
	return errors.Join(errs...)
}

// Save 把 agent 配置写回文件（路径为空 = 默认落点）。
func (a Agent) Save(path string) error {
	if strings.TrimSpace(path) == "" {
		p, err := AgentPath()
		if err != nil {
			return err
		}
		path = p
	}
	return saveYAML(path, a)
}

func (a *Agent) expandPaths() {
	a.TrustAnchor.CACert = Expand(a.TrustAnchor.CACert)
	a.TokenFile = Expand(a.TokenFile)
	a.StateDir = Expand(a.StateDir)
	a.PKI.Cert = Expand(a.PKI.Cert)
	a.PKI.Key = Expand(a.PKI.Key)
}

// isLowerHex64 判断是否为 64 位小写十六进制（CA 指纹的唯一定义形态）。
func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
