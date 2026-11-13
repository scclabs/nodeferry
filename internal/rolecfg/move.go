package rolecfg

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Move 是 move 角色的配置：一个瘦客户端，只需要知道"往哪儿提交"。
//
// 它刻意没有集群、没有节点、没有凭据：move 不做决策，所有判断都在 hub 里。
// 因此这台机器上放一份 move.yaml 就够了，换了谁跑都一样。
type Move struct {
	Log Log `yaml:"log"`
	// Socket 是 hub 的提交面（unix socket）。
	Socket string `yaml:"socket"`
	// Timeout 是等待批次结束的上限；0 = 不限制。
	Timeout Duration `yaml:"timeout"`
}

// DefaultMove 返回 move 配置的默认值。
func DefaultMove() (Move, error) {
	sock, err := SocketPath()
	if err != nil {
		return Move{}, err
	}
	return Move{
		Log:    DefaultLog(),
		Socket: sock,
		// Timeout 默认 0：一次搬运可能跑十几分钟，客户端超时只会把"还在跑"误报成失败，
		// 而用户看到失败就会重跑——那才是真正的破坏。要看进度用 `status`。
		Timeout: 0,
	}, nil
}

// Validate 校验 move 配置。
func (m Move) Validate() error {
	var errs []error
	errs = append(errs, m.Log.Validate())
	if err := validatePathLike("socket", m.Socket); err != nil {
		errs = append(errs, err)
	}
	// 超时要么不限（0），要么是个像样的等待时长：1ms 这种值只会让每次调用都失败。
	if t := m.Timeout.Std(); t != 0 && t < time.Second {
		errs = append(errs, fmt.Errorf("timeout = %s 太小（要么不写 = 不限制，要么给个像样的时长，例如 30m）", m.Timeout))
	}
	return errors.Join(errs...)
}

// Save 把 move 配置写回文件（路径为空 = 默认落点）。
func (m Move) Save(path string) error {
	if strings.TrimSpace(path) == "" {
		p, err := MovePath()
		if err != nil {
			return err
		}
		path = p
	}
	return saveYAML(path, m)
}

func (m *Move) expandPaths() { m.Socket = Expand(m.Socket) }
