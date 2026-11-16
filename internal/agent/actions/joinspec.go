package actions

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/scclabs/nodeferry/internal/contract"
	"github.com/scclabs/nodeferry/internal/nodefacts"
)

// joinSpecFile 是窗口内本地 join 凭据的文件名（放在 ToolsDir 下）。
//
// 为什么落在 ToolsDir 而不是 /etc/kubernetes 或 /var/lib/kubelet：
// 那个目录**恰好是 cutover 与 reset 要清理的地方**。凭据要活过"身份已经被删掉、join 还没跑"
// 的那一段窗口，放在被清理的目录里等于自己把自己删了。ToolsDir 是节点工作目录（旧流程里也是
// 放脚本与日志的地方，reset 明确保留它），语义上正好是"窗口内的暂存地"。
//
// 为什么是 JSON 而不是旧的 `KEY=VALUE` 脚本：Go 原生实现里没有任何 shell 去 `.` 这个文件，
// 直接复用 `contract.JoinSpec` 就少一份格式定义——格式漂移只会发生在"又写了一份解析"的时候。
const joinSpecFile = nodefacts.JoinSpecFileName

// JoinSpecFile 是本地 join 凭据的文件名。导出它是因为带外 `agent recover` 的报告要提到这个名字
// （报告是给人看的，说"凭据在 join-spec.json"比说一个内部常量更清楚）。
const JoinSpecFile = joinSpecFile

// joinSpecPath 返回本地 join 凭据在**节点内**的绝对路径（未经根前缀）。
//
// 这里给的是逻辑路径：nodeio 的每个方法自己会套根前缀，所以只有需要"宿主机路径"的地方
// （例如 os.Stat 做权限自查）才再调一次 deps.Node.Path。把前缀套两次会把凭据写到
// `<root><root>/...` 去——文件"写成功"却谁也读不到。
func joinSpecPath(deps Deps) string {
	return filepath.Join(deps.ToolsDir, joinSpecFile)
}

// writeJoinSpec 把凭据原子写入节点本地，权限 0600（动作契约 §3）。
//
// 先校验再写：半填的凭据（缺 token / 缺 CA hash）会在 kubeadm 里以一条看不懂的 TLS 报错
// 结束，而那时节点身份已经被删了——这种失败必须拦在窗口之前，而不是窗口中间。
func writeJoinSpec(deps Deps, spec contract.JoinSpec) error {
	if err := validateJoinSpec(spec); err != nil {
		return err
	}
	// 目录由 WriteFile 一并创建（同目录内的临时文件 + rename 才是原子的）。
	data, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("encode join credentials: %w", err)
	}
	if err := deps.Node.WriteFile(joinSpecPath(deps), data, 0o600); err != nil {
		return fmt.Errorf("write local join credentials %s: %w", joinSpecFile, err)
	}
	// 写完自查一次权限：凭据文件放开读就等于把明文 token 交给同机其他用户。
	// nodeio.WriteFile 本该已经设成 0600，这里再确认一次——真的不该出错的地方值得多一句断言。
	st, err := os.Stat(deps.Node.Path(joinSpecPath(deps)))
	if err != nil {
		return fmt.Errorf("confirm permissions of local join credentials %s: %w", joinSpecFile, err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		return fmt.Errorf("local join credentials %s have mode %o, must be 600", joinSpecFile, perm)
	}
	return nil
}

// readJoinSpec 读本地 join 凭据；不存在时返回 ok=false（不是错误：没收到 cutover 的节点就是没有）。
//
// 读出来仍要校验一次：崩溃可能把文件截断，此时 join 必须报"凭据不完整，需重新下发"，
// 而不是带着半个 token 去 kubeadm。
func readJoinSpec(deps Deps) (contract.JoinSpec, bool, error) {
	path := joinSpecPath(deps)
	if !deps.Node.FileExists(path) {
		return contract.JoinSpec{}, false, nil
	}
	data, ok := deps.Node.ReadFile(path)
	if !ok {
		// FileExists 与 ReadFile 之间被别的进程删掉了（或权限不足读不到）：
		// 这仍是"没有凭据"，但要说清是哪一种，否则排障只能靠猜。
		return contract.JoinSpec{}, false, fmt.Errorf("local join credentials %s could not be read after the existence check (deleted or unreadable)", joinSpecFile)
	}
	var spec contract.JoinSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return contract.JoinSpec{}, false, fmt.Errorf("local join credentials %s are corrupt (may have been truncated by a crash), must be re-issued: %w", joinSpecFile, err)
	}
	if err := validateJoinSpec(spec); err != nil {
		return contract.JoinSpec{}, false, fmt.Errorf("local join credentials %s are incomplete, must be re-issued: %w", joinSpecFile, err)
	}
	return spec, true, nil
}

// JoinSpecOnNode 读节点本地的 join 凭据（带外 `agent recover` 用）。
//
// 为什么需要一个出口：正常路径上 join 的参数来自 hub 的动作帧，而带外收尾的前提恰恰是
// **hub 不可达**——那时参数只能来自本地。载体与格式仍然只有一份（就是本文件），
// 出口只是把同一份读法暴露给另一个进程，而不是让 recover 自己再解析一遍文件内容。
func JoinSpecOnNode(d Deps) (contract.JoinSpec, bool, error) {
	return readJoinSpec(d)
}

// removeJoinSpec 删除本地 join 凭据。join 成功后立即调用（契约 §3：明文 token 不长期驻留）；
// 删除是幂等的——文件已经不在也算成功。
func removeJoinSpec(deps Deps) error {
	if err := deps.Node.Remove(joinSpecPath(deps)); err != nil {
		return fmt.Errorf("delete local join credentials %s: %w", joinSpecFile, err)
	}
	return nil
}

// validateJoinSpec 检查凭据是否够 join 用。
func validateJoinSpec(spec contract.JoinSpec) error {
	var missing []string
	if strings.TrimSpace(spec.URL) == "" {
		missing = append(missing, "url")
	}
	if strings.TrimSpace(spec.Token) == "" {
		missing = append(missing, "token")
	}
	if strings.TrimSpace(spec.CACertHash) == "" {
		missing = append(missing, "caCertHash")
	}
	if len(missing) > 0 {
		return fmt.Errorf("join credentials are missing %s: the JoinSpec issued by the hub is incomplete", strings.Join(missing, "/"))
	}
	return nil
}
