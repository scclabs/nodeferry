package rolecfg

import (
	"errors"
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
	return fmt.Sprintf("config file %s does not exist yet: write it by hand, or run `nodeferry config init` first to generate a skeleton", path)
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
		return out, fmt.Errorf("hub config %s is unusable: %w", path, err)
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
		return out, fmt.Errorf("agent config %s is unusable: %w", path, err)
	}
	return out, nil
}

// HubClient 是执行机上"本机客户端"（move / status / hub dispatch）真正需要的那几项。
//
// 刻意只给这几项、而不是把 Hub 整个交出去：客户端不读监听地址、名单、证书与集群注册表，
// 把它们摆在手边只会引诱调用方去依赖一个自己不该管的值。
type HubClient struct {
	Log    Log
	Socket string
	Move   MoveClient
}

// LoadHubClient 读执行机配置里客户端需要的那部分（提交面 socket 与 move 段）。
//
// 与 LoadHub 的区别只在**校验范围**：这里不要求 listen.address / 名单 / 证书就绪——
// 那些与"能不能提交"无关，而 `status` 恰恰是在"执行机还没配完"时用来排障的命令，
// 不该被 hub 那一半配置的问题挡住。文件的严格解析（未知键、别的角色的键一律报错）
// 与 LoadHub 完全一致，所以"把 hub 的键写进 agent.yaml"这类错误依旧当场暴露。
func LoadHubClient(opts Options) (Loaded[HubClient], error) {
	h, err := DefaultHub()
	if err != nil {
		return Loaded[HubClient]{}, err
	}
	path, exists, err := readConfig(opts, HubPath, &h, "hub")
	if err != nil {
		return Loaded[HubClient]{}, err
	}
	h.expandPaths()
	c := HubClient{Log: h.Log, Socket: h.Socket, Move: h.Move}
	applyLogEnv(&c.Log, envOf(opts))
	out := Loaded[HubClient]{Config: c, Path: path, Exists: exists}
	if opts.SkipValidate {
		return out, nil
	}
	var errs []error
	errs = append(errs, c.Log.Validate())
	if err := validatePathLike("socket", c.Socket); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, c.Move.validate())
	if err := errors.Join(errs...); err != nil {
		return out, fmt.Errorf("executor config %s is unusable: %w", path, err)
	}
	return out, nil
}
