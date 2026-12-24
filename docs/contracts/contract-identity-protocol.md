# 契约：身份与协议

> 本文定义身份、入网、线协议、端口与控制面客户端：节点凭什么被 hub 指挥、走什么线。变更规则见 §7。
> 分工：[动作契约](contract-actions.md) 定义节点做什么（动作白名单与参数/结果）。
> 冲突时以两份契约文档为准；[方案](../archive/plans/README.md) 与 [运行示例](../archive/plans/README.md) 只解释来历。

## 0. 名词

| 名词 | 含义 |
|---|---|
| hub | 执行机常驻进程，唯一决策者与调度者 |
| agent | 节点常驻进程，唯一执行者；与 hub 同一二进制、`agent` 子命令 |
| 动作 | 白名单内的六个（`facts` / `prep` / `cutover` / `join` / `verify` / `reset`），定义见[动作契约](contract-actions.md) |
| 入网 RPC | `enroll` / `renew`：**不占动作白名单**，不产生破坏性副作用 |
| `actionId` | 动作的幂等键，由 hub 生成（见 §3.3） |
| `machine-id` | 节点身份的锚点（见 §2.1），不是 Kubernetes 的 Node 名 |

## 1. 线格式与实现形态（拍板）

| 项 | 决定 |
|---|---|
| 传输 | TCP + TLS 1.3，**稳态双向 mTLS**：hub 出示服务端证书，agent 出示携带 `machine-id` 的客户端证书，双方互验。**入网首跳是唯一例外**（那时 agent 还没有证书，见 §2.2 与下文说明） |
| 线格式 | **gRPC + protobuf**。不自研帧格式（TLS 会话、长连接、超时、保活、流控都由成熟库承担） |
| 定义落点 | `proto/nodeferry/v1/*.proto`（`common` / `facts` / `actions` / `agent`）；**message 定义是参数/结果结构的唯一事实源**，生成物在 `internal/wire` 并入库（`make proto` 重新生成，CI 与构建都不需要 protoc） |
| 服务名 | `nodeferry.v1.NodeAgent` |
| 入站监听 | agent **不新增任何入站监听**；只有 hub 监听（§4） |
| move 提交面 | 本机 unix socket `~/.nodeferry/hub.sock`，鉴权用 `SO_PEERCRED`；**不提供远程提交入口**（协议见[本机提交面契约](contract-submit.md)） |

**与[动作契约](contract-actions.md) §1 的对应关系**（消除歧义）：那里的 `Envelope{ActionID, Action, Payload []byte}` 是 Go 侧的**语义速记**；上线时 `Payload` 就是该动作 args message 的 **protobuf 序列化体**，不是 JSON 文本。JSON 只用于本地配置与 `--report` 报告，不上线。

**RPC 一览**：

| RPC | 方向 | 幂等 | 白名单内 | 说明 |
|---|---|---|---|---|
| `Hello` | agent → hub（连接首帧） | — | 否 | 协议版本 + 二进制版本 + `machine-id`（§3.1） |
| `Heartbeat` | 双向 | — | 否 | 周期心跳，兼作在线视图来源（§3.2） |
| `Enroll` | agent → hub | 是（同一公钥重放返回同一结果；`already_enrolled` 置真，不报失败） | 否 | 首次入网，凭 enrollment token 换正式证书（§2.2） |
| `Renew` | agent → hub | 是（同一 CSR 重放返回同一证书） | 否 | 在已建立的 mTLS 上续期（§2.3） |
| `ActionChannel` | hub → agent 指令 / agent → hub 回执（一条双向流） | **是**（`actionId`） | 是 | 唯一能产生**破坏性**副作用的入口；`verify` 的可选 `PULL_IMAGES` 默认关闭（[动作契约](contract-actions.md) §2.5） |
| `ReportState` | agent → hub | 是（幂等覆盖） | 否 | 上报本地动作进度与结果，重连即报 |
| `ReportIdentity` | agent → hub | 是（按 `collected_at_unix` **单调**合并：旧摘要收到但不采纳） | 否 | 会话中途重新声明身份：身份被动作改写（`cutover` / `join` / `reset`）后在同一条连接上重报一次（§3.2） |

