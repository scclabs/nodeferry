package move

import (
	"context"
	"fmt"
	"strings"
)

// remoteHomeProbe 只做一件事：把远端登录 shell 的 $HOME 原样吐出来。
//
// 用 RunScript 而不是 Run：Run 会把每个参数单独加引号（逐参安全引用），而 `$HOME` 必须在
// **远端**的 shell 里展开——进了引号它就只是个字面量。
const remoteHomeProbe = `printf '%s' "$HOME"`

// toolsDirOn 返回 host 上实际使用的远端工作目录。
//
// 配置默认写成 `~/.nodeferry/tools`（项目约定：工具相关的东西都收在 `~/.nodeferry/` 下），
// 但 `~` 只能由**远端**展开，不能在本地拼：
//   - 远端命令要么逐参引用（sshx.Run），要么把路径塞进 ShellQuote 的单引号里；`~` 在这种位置
//     不会展开，`mkdir -p '~/.nodeferry/tools'` 会老实建出一个名字就叫 `~` 的目录；
//   - 本地展开同样是错的：执行机的 `$HOME` 与远端 ssh 用户的 `$HOME` 不是一回事
//     （ssh.user 可配置，默认 root）：展开跟的是**远端登录用户**的主目录，写死 /root 就等于
//     把它钉死了。
//
// 所以这里向该主机问一次 `$HOME`，展开后按主机缓存——一次搬运最多多两次 SSH 往返，
// 之后所有远端命令（脚本下发、join-env、staging、备份目录）拿到的都是绝对路径。
// 配置里写绝对路径时不做任何查询（老配置保持零额外往返）。
func (s *Session) toolsDirOn(ctx context.Context, host string) (string, error) {
	dir := s.Cfg.ToolsDir
	if !hasTildePrefix(dir) {
		return dir, nil
	}
	if cached, ok := s.toolsDirByHost[host]; ok {
		return cached, nil
	}
	res, err := s.SSH.RunScript(ctx, host, remoteHomeProbe)
	if err != nil {
		return "", fmt.Errorf("展开 toolsDir %q：读取 %s 的 $HOME 失败: %w", dir, host, err)
	}
	resolved, err := resolveToolsDir(dir, res.Stdout)
	if err != nil {
		return "", fmt.Errorf("%s: %w", host, err)
	}
	if s.toolsDirByHost == nil {
		s.toolsDirByHost = map[string]string{}
	}
	s.toolsDirByHost[host] = resolved
	s.Log.Info("远端工作目录按主机主目录展开", "host", host, "configured", dir, "resolved", resolved)
	return resolved, nil
}

// nodeToolsDir 是"节点"这台机器上的工作目录。
func (s *Session) nodeToolsDir(ctx context.Context) (string, error) {
	return s.toolsDirOn(ctx, s.NodeIP)
}

// targetCPToolsDir 是"目标控制面"这台机器上的工作目录。
//
// 它与节点上的值由各自的 $HOME 决定：同一个 `~` 在两台机器上通常相同（都是 root），
// 但工具不假设这一点——join-env 要落在控制面，staging/脚本/备份要落在节点。
func (s *Session) targetCPToolsDir(ctx context.Context) (string, error) {
	return s.toolsDirOn(ctx, s.To.APIServer)
}

// hasTildePrefix 判断路径是否以 `~` 开头（纯函数，便于单测）。
func hasTildePrefix(p string) bool {
	return p == "~" || strings.HasPrefix(p, "~/")
}

// resolveToolsDir 把配置值与该主机的 $HOME 合成实际目录（纯函数，便于单测）。
//
// 只处理 `~` 开头的配置：绝对路径原样返回，不受远端 $HOME 影响。
// 远端 $HOME 不可用（空、或不是绝对路径）时**直接报错**：把 `~` 当普通目录名用的后果是
// 建出一个名字真叫 `~` 的目录，这种错要等运维找不到文件时才暴露。
func resolveToolsDir(configured, home string) (string, error) {
	if !hasTildePrefix(configured) {
		return configured, nil
	}
	home = strings.TrimSpace(home)
	if !strings.HasPrefix(home, "/") {
		return "", fmt.Errorf("展开 toolsDir %q：远端报告的主目录不可用（%q）", configured, home)
	}
	return expandTilde(configured, home), nil
}

// expandTilde 把开头的 `~` / `~/` 换成 home（纯函数，便于单测）。
//
// 只认开头的 `~`：`/root/~/x` 里的 `~` 是普通字符，shell 也不展开它；
// home 末尾的 `/` 先去掉，免得拼出 `//`。
func expandTilde(p, home string) string {
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return strings.TrimRight(home, "/") + p[1:]
	default:
		return p
	}
}
