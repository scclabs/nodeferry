// Package identity 收拢 nodeferry C/S 重构里"身份"这一件事：节点身份的锚点
// （machine-id）、证书 SAN 的格式、CA 的生成/加载/签发，以及 enrollment
// token（长期凭据，可重复入网）与它随身携带的信任锚文件。
//
// 为什么单独成包：这些内容是 hub 与 agent 的**共同语言**——hub 按同一套规则签发与
// 校验，agent 按同一套规则出示与自检。任何一处口径漂移，轻则"连不上"，重则"连上了
// 但不是这台机器"（证书把 A 节点的动作下到了 B 节点），因此取值、格式、校验只允许有
// 一个实现：本包只做纯计算与文件读写，不依赖网络、不依赖真实集群，便于单测与复用。
//
// 归属开发单元：U0（公共基础，见 docs/archive/plans/dev-plan-by-boundary.md §4 U0）；
// 契约冻结物是 docs/contracts/contract-identity-protocol.md §2（身份与入网），
// 本包的常量与行为以它为准。下游消费方：
//   - U2 连接准入、`renew` 的 machine-id 核对；
//   - U3 agent 启动自检、`enroll`/`renew` 的 CSR 提交与证书落盘；
//   - U4 本机提交面（unix socket）不涉及本包，仅供参照。
//
// 本包刻意不做的事：不监听端口、不建 TLS 连接、不写任何运行台账（台账归 U2/U3）。
// 一个包只说"这是谁"，不说"现在怎么办"。
package identity