**RPC 的落地**：生成代码在 `internal/wire/agent_grpc.pb.go`（服务端接口 `wire.NodeAgentServer`）。**七个 RPC 全部由 hub 提供、agent 只调用**——这是「hub 是唯一监听方、agent 零入站」的直接后果（§1 入站监听行、§4 节点侧行）。

动作因此不再表现为「hub 调 agent 的 unary」，而是 **`ActionChannel` 一条双向流**：agent 拨入后开流，hub 在流上写动作帧、agent 在流上写回执帧（下行是参数、上行是结果，靠 `actionId` 一一对应）。语义一个字没改：回执必须自报 `actionId` 与动作名，对不上就丢弃（`GRPCChannel.Run` 里那条读循环负责这件事）。hub 侧用 `internal/contract.NewGRPCChannel(stream, batchID)` 把服务端流包成 `NodeChannel`；agent 侧用 `internal/contract.ServeActionChannel` 消费这条流。

> **设计约束**：双向流取代了「agent 作为 gRPC 服务端、hub 反向调用」的设计。agent 零入站，hub 与 agent 之间只有一条 agent 发起的连接，因此 agent 证书只签 ClientAuth。
>
> **入网首跳的 TLS 客户端认证**：agent 不带客户端证书，hub 侧用 `tls.VerifyClientCertIfGiven`。Enroll 之前的可达面一律由应用层校验（token + 预登记 machine-id + 对端 IP）。这样「没有证书」是显式可判的（`peer.AuthInfo` 里没有已校验链）；入网成功后 agent 重新拨一次连接，那一跳才是 §1 意义上的 mTLS。
>
> **身份摘要由节点自报**：agent 在连接建立时与身份改写后（`ReportIdentity`）声明身份；hub 按采集时刻单调合并；`facts` 回执里的身份也并入在线视图。采集时刻必须在协议与 `--report` / `nodes --why` 中可取，默认表格不展示它（取舍见 §3.2）。

`Heartbeat` 的实现形态是 **agent 发起的 unary 调用 + hub 应答**，不维护双向流状态：§3.2 的「连续 N 次未收到即判离线」仍然成立，应答只是给 agent 一个明确的在网信号。

## 2. 身份

### 2.1 锚点与唯一口径

| 项 | 决定 |
|---|---|
| 取值 | `/etc/machine-id`；文件缺失回退 DMI `product_uuid`（需 root）。**两者都取不到则 agent 拒绝启动**——不生成随机值，避免"一台机器两个身份" |
| 证书载体 | SAN 里的 `URI:nodeferry://node/<machine-id>` |
| 签发 | hub 在线签发；CA 私钥是执行机本地文件 `0600` |

**三处校验，各查各的**：

| 校验点 | 谁做 | 依据 | 不通过时 |
|---|---|---|---|
| 启动自检 | agent | 证书 SAN 里的 `machine-id` == 本机当下现值 | **拒绝启动**（连都不连），本地日志留痕 |
| 连接准入 | hub | SAN 的 `machine-id` 在**预登记名单**内、且不在拒绝名单内 | 拒绝连接（不进入任何动作） |
| 破坏性动作下发前 | hub | 对端 IP 与批次清单里该台**解析出的地址**一致，且 `machine-id` 等于就绪核对得到的该台值 | 按跳过处理并留痕 |

