// Package config 负责配置的分层加载与校验。
//
// 加载优先级（后者覆盖前者）：内置默认值 < 配置文件 < 环境变量 < 命令行参数。
// 这里刻意不使用 viper 的"自动绑定"魔法：层层覆盖写成显式代码，可单测、可解释，
// 出错时能明确告诉用户"这个值来自哪里"。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/scclabs/nodeferry/internal/registry"
)

// Duration 让 YAML 能写 "30s" / "2m" 这类人类可读值。
type Duration time.Duration

// UnmarshalYAML 支持 "30s" 形式；纯数字按秒解释。
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err == nil && s != "" {
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("时间格式非法 %q（示例 30s / 2m / 1h）: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var secs int
	if err := node.Decode(&secs); err != nil {
		return fmt.Errorf("时间必须是时长字符串或秒数: %w", err)
	}
	*d = Duration(time.Duration(secs) * time.Second)
	return nil
}

// Std 返回标准库时长。
func (d Duration) Std() time.Duration { return time.Duration(d) }

// SSH 是节点侧连接的公共参数。认证与主机密钥信任来自执行机自己的 ssh 配置与互信
// （~/.ssh/config、ssh-agent、known_hosts），因此这里没有密钥与校验开关。
type SSH struct {
	User           string   `yaml:"user"`
	Port           int      `yaml:"port"`
	ConnectTimeout Duration `yaml:"connectTimeout"`
	CommandTimeout Duration `yaml:"commandTimeout"`
}

// Move 是跨集群平移的默认参数。
type Move struct {
	ReadyTimeout Duration `yaml:"readyTimeout"`
	StepTimeout  Duration `yaml:"stepTimeout"`
	AllowSkew    bool     `yaml:"allowSkew"`
	// Concurrency 是批量搬运（--nodes 路径）同时处理的节点数；1 = 一次一台。
	// 0 不是"不限"而是非法值：这个数字就是同时处于不可逆窗口的机器数，没有"不限"的含义。
	Concurrency int `yaml:"concurrency"`
}

// 批量并发度的内置默认值与硬上限。
//
// 【上限为什么必须存在】这个数字直接等于"最坏情况下同时处于不可逆窗口的机器数"：
// 100 台并发 100，意味着理论上可以有 100 台同时停在 limbo。多敲一个零是笔误而不是意图，
// 因此超限按用法错误拒绝，绝不静默钳值（钳到 100 会让人以为"我设的 1000 生效了"）。
const (
	// DefaultConcurrency 是并发度的默认值。
	DefaultConcurrency = 4
	// MaxConcurrency 是并发度的硬上限。
	MaxConcurrency = 100
)

// Config 是完整配置。
type Config struct {
	LogLevel  string             `yaml:"logLevel"`
	LogFormat string             `yaml:"logFormat"`
	ToolsDir  string             `yaml:"toolsDir"`
	SSH       SSH                `yaml:"ssh"`
	Move      Move               `yaml:"move"`
	Clusters  []registry.Cluster `yaml:"clusters"`

	// source 记录每个配置项的来源，供 --explain 与错误提示使用。
	source map[string]string
}

// Default 返回内置默认值。
func Default() Config {
	return Config{
		LogLevel:  "info",
		LogFormat: "text",
		// 项目约定：工具相关的一切都收在 ~/.nodeferry/ 下（执行机上装的是 ~/.nodeferry/bin/nodeferry，
		// 这里是**远端**节点/控制面上的工作目录）。`~` 由每台主机自己的 $HOME 展开——展开跟的是
		// 远端登录用户，写死 /root 就等于把它钉死；展开在 internal/move（问远端要 $HOME）。
		ToolsDir: "~/.nodeferry/tools",
		SSH: SSH{
			User:           "root",
			Port:           22,
			ConnectTimeout: Duration(8 * time.Second),
			CommandTimeout: Duration(60 * time.Second),
		},
		Move: Move{
			ReadyTimeout: Duration(300 * time.Second),
			// 0 = 不限制：verify 要等节点 Ready + cilium-agent 收敛，可能超过 readyTimeout，
			// 因此默认不施加单步超时；需要硬上限时在配置里显式指定。
			StepTimeout: 0,
			// 批量并发度：一次同时处理几台。它直接等于"最坏情况下同时处于不可逆窗口的机器数"，
			// 因此默认保守（见 design.md 的批量一节）。
			Concurrency: DefaultConcurrency,
		},
		source: map[string]string{},
	}
}

// Options 控制加载行为。
type Options struct {
	// Path 是显式指定的配置文件，只给测试与内部调用用。
	// 命令行**没有**这个开关：配置只有一个位置，见 ConfigPath。
	Path string
	// Env 可注入（测试用），默认 os.Getenv。
	Env func(string) string
	// AllowEmptyClusters 允许"还没有任何集群"的配置通过校验。
	// 只有 config init（从凭据生成配置）用它：那时候集群列表本来就还不存在。
	AllowEmptyClusters bool
}

// searchPaths 是**唯一**被读取的配置位置。
//
// 只有一个位置，就没有搜索顺序：不用猜"我改的那份为什么没生效"，也不会出现"机器 A 读 /etc、
// 机器 B 读当前目录"这种同一条命令行为不同的事。要换位置就换用户，或改这里的常量。
var searchPaths = []string{"~/.nodeferry/config.yaml"}

// ConfigPath 返回配置文件的真实路径（展开 ~）。取不到主目录就报错——"取不到值 = 失败"。
func ConfigPath() (string, error) {
	p := Expand(searchPaths[0])
	if p == searchPaths[0] {
		return "", fmt.Errorf("找不到用户主目录（$HOME），无法定位配置文件 %s", searchPaths[0])
	}
	return p, nil
}

// Load 按 默认值 → 文件 → 环境变量 的顺序合并，并做整体校验。
func Load(opts Options) (Config, error) {
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	cfg := Default()

	// 配置文件只有一个位置；opts.Path 只给测试与内部调用用。
	path := strings.TrimSpace(opts.Path)
	explicit := path != ""
	if !explicit {
		p, err := ConfigPath()
		if err != nil {
			return cfg, err
		}
		path = p
	}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		// 严格解析：写错的键（loglevel、已删除的 audit.*）必须当场报错，而不是被静默忽略
		// 后按默认值继续跑——"取不到值 = 失败"这条纪律同样适用于配置。
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil {
			return cfg, fmt.Errorf("解析配置文件 %s: %w", path, err)
		}
		cfg.mark("config", path)
	case explicit || !os.IsNotExist(err):
		// 显式给的路径必须存在；默认位置还没有文件是正常的（还没 config init），
		// 但读不动（权限、目录）不能当成"没有配置"。
		return cfg, fmt.Errorf("读取配置文件 %s: %w", path, err)
	}

	applyEnv(&cfg, env)
	// 生成配置时还不存在集群：这时只校验与集群无关的形态，其余交给运行期（那时集群一定在）。
	if opts.AllowEmptyClusters {
		if err := cfg.ValidateShape(); err != nil {
			return cfg, err
		}
		return cfg, nil
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c *Config) mark(field, src string) {
	if c.source == nil {
		c.source = map[string]string{}
	}
	c.source[field] = src
}

// Source 返回某配置项的来源（file:path / env:NAME / default）。
func (c Config) Source(field string) string {
	if c.source == nil {
		return "default"
	}
	if s, ok := c.source[field]; ok {
		return s
	}
	return "default"
}

func applyEnv(c *Config, env func(string) string) {
	set := func(name string, fn func(string)) {
		if v := strings.TrimSpace(env(name)); v != "" {
			fn(v)
			c.mark(name, "env:"+name)
		}
	}
	set("NODEFERRY_LOG_LEVEL", func(v string) { c.LogLevel = v })
	set("NODEFERRY_LOG_FORMAT", func(v string) { c.LogFormat = v })
	set("NODEFERRY_TOOLS_DIR", func(v string) { c.ToolsDir = v })
	set("NODEFERRY_SSH_USER", func(v string) { c.SSH.User = v })
	set("NODEFERRY_SSH_PORT", func(v string) {
		if p, err := strconv.Atoi(v); err == nil {
			c.SSH.Port = p
		}
	})
	set("NODEFERRY_SSH_CONNECT_TIMEOUT", func(v string) {
		if d, err := time.ParseDuration(v); err == nil {
			c.SSH.ConnectTimeout = Duration(d)
		}
	})
	set("NODEFERRY_SSH_COMMAND_TIMEOUT", func(v string) {
		if d, err := time.ParseDuration(v); err == nil {
			c.SSH.CommandTimeout = Duration(d)
		}
	})
	set("NODEFERRY_STEP_TIMEOUT", func(v string) {
		if d, err := time.ParseDuration(v); err == nil {
			c.Move.StepTimeout = Duration(d)
		}
	})
}

// Validate 一次性收集所有配置错误（含集群注册表）。
func (c Config) Validate() error {
	return errors.Join(c.ValidateShape(), c.validateClusters())
}

// validateClusters 校验集群注册表：与运行期同源，生成配置时也走同一套判据。
func (c Config) validateClusters() error {
	// 空注册表不是"配置合法但没集群"，而是"还没配置"——直接把位置和下一步命令说清楚。
	if len(c.Clusters) == 0 {
		return fmt.Errorf("还没有配置任何集群：先跑 `nodeferry config init <kubeconfig>...`（配置写在 %s）",
			searchPaths[0])
	}
	if _, err := registry.New(c.Clusters); err != nil {
		return err
	}
	return nil
}

// ValidateShape 校验与集群无关的那部分形态（config init 生成配置时集群还不存在）（logLevel、toolsDir、ssh、move 超时）。
func (c Config) ValidateShape() error {
	var errs []error
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("logLevel %q 非法（debug/info/warn/error）", c.LogLevel))
	}
	switch c.LogFormat {
	case "text", "json":
	default:
		errs = append(errs, fmt.Errorf("logFormat %q 非法（text/json）", c.LogFormat))
	}
	// toolsDir 必须是"绝对路径"或"~/ 开头"：相对路径会被各主机按各自的工作目录解释，
	// 同一份配置在不同主机上落到不同地方，而且报错时看不出是路径写错了。
	// 这里不展开 `~`（那是每台远端主机自己的事，见 internal/move.Session.toolsDirOn）。
	switch {
	case strings.TrimSpace(c.ToolsDir) == "":
		errs = append(errs, errors.New("toolsDir 不能为空"))
	case c.ToolsDir == "~" || strings.HasPrefix(c.ToolsDir, "~/"):
		// OK：交给远端展开
	case strings.HasPrefix(c.ToolsDir, "/"):
		// OK：绝对路径，各主机一致
	default:
		errs = append(errs, fmt.Errorf("toolsDir %q 必须是绝对路径或以 ~/ 开头（相对路径会在各主机上落到不同位置）", c.ToolsDir))
	}
	// user 留空、port 为 0 都表示"不传 -l/-p"，交给执行机的 ~/.ssh/config。
	if c.SSH.Port < 0 || c.SSH.Port > 65535 {
		errs = append(errs, fmt.Errorf("ssh.port %d 非法（1-65535；0 表示交给执行机的 ssh 配置）", c.SSH.Port))
	}
	if c.SSH.ConnectTimeout.Std() <= 0 || c.SSH.CommandTimeout.Std() <= 0 {
		errs = append(errs, errors.New("ssh 超时必须为正时长"))
	}
	if c.Move.ReadyTimeout.Std() <= 0 {
		errs = append(errs, errors.New("move.readyTimeout 必须为正时长"))
	}
	if c.Move.StepTimeout.Std() < 0 {
		errs = append(errs, errors.New("move.stepTimeout 不能为负（0 表示不限制）"))
	}
	if c.Move.Concurrency < 1 || c.Move.Concurrency > MaxConcurrency {
		errs = append(errs, fmt.Errorf("move.concurrency %d 非法（合法区间 1-%d）：它等于最坏情况下同时处于不可逆窗口的节点数",
			c.Move.Concurrency, MaxConcurrency))
	}
	return errors.Join(errs...)
}

// Registry 构造集群注册表（配置已校验，这里的错误属于编程错误）。
func (c Config) Registry() (*registry.Registry, error) {
	return registry.New(c.Clusters)
}

// Expand 展开 ~ 与环境变量，供路径配置使用。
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
