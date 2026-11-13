package rolecfg

import (
	"fmt"
	"os"
)

// Loaded 把"读到的配置"与"它来自哪个文件"绑在一起。
//
// 为什么返回来源：排查配置问题的第一句话永远是"你读的是哪个文件"。
// 三个角色的加载函数形状一致，调用方（config check / hub 启动 / agent 启动）就不必
// 各自去猜默认落点，也不会在提示里写出一个与实际读到的不同的路径。
type Loaded[T any] struct {
	Config T
	Path   string
	// Exists 报告这个文件是否真的存在：false 表示当前跑的是默认值。
	Exists bool
}

// MissingHint 是"配置文件不存在"时的统一提示。
func MissingHint(path string) string {
	return fmt.Sprintf("配置文件 %s 还不存在：可以手写，也可以先跑 `nodeferry config init` 生成基础骨架", path)
}

func envOf(opts Options) func(string) string {
	if opts.Env != nil {
		return opts.Env
	}
	return os.Getenv
}

// LoadHub 读取、补齐默认值并校验 hub 配置。
//
// 校验失败时**仍然返回**读到的内容与来源：调用方要能把"我读的是哪个文件"打进提示，
// 而错误信息里的路径与返回的 Path 是同一个值（不各自推算一遍路径）。
func LoadHub(opts Options) (Loaded[Hub], error) {
	h, err := DefaultHub()
	if err != nil {
		return Loaded[Hub]{}, err
	}
	path, exists, err := readConfig(opts, HubPath, &h, "hub")
	if err != nil {
		return Loaded[Hub]{}, err
	}
	applyLogEnv(&h.Log, envOf(opts))
	h.expandPaths()
	out := Loaded[Hub]{Config: h, Path: path, Exists: exists}
	if opts.SkipValidate {
		return out, nil
	}
	if err := h.Validate(); err != nil {
		return out, fmt.Errorf("hub 配置 %s 不可用: %w", path, err)
	}
	return out, nil
}

// LoadAgent 读取、补齐默认值并校验 agent 配置。
func LoadAgent(opts Options) (Loaded[Agent], error) {
	a, err := DefaultAgent()
	if err != nil {
		return Loaded[Agent]{}, err
	}
	path, exists, err := readConfig(opts, AgentPath, &a, "agent")
	if err != nil {
		return Loaded[Agent]{}, err
	}
	applyLogEnv(&a.Log, envOf(opts))
	a.expandPaths()
	out := Loaded[Agent]{Config: a, Path: path, Exists: exists}
	if opts.SkipValidate {
		return out, nil
	}
	if err := a.Validate(); err != nil {
		return out, fmt.Errorf("agent 配置 %s 不可用: %w", path, err)
	}
	return out, nil
}

// LoadMove 读取、补齐默认值并校验 move 配置。
func LoadMove(opts Options) (Loaded[Move], error) {
	m, err := DefaultMove()
	if err != nil {
		return Loaded[Move]{}, err
	}
	path, exists, err := readConfig(opts, MovePath, &m, "move")
	if err != nil {
		return Loaded[Move]{}, err
	}
	applyLogEnv(&m.Log, envOf(opts))
	m.expandPaths()
	out := Loaded[Move]{Config: m, Path: path, Exists: exists}
	if opts.SkipValidate {
		return out, nil
	}
	if err := m.Validate(); err != nil {
		return out, fmt.Errorf("move 配置 %s 不可用: %w", path, err)
	}
	return out, nil
}