**清单条目怎么落到身份上（唯一解析点）**：批次清单的条目是「节点 IP 或 node 名」（[方案](../archive/plans/README.md)），而身份的权威键是 `machine-id`。解析只在**批次前的就绪核对**（A 段，节点尚在原集群）做一次：地址取清单里写的 IP，或从源集群 `Node` 对象的 address 解析；`machine-id` 取自该 agent 连接时的 `Hello`；随后与**预登记名单**核对，得到"这台 = 这个 `machine-id`"。**B 段不再解析**——所以清单写 node 名不会在窗口内变成"解析不出来"。

**两份名单的定位**：**预登记名单**是按 `machine-id` 索引的**权威名单**（hub 侧配置，既不是集群注册表的内容，也不是批次清单）；**拒绝名单**同样按 `machine-id` 索引，三处查同一份。**IP 校验只是"防串台"门禁，不承担身份**——身份由 `machine-id` 承担（理由见[归档方案](../archive/plans/README.md)）。名单具体落在哪个配置文件由配置 schema 定，本契约只定语义与键。

**唯一口径**：身份锚点是**预登记名单**——属于 hub 侧**配置**（不是集群注册表的内容），也不是 hub 的运行台账。`prep` 只把 `machine-id` 与预登记值核对一次并写日志，不因此产生任何事实源。

**为什么锚在集群之外**：B 段节点在两个集群里都没有有效身份（源集群记录已删、尚未 join），hub 仍要下发 `join`；绑 IP 可冒用，绑 Node 名随搬迁失效，绑集群 CA 违背"换集群不换身份"。

### 2.2 入网 `enroll`

1. 每台机器一枚 **enrollment token**：hub 为该 `machine-id` 生成的**长期凭据**，同一台机器可凭它重复入网（重装、换新密钥）。经 cloud-init / 平台 metadata 单独注入，**不放镜像**；token 文件同时携带 hub CA 证书（或指纹）作为**信任锚**。
2. agent 首次启动：校验信任锚（**禁止跳过**）→ 带 token 调 `Enroll`。这一跳**不带客户端证书**（agent 此刻还没有证书，也不自签一张临时的），hub 侧 `VerifyClientCertIfGiven` 放行；Enroll 之后 agent 用新证书**重新拨号**，此后所有 RPC 都在 mTLS 上。hub 必须把「没有已校验链」当成唯一允许 Enroll 的状态：除 Enroll 外的 RPC 在应用层直接拒绝。
3. hub 校验：token 与该 `machine-id` 的原件一致（常量时间比较）+ `machine-id` 在预登记名单内、不在拒绝名单内 + CSR 的 `machine-id` 与请求一致 + 对端 IP 在 `identity.allowedCIDRs` 内（配置了才校验）→ 签发客户端证书（有效期 **1 年**，对齐 kubeadm 叶子证书 8760h）。证书按 CSR 的公钥与 `machine-id` 签发；私钥由节点本地生成，不离开节点。
4. 同一把公钥再次入网（重试、重复执行）回报**同一张**证书；换了新密钥再入网（重装、丢私钥）签发新证书。两种情况都置 `already_enrolled`，**不报失败**。
   「已入网」必须是**可判定的信号**，不是错误文本：`EnrollResponse.already_enrolled` 为真时 agent 的落盘与校验与首次入网相同，随后重连，续期仍按 §2.3 的判据触发。否则 agent 只能靠猜错误文案，升级 hub 文案就断。

**实现口径**——上面四条在执行时逐条落到这些决定上：

