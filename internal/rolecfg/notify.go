package rolecfg

import (
	"errors"
	"fmt"
	"os"

	"github.com/scclabs/nodeferry/internal/notify"
)

// Notify 是批次结束通知的配置（契约见 docs/contracts/contract-notify.md）。不配置即关闭。
type Notify struct {
	Channels []NotifyChannel `yaml:"channels,omitempty"`
}

// NotifyChannel 是一个群机器人。webhook 地址本身即凭据，只接受文件路径。
type NotifyChannel struct {
	Type       string `yaml:"type"` // wecom | feishu
	URLFile    string `yaml:"urlFile"`
	SecretFile string `yaml:"secretFile,omitempty"` // 飞书启用签名校验时
}

// NotifyDir 是待发通知目录。
func NotifyDir() (string, error) { return pathIn("notify") }

// Targets 把配置转成投递器的通道。
func (n Notify) Targets() []notify.Channel {
	out := make([]notify.Channel, 0, len(n.Channels))
	for _, c := range n.Channels {
		out = append(out, notify.Channel{Type: c.Type, URLFile: c.URLFile, SecretFile: c.SecretFile})
	}
	return out
}

// Validate 校验配置本身（类型、必填项），不读凭据文件：它决定整份配置能否加载，
// 通知凭据出问题不应挡住身份名单热加载与其它命令。
func (n Notify) Validate() error {
	var errs []error
	seen := map[string]bool{}
	for i, c := range n.Channels {
		field := fmt.Sprintf("notify.channels[%d]", i)
		if c.Type != notify.Wecom && c.Type != notify.Feishu {
			errs = append(errs, fmt.Errorf("%s.type %q is not supported: use wecom or feishu", field, c.Type))
			continue
		}
		if seen[c.Type] {
			errs = append(errs, fmt.Errorf("%s: type %s appears more than once (one channel per type)", field, c.Type))
		}
		seen[c.Type] = true
		if c.URLFile == "" {
			errs = append(errs, fmt.Errorf("%s.urlFile is required: the file holding the webhook URL", field))
		}
		if c.SecretFile != "" && c.Type != notify.Feishu {
			errs = append(errs, fmt.Errorf("%s.secretFile: only feishu signs requests", field))
		}
	}
	return errors.Join(errs...)
}

// CheckFiles 检查凭据文件存在且只有属主能读。用到通知的地方调用：hub 启动、
// `notify test`、`config check`。
func (n Notify) CheckFiles() error {
	var errs []error
	for i, c := range n.Channels {
		for _, f := range []struct{ key, path string }{{"urlFile", c.URLFile}, {"secretFile", c.SecretFile}} {
			if f.path == "" {
				continue
			}
			if err := privateFile(f.path); err != nil {
				errs = append(errs, fmt.Errorf("notify.channels[%d].%s: %w", i, f.key, err))
			}
		}
	}
	return errors.Join(errs...)
}

// privateFile 要求凭据文件只有属主能读。
func privateFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is readable by other users (mode %04o): it holds a credential, chmod 0600", path, info.Mode().Perm())
	}
	return nil
}
