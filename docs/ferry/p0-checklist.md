# PRD P0 实现清单（对照 nodeferry 0.4.0 现状的冻结快照）

> 分层：本文件属 `docs/ferry/` 主题区的**核对层**——回答"需求与现状差多少"，逐条给出**归属**与代码判据。
> 不定义需求（那在 [prd.md](prd.md)）、不排期（那在 [dev-plan.md](dev-plan.md)）。
> **本文件是快照而非权威**：代码一变即过期，事实与代码不符时以代码为准。

> 本文从 [prd.md](prd.md) 中抽出**全部 P0 需求**，逐条对照当前仓库代码，
> 标注"已具备 / 部分具备 / 缺失"、判据出处与要补的工作。
>
> 基线：`VERSION` 0.4.0（**冻结快照，未复核 0.5.x**；当前版本见仓库根 `VERSION`）。核对范围：`cmd/`、`internal/`（排除 `.cache/`）。
> **复核日期 2026-11-06**：A1（退出码 3 / `--lock` / `SkipReason`）、A2（`--report`）、A4（`status` 事实结构化）、
> A5（`--step-timeout` 与超时覆盖优先级）已落地，本表据当前代码逐条重标；引用行号同步校正。
> 仍标"缺失"的几乎全部归 **ferryctl**（审计、护栏、冷却、熔断、紧急停止、锁定清单、双侧列表比对）。
> PRD 里标 P1 的 R2（主动释放）、R3（突发抢占）**不在本文范围**；它们只在"预留接口"处被提及。

## 0. 结论摘要

**R1/R4/R6/R7 与 §6 正确性、§11 验收里，nodeferry 已具备的是"搬运 + 门禁 + 逐台结果"；
P0 真正缺的是一个**独立于工具之外**的层——它要做的决策（搬不搬、搬几台、什么时候能搬）都需要持久化状态，
恰恰是 nodeferry 明确不做的部分。**P0 里归 nodeferry 的只有"把结果与退出码做成机器可判断"这一小块。**

| 事实 | 出处 | 归属 | 对 P0 的影响 |
| --- | --- | --- | --- |
| 工具不落任何状态，事实每次现算 | `internal/move/move.go` 包注释；`internal/move/lock.go` | ferryctl | 审计、冷却、每日上限、熔断**必须**由 ferryctl 持久化 |
| 没有 daemon / HTTP / ticker，唯一磁盘写是配置 | `internal/cli/config.go:99`（全仓唯一 `os.WriteFile`） | nodeferry | 定时触发只能靠外层 cron 触发 ferryctl；ferryctl 不需要变成常驻 daemon |
| 节点级 `flock`（仅同机生效）**加** `--lock` 批次锁 | `internal/move/lock.go` 的 `AcquireLock` / `AcquireFileLock` | **共同** | §5.1 的"两方向共用一把锁"分两层，**nodeferry 那层已落地**：`--lock <file>` 在 `RunBatch` 入口取，拿不到即整批跳过、退 3。ferryctl 的大临界区仍要自己加锁（见 [contract.md](contract.md) §3） |
| "跳过"与"失败"**已分成两个码**（3 / 1） | `internal/cli/root.go` 的 `Execute`（0 / 1 / 2 / 3 四档）；[contract.md](contract.md) §1 | nodeferry | **已落地**：告警侧据此程序化区分"未执行"与"真失败"，混合批次里失败优先（退 1）。**纯 shell 包装只能拿到进程级结论**，逐台明细仍须读 `--report` |
| 逐台结果已结构化，**且可机器读** | `internal/move/batch.go` 的 `BatchItem`（含 `SkipReason`）；`internal/move/report.go` 的 `Report` | nodeferry | `SkipReason`（`busy`/`batch_locked`/`interrupted`）与 `--report`（JSON，schema `nodeferry.report/v1`）**均已落地**，ferryctl 可直接消费 |
| 日志已支持 JSON + ANSI 剥离 | `internal/logging/logging.go`；`--log-format`（`internal/cli/root.go` 的持久标志 `log-format`） | nodeferry | §6 可观测只需补事件契约，不需改日志层 |

### 架构结论（P0 的落点，必须先定）

ferryctl 是 **`docs/ferry/` 主题区里的独立二进制**（`docs/ferry/dev-plan.md` §2），**直接 `import` 复用 `internal/move`**
（含 `RunBatch`），而不是去 shell 包一层 `nodeferry move`：