| 问题 | 决定 | 为什么 |
|---|---|---|
| token 存哪、谁是台账 | hub 侧 `~/.nodeferry/enroll-tokens/<machine-id>.yaml` 是**原件**（0600，与节点侧 `enroll.yaml` 同格式），节点侧那份是投放出去的副本；"这份 token 被哪台机器用过"只在 hub **内存**里 | 只存一份可核对的凭据，就不存在两份台账对不上的问题；内存里的那张表丢了只是"同一份 token 可能再被用一次"，而它本来就只可能投向那一台机器 |
| 重放怎么判 | 按 **CSR 公钥指纹** 判：同一把公钥再来 = 重放（回报**同一张**证书，`already_enrolled=true`）；换了公钥 = 重装/丢私钥的恢复路径（签**新**证书，同样 `already_enrolled=true`） | 只看"token 用没用过"会把重装卡死；只看 machine-id 又会给两把不同的密钥签出同一张证书（TLS 握手用不了） |
| `Renew` 的身份从哪来 | 从**证书 SAN** 取（不信任请求里的 `machine_id`），且必须与请求里写的一致 | 请求字段是对端自报的，证书才是 hub 自己签的 |
| "对端 IP 在允许网段" | 可选门禁 `identity.allowedCIDRs`：留空 = 关着（启动时打 `WARN` 说清后果），填了就只受理列表内的 `Enroll` / `Renew` | 身份由 machine-id 承担，这道门禁只防"凭据被搬到别的网段的机器上"；默认开着会在首次部署时把合法的节点挡在门外，而那时最缺的正是"能入网"这条反馈 |
| 除 `Enroll` 外的 RPC 无证书怎么办 | 应用层直接拒绝（`Unauthenticated`），且拒的是**连接**而不是某个动作 | 与第 2 条同一件事，只是判在 RPC 边界上——判在动作里就会漏掉将来新增的 RPC |

**安全边界**：token 是 bearer 凭据，持有它与 `machine-id` 的一方即可为该机器签发证书。入网的防线由以下几处共同承担：

- 预登记名单与拒绝名单（§2.1）：未登记或已拒绝的 `machine-id` 连 token 都不校验；
- `identity.allowedCIDRs`（可选）：留空时门禁关闭，hub 启动时打 `WARN`；填写后只受理网段内的入网与续期；
- token 文件以 0600 写出，目录 0700（`TokenFile.Save`）。

**泄露处置**：

1. 把该 `machine-id` 加入拒绝名单并保存 `nodeferry.yaml`（§2.4）。hub 约 2 秒内热加载新名单，此后该节点的新 RPC（含下一次心跳、`Renew`、动作流与批次就绪核对）均会被拒；若需立刻切断已打开的动作流，仍可重启 hub；
2. 若该机器之后仍要入网：从拒绝名单移回预登记名单并保存 `nodeferry.yaml`（自动热加载）；再执行 `nodeferry hub token issue --force` 重签原件并投放新文件。旧 token 从此对入网无效，全程无需重启 hub。

### 2.3 续期 `renew`

- 触发：证书有效期用到约 **70%** 时自动续期（不靠人记，不靠短命换安全）。
- 在**已建立的 mTLS** 上提交 CSR；hub 校验 `machine-id` 与拒绝名单后签发。同一 CSR 重放返回同一证书（幂等）。

### 2.4 吊销与重新入网

| 项 | 决定 |
|---|---|
| 机制 | hub 侧**拒绝名单**（按 `machine-id`，落配置），替代 CRL。`identity.enrolled`、`identity.revoked`、`identity.allowedCIDRs` 与 `minAgentVersion` 由 hub 按 `nodeferry.yaml` 文件变更自动热加载（约 2 秒内生效；配置解析或校验失败时保留上一份有效快照并记 WARN） |
| 已建立的会话 | 准入在每个 RPC 与每条动作流开始时判定，热加载后该节点的下一次心跳、`Renew`、新建动作流与就绪核对都会被拒（`PermissionDenied`），agent 重连时按致命错误退出，不再退避重连；若需立刻中断已打开的长连接流，可重启 hub |
| 查同一份名单的三处 | 连接准入、`Renew`、批次前就绪核对 |
| 重新入网 | 与首次入网**同一条路径**；凭据来源可重复获取（平台 metadata / 配置管理），同一 token 可再次使用（§2.2） |
| 重装 | `machine-id` 变化 → 旧证书自然作废（拷到别的机器也失效）；需在预登记名单里换上新的值 |
| 退役 | 只登记一次，之后所有入口一律拒绝 |

