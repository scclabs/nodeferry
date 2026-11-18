# 开发计划：nodeferry C/S 重构

> **本文件是本项目唯一的开发计划来源。** 排期、范围、完成标准以本文为准。
> 配套：[方案](no-ssh-agent-gpu-batch.md)（为什么这么设计）、[运行示例](no-ssh-agent-gpu-batch-workflow.md)（做完怎么运转）。
> 契约：[动作白名单与参数/结果](../../contracts/contract-actions.md)、[身份与协议](../../contracts/contract-identity-protocol.md)（U1 的冻结物）、[命令行与退出码](../../contracts/contract-cli-errors.md)（U0 的冻结物）、[本机提交面](../../contracts/contract-submit.md)（U2/U4 的冻结物）；实现以这四份为准。

## 1. 这次重构是什么

**不是改造旧代码，是全新开发。** 旧代码只当逻辑参考（算法、判据、真机踩过的坑），不作为资产继承。

**架构从"单执行端"变为 C/S**：

```
旧：执行机（决策 + 执行 + 调度 全在一个进程）+ SSH 直连节点
新：hub（常驻，唯一决策者与调度者） ← mTLS 长连接 → agent（节点常驻，唯一执行者）
     move（薄客户端，经 unix socket 提交任务）
```

核心不是"多了两个进程"，而是**把决策与执行分开**：hub 决定"该不该、什么时候、对谁"，agent 负责"在节点上做，并保证做到收尾"。旧代码里这两件事混在一起，是本次重构要消灭的根源问题。

**已实测、作为设计依据的基线**（2026-11-13 真机，v0.6.1，2 台 8×GPU 节点）：不可逆窗口 W = 19.0s / 19.9s；单台端到端 45.2s / 43.8s；分段 verify 占 16–18s。
判据 `500 ÷ C × W ≤ 600 秒`：C=50 → 200s（余量 3×）；C=10（SSH 安全上限）→ 1000s（不达标）。
**结论：10 分钟不是风险点，SSH 扇出才是。** 重构的价值在解瓶颈，不在挤时间。

## 2. 唯一的正确性约束

**与不可逆窗口相关的破坏性动作只有两个，且相邻**：`cutover` 打开不可逆窗口，`join` 关上它。窗口内节点两边都不属于（limbo）。
另有一个破坏性动作 `reset`（"变干净"），但它不参与窗口、不与某个目标集群绑定，故不计入本条（分界见[动作契约](../../contracts/contract-actions.md) §2.6）。`prep` 会改节点（写运行时与 containerd 配置、**重启 containerd**）但可重复、可回退，同样不属于破坏性动作——**它不是只读动作**，A 段的并发语义见 §4 U2 与[动作契约](../../contracts/contract-actions.md) §2.2。

这条约束推出全部设计：

- 窗口**开启时**要用的东西必须已在本机：运行时配置随 `prep` 下发，join token 随 `cutover` 下发、窗口内落 0600 本地文件（见[动作契约](../../contracts/contract-actions.md) §3）——**不是"窗口开启前在 `prep` 就位"**；
- 窗口一旦开启，**只能向前做完，不能回退**（回退需重建已删除的身份，代价更高）；
- agent 不可用没有"半途退出"这个选项：`Restart=always`，崩溃后读本地事实继续。

## 3. 划分原则

| 原则 | 含义 |
|---|---|
| 按功能边界切，不按时间切 | 每块都有可独立验收的完成态，不存在"半拉子阶段" |
| 一份实现 | 同一件事只有一个所有者。旧代码里"Go 侧下发 containerd 配置"与"节点脚本从控制面拉"就是典型的双实现，必须消灭 |
| 决策与执行分离 | hub 不碰节点本地事实之外的判断；agent 不做集群级决策 |
| 节点是唯一事实源 | hub 不持久化动作台账；新增任何状态前先问"能否由节点本地事实推出" |
| 不兼容旧 SSH、不保留双轨 | 测试阶段直接替换，不写新旧对照 |

## 4. 开发单元

> **完成度总表与已知缺口见 §11**——下面各单元的"落进展"记的是**做了什么**，§11 记的是**还差什么**（S 阶段状态、四处已知缺口、三段未跑验收）。

### U0 公共基础

| 项 | 内容 |
|---|---|
| 拥有 | 配置加载与校验 · 结构化日志 · 错误码与退出码契约 · 超时/退避 · 版本与最低支持版本 · 证书与密钥工具 · CLI 骨架（`config` / `version` / `status`）与配置、kubeconfig 的落盘（见[身份与协议契约](../../contracts/contract-identity-protocol.md) §5.2） |
| 完成态 | 三个角色各读自己的配置子集且可单测；退出码契约固定；日志格式统一 |
| 依赖 | 无 —— **可立即开工** |

**U0 进度**：完成态三项（三个角色各读自己的配置子集且可单测 / 退出码契约固定 / 日志格式统一）**均已收口**（2026-11-14），结论落在 [U0 契约](../../contracts/contract-cli-errors.md)：角色 schema、默认值与严格解析落 `internal/rolecfg`（一套 schema 按角色取子集，跨角色的键启动即失败）；退出码与错误分类落 `internal/exitcode`（新增槽位 4 = 「连不上 hub」，与「节点执行失败」分开）；退避落 `internal/backoff`；二进制与协议版本落 `internal/version`（取代旧的 `internal/cli` 版本变量）；证书、`machine-id` 与入网 token 落 `internal/identity`；CLI 骨架为 `version` / `config init`（含 `hub.yaml` 与 `~/.nodeferry/kubeconfig/<集群名>.conf` 落地）/ `config check` / `status` / `ca init`。

### U1 契约层（唯一的并行前提）

| 项 | 内容 |
|---|---|
| 拥有 | `NodeChannel` 抽象与值类型 · 动作白名单与参数/结果结构体 · hub↔agent 协议 · 身份与入网/续期 · 信任锚 · 幂等与重连对账语义 |
| 完成态 | 接口冻结 + 契约测试 + 两个可替换实现（真 / 假） |
| 依赖 | U0 |

**必须先冻结的六项**（不冻结，U2 与 U3 并行必然漂移）——冻结结论落在两份契约里，不另立第三处：

1. 动作白名单与每个动作的参数/结果结构体 → ✅ [动作契约](../../contracts/contract-actions.md)（2026-11-13 冻结）
2. 身份：`machine-id` 绑定、入网（enrollment token）、续期、吊销名单 → ✅ [身份与协议契约](../../contracts/contract-identity-protocol.md) §2
3. 协议：版本协商、心跳、`actionId` 幂等键、断连语义（超时只记"未知"，靠重连对账收口）→ ✅ [身份与协议契约](../../contracts/contract-identity-protocol.md) §3
4. 端口与可达性（默认 27443）——**已实测通过**（见 §8 第 1 项），定稿在 [身份与协议契约](../../contracts/contract-identity-protocol.md) §4
5. 控制面客户端的构造形态：**已实测确定**——执行机可用登记 kubeconfig 的原样 server 直连两个集群（见 §8 第 3 项），因此不需要旧代码里"读 admin.conf + 把 server 改写成直连 IP"那一步；加载时用注册表 CA 指纹核对一次即可 → [身份与协议契约](../../contracts/contract-identity-protocol.md) §5
6. **登记 kubeconfig 的落点**：`~/.nodeferry/kubeconfig/<集群名>.conf`（与 `~/.nodeferry/config.yaml` 同级同风格）；配置里只记集群名与路径约定，不复刻 kubeconfig 内容 → [身份与协议契约](../../contracts/contract-identity-protocol.md) §5.2