- **必须拿到逐台 `BatchItem`**：`nodeferry move` 是给运维用的前台命令，进程退出码只能给出"这一批整体如何"；
  壳层拿不到"哪几台成功、哪几台跳过、哪几台 limbo"。退出码 3 能解决"跳过还是失败"，但**解决不了逐台明细**，
  而 §5.1「跳过与失败分列」与 §7 成功率口径都需要逐台字段。所以 ferryctl 在进程内调用 `RunBatch` 拿 `BatchItem`
  （A1/A2 补的 `SkipReason` 与 `--report` 对壳层接入同样有用，但那是接入方式的取舍，不是 ferryctl 的形态）。
- **调用现有代码，不重写门禁**：`internal/move` 的门禁与步骤表（`steps.go`，1283 行）是执行语义的
  唯一事实源，协调器只在其**前后**加壳（决定搬不搬、记不记账），不复制判据。这条与
  [control-plane.md](control-plane.md) §2「执行语义唯一」一致。
- **定时仍建议用 cron 触发协调器**（而非协调器自带 ticker）：运维模型与 README 现有 crontab 一节
  同形，失败可见、日志接现有告警；协调器不需要变成常驻 daemon。

### 状态与配置的落点（缺失，需新建）

| 需要持久化的东西 | 现状 | 归属 | 建议落点（归 ferryctl） |
| --- | --- | --- | --- |
| 每次摆渡的审计记录（§5.6） | 无 | ferryctl | 追加写 JSONL，按天分片（`/var/lib/ferryctl/journal/YYYY-MM-DD.jsonl`） |
| 节点搬迁历史（冷却、抖动统计） | 无 | ferryctl | 由审计记录**派生**，不另存一份可漂移的副本 |
| 每日台数计数（§5.4） | 无 | ferryctl | 同上，按天聚合 |
| 连续失败计数（熔断，§5.4） | 无 | ferryctl | 状态文件 `/var/lib/ferryctl/breaker.json`（唯一需要"读改写"的小状态） |
| 紧急停止（§5.4） | 无 | ferryctl | 开关文件 `/var/lib/ferryctl/halt`（存在即停；`touch`/`rm` 即可操作） |
| 人工锁定清单（§5.7） | 无 | ferryctl | 清单文件 `/etc/ferryctl/locks`（可进 Git，与节点清单同构） |
| ferryctl 配置（时间表、上限） | 无（nodeferry 的配置段是 `internal/config/config.go` 的 `Move`/`SSH`） | ferryctl | 独立配置文件 `/etc/ferryctl/config.yaml`，**不进 nodeferry 的 `config.Config`**（工具不该认识协调器） |

**红线（不要在协调器里做的事）**：不缓存"节点现在在哪"作为事实（§6 无状态执行、[control-plane.md](control-plane.md) §2
"事实永远现算，账本只存意愿"）；不把审计记录当成节点现状使用。

---

## 甲、R1 定时摆渡（P0，含 §11-1、§11-5 验收）

PRD 要求见 §5.1。逐条对照：

