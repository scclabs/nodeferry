// Package config 负责配置的分层加载与校验。
//
// 加载优先级（后者覆盖前者）：内置默认值 < 配置文件 < 环境变量 < 命令行参数。
// 这里刻意不使用 viper 的"自动绑定"魔法：层层覆盖写成显式代码，可单测、可解释，
// 出错时能明确告诉用户"这个值来自哪里"。
package config

import (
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

// SSH 是节点侧连接的公共参数。
type SSH struct {
	User           string   `yaml:"user"`
	Port           int      `yaml:"port"`
	IdentityFile   string   `yaml:"identityFile"`
	KnownHostsFile string   `yaml:"knownHostsFile"`
	ConnectTimeout Duration `yaml:"connectTimeout"`
	CommandTimeout Duration `yaml:"commandTimeout"`
	Concurrency    int      `yaml:"concurrency"`

	// StrictHostKeyChecking 默认 true。生产环境不允许关闭；置 false 时程序会打印显著警告。
	StrictHostKeyChecking *bool `yaml:"strictHostKeyChecking"`
}

// Strict 返回是否启用严格主机密钥校验（默认启用）。
func (s SSH) Strict() bool { return s.StrictHostKeyChecking == nil || *s.StrictHostKeyChecking }

// Move 是跨集群平移的默认参数。
type Move struct {
	// SnapshotDir 是节点上的备份根目录（脚本的 BACKUP_ROOT）：detach 在这里归档旧身份、
	// 并在归档前留一份带 restore.sh 的快照。键名是历史遗留，含义就是“备份”。
	SnapshotDir  string   `yaml:"snapshotDir"`
	JobDir       string   `yaml:"jobDir"`
	ReadyTimeout Duration `yaml:"readyTimeout"`
	StepTimeout  Duration `yaml:"stepTimeout"`
	AllowSkew    bool     `yaml:"allowSkew"`
}

// Audit 是巡检阈值。
type Audit struct {
	CertWarnDays  int  `yaml:"certWarnDays"`
	CertFailDays  int  `yaml:"certFailDays"`
	MinDiskMB     int  `yaml:"minDiskMB"`
	BackupWarnMB  int  `yaml:"backupWarnMB"`
	StagingWarnMB int  `yaml:"stagingWarnMB"`
	SkipNodeSSH   bool `yaml:"skipNodeSSH"`
}

// Config 是完整配置。
type Config struct {
	LogLevel  string             `yaml:"logLevel"`
	LogFormat string             `yaml:"logFormat"`
	ToolsDir  string             `yaml:"toolsDir"`
	SSH       SSH                `yaml:"ssh"`
	Move      Move               `yaml:"move"`
	Audit     Audit              `yaml:"audit"`
	Clusters  []registry.Cluster `yaml:"clusters"`

	// source 记录每个配置项的来源，供 --explain 与错误提示使用。
	source map[string]string
}

// Default 返回内置默认值。
func Default() Config {
	return Config{
		LogLevel:  "info",
		LogFormat: "text",
		ToolsDir:  "/root/tools",
		SSH: SSH{
			User:           "root",
			Port:           22,
			IdentityFile:   "~/.ssh/id_ecdsa",
			KnownHostsFile: "~/.ssh/known_hosts",
			ConnectTimeout: Duration(8 * time.Second),
			CommandTimeout: Duration(60 * time.Second),
			Concurrency:    4,
		},
		Move: Move{
			SnapshotDir:  "/root/tools/backup",
			JobDir:       "/root/tools/jobs",
			ReadyTimeout: Duration(300 * time.Second),
			// 0 = 不限制：verify 要等节点 Ready + cilium-agent 收敛，可能超过 readyTimeout，
			// 因此默认不施加单步超时；需要硬上限时在配置里显式指定。
			StepTimeout: 0,
		},
		Audit: Audit{
			CertWarnDays:  30,
			CertFailDays:  7,
			MinDiskMB:     2048,
			BackupWarnMB:  5120,
			StagingWarnMB: 2048,
		},
		source: map[string]string{},
	}
}

// Options 控制加载行为。
type Options struct {
	// Path 是显式指定的配置文件（命令行 --config）。
	Path string
	// Env 可注入（测试用），默认 os.Getenv。
	Env func(string) string
}

// 配置文件搜索顺序（--config 优先）。
var searchPaths = []string{
	"nodeferry.yaml",
	"nodeferry.yml",
	"/etc/nodeferry/config.yaml",
	"~/.config/nodeferry/config.yaml",
}

// Load 按 默认值 → 文件 → 环境变量 的顺序合并，并做整体校验。
func Load(opts Options) (Config, error) {
	env := opts.Env
	if env == nil {
		env = os.Getenv
	}
	cfg := Default()

	path := strings.TrimSpace(opts.Path)
	if path == "" {
		path = strings.TrimSpace(env("NODEFERRY_CONFIG"))
	}
	explicit := path != ""
	if !explicit {
		for _, p := range searchPaths {
			if _, err := os.Stat(Expand(p)); err == nil {
				path = p
				break
			}
		}
	}
	if path != "" {
		data, err := os.ReadFile(Expand(path))
		switch {
		case err != nil && explicit:
			return cfg, fmt.Errorf("读取配置文件 %s: %w", path, err)
		case err == nil:
			if err := yaml.Unmarshal(data, &cfg); err != nil {
				return cfg, fmt.Errorf("解析配置文件 %s: %w", path, err)
			}
			cfg.mark("config", path)
		}
	}

	applyEnv(&cfg, env)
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
	set("NODEFERRY_SSH_IDENTITY", func(v string) { c.SSH.IdentityFile = v })
	set("NODEFERRY_SSH_KNOWN_HOSTS", func(v string) { c.SSH.KnownHostsFile = v })
	set("NODEFERRY_SSH_STRICT_HOST_KEY", func(v string) {
		b := strings.EqualFold(v, "true") || v == "1"
		c.SSH.StrictHostKeyChecking = &b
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
	set("NODEFERRY_JOB_DIR", func(v string) { c.Move.JobDir = v })
	set("NODEFERRY_SNAPSHOT_DIR", func(v string) { c.Move.SnapshotDir = v })
	set("NODEFERRY_STEP_TIMEOUT", func(v string) {
		if d, err := time.ParseDuration(v); err == nil {
			c.Move.StepTimeout = Duration(d)
		}
	})
	set("NODEFERRY_SSH_CONCURRENCY", func(v string) {
		if n, err := strconv.Atoi(v); err == nil {
			c.SSH.Concurrency = n
		}
	})
}

// Validate 一次性收集所有配置错误。
func (c Config) Validate() error {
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
	if strings.TrimSpace(c.ToolsDir) == "" {
		errs = append(errs, errors.New("toolsDir 不能为空"))
	}
	if c.SSH.User == "" {
		errs = append(errs, errors.New("ssh.user 不能为空"))
	}
	if c.SSH.Port < 1 || c.SSH.Port > 65535 {
		errs = append(errs, fmt.Errorf("ssh.port %d 非法", c.SSH.Port))
	}
	if c.SSH.Concurrency < 1 {
		errs = append(errs, fmt.Errorf("ssh.concurrency %d 必须 ≥1", c.SSH.Concurrency))
	}
	if c.SSH.ConnectTimeout.Std() <= 0 || c.SSH.CommandTimeout.Std() <= 0 {
		errs = append(errs, errors.New("ssh 超时必须为正时长"))
	}
	if !c.SSH.Strict() && c.SSH.KnownHostsFile == "" {
		// 允许，但下面会给显著警告
		_ = errs
	}
	if c.Audit.CertFailDays >= c.Audit.CertWarnDays {
		errs = append(errs, fmt.Errorf("audit.certFailDays(%d) 必须小于 certWarnDays(%d)", c.Audit.CertFailDays, c.Audit.CertWarnDays))
	}
	if c.Move.ReadyTimeout.Std() <= 0 {
		errs = append(errs, errors.New("move.readyTimeout 必须为正时长"))
	}
	if c.Move.StepTimeout.Std() < 0 {
		errs = append(errs, errors.New("move.stepTimeout 不能为负（0 表示不限制）"))
	}
	if _, err := registry.New(c.Clusters); err != nil {
		errs = append(errs, err)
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
