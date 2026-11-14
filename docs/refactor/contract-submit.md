# U2/U4 契约：本机提交面（move ↔ hub）

> 本文是 [开发计划](dev-plan-by-boundary.md) §4 U2/U4 的冻结物：**第二处跨进程契约面**。
> **已冻结**（2026-11-17）。变更规则见 §7。
> 分工：[身份与协议契约](contract-identity-protocol.md) 冻结 hub ↔ agent 那条线（第一处契约面）与身份本身；[动作契约](contract-actions.md) 冻结"让节点做什么"；[CLI 契约](contract-cli-errors.md) 冻结人机界面与退出码。**本文只冻结一件事**：同一台执行机上，`move` 怎么把任务交给 `hub`、`hub` 怎么回话。
> 线格式的唯一事实源是 `proto/nodeferry/v1/submit.proto`（生成物 `internal/wire/submit.pb.go` / `submit_grpc.pb.go` 入库，`make proto` 重新生成）。

## 0. 名词

| 名词 | 含义 |
|---|---|
| 提交面 | hub 监听的 unix socket `~/.nodeferry/hub.sock`；move 唯一的入口 |
| 批次 | 一次 `Submit` 受理的任务：一组节点 × 一串动作 |
| 清单条目 | `SubmitRequest.nodes` 里的一项：IP 或 node 名（沿用 `--nodes` 文件的行格式） |
| 受理 | hub 完成就绪核对后把该批纳入调度；受理的节点才可能被执行 |
| 跳过 | 某台没被受理（核对不通过或冷却拦下）；**不计入失败分母** |

## 1. 传输与鉴权（拍板）

| 项 | 决定 |
|---|---|
| 传输 | unix socket `~/.nodeferry/hub.sock`（路径取自 move 配置的 `socket`，hub 用同一份默认值），**gRPC over UDS**（HTTP/2） |
| 线格式 | protobuf；与 agent 那条线同一套编解码。JSON 仍只用于本地配置与 `--report`（[身份与协议契约](contract-identity-protocol.md) §1） |
| 加密 | **不做 TLS**。这条链路不出机器，两端是同一台机器上同一个 uid 的进程；引入证书只多一份要维护与轮换的凭据，而下面那条 uid 检查是内核对连接的断言，伪造不了 |
| 鉴权 | 对端 **uid == hub 进程的 uid**（Linux `SO_PEERCRED`，macOS `LOCAL_PEERCRED`）。不匹配即拒绝，日志记下对端 uid 与地址 |
| 权限位 | socket 文件 `0600`、所在目录 `0700`（同 uid 之外谁也连不上） |
| 启动自检 | socket 已存在且**能连上** → 拒绝启动（已有 hub 在跑，不抢）；连不上 → 视为残留，删除后重建 |
| 远程提交 | **不提供**。不做 TCP 转发，也不接受 socket 路径之外的目标；运维与 hub 同机（[CLI 契约](contract-cli-errors.md) §4） |
| 被拒时 | move 按"真实失败"退出（码 1），不是"未执行"——连不上才是码 4 |

**为什么鉴权不做成第二种凭据**：这里要回答的问题只有一个——"调用方是不是这台机器上能读 `hub.sock` 的那个 uid"。证书回答的是"对端是谁"，它更强，但**更强的那部分在这条链路上没有对象**：能连上 0600 的 socket 的进程，本来就已经是同一个 uid。真正的风险是"误把提交面暴露到网络上"，防它靠的是"不做远程入口"这一条，不是凭据。

## 2. RPC 一览

| RPC | 方向 | 说明 |
|---|---|---|
| `Submit` | move → hub | 提交一批；同步返回受理与跳过清单（§3） |
| `Status` | move → hub | 在线视图 + 批次进度；`batch_id` 为空 = 全部（§4） |
| `Watch` | move → hub（服务端流） | 订阅进度事件，用于进度展示（§5） |

**版本协商**：每个请求带 `client_version`（`VERSION` 的 `x.y.z`）与 `protocol_version`（`major.minor`，↔ proto 包名 `nodeferry.v1`）。hub 要求 **protocol major 一致**且**二进制版本相等**，不满足即拒绝并说明。

为什么这里不是 agent 那条线的"最低支持版本"规则：agent 有几百台、升级必须允许先后（[身份与协议契约](contract-identity-protocol.md) §3.1 的 hub 先行顺序）；而 move 与 hub **是同一个二进制、在同一台机器上**，不等就是有人把旧二进制拷来用了。宽松只会把这件事藏起来。

## 3. `Submit`：一次提交的语义

### 3.1 请求字段

| 字段 | 语义 |
|---|---|
| `batch_id` | 空 = hub 生成。调用方**只当它是不透明标识**，不得解析其结构 |
| `from_cluster` / `to_cluster` | 集群短名，取自注册表（冷却判据要读源集群的 `Node` 年龄） |
| `nodes` | 清单条目；去重、解析（IP 或 node 名 → 地址）由 hub 做 |
| `actions` | 动作子序列，按给定顺序执行；**空 = 流水线默认 `prep` / `cutover` / `join` / `verify`** |
| `concurrency` | 0 = 取 hub 配置默认；只改 B 段信号量宽度，不动 `prep` 的写入拍上限 |
| `force_cooling` | 一次性放行被冷却拦下的节点（方案 §3.4）；**只放宽冷却**，不绕过并发与熔断 |
| `client_version` / `protocol_version` | 见 §2 |