| # | 要求 | 归属 | 现状（对照 0.4.0） | 判据/出处 | 要补什么 |
| --- | --- | --- | --- | --- | --- |
| 1.1 | 两条定时任务，时间由配置决定、不写死 | ferryctl | **已具备（工具侧）** | `flock` + crontab 示例见 README「定时执行（crontab）」节 | 时间表配置 + 两条 cron 行（时间进配置，行内只写方向） |
| 1.2 | 每方向一份固定清单文件，`#` 注释，清单进 Git | nodeferry / ferryctl | **已具备** | `internal/move/nodes.go` 的 `ParseNodeList`：每行一个 IP/名字，`#` 注释，容忍空白与逗号，**去重**（重复项按首次出现保留） | 无。ferryctl 只需校验文件存在与绝对路径 |
| 1.3 | `--nodes <文件路径>` **并发执行**（默认 4，上限 100） | nodeferry | **已具备** | `internal/cli/move.go`（`--nodes` 收文件路径、`--concurrency` 范围校验）；`internal/move/batch.go` 的 `RunBatch`（保序并发 worker 池）+ `EffectiveConcurrency`（定并发度） | 无。要回到"一次一台"用 `--concurrency 1` |
| 1.4 | 两个方向共用一把锁，抢不到则跳过并记录、不排队 | **共同，两层叠加** | **nodeferry 侧已具备**：节点级 `flock`（`internal/move/lock.go`）+ 批次锁 `--lock <file>`（`AcquireFileLock`，在 `RunBatch` 入口取，拿不到即整批跳过、退 3，见 [contract.md](contract.md) §3）。**判据是输入形式**：`--nodes` 给的清单哪怕只有一台也算批量、锁照样生效；`--node` 是单台交互式路径，按设计不取批次锁 | `internal/move/lock.go`、`internal/move/batch.go` | **ferryctl**：在"选哪几台 + 决定搬不搬"这个更大的临界区上加自己的锁。两层叠加，不是替代 |
| 1.5 | 每台结果（成功/失败/**未执行**）逐台记录 | nodeferry（数据）/ ferryctl（留痕） | **nodeferry 侧已具备**：`BatchItem.Node/Skipped/SkipReason/Err/Result/Elapsed`，`SkipReason` ∈ `busy` / `batch_locked` / `interrupted`；`printBatchTable` 打印"未执行"；`--report` 逐台结构化（`outcome` + `skipReason`） | `internal/move/batch.go`、[contract.md](contract.md) §2.2 | **ferryctl**：把 `BatchItem` / `items[]` 落成审计记录 |
| 1.6 | 退出码与日志可被告警系统判断 | nodeferry（退出码）/ ferryctl（事件契约） | **nodeferry 侧已具备**：`--log-format json`（`internal/logging/logging.go`）；退出码 0/1/2/**3**，"未执行"与"真失败"已分开，混合批次里失败优先 | `internal/cli/root.go` 的 `Execute`；[contract.md](contract.md) §1 | **ferryctl**：定义事件契约（**事件名不由 nodeferry 冻结**，见丁节与 [contract.md](contract.md) §5） |
| 1.7 | 验收：连续 7 天每天一往返，成功率 ≥ 99%，失败原因均有记录 | ferryctl | **缺失（判据无）**：仓库无成功率统计、无审计持久化 | — | 审计记录 + 汇总口径（分母排除"跳过"）。**注意**：逐台现状查询本身已具备（`move status --nodes` 打汇总表），缺的是审计与统计 |
| 1.8 | §11-1：节点数与清单一致、每台可追溯 | nodeferry（逐台结果）/ ferryctl（留痕） | **部分具备**：`--plan`（零副作用预检）+ `BatchItem` 逐台可追溯 | `internal/cli/move.go` | **ferryctl**：搬迁前用 `--plan` 做整批预检并留痕（与真实执行共用同一份清单，避免抄错机器） |
| 1.9 | §11-5：能从日志还原"谁触发、搬了哪几台、结果如何" | ferryctl | **缺失**：无触发来源字段、无审计存储 | — | 审计记录需含 `trigger`（cron/人工/紧急）、`actor`、节点清单、源与目标、起止时间、逐台结果 |

**R1 的待决策依赖**：D5（定时窗口与清单具体内容）——不阻塞代码骨架，阻塞上线参数。

---

## 乙、R4 优先级与护栏（P0，含 §11-3 验收）

PRD 要求见 §5.4。**这是 P0 里工作量最大、几乎没有现成代码可复用的一项**：nodeferry 没有任何"次数/时长/开关"
概念，全部要由 ferryctl 新建。逐条对照：

| # | 护栏 | 归属 | 现状（对照 0.4.0） | 要补什么 |
| --- | --- | --- | --- | --- |
| 2.1 | MaaS 最小保留量 | ferryctl | **缺失**（依赖 D3 数值） | 需要"两侧当前各有多少节点"的口径——单台/批量现状查询已具备（`move status --node`、`--nodes <列表文件>`），但**没有任何接口直接给出"节点总数"**，需逐台汇总或直接查两侧 API。**口径未定，先做成可替换实现**。注意 §6 已定"意愿不能替代现状"。<br>附注（防误读）：`internal/cli/move.go` 里 `addStatusCmd` 附近的注释"不提供列表类命令"指的是**不提供独立的 ls 类子命令、不落状态**，不是"不能批量查"（批量查询见丁.4.3） |
| 2.2 | 单次搬迁上限（建议 4 台） | ferryctl | **缺失**（易实现） | 搬迁前裁剪清单、记录被裁剪的台数 |
| 2.3 | 每日搬迁上限（口径待定） | ferryctl | **缺失** | 需 D5/评审先定"次数还是台数"；从审计记录按天聚合 |
| 2.4 | 冷却时间（建议 2 小时） | ferryctl | **缺失** | 从审计记录派生每台节点的最近搬迁时间，冷却期内拒绝并记录原因 |
| 2.5 | 禁止抢占时段 | ferryctl | **不适用（属 R3 = P1）** | 本期不实现，但**配置项与判定函数要预留**，否则 M1 的配置结构会返工 |
| 2.6 | 抢占优先级（先空闲后抢占） | ferryctl | **不适用（属 R3 = P1）** | 同上，预留配置与判定入口 |
| 2.7 | 熔断：连续 N 次失败暂停自动摆渡（N=2） | ferryctl | **缺失** | 状态文件 + 计数逻辑 + 熔断事件；**必须定义"连续失败"的粒度**（以"次摆渡"还是"台"计？一次摆渡里 4 台全失败算 1 还是 4？） |
| 2.8 | 紧急停止：一个开关停掉所有自动摆渡、立即生效 | ferryctl | **缺失** | 开关文件 + 每个调度周期的入口检查；§11-3 只要求"一个调度周期内不再发起新的摆渡"，**不要求中断进行中的批次**（这一条要在文档里写明，否则会被理解成硬中断） |
| 2.9 | §11-3 验收：紧急停止生效后一个调度周期内不再发起 | ferryctl | **缺失** | 需要一条可测的判定：停止开关 → 跑一次调度 → 断言零新搬迁 + 零执行中批次 |

**反 ping-pong 的说明**：§5.4 的护栏全部是**协调器状态**，与 nodeferry 的幂等**不重叠**——幂等只保证
"重跑同一条命令不会重复搬"，挡不住"方向相反的两个自动触发互相追"。这条差异必须在实现说明里保留，
否则容易误以为已有防护。

---

## 丙、R5 训推平台配合契约（P0，管理动作 + 一个代码门）

PRD 要求见 §5.5：明确可抢占任务、checkpoint 间隔与最大丢失时长、抢占前通知窗口、否决特定时段。

| # | 要求 | 归属 | 现状（对照 0.4.0） | 要补什么 |
| --- | --- | --- | --- | --- |
| 3.1 | 书面契约（哪些任务可抢占、checkpoint 约定、通知窗口、否决时段） | 管理动作（非研发） | **缺失** | 文档与签署流程，代码无法代替 |
| 3.2 | 没有契约则 R3 不上线 | ferryctl | **部分具备** | R3 本身未实现，天然满足；**但要落成代码门**（如 `preemption.contractSigned: false` 时抢占路径直接拒绝），否则 M3 上线时容易靠自觉 |
| 3.3 | R1、R2 不依赖抢占，可以先行 | —（结论） | **已具备** | 现有能力即可支撑 R1；R2 属 P1 |

**判定**：3.1 是 P0 但**不是研发任务**；3.2 是研发任务（一个显式拒绝开关），成本极低但必须有。
建议在 §5.5 里把"契约"和"契约的代码门"显式分成两条，避免评审时被当成纯文档项跳过。

---

## 丁、R6 留痕与告警（P0，含 §6 可观测）

PRD 要求见 §5.6。现有资产：`slog` + `--log-format json` + `logging.StripANSI`（远端原文控制码兜底，
`internal/logging/logging.go`）；逐台字段已在 `BatchItem` 里。

| # | 要求 | 归属 | 现状（对照 0.4.0） | 要补什么 |
| --- | --- | --- | --- | --- |
| 丁.4.1 | 每次摆渡记录：触发来源、节点清单、源与目标、起止时间、逐台结果、（抢占时）被打断任务 | ferryctl | **部分具备** | 日志有 `node/from/to/step/elapsed`（`internal/move/move.go` 的 `log.Info` 调用），但**无持久化、无触发来源、无被打断任务**。审计记录落 JSONL + 事件契约 |
| 丁.4.2 | 失败、熔断、紧急停止、节点停在中间状态 都要告警 | ferryctl（判据来自 nodeferry） | **部分具备** | 失败已非 0 退出并打印；**熔断/紧急停止不存在**；limbo 的机器判据已具备——`Result.MigrationDone()`（`internal/move/move.go:195`）判"失败发生在所有破坏性步骤之后"，可直接复用 |
| 丁.4.3 | 提供只读视图，能查到每台节点当前归属 | nodeferry（查询）/ ferryctl（汇总留痕） | **具备（单台 + 批量）** | `move status --node <IP\|名字>` 打完整剖面、`--nodes <列表文件>` 打汇总表（`internal/move/status.go` 的 `RunStatus`；`internal/cli/move.go` 的 `printNodeStatus` / `printBatchStatus`），纯只读、现算现报。**已支持批量，ferryctl 不必自己逐台汇总**；机器可读输出也已具备——`--report` 把事实**结构化**成 `nodes[]`（`clientCertCN` / `certDaysLeft` / `hasLocalProxy` / `proxyUpstreams` 等逐字段可取，不必解析 `notes` 文本），见 [contract.md](contract.md) §2.4 |
| 丁.4.4 | §6 可观测：日志结构化（JSON），退出码可被告警系统直接判断 | nodeferry（退出码）/ ferryctl（事件契约） | **nodeferry 侧已具备** | JSON 日志已有；退出码已含"未执行"（3，见 1.6 与 [contract.md](contract.md) §1）。剩下的只是 ferryctl 侧的事件契约 |
| 丁.4.5 | §11-2(b) 无跨集群幽灵 Node 对象 | 共同 | **部分具备** | 已有单次出口断言 `verifySourceRecordsGone`（`internal/move/steps.go`：Node 必消失、CiliumNode 仅告警）；但它是**单台单次**检查，没有"两侧列表比对"的判据。**注意**：nodeferry 无独立列表子命令，两侧列表比对要由 ferryctl 做 |

**必须补的事件契约（P0 的核心交付物之一）**：至少区分
`skipped_busy`（`SkipReason=busy`：节点锁被占）、`skipped_batch_locked`（`SkipReason=batch_locked`：批次锁被占）、
`skipped_interrupted`（`SkipReason=interrupted`：整批被中断）、`skipped_halt`（紧急停止）、
`skipped_breaker`（熔断）、`skipped_cooldown`、`skipped_limit`（超出上限）、`failed`（真实失败）、`ok`。
理由：这几种"没搬"的语义完全不同，若合并成"失败"会同时污染 §7 的成功率分母与 §5.4 的熔断计数。
**命名归属（已定，Q4）**：nodeferry 只保证 `SkipReason` 的取值 `busy` / `batch_locked` / `interrupted`
与报告字段、退出码；**事件名不由 nodeferry 冻结**——上面这些名字（含 `skipped_` 前缀）是 **ferryctl**
写进自己审计的形态，由它自己映射（见 [contract.md](contract.md) §5）。这样协调器的内部设计不会被锁进
nodeferry 的契约。
---

## 戊、R7 人工覆盖（P0）

PRD 要求见 §5.7。**范围提醒**：R7 本身是 P0，但它第 5.1 条里的"取消"、以及 §5.7"暂停"与 §5.4 紧急停止的关系，
都牵动 R3（抢占，P1）的语义——这些子项本期只做"接口预留"，不实现抢占路径。

| # | 要求 | 归属 | 现状（对照 0.4.0） | 要补什么 |
| --- | --- | --- | --- | --- |
| 5.1 | 运营可手动触发、暂停、取消某次摆渡 | ferryctl | **缺失** | 手动触发 = 直接跑一次调度（复用同一入口，带 `trigger=manual`）；"暂停"与紧急停止的关系要定义（是同一个开关还是两个）；"取消"**不能中断进行中的单台搬迁**（nodeferry 一旦进入破坏性步骤就不可回滚，只能反向再搬） |
| 5.2 | 可手动指定某台节点不参与自动摆渡（锁定） | ferryctl | **缺失** | 锁定清单文件 + 搬迁前过滤；**注意**：nodeferry 自身无"锁定"概念，这个语义完全属于 ferryctl |
| 5.3 | 所有人工操作进审计记录 | ferryctl | **缺失** | 与 丁.4.1 同一套审计记录，`actor` 字段区分人工/自动 |

**取消语义的坑（必须写进实现说明）**：[control-plane.md](control-plane.md) §2 已定"失败只有重跑与反向再搬，
没有回滚与补偿事务"。因此"取消"只能是"取消尚未开始的批次/尚未开始的节点"，对已进入破坏性步骤的节点
只能反向搬运。这一条如果被理解成"可以随时撤销"，会直接违反 §6 正确性。

---

## 己、非功能与验收里的 P0 条目

这些不是独立需求章节，但属于 P0 承诺，实现时必须逐条落点。

| # | 要求 | 出处 | 归属 | 现状（对照 0.4.0） | 要补什么 |
| --- | --- | --- | --- | --- | --- |
| 6.1 | 正确性：不串集群 | §6 | nodeferry | **已具备** | nodeferry 不变量：节点带另一套集群的完整旧身份时**拒绝**（`internal/move/locate.go` 判定 + `--reset` 显式确认）。ferryctl 不得绕过或自动加 `--reset` |
| 6.2 | §11-2(a)：身份不变量（凭据任一时刻只属一侧） | §11 | nodeferry | **已具备** | 同上。ferryctl 只需要在搬迁后**断言**，不需要重新实现 |
| 6.3 | §11-2(b)：无跨集群幽灵 Node 对象 | §11 | 共同 | **部分具备** | 已有单次出口断言 `verifySourceRecordsGone`（`internal/move/steps.go`：Node 必消失、CiliumNode 仅告警），但那是**单台、单次**检查，没有"两侧列表比对"的判据（nodeferry 无独立列表子命令）。ferryctl 需补：搬迁后同时查两侧 Node 列表、源侧无残留 |
| 6.4 | 可靠性：ferryctl 失败时停在"什么都不做" | §6 | ferryctl | **缺失** | ferryctl 不持锁或持锁即崩时，锁必须自动释放（用 `flock` 而非 pid 文件，理由见 `internal/move/lock.go` 注释）；审计记录追加写、不做"两阶段" |
| 6.5 | 无状态执行：意愿/租约/审计需持久化，且不能替代节点现状 | §6 | 共同 | **部分具备** | nodeferry 侧已满足；ferryctl 的持久化是新增（见 甲-2 状态落点表）。需在实现里禁止"用账本回答节点在哪" |
| 6.6 | 安全：token 不进命令行与日志 | §6 | nodeferry | **已具备** | `internal/move/token.go` 的 `redactJoinToken`（专为 `kubeadm token create --print-join-command` 的明文输出而写）。ferryctl 记录审计时**不得**把 `move` 的原始 stdout 整段抄进 JSONL |
| 6.7 | 时效：单台身份切换 ≤ 1 分钟 | §6 | nodeferry（实测） | **已具备（0.4.0 实测）** | **38.4–43.2 秒/台**（2026-11-06 真机，经 `--force` 顺序执行、非 GPU 环境；批量场景 39.2s / 38.4s）。满足"≤ 1 分钟"，但比 0.2.x 旧记录的 26–30 秒慢约 30–45%，余量比旧记录显示的小。GPU 节点就绪耗时仍未测（无设备）。数字与出处见 `docs/verification.md` §0 与 PRD §3/§6/§10 |
| 6.8 | 兼容：版本/CNI/kube-proxy 超范围则拒绝 | §6 | nodeferry | **部分具备** | **硬拒绝的只有版本区间**；形态偏离（Calico+ipvs、非 containerd 等）按 `docs/compatibility.md` 只**警告**。PRD §6 的措辞需要按此收敛，否则实现者会去找一个不存在的"形态拦截开关"。严格模式（`--strict`）已决定**本轮不做**，见 [dev-plan.md](dev-plan.md) A6 |
| 6.9 | §11-4：抢占在未签契约前不可执行 | §11 | ferryctl | **缺失** | 与 3.2 是同一条的两种表述（后者在丙表），实现时只做一个显式拒绝开关 |
本表对应 PRD §6（非功能）与 §11（验收）里被标为 P0 的条目；R1–R7 的逐条核对见甲–戊。
**与 PRD 的差异另见辛表**；本节只记录"PRD 承诺了、但当前代码没有判据"的部分。
---

## 庚、完整 P0 工作项（建议按此建 issue）

| ID | 工作项 | 类型 | 归属 | 依赖 | 验收方式 |
| --- | --- | --- | --- | --- | --- |
| C1 | 协调器骨架：子命令 + 配置段 + 入口（锁 → 紧急停止 → 熔断 → 护栏 → 预检 → 调用 `RunBatch` → 留痕） | 新建 | ferryctl | 架构结论已定 | 单测：各跳过分支产出正确事件 |
| C2 | 审计记录（JSONL，按天分片）+ 事件契约（丁 表下的 **9** 种事件：7 个 `skipped_*` + `failed` + `ok`） | 新建 | ferryctl | C1 | 用假时钟跑一天，记录可重放、可统计 |
| C3 | 共享互斥锁（`flock -n`）+ `skipped_batch_locked` | 新建 | **共同（两层）** | C1 | 并发测试：两方向同时启动，恰好一个执行，另一个记 `skipped_batch_locked` 并以退出码 3 结束；**nodeferry 的 `--lock` 只覆盖既定搬迁，ferryctl 的大临界区须自己加锁**（见 甲.1.4） |
| C4 | 单次上限 + 每日上限 + 冷却 | 新建 | ferryctl | C2 | 构造超限清单，断言被裁剪/拒绝的台数与原因 |
| C5 | 人工锁定清单 | 新建 | ferryctl | C1 | 锁定一台后，自动摆渡跳过它且留痕 |
| C6 | 熔断（连续 N 次失败 → 暂停 + 需人工恢复） | 新建 | ferryctl | C2 | 连续制造 2 次失败，断言第 3 次不发起；人工清除后恢复 |
| C7 | 紧急停止开关 + §11-3 验收 | 新建 | ferryctl | C1 | 停止后跑一个周期，零新搬迁；已有批次不被硬中断 |
| C8 | 留痕只读视图（逐台汇总两侧归属，复用 `move status`） | 新建 | ferryctl（复用） | C2 | 与人工核对一致（同 M2 的验收手法） |
| C9 | 幽灵 Node 对象检查（两侧列表比对） | 新建 | ferryctl | C8 | 构造源侧残留，断言被检出并告警 |
| C10 | 契约代码门（未签契约则抢占路径拒绝） | 新建 | ferryctl | 无 | 关闭开关，断言抢占入口直接拒绝 |
| C11 | ~~0.4.0 往返实测重测（身份切换耗时 + GPU 栈就绪耗时）~~ **已完成（身份切换部分）** | 验证 | nodeferry | 真机 | ✅ 身份切换耗时已实测并回填 PRD §3/§6/§10 与 `docs/verification.md` §0（38.4–43.2s/台）。**GPU 栈就绪耗时仍未测**（本环境无 GPU 设备），等机器 |
| C12 | R1 落地：两条 cron + 时间表配置 + `--plan` 预检留痕 | 配置/新建 | ferryctl | C1 | 连续 7 天每天一往返，成功率 ≥ 99%（跳过不计分母） |

**归属小结**：C1/C2/C4–C10/C12 是 ferryctl 侧；**C3 是两层**（nodeferry 的 `--lock` + ferryctl 自己的大临界区锁）；
**C11 是 nodeferry 侧**（真机实测）。nodeferry 本轮真正要动代码的只有这一步——退出码 3 + 批次锁 `--lock` +
`SkipReason` + `--report`（见 [dev-plan.md](dev-plan.md) 第一梯队 A1/A2/A3）——**不要和 ferryctl 的工作项混进同一个 issue。**
**不需要做的（守住边界）**：不新建第二个搬运实现、不改节点侧脚本（`internal/move/scripts/*`）、
不新增门禁判据、不在协调器里缓存节点现状、不做 operator/CRD/autoscaler/节点 agent。

---

## 辛、与 PRD 的差异（本文暴露出的、需要回到 PRD 修的口子）

1. ✅ **§6 兼容**（6.8）：已修订为"版本区间与 skew 硬拒绝（可 `--allow-skew`）；形态偏离只告警"，与 `internal/move/steps.go` 版本门禁及 `compatibility.md` 一致。
2. ✅ **§5.4 熔断**：已定计数单位为"台"，"跳过"不计失败也不清零，"成功"清零该节点计数（PRD §5.4「熔断计数规则」）。
3. ✅ **§5.7 取消**：已定只作用于未开始破坏性步骤的节点，已在跑的不中断（PRD §5.7「取消语义」）。
4. ✅ **§5.4 紧急停止 vs 暂停**：已定为两个独立开关，紧急停止不可自动解除（PRD §5.4「紧急停止与暂停」）。
5. ✅ **§11-3**：已明确"只约束新发起，不中断进行中的批次"（PRD §11 第 3 条）。
6. ✅ **§5.1 结果**：已定 `Skipped` 区分 `interrupted` 与 `busy`/`batch_locked` 两种语义，不得合并（PRD §5.1「结果」）。

> 注：以上为 PRD 层的**建议写法**，均标注"待评审确认"。其中熔断计数粒度与紧急停止/暂停关系属产品语义，仍需业务方签字；代码层的实现待 ferryctl 启动后落地。
