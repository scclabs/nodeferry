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

// 节点侧的 kubeadm 相关动作（snapshot/detach/join/verify）由这份脚本承担：
// 它是经过真机验证的实现。脚本**内嵌在二进制里**，运行时按 sha256 下发/校验，
// 因此节点上不再需要人工铺脚本，也不会出现"版本对不上"的漂移。
//
// 后续版本（V0.2）会把这份脚本的逻辑原生移植进 Go（见 docs/design.md 的分阶段计划），
// 届时节点侧不再依赖 shell 脚本；在当前阶段"复用已验证实现 + 消除部署漂移"优先。
//
//go:embed scripts/mc01-node-join.sh
var nodeJoinScript string

// NodeJoinScriptName 是下发到节点的脚本文件名。
const NodeJoinScriptName = "mc01-node-join.sh"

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
	return remote, nil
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