**为什么 `actions` 允许子集**：单动作排障（只跑 `facts`、连发两次 `prep` 验幂等、只跑 `reset`）与[验收 runbook](agent-acceptance-runbook.md) §1–§6 都要它。hub 只校验"都在白名单内"，**不替调用方推断前置动作**——窗口内只能向前，方向必须由调用方说清。`reset` **不在**默认流水线里（它不与某个目标集群绑定，[动作契约](contract-actions.md) §2.6）。

**单台 = 只有一台的批次**：没有 `--node` 这种第二入口（计划 §4 U4）。"能不能只对一台动手"由 `nodes` 的长度回答，护栏照常生效。

### 3.2 受理判据（就绪核对，工具做）

| # | 判据 | 不通过时 |
|---|---|---|
| 1 | 清单条目可解析且**唯一**（重复条目、解析不出地址） | 整批拒绝 |
| 2 | 该台的 agent **在线**（在线视图里心跳新鲜） | 整批拒绝 |
| 3 | agent 版本达标（hub 拒绝低于最低支持版本的 agent，见[身份与协议契约](contract-identity-protocol.md) §3.1） | 整批拒绝 |
| 4 | `machine-id` 与**预登记名单**一致、不在**拒绝名单**内 | 整批拒绝 |
| 5 | 冷却：该台在源集群的 `Node` 年龄 ≥ 冷却期，或调用方显式带 `force_cooling` | 该台记跳过 |
| 6 | 无另一个批次在跑（批次锁） | 整批拒绝 |

**任一节点不通过即整批拒绝**（`accepted = 0`，`skipped` 逐条给出原因），move 按"未执行"退出（码 3）。

为什么不是"能跑的先跑"：那会把一次提交变成部分执行，事后无法从退出码判断"这次到底动了几台"；而"未执行"的全部价值就在于**它什么都没做**（[CLI 契约](contract-cli-errors.md) §1 的纪律 2、3）。冷却是个例外——它是**按台**的准入（一台被拦不代表别的台也拦），所以它落在 `skipped` 里而不是整批拒绝。

### 3.3 受理之后

- hub 把清单条目**钉死为 `machine-id`**：B 段不再解析（[身份与协议契约](contract-identity-protocol.md) §2.1）。
- 动作下发走 agent 那条 `ActionChannel`（第一处契约面），`actionId` 由 hub 确定性派生（[动作契约](contract-actions.md) §1）。
- **审计**：每次 `Submit` 都留痕——批次 ID、方向、节点、受理/跳过、原因、调用方 uid 与对端地址；`force_cooling` 额外记下冷却判据的实测值（方案 §3.4）。只记决策，不做全量动作台账（计划 §6）。

## 4. `Status`：在线视图与批次进度

| 部分 | 内容 | 事实来源 |
|---|---|---|
| `nodes` | `machine-id`、预登记名单里的名字、对端地址、agent 版本、是否在线、最后心跳时间 | hub 内存里的在线视图（[身份与协议契约](contract-identity-protocol.md) §3.2，连续 3 次未收到即判离线） |
| `batches` | 批次状态与每台的节点进度、动作状态 | hub 内存里的批次运行态（**不落盘**：节点是唯一事实源，计划 §6） |

**`nodes` 是在线视图，不是节点健康**：心跳只表达"通道活着"；节点健不健康由 `facts` 与集群 API 判定（[身份与协议契约](contract-identity-protocol.md) §3.2）。`status` 的输出必须让这句话在字面上成立，不能把"在线"说成"正常"。

**动作状态复用 `ActionState`**（`agent.proto` 里的定义：`action_id` / `action` / `state` / `result` / `updated_at_unix`）：它就是 agent 本地进度账里的一行，hub 只是把它透出来，不另立一套字段——两套字段一定会长出两套语义。

## 5. `Watch`：进度流

- 服务端流：订阅后收到事件（谁、哪个动作、到了什么状态），批次进入终态后流关闭。
- 事件**不带结果体**：结果由 `Status` 查。反复推大 payload 只为了让终端滚动得好看，代价是每台每次都要序列化一遍。
- **断流不影响调度**：move 只是观察者，它退出、断线、被杀，批次照常跑完（这是"节点是唯一事实源"的直接推论）。

## 6. 与退出码的对应

| 码 | 情形 |
|---|---|
| 0 | 批次内全部节点成功（"已经是目标成员、本次只做验收"也记 0） |
| 1 | 真实失败：至少一台执行失败、鉴权被拒、配置/注册表非法 |
| 2 | 用法错误：参数、标志、清单文件写错 |
| 3 | **本次未执行**：就绪核对不通过（整批拒绝）、批次锁争用、冷却拦下且未带 `force_cooling` |
| 4 | 连不上 hub：socket 不存在、无人监听、连接被拒 |

数值与语义以 [CLI 契约](contract-cli-errors.md) §1 为准，本文只说明提交面在什么情况下返回哪一个。

## 7. 冻结后的变更规则

以下任一项变更，**必须同步更新本文与 `submit.proto`，并通知 U2 / U4**：

1. `Submit` / `Status` / `Watch` 的字段增删改；
2. 鉴权方式与权限位（任何放松都要重新评估"本机提交面"这条边界）；
3. §3.2 的受理判据与"整批拒绝"的语义；
4. `batch_id` 的可见性约定（调用方不得解析其结构）。