**U1 进度**：六项冻结与完成态三项（接口冻结 / 契约测试 / 真·假两个实现）**均已收口**（2026-11-13）：线格式落 `proto/nodeferry/v1/*.proto`（生成物 `internal/wire` 入库，`make proto` 重生成），值类型与 `NodeChannel` / `Locate` 落 `internal/contract`，同一套契约用例同时跑真实现（`GRPCChannel`，gRPC over bufconn）与假实现（`FakeChannel`），另有反射断言把契约里的 Go 速记与生成类型钉成一一对应。契约里凡与[方案](no-ssh-agent-gpu-batch.md) §3.3 冲突的签名与线格式，一律以契约文档为准（方案已同步修订）。

**U1 契约修订（2026-11-16，U3 开工前）**：冻结物内部有一处自相矛盾——「agent 不新增任何入站监听」（身份契约 §1/§4，且 agent 证书只签 ClientAuth）与「U3 在 agent 侧实现 `NodeAgentServer`、U2 经 `GRPCChannel` 调 `RunAction`」不能同时成立。裁定结果：**动作改走 `ActionChannel` 一条双向流**（agent 拨入、hub 提供服务），六个 RPC 全部由 hub 提供、agent 只调用。同批补齐三处「文档承诺了、线格式里没有」的口子：`Envelope.Error`（单个动作失败不再表现为断流）、`VerifyArgs.PullImages`（默认关闭）、`EnrollResponse.already_enrolled`（「已入网，改走 Renew」必须可判定）。`internal/contract` 相应新增 `ActionState` 领域类型与 `ErrChannelClosed`/`ActionFailedError` 两个可判定的错误面。U2/U3 据此同步，不再有第二份口径。

### U2 hub

| 项 | 内容 |
|---|---|
| 拥有 | **协议与身份服务端**（mTLS 监听 · `NodeAgentServer` 七个 RPC〔2026-11-15 起含 `ReportIdentity`，见[身份契约](../../contracts/contract-identity-protocol.md) §3.2〕 · 版本协商 · 连接准入 · 入网/续期的在线签发与 token 消费）· 批次与流水线 · 并发 · 熔断 · 冷却 · 锁 · 限速 · 就绪核对 · 异步验收 · 在线视图与心跳 · 决策类审计 · 断连对账（含源集群孤儿记录的补删）· hub 侧只读查询接口（供 `status`）与提交面服务端（供 `move`，协议见[本机提交面契约](../../contracts/contract-submit.md)） |
| 完成态 | 在 fake agent 下跑通完整批次，含并发/熔断/冷却的确定性用例 |
| 依赖 | U1 |

**护栏只有一份，且只在 hub 内实现。** 新护栏默认先找无状态解（先例：`flock` 自动释放、冷却取 `Node` 年龄而非记账），找不到的必须写明"这份状态丢了会怎样"。

**"拥有"一栏的修订（2026-11-17）**：原先只列调度类能力，于是**服务端与身份面没有所有者**——[身份与协议契约](../../contracts/contract-identity-protocol.md) §1 规定六个 RPC 全部由 hub 提供、§2.2 规定 hub 在线签发入网证书，而 U0 只做"证书与密钥**工具**"、U2 只列了调度。缝里的东西按 §3 的"一份实现"原则必须落到明确的一格，故补进 U2。

**U2 分两片交付（2026-11-17 定）**——分界按"能不能解锁别的单元"，不按技术分层：

| 片 | 内容 | 出口条件 |
|---|---|---|
| 切片1 最小可下发 | hub 常驻进程与 mTLS 监听（启动自检端口合法性与占用）· 六个 RPC 的**服务端**（`Hello` 版本协商 / `Heartbeat` / `Enroll` / `Renew` / `ActionChannel` / `ReportState`）· 连接准入（`rolecfg.Identity.CanAccept`）· 入网在线签发与 enrollment token 签发 · 在线视图 · 提交面服务端与单动作下发 | [验收 runbook](../../acceptance/agent-runbook.md) §0 全过，且 `facts` 能经提交面下发到一台真机并取回结果（**其余五个动作的参数装配属切片2**，理由见下一条） |
| 切片2 批次与护栏 | 就绪核对（清单 → 地址 + `machine-id`）· `Locate` 决策接线 · 并发（`prep` / `cutover` 两个信号量）· 熔断 · 冷却 · 限速 · 异步验收 · 断连对账 · 决策类审计 · 只读 Pod 现取运行时配置 · bootstrap token API 化 | fake agent 下跑通完整批次（含并发/熔断/冷却的确定性用例） |
**为什么必须切成两片**：U3 的真机验收卡在切片1，而切片2 的护栏参数只有真机数字才能调；把两者绑成一坨，等于让"能下发"这件事被护栏的实现细节拖住。

**出口条件的一处修订（2026-11-17，切片1 实现期间）**：原写"六个动作各能下发一次"，但六个动作里只有 `facts` 不带参数——`prep`/`cutover`/`join`/`verify` 的参数要**读集群、现取控制面配置、生成 bootstrap token**，那正是切片2 的内容。若把"六动作都能下发"当切片1 的出口，切片1 就再也离不开切片2，分片等于没分。裁定：**切片1 的出口 = runbook §0 全过 + `facts` 经提交面下发到真机并取回结果**（这已经把"能下发"这条链路证完）；逐动作验证（runbook §1–§6）随切片2 的参数装配走。hub 对还不能装配参数的动作**返回明确原因、且不派发**——不回退成"发一个空参数让节点去报参数错误"，那会把 hub 的能力缺口伪装成节点的拒绝。

**落进展（2026-11-17，U2 切片1）**：`internal/hub` 落地为一个包（`doc.go` 边界声明 · `server.go` 生命周期与监听 · `admission.go` 连接准入 · `session.go` 在线视图 · `enroll.go` 入网/续期在线签发 · `actionchannel.go` 六个 RPC · `batch.go` 批次与流水线 · `submit.go` 提交面服务端 · `run.go` 批次驱动与进程启动 · `submitcreds.go` 与 `peercred_{linux,darwin,other}.go` 提交面 uid 鉴权 · `submitclient.go` 提交面客户端）。四处口径按契约收口：① 版本协商比的是**二进制版本**（`version.Version`）与协议 major，不是 `version.String()`（后者带 commit/平台后缀，拿它比会永远不等）；② 提交面鉴权取**内核**给的对端 uid（`SO_PEERCRED` / `LOCAL_PEERCRED`），没有实现的平台**拒绝启动**而不是降级成"只看文件权限"；③ 批次锁争用时已登记的批次会被撤掉（`batches.discard`），否则 `status` 会永远显示一个从没跑过、也永远不会跑的 running；④ 仅存的入网凭据是 hub 侧那份原件（`enroll-tokens/<machine-id>.yaml`），没有第二份 token 台账。切片1 的批次循环**串行**执行（`concurrency > 1` 时告警，信号量属切片2），一台失败即停这台、其余继续，批次结论按台累计。

