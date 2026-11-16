# 契约：机器可读报告（`--report`）

> 本文是 [开发计划](dev-plan-by-boundary.md) §4 U5 的冻结物：`status --report` 与 `move --report` 打出来的 JSON。
> **已冻结**（2026-11-17；2026-11 增补生命周期报告 §4）。变更规则见 §5。
> 唯一事实源：`internal/cli/report.go`（结构体与 json tag）；本文是它的散文版本，`docscheck` 会逐字核对"代码里每个字段都写进了这里"（方向是单向的：契约里多写的词不追究，代码里新增而契约没写 = CI 失败）。
> 为什么需要它：读这份 JSON 的是告警与工单机器人，不是人。字段名一旦漂移，它们会**静默读到空值而毫无提示**——所以字段是冻过的。

## 0. 名词

| 名词 | 含义 |
|---|---|
| 报告 | 一次查询（`status --report`）或一次搬运（`move --report`）的机器可读快照 |
| 在线视图 | hub 内存里的连接与心跳；**在线只证通道活着，不代表节点健康** |
| 批次逐台结果 | 该批次里每台机器落在哪个状态、每个动作的结果与原因 |
| 受理阶段跳过 | 就绪核对或冷却在**任何动作之前**按台跳过的机器（它们不在批次逐台结果里） |

## 1. 顶层字段

| 字段 | 类型 | 含义 |
|---|---|---|
| `schema` | string | 格式版本，固定 `nodeferry.report/v1`；字段语义变化时改它，**不改字段名** |
| `kind` | string | 来源：`status`（只读查询）/ `move`（一次搬运）/ `hub-init` / `agent-install` / `agent-doctor` / `agent-upgrade` / `agent-uninstall` / `service`（生命周期操作）。**读报告的一方必须忽略不认识的 `kind`**（新命令只增不改） |
| `version` | string | 写报告的客户端版本 |
| `hubVersion` | string | hub 自报的版本（连不上 hub 时不会产生报告） |
| `generatedAt` | string | 生成时刻，RFC3339 |
| `nodes` | array | 在线视图（§2），没有节点时省略 |
| `batches` | array | 批次（§3）；`move` 报告里只有一个：本次这一批 |
| `operations` | array | 生命周期操作逐台留痕（§4）；非生命周期报告省略 |

## 2. `nodes[]`（在线视图 / 批次逐台结果共用）

| 字段 | 类型 | 含义 |
|---|---|---|
| `node` | string | 预登记名单里给人看的名字（未登记时为空） |
| `machineId` | string | machine-id（身份的唯一键） |
| `cluster` | string | 这台机器**现在**属于哪套集群（展示词，英文）：集群名 / `migrating A→B` / `unassigned` / `pending confirmation` / `unknown`；hub 没上报身份摘要时省略。**脚本请用 `membership` 分类，不要解析本字段的文字**（2026-11-18 起展示词由中文改为英文，见 CHANGELOG） |
| `membership` | string | 归属判定的机器可读取值：`assigned` / `incomplete` / `unassigned` / `unconfirmed` / `migrating` / `unknown`（与 `cluster` 同源，供脚本分类） |
| `movable` | string | hub 对「现在能不能搬」的三态结论：`yes` / `no` / `unknown`；本次查询没判定（`status`）时省略（机器值，始终英文） |
| `movableReason` | string | 可迁移结论的最短原因（`movable` 为 `yes` 时是「为什么能」） |
| `identityAt` | string | 身份摘要的采集时刻（RFC3339）；没上报摘要则省略 |
| `state` | string | 批次逐台状态：`pending` / `running` / `done` / `failed` / `skipped` / `unknown`；在线视图里为空 |
| `reason` | string | 非正常出口的原因（跳过 / 失败 / 未知）；成功时省略 |
| `actions` | array | 这台机器在本批次里逐个动作的状态（§2.1） |
| `online` | bool | 心跳是否新鲜；**不等于节点健康** |
| `lastHeartbeat` | string | 最后一次心跳时刻（RFC3339）；从没心跳过则省略（**不印 1970**） |
| `agentVersion` | string | 节点上报的 agent 版本 |
| `address` | string | 连接的对端地址 `host:port` |

### 2.1 `actions[]`

