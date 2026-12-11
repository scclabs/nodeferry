// Package rolecfg 是 C/S 重构后**一套配置 schema 的唯一实现**，按角色取子集。
//
// 配置文件按**机器**分，不按进程分（计划 §6 横切功能归属）：
//
//	~/.nodeferry/nodeferry.yaml  执行机：hub 的监听/CA/名单/集群注册表/护栏，
//	                             外加 move、status 的提交 socket 与等待超时
//	~/.nodeferry/agent.yaml      节点：hub 地址、信任锚、状态目录、心跳间隔
//
// 为什么不给每个进程一份：执行机上的 hub 与 move/status 是**同一台机器的两端**——
// 提交面是 unix socket，只有本机同 uid 的调用方能连，它们必然读同一份配置。
// 拆成两份时那个 socket 要写两遍，改了一边就得到"hub 明明在跑、move 报连不上"的假故障。
// 真正需要分开的是执行机与节点：节点的信任锚与 hub 的名单、集群注册表互不相干，
// 混进一份"什么都有"的配置里，读的人分不清哪个值影响谁。
//
// "一套 schema"体现在本包：默认值、时长解析、日志字段、路径规则、名单查询只有一份实现。
// 每个角色的文件都用**严格解析**（`yaml.Decoder.KnownFields(true)`）：写错的键当场报错，
// 于是"把 hub 的键写进 agent.yaml"不是被静默忽略，而是启动即失败——这正是"不共用配置"
// 的执行方式，也是这份 schema 能被单测钉住的原因。
//
// v0.6.x 的 `internal/config`（SSH、批量并发那份单执行端配置）已随 U5 删除：
// 配置面只有上面两份文件，没有第三份，也没有过渡期文件。
//
// 落地约定（身份与协议契约 §5.2）：登记 kubeconfig 放 `~/.nodeferry/kubeconfig/<集群名>.conf`，
// 配置里只记集群名与路径约定，不复刻 kubeconfig 内容。
package rolecfg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/scclabs/nodeferry/internal/logging"
)

// 落点常量。改这些名字等于让运维手上的文档与脚本同时失效，因此它们和契约一样是冻结的。
const (
	// DirName 是项目约定：工具相关的一切都收在 ~/.nodeferry/ 下。
	DirName = ".nodeferry"
	// HubFileName / AgentFileName 是两台机器各自的配置文件。
	HubFileName   = "nodeferry.yaml"
	AgentFileName = "agent.yaml"
	// KubeconfigDirName 下按 `<集群名>.conf` 存放登记 kubeconfig（契约 §5.2）。
	KubeconfigDirName = "kubeconfig"
	// SocketFileName 是 move 提交任务的 unix socket（契约 §1）。
	SocketFileName = "hub.sock"
	// StateDirName 是 agent 的本地进度落盘目录（契约 §3.3：结果先落盘、后回执）。
	StateDirName = "state"
	// PKIDirName 放 CA 与叶子证书、私钥。
	PKIDirName = "pki"
	// LogsDirName 是 nodeferry 所有日志的唯一落点（运维约定：只看这一个目录）：
	// hub / agent 的按天运行日志、kubeadm join 日志都在这里（见 internal/logfile）。
	LogsDirName = "logs"
	// EnrollFileName 是随 agent 一起投放的入网凭据（长期，可重复用于入网），同时携带信任锚（契约 §2.2）。
	EnrollFileName = "enroll.yaml"
	// EnrollTokensDirName 是 hub 侧入网凭据目录：<machine-id>.yaml，与节点侧 enroll.yaml 同格式。
	// 它是**投放物**而不是运维配置：500 台就是 500 份入网凭据，塞进 nodeferry.yaml 会让
	// 配置体积与秘密数量一起膨胀。
	EnrollTokensDirName = "enroll-tokens"
)

// 三个角色都认的环境变量（覆盖配置文件里的 log 段）。
//
// 只开这两个：日志级别与格式是"排障时要临时改一下"的东西，值得用环境变量；
// 其余配置一律走文件——多一条环境变量就多一个"我改的为什么没生效"的来源。
const (
	EnvLogLevel  = "NODEFERRY_LOG_LEVEL"
	EnvLogFormat = "NODEFERRY_LOG_FORMAT"
)

// Dir 返回 ~/.nodeferry 的真实路径。取不到主目录就报错，不退化成当前目录。
func Dir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("cannot find the home directory ($HOME): nodeferry config always lives under ~/.nodeferry/, no guessing")
	}
	return filepath.Join(home, DirName), nil
}

// pathIn 拼出 ~/.nodeferry 下的路径。
func pathIn(parts ...string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{dir}, parts...)...), nil
}

// HubPath / AgentPath 返回两台机器各自配置文件的默认落点。
func HubPath() (string, error)   { return pathIn(HubFileName) }
func AgentPath() (string, error) { return pathIn(AgentFileName) }

// SocketPath 是提交面（hub 监听，move / status 连接）。
func SocketPath() (string, error) { return pathIn(SocketFileName) }