**落进展（2026-11-17，U2 切片2 第一批：并发、冷却、清单解析）**：

- **并发**：`internal/hub/semaphore.go`（许可池）+ `batch.window`（**每批次**的窗口宽度）+ `prepSem`（全局写入拍）。宽度在**受理时**定下：`resolveConcurrency` 让请求只能**收窄**（`0` = 取 `limits.cutoverConcurrency`，超过上限按上限执行并告警）——配置里那个数是运维按规模算出来的上限，不该被最后一刻的命令行顶掉。`cutover` 取窗口许可、`join` 结束（成功或失败都）归还：切在 `cutover` 之后等于宽一倍，永不归还则一台卡住锁死整批。批次改为**每台一个 goroutine、节点内严格按动作顺序**。
- **冷却**：判据是**源集群里那个 `Node` 对象的年龄**（`creationTimestamp`），不需要任何记账——刚搬来的节点在源集群里就是新的。落在 `skipped`（按台）而不是整批拒绝；带 `force_cooling` 时放行但把**实测年龄**写进审计与批次说明（契约 §3.3）。两处细化见[提交面契约](../../contracts/contract-submit.md) §3.2 的日期注。
- **清单解析**（契约 §2.1 的"唯一解析点"）：`machine-id` / 预登记名字 / IP / node 名四种写法收在 `lookupEntry`；后两种先落在某个**已拨入**的会话上，`machine-id` 仍是身份（IP 只是入口，撞车不会搬错机器）。node 名要读源集群的 `Node` 地址，因此新增按集群名取客户端（`internal/hub/clusterclient.go`，走 `kubeconfigDir` 的约定、只读不 SSH），并给 `cluster.Options` 加了 `Context`——**按注册表里的集群名选 context**，不依赖 kubeconfig 的 `current-context`（一份多集群 kubeconfig 会被复制成每集群一份，依赖它就等于让"动作打到哪个集群"由源文件决定）。名字对不上时有一条窄回退：**文件里只有一个 context 就用它**（集群短名是从文件路径推导的，context 名却与路径无关——kubeadm 的 `kubernetes-admin@cluster.local` 永远对不上 `maas`；只有一个 context 时这个文件不可能是别的集群的）；多个 context 仍然报错，并让人去 `kubectl config rename-context`。
- 判据读不到时的口径统一为"**按台跳过**"：`facts` 与只读路径不因缺 kubeconfig 而不可用（那是把护栏做成了路障）。

**落进展（2026-11-17，U2 切片2 第二批：参数装配、窗口凭据、熔断、限速）**：

- **六个动作的参数都能装了**（`internal/hub/args.go` 纯函数、`args_cluster.go` 注册表 + 凭据、`runtimeconfig.go` 现取运行时配置）：`facts` 无参；`prep` 现取目标集群控制面的运行时配置（只读 Pod，每批次每集群一次）；`cutover` 带注册表里的目标集群引用（含全部控制面）、源集群 `apiServer` 作 `OldCP`、现场签发的 `JoinSpec`；`join` 在同批次有 `cutover` 时**留空**（凭据已在节点本地 0600 文件里）；`verify` 只带期望值且 API 入口恒为 `localhost:6443`；`reset` 按节点本地事实全清并留 Warn。**装配不出来就返回错误、不派发**——绝不发一个空参数让节点去报"参数类型不对"。
- **引导 token API 化**（`internal/cluster/bootstrap.go`）：不再 SSH 到控制面跑 `kubeadm token create`，改为写 `bootstrap.kubernetes.io/token` Secret；TTL 2 小时；`--discovery-token-ca-cert-hash` 由注册表里的 CA 指纹直接换算（同一个 sha256，少读一次集群）；**整批一张、批次结束前回收**。
- **熔断**（`internal/hub/breaker.go`）：按台计**连续** B 段失败，连续 2 台即暂停放行新节点进窗口；已在窗口内的照常收尾；跳过**不加计数也不清零**，B 段成功清零。被拦下的机器记 `skipped`（不是失败）且**不产生动作记录**。新增批次结束态 `skipped`（全部没轮到）。
- **限速**（`limits.apiQPS` / `apiBurst` → `cluster.Options`，默认 50/100）：client-go 默认的 QPS 5 会让 50 台的批次"看起来卡住"，而不限速又会把 apiserver 的队列顶满、连带拖慢**已经进入窗口**的节点；`burst < qps` 在配置校验里直接判为写反（集群客户端那一层只是对齐，不让一个数值组合把客户端变得不可用）。
- **修了一处并发实现错误**：窗口许可原本在 `cutover` 结束后就归还了，等于"不可逆窗口同时开着的台数"是并发数的两倍；现在许可是**跨动作**持有的（进入 B 段取、join 结束或失败才还），并且熔断判在"拿到许可之后、装配参数之前"。
- **CLI 的入口跟上**：`hub dispatch` 支持多台（`--node` 可重复 / `--nodes a,b`）、动作序列（`--actions prep,cutover,join,verify`，两个都不给 = 默认流水线）、`--concurrency`、`--force-cooling`、`--wait`（按 `Status` 轮询到批次结束）。

**落进展（2026-11-17，U2 切片2 第三批：决策拍）**：含窗口动作的批次在开窗口之前先跑一拍决策（`internal/hub/decide.go`）——采事实（`facts` 只读，与序列里的 `facts` 共用同一个动作 ID，进度里只有一条）→ 门禁（`gate.Fails`，不合格即失败并列出全部问题，此时现场没有任何东西被改动）→ 定位（`contract.Locate`，hub 与 agent 调的是同一个纯函数）。定位结论会**裁剪动作序列**：已是目标集群成员的机器不再 `prep`/`cutover`/`join`（重开窗口等于把好机器拆了重建）、上次中断在窗口内的机器跳过 `cutover` 直接 `join`、判不了的机器整台跳过并留痕；裁掉的动作不进进度，日志里留一条决策审计（路径、下一步、裁剪、理由）。只读批次不做这一拍。

**落进展（2026-11-17，U2 切片2 第四批：断连对账 · 验收不占窗口）**：`ReportState` 的补报不再只进在线视图，而是**对账批次进度**（`internal/hub/reconcile.go`）——补报覆盖 hub 的 `unknown`（节点是"它自己动没动手"的权威）、两侧终态不一致时以节点为准并 Warn（那是一条要查的线索）、对不上任何记录的补报计入日志的"孤儿"而不是报错。窗口许可改为 **`join` 成功即归还**（不再等整条流水线跑完）：后面的 `verify` 是只读的，让它占着许可只会把"同时开着的窗口数"拖长。