| 字段 | 类型 | 含义 |
|---|---|---|
| `action` | string | 动作名：`facts` / `prep` / `cutover` / `join` / `verify` / `reset`（契约名，不是枚举号） |
| `state` | string | 动作状态：`pending` / `running` / `succeeded` / `failed` / `unknown` |
| `updatedAt` | string | 节点落盘该状态的时刻（RFC3339）；未落盘则省略 |
| `reason` | string | 失败原因或结果文本；成功时省略 |

## 3. `batches[]`

| 字段 | 类型 | 含义 |
|---|---|---|
| `batchId` | string | 批次 id（`status --batch` 与 `move` 的汇总行都是它） |
| `from` | string | 源集群名（批次记录的方向） |
| `to` | string | 目标集群名 |
| `state` | string | `running` / `succeeded` / `failed` / `skipped`；结果未知时为 `unknown` |
| `accepted` | int | 受理（真正进入窗口）的节点数；被跳过的**不计入** |
| `skipped` | array | 受理阶段就跳过的机器与原因（`node` / `reason`） |
| `nodes` | array | 逐台结果（§2） |

**`reason` 是给人照做的那句话**：报告的价值不在计数，而在"哪几台没成、为什么"。跳过与失败都必须带原因（没有原因的失败等于让人去现场猜）。

## 4. `operations[]`（生命周期操作）

一次生命周期命令（`hub init` / `agent …` / `service …`）逐台一条记录。**与 `nodes[]` 分开**：那不是在线视图，而是
"谁在什么时候对哪台做了什么"的留痕（[设计稿](design-lifecycle-ssh.md) §7）；字段先冻在这里再写实现——
字段漂移是静默的，而 `docscheck` 只核对 `internal/cli/report.go` 一处。

| 字段 | 类型 | 含义 |
|---|---|---|
| `target` | string | 操作对象：节点地址或名字；`hub init` 时是本机 hostname |
| `machineId` | string | 目标机器的 machine-id；SSH 都没连上时省略 |
| `action` | string | `hub-init` / `install` / `upgrade` / `uninstall` / `doctor` / `service-status` / `service-restart` / `service-logs` |
| `result` | string | `done` / `failed` / `skipped` |
| `changed` | bool | 本次是否真的改动了东西；`false` = 已是最新（未改动），**幂等判据** |
| `reason` | string | 失败或跳过的原因；成功时省略 |
| `startedAt` | string | 开始时刻，RFC3339 |
| `finishedAt` | string | 结束时刻，RFC3339 |
| `operator` | string | 谁发起的：执行机上的 `用户@主机` |
| `backup` | string | 升级留下的旧二进制位置（如 `/root/.nodeferry/bin/nodeferry.bak`）；没升级时省略 |
| `steps` | array | 可选：本次实际跑到的步骤（`name` / `state` / `reason`），排障用 |

**失败也要写报告**：一台失败不影响其余台继续跑；退出码按[命令行契约](contract-cli-errors.md) §1 给（1 / 5），
明细全在 `operations[]` 里——"哪几台没成、为什么"与 `batches[].nodes[]` 是同一条纪律。

## 5. 变更规则

1. **字段只增不改**：新增字段必须同时写进本文（否则 `docscheck` 失败）；改名或改语义 = 改 `schema`，并当成一次破坏性变更通知读报告的一方。
2. **退出码与报告解耦**：写报告失败**不改变退出码**（一次成功的搬运不该因为盘写不进去而被报成失败——假红灯会引导人撤销一次本来就成功的搬迁）；反之报告也不会把失败写成成功。
3. **只有这一个出口**：`-` 走 stdout，其余当路径（目录不存在时按 `0700` 建好）；没给 `--report` 时是静默 no-op。
4. `--report -` 时人读输出**改走 stderr**（而不是沉默）：一次搬运要跑十几分钟，让人对着毫无输出的终端等，分不清"在搬"还是"卡住了"；进度进 stderr、报告进 stdout 也是 Unix 的常规分工。

## 6. 与旧报告契约的关系（历史）

旧报告（`internal/move/report.go` + `docs/ferry/contract.md`）随 SSH 执行链在 U5 一起删除：它的字段描述的是"执行机 SSH 到节点上做了几步"，而新架构里**节点才是唯一事实源**（它自己报告状态），执行机不再有"步骤"可言。新报告只描述 hub 的视图：批次、逐台、逐动作。