### 2.5 别把两种 token 搞混

| | agent 身份凭据 | k8s bootstrap token |
|---|---|---|
| 是什么 | `enrollment` token → agent 客户端证书 | 加入集群用的 `bootstrap-token-<id>` Secret |
| 谁消费 | hub（本文 §2.2） | 目标集群 kubelet |
| 生命周期 | 长期 token（可重复入网）→ 1 年证书 + 自动续期 | 整批一次，TTL 覆盖整批 |
| 定义处 | 本文 | [动作契约](contract-actions.md) §2.4 `JoinSpec` |

## 3. 协议

### 3.1 版本协商

- 两个版本号各管各的：**协议版本**（protobuf/服务语义，`major.minor`）与**二进制版本**（`VERSION`）。
- `Hello` 同时携带两者；hub 的判定：

| 情况 | 处理 |
|---|---|
| 协议 major 不一致 | 拒绝连接（语义不同，无法降级兼容） |
| 二进制版本 < hub 的**最低支持版本** | 拒绝连接并明确提示升级（节点侧日志要能照抄） |
| 二进制版本 > hub 版本 | 拒绝连接（避免用新语义做旧决策） |
| 其余 | 放行；hub 记录版本，供就绪核对 |

- **最低支持版本的提升以"就绪核对全量达标"为前提**，不靠人记；不要求 500 台 agent 与执行机同时升级。**因此升级顺序固定为 hub 先行、agent 随后**——上表第 3 行意味着更新的 agent 会被旧 hub 拒绝，反之不然。

### 3.2 心跳与在线视图

- 周期心跳（默认 15s，可配）；hub 连续 **3 次**未收到即判离线，**据此维护在线视图（只在内存）**。
- agent 断连后指数退避重连：1s → 2s → … → 上限 30s，带抖动；重连成功先发 `ReportState` 补报本地进度。
- 心跳只表达"通道活着"，**不表达"节点健康"**——健康与否由事实（`facts`）与集群 API 判定。

**在线视图还带一份"这台现在算谁的"的身份摘要**。`Hello` 的 `identity` 字段带上一份**只读、极轻**的摘要（CA 指纹、`kubelet.conf` 在不在、客户端证书 CN、kubelet 是否在跑、代理 upstream、窗口凭据在不在、采集时刻），由 hub 与执行机上的注册表推出归属。四条纪律：

- **它是快照，不是健康状态**：摘要只在"节点自报"的时刻采集（`Hello` / 重连、身份被动作改写后的 `ReportIdentity`、`facts` 回执）。快照时刻（`collected_at_unix`）**必须可取**，但默认表格不展示它：
  - 归属快照可以合法地陈旧很久（稳定运行几天的节点，采集于几天前完全正常）。用时间阈值提示"可能过期"只会制造每天都在的噪声，工程师很快就会忽略它；
  - 因此默认表与"说明"列**只在归属本身不可信时**给出原因（未知 / 身份不齐 / 搬家中 / 归属存疑，即各自的判据），不依赖时间；
  - 采集时刻只在 `nodeferry nodes --why`（"摘要采集于 12:03:41"）与 `--report` 的 JSON 里给出，需要核对时才看；
  - 取舍：默认视图里没有"快照有多旧"的时间信号，这是有意的。归属停在搬之前、表上无提示的情形由"归属存疑"判据与 `cutover`/`join` 后的重报兜底，而不是靠一列时间。
- **改了就重新声明**：身份会在动作里被改写（`cutover` 清身份 / `join` 装新身份 / `reset` 清场），而一条常驻连接可以跨越很多次搬运。agent 因此在**会改身份的动作执行完之后**（成功与失败都算：cutover 停在半路时身份同样已经变了）用 `ReportIdentity` 在同一条连接上重报一次；hub 按 `collected_at_unix` **单调合并**——旧摘要一律不采纳，并如实回 `accepted=false`（乱序与重试都会送来旧摘要，"旧盖新"正是这次要修的病）。
  - 不采用**周期性重采**：心跳只表达"通道活着"，让它顺带改变归属会把两件事混成一件。
  - 不采用**搬完强制重连**：断开会把动作流一起废掉，而搬运中途断流会让后续动作发不下去。