**落进展（2026-11-17，U5 第四批：文档收敛，U5 完成）**：`docs/ferry/`（0.4.0 冻结的上层协调器 PRD/核对/计划/契约/架构提案六份文档）与 `docs/how-it-works.svg`（旧的 5 步 SSH 流程图）删除——它们的输出契约已被 `docs/contracts/contract-report.md` 取代，其余内容描述的是已被替换掉的形态。`docs/design.md`（分层、一个决策者与决策拍、动作裁剪、不变量 I1–I5、失败恢复表、hub 侧护栏一览）、`docs/requirements.md`（A/B/C/D 按 `internal/gate` 的实际判据重写，E/F 换成"提交面 + 集群侧前提"，G 记录目标集群版本判据这个缺口）、`docs/runbook.md`（部署三角色、CA 与入网、systemd、提交与观察、失败处理、hub 重启与 agent 掉线语义）按 hub/agent 形态重写；`docs/verification.md`（现 `docs/archive/verification.md`）标注为**历史测量记录**（只有"约 40 秒/台"这个身份平移本身的量级仍然可用，当前验收走 `agent-acceptance-runbook.md`）；`examples/nodeferry.yaml`、CHANGELOG 与 research 文档里的链接一并收敛。

**U5 完成判据核对**：源码面（`internal/move`/`internal/sshx`/`cluster.FromControlPlane`/`nodefacts` 的 SSH 采集路径/CLI 的 `--ssh-user` 与 `App.SSH()` 全删）、配置面（`ssh:` 一节与 4 个 `NODEFERRY_SSH_*` 环境变量删除，残留键被未知键拒绝）、脚本面（`deploy/scheduled-ferry/` 与内嵌节点脚本删除）、文档面（README/design/requirements/runbook 重写，ferry 主题区删除）四处核对通过：全仓 `ssh` 只剩三类合法出现——运维自己敲的 `ssh <节点>` 排障命令、文件/仓库名（`no-ssh-agent-gpu-batch*.md`、OpenSSH 兼容性说明）、以及明确标注的历史说明。

**落进展（2026-11-17，U5 第三批：脚本面与用户文档）**：`deploy/scheduled-ferry/`（cron 版定时摆渡：`tick-a/b/win.sh`、`summarize.sh`、`calendar.tsv` 与它的 README）与 `docs/scheduled-ferry-test.md` 删除，`docscheck` 的"台账列契约"检查（那条检查的全部对象就是那三份脚本）随之退役。README 重写为用户面向新架构的版本：一个调度者与两处契约面、六个动作与决策拍、护栏与旋钮（并发/冷却/熔断/限速/批次锁）、门禁五级、三个角色配置文件、安全模型（节点面 mTLS + 提交面 uid 鉴权）、退出码 0–4、`--report` 新 schema、`status` 与 `hub dispatch` 的排障入口。CLI 的内置帮助文本同样收敛（根命令与 `config init` 里残留的"SSH 互信前提""依赖 SSH 通路"等表述删除）。

**落进展（2026-11-17，U5 第二批：删 SSH 执行链）**：`internal/move`（7.9k 行）与 `internal/sshx` 整体删除，CLI 侧 `--ssh-user` / `App.SSH()` / `~/.nodeferry/ssh` 复用目录、`config.yaml` 的 `ssh:` 一节（含 4 个 `NODEFERRY_SSH_*` 环境变量）一并摘掉——老配置里残留的 `ssh:` 键现在会被**未知键拒绝**（有意：留一个没人读的段只会让人以为它还在生效）。`cluster.FromControlPlane`/`Executor`、`nodefacts` 的 SSH 采集路径（内嵌脚本、`Executor`、`parseKV`/`parseEnvFacts`/`parseGPUFacts`）删除，agent 只走 `CollectFacts` 的本地采集。

版本类判据搬到 `internal/gate/versions.go`：支持区间（1.34–1.36）、containerd ≥ 2.0.0 基线、"读不到 kubelet 版本即硬失败"进入决策拍（与 `docs/compatibility.md` 的支持矩阵由测试互锁）。**已知缺口**：与**目标集群** apiserver 的版本比较 / kubelet skew / kubeadm 版本约束没有搬过来——它们需要目标控制面版本，旧实现是 SSH 读 admin.conf 时顺带取的，那条通路已不存在；补法是让 hub 从目标集群 API 读版本再传进 `gate.Fails`（不能在客户端留一条 SSH 读法）。

**落进展（2026-11-17，U5 第一批：报告契约迁移）**：机器可读报告从旧执行链里**拆出来**重建——`internal/cli/report.go`（新事实源）+ [契约：机器可读报告](../../contracts/contract-report.md)，`status --report` 与 `move --report` 共用同一份 `wire.StatusResponse`（人读表格与 JSON 同源，避免"表格说成功、JSON 说未知"）。`docscheck` 的报告契约检查（C 检查）锚点从 `internal/move/report.go` + `docs/ferry/contract.md` 迁到 `internal/cli/report.go` + `docs/contracts/contract-report.md`；旧报告出口（`internal/cli/report_legacy.go`）删除。字段冻结口径：只增不改，改名 = 改 `schema`。

**落进展（2026-11-17，U4：move 接提交面）**：`nodeferry move` 重写为**薄客户端**（`internal/cli/move.go`，785 行旧实现删除）——读 `move.yaml` 找提交面 → `Submit`（不填动作序列 = hub 的默认流水线）→ 跟着 `Watch` 打连续进度 → 以 `Status` 定退出码（0 全部成功 / 1 有失败 / 3 未执行 / 4 连不上提交面 / 2 用法错）。旧入口随之摘掉：`--plan`、`--report`、`--lock`、`--force`、`--reset`、`--allow-skew`、`--allow-runtime-drift` 与 `move status` 子命令（**没有第二个调度者**：单台排障就是"只有一台的批次"，护栏照常生效）。`--from` 可选（缺省按每台的当前归属推断；冷却判据读的源集群 = 推断值或显式值）；旧 JSON 报告契约随 `internal/move` 在 U5 一起迁移，在那之前 `move` 不提供 `--report`（换内容不换名字会让冻结契约静默失效）。旧报告输出管道暂存在 `internal/cli/report_legacy.go`（只被 `root_test.go` 用），U5 与 `internal/move` 一起删。

**切片1 的本地入口（验收要用）**：`nodeferry hub serve`（常驻）· `nodeferry hub token issue|list`（入网凭据的原件）· `nodeferry hub dispatch --node <id|名字> --action <动作> --from <源> --to <目标>`（**排障用的单动作下发**：内部就是"一台机器一个动作"的批次，走同一条提交面，不是第二条通路）· `nodeferry status` 改为查提交面的 `Status` RPC，输出在线视图与批次运行态。

