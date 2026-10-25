package move

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/scclabs/nodeferry/internal/sshx"
)

// 节点侧的 kubeadm 相关动作（摘除/接入/验收等）由这份经过真机验证的脚本承担。
// 它**内嵌在二进制里**，运行时按 sha256 下发/校验：节点上不必人工铺脚本，也不会版本漂移。
// 后续会把这段逻辑原生移植进 Go（见 docs/design.md 的后续方向）。
//
//go:embed scripts/nodeferry-node-join.sh
var nodeJoinScript string

// NodeJoinScriptName 是下发到节点的脚本文件名。
//
// 名字必须留在 nodeJoinScriptPattern 这个家族里：EnsureNodeScript 用家族通配符清掉历史副本
// （改名前后留下的旧文件），一旦换了家族名，节点上就会永久留下一份没人清理的脚本。
const (
	NodeJoinScriptName    = "nodeferry-node-join.sh"
	nodeJoinScriptPattern = "*-node-join.sh"
)

// NodeJoinScriptSHA256 返回内嵌脚本的 sha256（小写十六进制）。
func NodeJoinScriptSHA256() string {
	sum := sha256.Sum256([]byte(nodeJoinScript))
	return hex.EncodeToString(sum[:])
}

// EnsureNodeScript 把内嵌脚本下发到节点，并校验节点上的实际哈希。
// 内容一致时直接返回，不做多余写入（幂等）。
func EnsureNodeScript(ctx context.Context, ex *sshx.Client, host, toolsDir string) (string, error) {
	remote := strings.TrimRight(toolsDir, "/") + "/" + NodeJoinScriptName
	want := NodeJoinScriptSHA256()

	got, err := remoteSHA256(ctx, ex, host, remote)
	if err != nil {
		return "", err
	}
	if got == want {
		return remote, nil
	}

	tmp := remote + ".tmp"
	push := fmt.Sprintf("umask 077; mkdir -p %s; cat > %s && chmod 700 %s && mv -f %s %s && sha256sum %s | cut -d' ' -f1",
		sshx.ShellQuote(strings.TrimRight(toolsDir, "/")),
		sshx.ShellQuote(tmp), sshx.ShellQuote(tmp), sshx.ShellQuote(tmp), sshx.ShellQuote(remote), sshx.ShellQuote(remote))
	res, err := ex.RunScriptStdin(ctx, host, strings.NewReader(nodeJoinScript), ex.CommandTimeout(), push)
	if err != nil {
		return "", fmt.Errorf("下发 %s 到 %s 失败: %w", NodeJoinScriptName, host, err)
	}
	got = strings.TrimSpace(res.Stdout)
	if got != want {
		return "", fmt.Errorf("下发 %s 到 %s 后哈希不匹配（远端 %s ≠ 本地 %s）", NodeJoinScriptName, host, short(got), short(want))
	}
	dropStaleNodeScripts(ctx, ex, host, toolsDir, remote)
	return remote, nil
}

// dropStaleNodeScripts 删掉工具目录里同家族（参见 nodeJoinScriptPattern）的其它脚本副本，
// 免得改名前后在节点上留下永远没人用的旧脚本。
//
// 纯清理动作：只动工具自己的目录、只删这个家族的文件，失败只意味着"旧文件还在"，
// 与搬迁正确性无关，因此吞掉错误、不影响调用方。
func dropStaleNodeScripts(ctx context.Context, ex *sshx.Client, host, toolsDir, keep string) {
	cmd := fmt.Sprintf(`for f in %s/%s; do [ -f "$f" ] || continue; [ "$f" = %s ] && continue; rm -f "$f"; done; true`,
		sshx.ShellQuote(strings.TrimRight(toolsDir, "/")), nodeJoinScriptPattern, sshx.ShellQuote(keep))
	_, _ = ex.RunScript(ctx, host, cmd)
}

func remoteSHA256(ctx context.Context, ex *sshx.Client, host, path string) (string, error) {
	res, err := ex.Run(ctx, host, "sha256sum", path)
	if err != nil {
		if sshx.IsExitError(err) {
			return "", nil // 文件不存在 → 视为需要下发
		}
		return "", err
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], nil
}

func short(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12] + "…"
}