- **采集失败不阻断连接**：采不到就不带这个字段（展示为"未知"）。把"看不到归属"升级成"节点连不上"，等于让排障工具自己变成故障源。
- **不参与准入**：准入只看 `machine-id` 与证书（§2.1）。让自报的身份影响准入，等于给节点开了一条"自己声明自己属于谁"的路。

**归属的词表只有一份**（`internal/contract/membership.go`）：`assigned`（是某套集群的完整成员）/ `incomplete`（身份不齐，join 半途）/ `unassigned`（没有集群身份）/ `unconfirmed`（带着身份但 CA 不在注册表里，需人工确认）/ `migrating`（在不可逆窗口内，或身份与流量指向不一致）/ `unknown`（没上报摘要）。展示层只许用这几个词（人读侧是 `未接入` / `待人工确认` / `搬家中 A→B` / `未知`），**不许另造词**。

**判定与展示的分工**：归属由 hub 判定（`DeriveMembership` 是纯函数，判据与[定位契约](contract-actions.md)的 `Locate` 落在同一组量上：完整身份、认不出的 CA、代理 upstream 集合完全一致），并通过 `Status` 的字段原样交给调用方；命令行**不自己读注册表再推一遍**——两个命令各推一遍，就会出现"同一台机器在两条命令里说法不同"。

### 3.3 `actionId` 幂等

| 项 | 决定 |
|---|---|
| 生成 | hub 生成，确定性派生：`批次ID / 节点 / 动作`（同一动作重发必得同一个 ID） |
| agent 侧 | 已受理的 `actionId` 与其结果落**本地进度文件**；重复到达只回上次结果，**不重复执行** |
| 顺序 | 结果**先落盘、后回执**；落盘失败不能回执成功 |
| 有效期 | 本地进度保留到该节点进入稳定态（`joined` 或 `reset` 完成）或收到下一个批次的动作；不做长期台账 |

**幂等由谁承担**：`actionId` 只在 hub 的**同一生命周期内**去重。hub 重启后批次需重提交、`actionId` 随之变化（生成规则见上），此时"重复执行无副作用"由 **agent 的本地事实（方向性幂等）**保证——`actionId` 不是跨重启的台账，也不该被当台账用。

### 3.4 单节点并发约束

**同一节点同一时刻最多一个破坏性动作**（`cutover` / `join` / `reset`）；只读动作（`facts` / `verify`）可与之并行，但**同一节点不做两个 `facts`**（无意义且放大负载）。

### 3.5 断连语义

| 时刻 | 现象 | 后果 |
|---|---|---|
| 平时（无批次） | agent 连不上 hub | 退避重连 + 本地日志；agent 不是 kubelet 的依赖，节点业务不受影响 |
| 提交任务时 hub 未监听 | `move` 连不上 unix socket | **快速失败**，不进入任何破坏性步骤；该退出码单列，不与"节点失败"共用（见[命令行与退出码契约](contract-cli-errors.md)） |
| 批次已排定、节点连不上 | 该节点未收到任何动作 | 整批报"未执行"（跳过），**结果是"没跑"而不是"搬坏一半"** |
| 动作已下发、随后断连 | agent 已受理 | **跑到收尾**并把过程与结果落盘，重连后补报；已越过不可逆点就向前做完 `join`，不回退 |
| hub 下发后超时 | 结果未知 | **只记"未知"，不盲目重发**；靠重连对账收口 |
| hub 重启 | 批次清单只在内存 | 需重提交批次；已完成的节点按 agent 上报的本地进度识别并跳过；重提交幂等 |
| hub 崩在 `cutover` 之后、删源记录之前 | 源集群留有 NotReady 的 Node | **可补做**：agent 的 `cutover` 已闭环（不阻塞 join），hub 重连后按本地进度补删（见[动作契约](contract-actions.md) §2.3）；孤儿记录由断连对账清理 |