### U3 agent

| 项 | 内容 |
|---|---|
| 拥有 | `facts` / `prep` / `cutover` / `join` / `verify` / `reset` · 本地门禁 · 本地判据与收尾权 · 断连续跑与本地落盘 · 带外 `recover` |
| 完成态 | **代码收口**（已达成）：每动作单测（78 个用例）+ 零 shell（不生成也不执行脚本、不 `sh -c`）。**真机验收**（未达成）：按[验收 runbook](../../acceptance/agent-runbook.md) 每动作各跑一次 + 一轮端到端——**前提是 U2 切片1 能把动作下发下来**，判据取节点本地事实与目标集群 API 结果 |
| 依赖 | U1 |

**本单元是工作量大头，也是真机验证的集中点。** 动作按 Go 原生化实现；`recover` 复用同一份动作代码，不是第二套逻辑。

**已知要修的缺陷（实测发现）**：镜像加速判据写错了对象——`nodefacts/facts.go` 只检查 `/etc/containerd/certs.d/registry.k8s.io/hosts.toml`，而真机 `certs.d` 下实际是 `nvcr.io`、`<私有 registry 前缀>`、`docker.io`、`quay.io` 四个前缀，**检查的那个不存在、存在的全没检查**。U3 应改为"`config.toml` 的 `config_path` 下每个被引用的 registry 前缀都有对应 `hosts.toml`"。

**落进展（2026-11-16，U3 第一批）**：`internal/nodefacts/{env.go,collect.go}` 落地 Go 原生采集——`Env` 是"文件系统根前缀 + 两个 OS 原语"，测试用"真实临时文件系统 + 假命令"，不模拟文件系统；`facts` 动作因此不再依赖 awk/grep/sed/base64 那 30 余处外部命令。上面那条缺陷按既定口径修好，且**两条路径同步修**（SSH 旧路的脚本随 U5 删除，在此之前两者必须同判）：certs.d 根取 `config.toml` 的 `config_path`（缺省 `/etc/containerd/certs.d`），被引用的前缀只取"暂停/沙箱镜像 + 代理镜像"，一个都取不到时**不算就绪**（证明不了的事不许当成就绪）。同批统一一处事实语义：`DiskFreeMB`/`StagingMB` 量不到时为 `-1`（未知），不再退回 `0`——`0` 会被读成"磁盘满了"，而两者在门禁上同样是硬失败，判定不变。门禁判据同批抽出为 `internal/gate`（原 `internal/move/preconditions.go`）：hub、CLI 与 agent 三处共用同一份纯函数，兑现[动作契约](../../contracts/contract-actions.md) §1 的承诺。

**落进展（2026-11-17，U3 第二批）**：agent 侧骨架与动作分开落地。① `internal/agent`：`Dial`（两种模式都必须带信任锚，禁止跳过校验；未入网时**不带客户端证书**，见[身份契约](../../contracts/contract-identity-protocol.md) §1 的修订记录）、`Enroll`/`Renew`、`Heartbeat`、`ActionChannel` 动作流与 `Journal`（本地进度账接口）。② `internal/agent/state`：文件版进度账（追加式 JSONL + fsync = 契约 §3.3 的"先落盘、后回执"）。③ `internal/nodeio`：动作侧可写接缝（与采集共用同一根前缀与命令注入）。④ `internal/agent/actions`：六个动作 Go 原生实现；`facts` 复用采集，其余五个按[动作契约](../../contracts/contract-actions.md)实现——**不是**把旧 bash 逐行翻译，两者不一致的地方逐条记在[动作迁移差异清单](action-migration-deltas.md)，U5 删旧路径时照它核对。⑤ 窗口内 join 凭据的载体定为 `ToolsDir/join-spec.json`（0600、原子写、join 成功即删，契约 §3）。

**落进展（2026-11-17，U3 第三批 = 代码收口）**：三件事合成一次交付（互相引用，必须同时在场）——
`4be54b9` 五个动作（prep/cutover/join/verify/reset）的 Go 原生实现 + 78 个用例；`721295a` 带外收尾包；
`655ac8b` agent 骨架（拨号/入网/会话/进度账）+ 六动作适配层 + CLI（`agent run` / `agent recover`）。
**并行的两处契约修正**（都已回写文档）：① `TargetRef` 补 `ControlPlanes []string`（`c902f6c`）——
本地代理的 API 入口不能是单点，多控制面集群要把全部 CP 写进 upstream，渲染前排序保证同批节点字节一致；
② `JoinSpec.ServerOverride` 的语义按契约与旧流程对齐为**空 = 不改写**（agent 不替 hub 猜这个值，
猜错会把 kubelet 指到没人监听的入口），并把 `VerifyExpect.APIServer` 的口径写清（= 节点本地入口
`localhost:6443`，hub 下发控制面 IP 会得到假失败）。**入网首跳经用户裁定不带客户端证书**（hub 侧
`VerifyClientCertIfGiven`，首跳身份由应用层回答），入网成功后**重新拨号**上 mTLS——首跳那条连接
没有经过身份校验，不能承载后续动作。`rolecfg.Agent` 补 `toolsDir`（默认与 config.yaml 同源）：
hub 侧 staging 与 agent 侧动作必须落在同一目录，否则 facts 分区/verify 镜像/join 凭据会**静默**对不上。
三处"同一规则两份实现"已合并（指纹归一化进 `nodefacts`，截断/列表/权限位进 `actions.go` 共享工具）。
**U3 代码到此收口**：`make ci` 全绿（含 `-race`、docs-check、build），六个动作零 shell（不生成也不
执行脚本、不 `sh -c`）。**剩余**：真机验收按[验收 runbook](../../acceptance/agent-runbook.md)执行——它需要
U2 能把动作下发下来，判据全部取节点本地事实与目标集群 API 结果，**不做新旧通道对照**。
### U4 move

| 项 | 内容 |
|---|---|
| 拥有 | CLI 与参数 · unix socket 提交与鉴权（`SO_PEERCRED`）· 进度展示；协议见[本机提交面契约](../../contracts/contract-submit.md) |
| 完成态 | 在 fake hub 下全量单测，**不连真机** |
| 依赖 | U1 · [本机提交面契约](../../contracts/contract-submit.md) · U2 切片1（服务端先落地） |
**只保留"提交 + 看进度"。** 不直连节点、不自带调度。

**不保留绕过 hub 的单台旁路。** 现有 `--node` 单台路径自带一个进程内执行入口，C/S 化后它会成为第二个调度者（hub 的并发/熔断/冷却/限流/批次锁都看不到它）。单台排障改用"只有一台的批次"满足，护栏照常生效：**架构上永远只存在一个调度者**，这条不因便利性让步。

### U5 收尾