// StateDir 是 agent 的本地进度目录。
func StateDir() (string, error) { return pathIn(StateDirName) }

// LogsDir 是 nodeferry 日志目录（hub / agent 运行日志与 join 日志）。
func LogsDir() (string, error) { return pathIn(LogsDirName) }

// PKIDir 是 hub 与 agent 的证书目录。
func PKIDir() (string, error) { return pathIn(PKIDirName) }

// EnrollPath 是随 agent 投放的入网凭据文件（**节点侧**的落点）。
func EnrollPath() (string, error) { return pathIn(EnrollFileName) }

// EnrollTokensDir 是 hub 侧入网凭据的落地目录：每台机器一枚，按 machine-id 命名。
//
// 目录里的文件与节点上收到的 enroll.yaml 是同一份格式（identity.TokenFile）：
// hub 侧那份是**原件**，节点侧那份是投放出去的副本。hub 校验入网请求时读的就是原件，
// 因此不存在"第二份 token 台账"要维护。
func EnrollTokensDir() (string, error) { return pathIn(EnrollTokensDirName) }

// KubeconfigDir 是登记 kubeconfig 的目录。
func KubeconfigDir() (string, error) { return pathIn(KubeconfigDirName) }

// KubeconfigPath 返回某个集群的 kubeconfig 约定路径。
//
// hub 只按集群名找文件、**不再要求传路径**（契约 §5.2）：路径是约定，不是每次都要重复说的参数。
func KubeconfigPath(cluster string) (string, error) {
	name := strings.TrimSpace(cluster)
	if name == "" {
		return "", errors.New("cluster name is empty: the kubeconfig path is dir + cluster name + .conf, the name is required")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", fmt.Errorf("cluster name %q must not contain a path separator (it is part of the file name)", cluster)
	}
	return pathIn(KubeconfigDirName, name+".conf")
}