### 3.6 明确不做（防止过度设计）

- 不做全量动作台账；hub 不持久化批次运行态（**节点是唯一事实源**）。
- 不做 CRL / OCSP（吊销由服务端名单承担）。
- 不做跨进程共享日志文件：调用链靠 `actionId` 串。

## 4. 端口与可达性

| 项 | 决定 |
|---|---|
| 默认端口 | **27443**（可配）；非特权、避开 NodePort 30000–32767 与临时端口段 32768–60999、避开 Kubernetes 固定端口；IANA 27443–27503 为 Unassigned（选型论证见[方案](../archive/plans/README.md)） |
| 绑定 | hub 绑定**节点可达的具体 IP**（非 `0.0.0.0`）；防火墙只放行节点网段 |
| 启动自检 | 端口非法（区间/越界）或已被占用 → **快速失败**并提示占用进程；不静默换端口 |
| 出站可达性验证 | 节点 `gpu-b2` → 执行机 `192.0.2.10:27443`：节点侧 `nc` 退出码 0，执行机侧收到 `probe` 载荷 |
| 节点侧 | 不开任何入站端口（新增监听数为 0，`ss -lntp` 可核对） |

## 5. 控制面客户端

### 5.1 构造形态

- 直接用**登记 kubeconfig 的原样 server** 建客户端，**不改写 server**。
- 验证：执行机 `exec-01` 对 maas `192.0.2.10:6443`、mlops `192.0.2.23:6443` 均 HTTP 200，且 `kubectl version` 退出码 0。
- 加载时用**注册表 CA 指纹**核对一次：不符即失败，**不降级**（防"取错集群"）。
- 每集群一个 client-go 客户端，QPS/Burst 由 hub 的限速配置统一给；hub 内不复用源/目标客户端。

### 5.2 登记 kubeconfig 的落点（已定）

| 项 | 决定 |
|---|---|
| 路径约定 | `~/.nodeferry/kubeconfig/<集群名>.conf`（与 `~/.nodeferry/nodeferry.yaml` 同级同风格） |
| 配置里记什么 | 集群名 + 约定路径；**不复刻 kubeconfig 内容**，不把 CA/凭据抄进 `nodeferry.yaml` |
| 谁负责落盘 | 现有的 `nodeferry config init <kubeconfig>...` 仍是**唯一入口**：校验 CA 指纹、推导集群短名、写注册表，并把文件落到上述约定路径 |
| hub 侧 | 只按集群名找文件，**不再要求传路径** |
| 命名冲突 | 沿用 `internal/setup` 现有规则（剥 `.conf`/`.kubeconfig`/… 扩展名；`admin`/`config`/`kubeconfig` 属通用名不可用则按路径推导，仍冲突则加序号） |

## 6. 与其它文档、其它单元的关系

- 动作与参数/结果 → [动作契约](contract-actions.md)（本文不重复）。
- [方案](../archive/plans/README.md) / §3.3 / §9.2、[运行示例](../archive/plans/README.md) / §9 只解释来历；与本文冲突处以本文为准

## 7. 变更规则

以下任一项变更，**必须同步更新本文，并同步修改 hub 与 agent 的实现与测试**：

1. 身份锚点取值、SAN 格式、三处校验的依据；
2. `enroll` / `renew` 的校验项——**任何放松都要重新评估"窗口内只能向前"**；
3. `actionId` 的派生规则与幂等语义；
4. 线格式（gRPC + protobuf）与默认端口；
5. 版本协商规则，尤其"最低支持版本"的提升条件。