| 项 | 内容 |
|---|---|
| 拥有 | 删 SSH 全链 · 删节点侧 shell 脚本 · 文档与 runbook 收敛 · **`docs-check` 报告契约锚点迁移**（检查 C 现锚在 `internal/move/report.go` + `docs/ferry/contract.md`；旧路径一删，这道"新增字段忘了冻进契约"的守门人要么红、要么静默失效） |
| 完成态 | 全仓库无 SSH 残留（源码、脚本、文档三处核对）；端到端只走 agent 通道 |
| 依赖 | U2 · U3 · U4 |

## 5. 依赖与并行

```
U0 ──> U1 ──┬──> U2(切片1) ──> U2(切片2) ──┬──> U5
            │         └── 解锁 ──┐          │
            ├──> U3(代码) ──> U3(真机) ─────┤
            └──> U4 ──────────────────────┘
```

**关键路径是 `U0 → U1 → U2(切片1) → U3 真机验收 → U5`。**（2026-11-17 修订：原写 `U0 → U1 → U3 → U5`，与 U3 的完成态"真机各跑一次"及[验收 runbook](../../acceptance/agent-runbook.md) §0 的前提"U2 已能把动作下发"矛盾——改节点的权力全在 agent 上、动作只从 `ActionChannel` 来，U2 不立项则 U3 一步都跑不了；计划 §10 第一条正是为这种情况写的。）U2 与 U3 的**代码**在 U1 冻结后并行；U4 另需提交面契约（[本机提交面](../../contracts/contract-submit.md)）与 U2 的服务端，**不再是"几乎立刻可收口"**；**U5 另需 U2 与 U4 完成**（见 §4 的 U5 依赖行）。

## 6. 横切功能归属

| 功能 | 归属 | 要点 |
|---|---|---|
| 日志 | U0 提供，各进程各自落盘 | 跨进程调用链靠 `actionId` 串，不共享文件 |
| 审计 | U0 定义事件结构，hub 独占决策类留痕 | **不过度设计**：只记决策（拒绝/跳过/交接），不做全量动作台账；节点只报事实 |
| 配置 | U0 一套 schema，按角色取子集 | 禁止跨角色共用一个配置文件，否则退回单端思维 |
| 状态 | 按"节点是唯一事实源"分配 | hub 不持久化台账；agent 落本地进度；move 无状态 |
| 错误码 | U0 定义，U2/U4 消费 | 退出码是运维接口：hub 未监听、节点失败、批次未执行各自单列。**只增新码、不改既有码的语义；报告字段不动**（与方案 §1、运行示例 §4.4 同一口径） |
| 版本与发布 | U5 收尾时统一处理 | 本轮改动量按语义化版本是小版本：分支内 `VERSION` 不动，**合并 main 前**抬号并补 CHANGELOG `[Unreleased]`（退出码只增不改，报告字段不动） |

## 7. 验收

| 层次 | 手段 |
|---|---|
| 单元/契约 | 各自单测 + 契约测试，用假实现，不依赖真机 |
| 集成 | U2 用 fake agent 跑完整批次；U4 用 fake hub 跑提交与进度 |
| 真机 | **集中在 U3 收口**（前提：U2 切片1 已能下发动作）：每动作各跑一次 + 一轮完整端到端（现有 2 台 GPU 节点）。判据取节点本地事实与目标集群 API 结果，**不与旧通道输出比对**（见 §9 第一条） |
| 收尾 | U5 的"无残留"检查 |

**不用"删掉了什么"当验收标准**——那是负数定义，会漏掉"该有的还没建"。每块用"交付了什么"的正数定义。

## 8. 开工前的 4 个前提问题（已全部闭合；任一答案变否即触发 §10）

| # | 问题 | 为什么卡在这里 | 状态 |
|---|---|---|---|
| 1 | 节点能否主动连到执行机 `IP:27443` | agent 通道的前提，不成立则整个架构不成立 | ✅ **已实测通过**（2026-11-13：gpu-b2 → 执行机 `192.0.2.10:27443`，节点侧 `nc` 退出码 0，执行机侧收到 `probe` 载荷） |
| 2 | bootstrap token Secret 的形状（含 `auth-extra-groups`） | 节点侧消费凭据的前提；错了表现为 join 时权限不足 | ✅ **已验证（第 1 层）**：目标集群为**标准 kubeadm 布局**，集群侧 RBAC 齐备、无需额外准备——`kubeadm:kubelet-bootstrap`（`system:node-bootstrapper → system:bootstrappers:kubeadm:default-node-token`）与 `kubeadm:node-autoapprove-bootstrap`（`…:nodeclient →` 同一组）均在位，故 nodeferry 可自行建 Secret。**第 2 层（真实 kubelet 换证）未验**，随 U3 真机收口一并做 |
| 3 | 执行机到目标集群 API server 是否直连可达 | 控制面 API 化的前提（旧路是靠 SSH 读 kubeconfig 再改写 server） | ✅ **已实测通过**（2026-11-13，exec-01：maas `192.0.2.10:6443`、mlops `192.0.2.23:6443` 均 HTTP 200 且 `kubectl version` 退出码 0） |
| 4 | containerd 配置的本地副本从哪来、怎么刷新 | ~~由 hub 下发的唯一来源~~ | ✅ **已闭合：取消"本地副本"这个设计**（原先设想的"刷新命令 + 指纹记录"随之作废）。按"现取优先"走——每次 prep 从**目标集群控制面节点的原始文件**现读，**不保存、不刷新、不留指纹**（零维护）。取法：只读 Pod（`hostPath: /` → `/host`，`nodeName` 钉住控制面，`--rm` 用完即删），镜像用节点上已有的 `busybox`（`sh`+`tar` 齐备，无新增离线依赖）。已实测跑通。 |

> 地址与主机名一律写占位（`192.0.2.0/24` 与 `exec-01` / `cp-a*` / `cp-b*` / `gpu-a*` / `gpu-b*` 等角色名）：具体地址属于环境，不属于项目（约定沿用旧定时摆渡测试文档的写法；该文档随 U5 删除）。

## 9. 明确不做

- 不写"新旧通道对照"测试，不做双轨灰度
- 不保留节点侧 shell 脚本作为兜底（确需兜底用上一版二进制的 systemd 实例，复用同一份代码）
- 不为测试阶段引入多余抽象（例如非测试代码里只有一种实现的接口）——**例外：进程/角色边界上的接口**，如 `NodeChannel` 是 hub 与 agent 之间唯一的契约面，不是为测试搭的脚手架；进程内替身只用于测试
- 不追求 500 台真机：`500 ÷ C` 的实质是向目标集群刷并发 join（bootstrap token + 并发 CSR），可用脚本构造

## 10. 本计划何时需要修订

以下任一情况发生，说明本文已与现实不符，**必须先改本文再继续开发**：

- §8 的 4 个问题有任何一个答案是否定的（架构前提不成立，需回到方案层）
- U1 冻结的六项（两份契约文档）发生实质变更（下游 U2/U3 必须同步）
- 真机验证发现"不可逆窗口内只能向前"这条约束被违反
- 任一开发单元出现了第二个所有者（双实现）

