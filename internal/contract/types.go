package contract

import "github.com/scclabs/nodeferry/internal/nodefacts"

// 本文件是 docs/contracts/contract-actions.md 里那份 Go 速记的落地：字段名、可空性、单位都照抄。
// 对应的线格式在 proto/nodeferry/v1/actions.proto，两侧的搬运在 convert.go/convert_facts.go，
// 一致性由 convert_parity_test.go 断言。

// Envelope 是 hub → agent 与 agent → hub 的共同外壳（contract-actions.md §1）。
type Envelope struct {
	// ActionID 是幂等键：同一 ActionID 重发只返回上次结果，不重复执行。
	ActionID string
	Action   Action
	// Payload 是参数（hub→agent）或结果（agent→hub）结构体的序列化体（protobuf，不是 JSON）。
	Payload []byte
	// Error 是本动作失败的原因（人类可读）；成功时为空，此时 Payload 才有结果。
	//
	// 失败必须能单独表达：一条动作流上还有后续动作，失败不能表现为「断流」。
	Error string
}

// Node 是 hub 侧对一台节点的引用：**就绪核对的产物**（contract-identity-protocol.md §2.1）。
//
// 三个字段各有分工，不要互相替代：
//   - Name 只用于日志与"清单里写的是哪一行"；
//   - IP 是已解析出的地址，用于下发前的防串台复核；
//   - MachineID 是身份的权威键——IP 可冒用，node 名随搬迁失效。
type Node struct {
	Name      string
	IP        string
	MachineID string
}

// Key 返回幂等键里代表"哪台节点"的那一段：优先 machine-id（权威），退化到 IP，再到名字。
func (n Node) Key() string {
	switch {
	case n.MachineID != "":
		return n.MachineID
	case n.IP != "":
		return n.IP
	default:
		return n.Name
	}
}

// TargetRef 指向目标集群（要搬去的那个）。
type TargetRef struct {
	Name          string
	APIServer     string
	CAFingerprint string
	// ControlPlanes 是目标集群全部控制面地址（host:port），供节点本地 nginx 代理做 upstream。
	// 单值 APIServer 会把节点的 API 入口变成单点，而这个改动发生在不可逆窗口里——
	// 所以入口按列表下发。顺序不敏感：agent 渲染前会排序。为空表示回落到 APIServer 一个入口。
	ControlPlanes []string
}

// RuntimeConfig 是目标集群控制面现取的运行时配置（不建副本、不落盘，contract-actions.md §2.2）。
type RuntimeConfig struct {
	// ConfigTOML 是 /etc/containerd/config.toml 的原始内容。
	ConfigTOML []byte
	// CertsD 是 registry 前缀 → hosts.toml。
	CertsD map[string][]byte
}

// PrepArgs 是 prep 的参数。Runtime 允许为空：为空表示不带运行时配置。
type PrepArgs struct {
	Runtime *RuntimeConfig
}

// PrepResult 是 prep 的结果。Applied/Skipped 是"写了什么、跳过了什么"，供日志与报告照抄。
type PrepResult struct {
	Applied             []string
	Skipped             []string
	ContainerdRestarted bool
}

// JoinSpec 是窗口内"只能向前"所需的一切：随 cutover 下发，agent 在 cutover 收尾时写入本地
// 0600 文件，join 成功后立即删除（contract-actions.md §3）。
type JoinSpec struct {
	// URL 是 kubeadm 的端点写法 `host:port`——**不带 scheme**：kubeadm 自己会补
	// `https://`，带 scheme 的地址会被它判 `too many colons in address`（真机实测）。
	// 这份值还要供窗口内的人工带外恢复照着敲，所以它必须能直接粘进 kubeadm。
	URL            string
	Token          string
	CACertHash     string
	ServerOverride string
	// CACertPEM 是目标集群 CA 的 PEM（公开材料，不是凭据）。用于节点上"kubelet 读 CA 的路径与
	// kubeadm 写 CA 的路径不是同一个文件"时的自愈：见 docs/contracts/contract-actions.md §3。
	// 旧 hub 不带这个字段，agent 遇到空值就不动手（正常布局也不需要）。
	CACertPEM string
}

// CutoverArgs 是 cutover 的参数。Join 为 nil 表示本次不携带 join 凭据（正常路径必须携带）。
type CutoverArgs struct {
	To    TargetRef
	OldCP string
	Join  *JoinSpec
}

// CutoverResult 是 cutover 的结果。
type CutoverResult struct {
	OldIdentityRemoved bool
	ProxyRepointed     bool
}

// JoinArgs 是 join 的参数。
type JoinArgs struct {
	Spec JoinSpec
}

// JoinResult 是 join 的结果。
type JoinResult struct {
	KubeletConfGenerated bool
	NodeRegistered       bool
}

// VerifyExpect 是 hub 给出的期望值：agent 只负责比对并报结论，不做"该不该通过"的决策。
type VerifyExpect struct {
	CAFingerprint string
	APIServer     string
}

// CheckResult 是一条比对结论。
type CheckResult struct {
	Name   string
	OK     bool
	Detail string
}

// VerifyArgs 是 verify 的参数。
type VerifyArgs struct {
	Expect VerifyExpect
	// PullImages 要求先拉镜像再报结论；默认 false。验收不该在不可逆窗口之后再联网，
	// 所以这个开关默认关着，开了就得知道自己在拿什么换什么。
	PullImages bool
}

// VerifyResult 是 verify 的结果。
type VerifyResult struct {
	Checks []CheckResult
}

// ResetArgs 是 reset 的参数。Targets 为空表示按节点本地事实清理全部身份。
type ResetArgs struct {
	Targets []string
}

// ResetResult 是 reset 的结果。
type ResetResult struct {
	Removed   []string
	Remaining []string
}

// FactsResult 是 facts 动作的结果类型别名：契约里 facts 的结果就是节点事实本身。
type FactsResult = nodefacts.Facts