// Expand 展开 `~` 与环境变量。
//
// 与 internal/config.Expand 暂时重复：旧包随 U5 删除 SSH 全链一起退场，届时只剩这一份。
// 重复期间两边的行为必须一致（同样的 `~`/`~/` 规则、同样调用 os.ExpandEnv）。
func Expand(p string) string {
	if p == "" {
		return p
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return os.ExpandEnv(p)
}

// maxDurationSecs 是能放进 time.Duration（int64 纳秒）的最大整秒数：math.MaxInt64 / 1e9。
const maxDurationSecs = math.MaxInt64 / int64(time.Second)

// Duration 让 YAML 能写 "30s" / "2m" 这类人类可读值（纯数字按秒解释）。
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	// 先看标量标签，不能靠「能不能解成字符串」来区分两种写法：
	// yaml.v3 会把 `timeout: 15` 也解成字符串 "15"，于是纯数字会被当成缺单位的时长而报错。
	// 纯数字按**秒**解释是旧配置就有的写法（`cooldown: 7200`），必须继续能用。
	if node.Tag == "!!int" {
		var secs int64
		if err := node.Decode(&secs); err != nil {
			return fmt.Errorf("must be a duration string or a number of seconds: %w", err)
		}
		if secs > maxDurationSecs || secs < -maxDurationSecs {
			return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: %d seconds is out of range (at most ±%d seconds, the limit of time.Duration); a larger value would wrap around silently", node.Line, secs, maxDurationSecs)}}
		}
		*d = Duration(time.Duration(secs) * time.Second)
		return nil
	}
	var s string
	if err := node.Decode(&s); err != nil {
		return fmt.Errorf("must be a duration string (e.g. 30s / 2m / 1h) or a number of seconds: %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid time format %q (e.g. 30s / 2m / 1h; a bare number means seconds): %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML 写回配置时用人类可读形式（`config init` 会把整个文件重写一遍）。
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// Std 返回标准库时长。
func (d Duration) Std() time.Duration { return time.Duration(d) }

func (d Duration) String() string { return time.Duration(d).String() }

// Log 是三个角色共用的日志字段。
//
// 它在这里而不是在每个角色里各写一遍：日志格式统一是 U0 的完成态之一，
// 而"统一"最可靠的实现是**只有一处能构造日志器**（见 Logger）。
type Log struct {
	Level  string `yaml:"level"`  // debug | info | warn | error
	Format string `yaml:"format"` // text | json
}

// DefaultLog 返回默认日志配置：info + text（给人看，且不含转义引号，见 internal/logging）。
func DefaultLog() Log { return Log{Level: "info", Format: "text"} }

func (l Log) Validate() error {
	var errs []error
	switch l.Level {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("log.level %q is invalid (debug/info/warn/error)", l.Level))
	}
	switch l.Format {
	case "text", "json":
	default:
		errs = append(errs, fmt.Errorf("log.format %q is invalid (text/json)", l.Format))
	}
	return errors.Join(errs...)
}

// SlogLevel 把配置里的级别映射成 slog 级别（已校验，这里只做映射）。
func (l Log) SlogLevel() slog.Level {
	switch l.Level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Logger 构造本项目的日志器。
//
// 三个角色都必须经这里建日志器：格式、级别、以及 ANSI 控制码剥离三条策略都在
// internal/logging 里，绕过去就等于各写一套，日志立刻不再统一。
func (l Log) Logger(w io.Writer) *slog.Logger { return logging.New(w, l.Format, l.SlogLevel()) }

// Options 控制加载行为。
type Options struct {
	// Path 是显式指定的配置文件路径，只给测试与内部调用用（命令行不暴露这个开关）。
	Path string
	// Env 可注入（测试用），默认 os.Getenv。
	Env func(string) string
	// SkipValidate 跳过整体校验，只做严格解析。
	// 只有"正在生成配置"的场景用它（例如 config init 把集群写进还没有名单的 nodeferry.yaml）。
	SkipValidate bool
}

// applyLogEnv 用环境变量覆盖日志字段（命令行 > 环境变量 > 文件 > 默认值）。
func applyLogEnv(l *Log, env func(string) string) {
	if v := strings.TrimSpace(env(EnvLogLevel)); v != "" {
		l.Level = v
	}
	if v := strings.TrimSpace(env(EnvLogFormat)); v != "" {
		l.Format = v
	}
}

const maxConfigFileBytes = 1 << 20 // 配置文件上限：正常配置只有几 KB，超过 1 MiB 几乎必是误投的文件

// readConfig 读取并严格解析某个角色的配置，返回文件路径与"文件是否存在"。
//
// 两条规则：
//   - 显式指定的路径**必须存在**（写错了要立刻知道，而不是静默用默认值跑起来）；
//   - 默认落点不存在是正常的（还没生成配置的机器），此时全用默认值继续，
//     由 Validate 决定"这份配置能不能用"——几条默认值凑不出一个能跑的 hub。
func readConfig(opts Options, defaultPath func() (string, error), out any, role string) (string, bool, error) {
	path := strings.TrimSpace(opts.Path)
	explicit := path != ""
	if !explicit {
		p, err := defaultPath()
		if err != nil {
			return "", false, err
		}
		path = p
	}

	if fi, err := os.Stat(path); err == nil && fi.Size() > maxConfigFileBytes {
		return path, true, fmt.Errorf("failed to read config file %s for the %s role: %d bytes is over the %d-byte limit (a config file is a few KB; this is likely the wrong file)", path, role, fi.Size(), maxConfigFileBytes)
	}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(out); err != nil {
			return path, true, fmt.Errorf("failed to parse config file %s for the %s role: %w"+
				"(each role's file only accepts its own keys: misspelled keys and keys of other roles are rejected, see the package comment in internal/rolecfg)",
				role, path, err)
		}
		// 只解码第一份会把后面的文档静默丢掉；末尾单独的 `---` 是空文档，不含内容，允许。
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) && (err != nil || extra != nil) {
			return path, true, fmt.Errorf("config file %s for the %s role must contain exactly one YAML document (content after a `---` separator would be silently ignored)", path, role)
		}
		return path, true, nil
	case explicit || !os.IsNotExist(err):
		return path, false, fmt.Errorf("failed to read config file %s for the %s role: %w", role, path, err)
	default:
		return path, false, nil
	}
}

// saveYAML 把角色配置写成 YAML：目录 0700、文件 0600。
//
// 权限收紧的理由：这些文件里有预登记名单、信任锚与证书路径——能改它们就能决定
// "哪台机器可以成为节点"，属于控制面凭据的一部分。
func saveYAML(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create config directory %s: %w", dir, err)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("failed to serialize config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("failed to serialize config: %w", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("failed to write config file %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("failed to tighten permissions of config file %s: %w", path, err)
	}
	return nil
}

// validatePathLike 校验"写进配置的路径"：必须是绝对路径或以 ~/ 开头。
//
// 相对路径会被不同进程按各自的工作目录解释：同一份配置在 systemd 单元里（工作目录 /）
// 与交互式终端里落到不同地方，而且报错时看不出是路径写错了。
func validatePathLike(field, p string) error {
	v := strings.TrimSpace(p)
	switch {
	case v == "":
		return fmt.Errorf("%s must not be empty", field)
	case v == "~" || strings.HasPrefix(v, "~/"):
		return nil
	case filepath.IsAbs(v):
		return nil
	default:
		return fmt.Errorf("%s %q must be an absolute path or start with ~/ (a relative path changes with the process working directory)", field, p)
	}
}

// validateHostPort 校验 `host:port` 形态的地址（agent 连 hub 用它）。
func validateHostPort(field, addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("%s %q is not in host:port form (e.g. 192.0.2.10:27443): %w", field, addr, err)
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("%s %q is missing the host part", field, addr)
	}
	p, err := net.LookupPort("tcp", port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("%s %q has an invalid port (must be 1-65535)", field, addr)
	}
	return nil
}