## 11. 完成度总表与已知缺口（2026-11-14）

这一节只回答一个问题：**这套重构现在完成到哪儿了**。三张表分别对应开发单元（本文 §4）、方案的实施阶段（[方案](no-ssh-agent-gpu-batch.md) §6，用 `S0–S5` 编号，与本文的 `U0–U5` 并行、勿混用）与项目自己记下的缺口。

### 11.1 单元：全部收口

| 单元 | 完成态 | 落进展（本文 §4） | 真机证据 |
| --- | --- | --- | --- |
| U0 公共基础 | 完成 | `U0 进度`：角色 schema、退出码、退避、版本、证书/身份、CLI 骨架 | —（纯单测） |
| U1 契约层 | 完成 | `U1 进度`：六项冻结 + 契约测试 + 真·假两个实现 | —（纯契约测试） |
| U2 hub（切片1） | 完成 | `落进展（U2 切片1）` | 全部批次的 hub 侧日志 |
| U2 hub（切片2 四批） | 完成 | 并发/冷却/清单 → 参数装配/窗口凭据/熔断/限速 → 决策拍 → 断连对账 | 记录 §7/§8/§11/§13 |
| U3 agent（三批 + 真机） | 完成 | 三批落进展（事实采集 → 骨架与动作 → 代码收口） | 记录 §0–§9（六动作 + 端到端 + 带外 recover）、§14（GPU 环境复验） |
| U4 move | 完成 | `落进展（U4）`：重写为薄客户端（785 行旧实现删除） | 记录 §7/§8 + 后续每一次 `move` |
| U5 收尾（四批） | 完成 | 报告契约迁移 → 删 SSH 执行链 → 脚本面与用户文档 → 文档收敛 | 无 SSH 残留的三处核对（见 §11.3 末行） |

### 11.2 阶段：S1–S3 完成，S4 部分，S5 未做

| 阶段 | 出口条件（方案 §6 原文要点） | 状态 | 差在哪 |
| --- | --- | --- | --- |
| S0 基线 | W=19.9s 时 C=50 得 200 秒 ≤ 600 秒 | 已满足 | 已并入方案 §1，不单独测 |
| S1 控制面去 SSH | 控制面 SSH 调用点逐条归零 + 旧路径回归测试全通过 | 完成 | token 走 API、CA 指纹离线、containerd 现取现发都落在 `internal/cluster` |
| S2 `NodeChannel` + agent 最小版 | agent 版 facts 与节点本地事实一致（真机核对） | 完成 | 记录 §1/§3/§6 |
| S3 agent 承接三个动作 | **GPU 节点真机往返一致（按实际资源 2 台）** + token TTL 内自愈 | 完成 | 两台 8×RTX 4090 节点在 `maas` / `mlops` 之间双向往返，GPU 容量跟着走（8 → 0 → 8 → 8）、`prep` 不抹 nvidia 注入、带外 `recover` 拿到了一次“从窗口走到全绿”（[记录](../records/0.6.1-live.md) §14）；三个动作本身的真机证据见记录 §3–§9 |
| S4 流水线/护栏 + 生产化部署 | 并发 5 → 20 → 50 → 100 逐档压测通过；agent 通道成为默认传输 | 部分 | 代码与护栏全部落地、agent 通道是**唯一**通道、5 台并发实测通过；**20/50/100 档没有测量**；hub 的 systemd 托管只有 [runbook](../../runbook.md) §0.4 示例（`install.sh` 明确不写 systemd），原出口里的"定时任务依赖"随 U5 删掉 cron 版定时摆渡而作废 |
| S5 500 台 | 端到端（同步验收）≤ 10 分钟 | 未做 | 本文 §9 明说"不追求 500 台真机，可用脚本构造"，但**那个预演脚本不存在**，因此连近似测量也没有 |

### 11.3 已知缺口：四处，已记档、不在本轮

出处是 `docs/requirements.md` §I（已知缺口），这里只标"算不算把重构做完了"：

| # | 缺口 | 性质 | 补法 |
| --- | --- | --- | --- |
| 1 | **目标集群版本类判据**：与目标 apiserver 的版本比较、kubelet skew（≤3 个 minor）、"节点 kubeadm 旧于目标集群 kubeadm" | **功能缺口**（旧实现是 SSH 读控制面 `admin.conf` 顺带取版本，那条通路已随 U5 删除；`internal/gate/versions.go` 只有节点侧那一半） | hub 从目标集群 API 读版本后传进门禁（不在节点侧留"自己连过去读"的近路） |
| 2 | **GPU 风险没接进报告**：两条集群侧查询（`GPUProviderDaemonSets()` / `GPUCapacityNodes()`）已实现，但没接进决策拍报告 | **功能缺口**（`move` 不打印 GPU 风险，要靠人按表核对） | 接线时一并给出“WARN 落在哪条报告字段”的契约——`ReportNode` 目前没有 `warnings` 字段。本轮已在真机上确认这条风险的实际表现：目标集群有 GPU 供给方时容量会回来、没有时不会（[记录](../records/0.6.1-live.md) §14.1） |
| 3 | 内核模块判据只在人工核对清单里 | 范围界定（加载模块会改内核状态，不进只读采集） | 不补，保持人工 |
| 4 | 协调器层（`ferryctl`）"什么时候搬、搬哪几台" | 未来工作（批次清单是唯一入口格式） | 另立项 |

另有三段验收**未跑**（记录 §10 自列，都是需要额外窗口的破坏性反例，不是能力缺口）：`registryMirror` 反例、备份回滚演练、多控制面部分不可用。原来记在 §10 的“§2.3 GPU 检查 = 不适用”已在第二轮补跑（[记录](../records/0.6.1-live.md) §14）；那里剩下的 GPU 空白只有“目标集群没有 GPU 供给方”这一格。

**末行：SSH 残留的三处核对（U5 的"无残留"判据）——只覆盖业务面**——源码（`internal/move` 与 `internal/sshx` 已删、`internal/hub` 与 `internal/agent` 无 `exec ssh/scp` 调用）、脚本（`bin/rehearse.sh` 无 ssh/scp；`install.sh` 已移除）、文档（`docs/ferry/`、`docs/how-it-works.svg` 已删，`docs/verification.md` 已移入 `docs/archive/`）。旧命令面的缺席有测试钉着：`ssh:` 配置段必须被拒、旧命令名不再注册。**2026-11 起**这条判据只针对业务面：生命周期管理按[设计稿](design-lifecycle-ssh.md)重新引入 SSH（见 §12），落点单独成包，业务面仍不得出现 SSH。

## 12. U6 生命周期管理（SSH 通道，2026-11 起）

**这是一期新工作，规格在[设计稿](design-lifecycle-ssh.md)**：把执行机与节点两侧的安装、升级、卸载、体检、服务与日志
收进一个二进制，由执行机上的子命令远程完成；用户只提供 kubeconfig 与节点清单。**本节是这一期唯一的计划来源**——
顺序与出口条件以本节为准，设计稿 §10 降为摘要。

