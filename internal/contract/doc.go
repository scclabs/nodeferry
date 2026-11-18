// Package contract 是 C/S 重构的契约层（开发计划 §4 U1）：hub 与 agent 只通过它说话。
//
// 它冻结三件事：
//
//   - **动作白名单**与每个动作的参数/结果值类型（见 docs/contracts/contract-actions.md §2）；
//   - **线格式**：proto/nodeferry/v1/*.proto 生成的 internal/wire（见 docs/contracts/contract-identity-protocol.md §1）；
//   - **NodeChannel**：hub 下发动作的唯一抽象，带一个真实现（GRPCChannel）与一个进程内替身（FakeChannel）。
//
// 为什么值类型是手写的镜像而不是直接用生成类型：冻结契约里写的是 Go 速记（ActionID、ConfigTOML、
// CAFingerprint…），而 protoc-gen-go 只能从 lower_snake_case 生成 ActionId、ConfigToml、CaFingerprint。
// 为了让 U2/U3 读到的代码与契约逐字一致，这里保留手写值类型，并用两条机械保障钉死镜像关系：
//
//   - convert.go 负责两个方向的全部字段搬运；
//   - convert_parity_test.go 用反射断言两边字段一一对应（名字归一化后相同、类型相容），
//     只改一边就会红——这正是"同一件事只有一个所有者"的可执行形式。
//
// Locate（locate.go）是另一条硬约束：cutover 的三个判据必须由 hub 与 agent 用**同一份**纯函数算，
// 各写一份必然漂移（本仓库旧代码已在 Go 与 bash 之间漂移过一次）。
package contract