| 项 | 内容 |
|---|---|
| 拥有 | `hub init` · `agent install\|doctor\|upgrade\|uninstall` · `service status\|restart\|logs` · `nodes --discover` · SSH 生命周期通道 |
| 完成态 | 一台全新执行机 + 一台全新节点**零手工**装完并接入（设计稿 §4）；同一条命令重跑不改动 |
| 依赖 | U0（配置 / 退出码 / 证书）、U2（`hub serve` 与提交面）、U3（agent 与 `run --once` 自检） |
| 不做 | 不碰业务面（搬运仍只走 agent 动作通道）；不建第二份安装实现（`deploy/` 脚本与模板已在本期 P6 整体删除；`install.sh` 也已移除，安装只剩二进制直接落盘一条路径） |

**交付顺序与出口条件**：

| # | 内容 | 出口条件 |
|---|---|---|
| P0 | 契约与计划收口：命令面、退出码 5、`listen.address` 来源、`hub init` 幂等、名单生效时序、SSH 实现与 host key、报告字段 | 四份契约与本节一致；`make ci` |
| P1 | `hub init`（登记集群 → 写入 `listen.address` → CA → 配置 → 单元 → 起服务 → 自检） | 全新执行机一条命令起好服务；重跑不重建 CA、报"已是最新"；`listen` 规则（**首次必填 / 重跑沿用配置 / 换地址被拒**）与幂等有单测；`make ci` |
| P2 | `agent install`（SSH 通道 + `--dry-run` + 幂等 + 末尾接入自检；`agent doctor` 是 P3） | 一台全新节点零手工装完并接入；同一条命令重跑不改动、不重启 hub；`make ci` |
| P3 | `agent doctor`、`service status\|restart\|logs` | 每台 FAIL 0；状态 / 日志 / 重启从执行机一条命令拿到（本机 hub 不经 SSH，节点经 SSH）；`make ci` |
| P4 | `agent upgrade`、`agent uninstall` | 升级后两侧同源同版本且留 `.bak`；卸载后目录、单元与名单清理干净（`--keep-registry` 除外）；`make ci` |
| P5 | `nodes --discover` + `--from-file` | 候选清单能直接喂 `agent install --from-file`；`make ci` |
| P6 | 清理 `deploy/` 脚本与模板，更新 README 与契约 | 安装与生命周期只剩二进制一条路径，文档无过期指引；`make ci` |

| 阶段 | 状态 | 说明 |
|---|---|---|
| P0 | 完成（2026-11） | 契约与计划已收口 |
| P1 | 完成（2026-11） | `hub init` 已落地：`internal/lifecycle` 编排 + `internal/setup`（落盘；`listen.address` 路由推导见下条修订，已删除）+ `internal/identity`（四件套）+ `internal/payload`（二进制）+ `internal/systemd`（单元与 argv）；`config init` / `ca init` 改为调用同一份实现；重跑不重建 CA、内容一致即报"已是最新" |
| P1 修订 | 完成（2026-11） | `listen.address` 改为**人工指定**：`hub init` 首次必须给 `--listen`（执行机多网卡，推错代价高），重跑沿用配置里的值、换地址被拒；`internal/setup` 的 `DeriveListen` / `routeSourceIP` / `Options.Dial` 与 `localaddr.go` 整体删除；回环地址在配置校验层被拒；复用四件套时核对证书 SAN 是否覆盖本次地址（设计稿 §5.1） |
| P2 | 完成（2026-11） | `agent install` 已落地：执行机侧四轮编排（推二进制 + sha256 → 一批一次登记 `identity.enrolled` 并重启 hub → 取/签凭据 → 节点本机安装与接入自检）在 `internal/lifecycle`；SSH / SCP 走系统 `ssh` / `scp`（`internal/lifecycle/ssh.go`，退 255 = 连不上 → 退 5）；节点本机形态 `agent install --local` 把写入全部留在节点（凭据走 stdin，不经 scp）；推过去的临时二进制用完即删 |
| P3 | 完成（2026-11） | `agent doctor` 与 `service` 已落地：体检在节点本机跑七项（身份 / 配置 / 目录权限 0700、0755 / 关键文件 0600 / 单元与服务状态 / 接入自检），**只读**且服务在跑时把接入自检记 `skip`（不扰动、也不把没查的说成好的），“还没装”按 FAIL 退 1；`service status\|restart\|logs` 不给 `--node` / `--in` 就是本机 hub（直接 `systemctl` / `journalctl`，不经 SSH），给了则经 SSH 调 `agent service --local`（远程仍然只跑 nodeferry 自己的子命令）；`status` 报现状（没在跑也是成功回答），`restart` 轮询到 active 才算成功；报告 kind `agent-doctor` / `service`，action 走契约 §4 词表 |
| P4 | 完成（2026-11） | `agent upgrade` 与 `agent uninstall` 已落地：升级推执行机上正在跑的那一份（sha256 → 同目录 tmp + rename 原子替换 → 旧版 `.bak` → 重启并等 active），执行者是**新**二进制，内容一致时不动不重启，不碰 hub，没装的机器拒绝；卸载停服务 → 删单元 → `daemon-reload` → 清 `~/.nodeferry` → 复核，再撤销 `identity.enrolled` 并重启一次 hub（`--keep-registry` 跳过），幂等且干净机器算成功；报告 kind `agent-upgrade` / `agent-uninstall`，回滚点落进 `backup` 字段 |
| P5 | 完成（2026-11） | `nodes --discover --in <集群>` 已落地：候选来自归属集群的 API `Node` 列表（`internal/hub.ClusterClient` 与 hub 内部共用同一份构造），与在线视图先按 IP、再按 node 名对齐；`--plain` 只列未接入的（stdout 是干净清单、汇总走 stderr），归属别的集群单列一类；只读、hub 连不上退 4 |
| P6 | 完成（2026-11） | `deploy/` 整套脚本与单元模板已删除（安装与生命周期只剩二进制一条路径）；README 安装段与 `docs/runbook.md` 的部署/升级/卸载指引改写为新命令面（`hub init` / `agent install` / `agent doctor` / `service` / `agent upgrade` / `agent uninstall` / `nodes --discover`）；systemd 单元文本由 `internal/systemd` 一处成文；`install.sh` 已移除（安装只剩二进制直接落盘） |

**对 §11 的两条口径修订**：

1. **§11.3 末行的"无 SSH 残留"判据只覆盖业务面**（搬运动作与提交面）：`internal/move` / `internal/sshx` 仍不存在，
   `internal/hub` / `internal/agent` 不调用 `ssh` / `scp`；本期新增的 SSH 只出现在生命周期包，且只由执行机上的
   安装 / 服务子命令调用——**业务面永远不经过它**。
2. 退出码新增 **5 = 连不上节点（SSH 不可达）**（[命令行契约](../../contracts/contract-cli-errors.md) §1）：只增不改，0–4 的语义不动。
