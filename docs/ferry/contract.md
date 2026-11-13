# nodeferry → 上层 的输出契约（冻结）

> 分层：本文件属 `docs/ferry/` 主题区的**契约层**。它只冻结 nodeferry **交出去的东西**
> ——退出码、报告字段、锁争用语义；**不冻结** `ferryctl` 的内部结构、配置格式与审计形态。
> 依据：[prd.md](prd.md)（要什么）、[p0-checklist.md](p0-checklist.md)（现状差多少）、
> [dev-plan.md](dev-plan.md)（本轮做什么，§3 保留了各字段的设计来历）。
>
> **本文是输出契约的唯一事实源。** 其余文档只解释来历，不得另写一套表格；
> 代码与之冲突时以**代码**为准，并回来改本文。

## 0. 为什么会有这份契约

`ferryctl` 会**在进程内复用 `internal/move`**，所以它本来能直接读 Go 结构体。
之所以还要冻结一份对外契约，是因为另外两个消费方也存在，且只看得到 JSON 与退出码：

1. **cron + shell + `jq`**：不写 Go 代码，只按字段与退出码判断；
2. **告警系统**：按退出码区分"失败"与"没执行"。

契约冻结的是**这两个消费方看到的面**，它与 Go 结构体字段同名、同语义。

## 1. 退出码

| 码 | 含义 | 说明 |
| --- | --- | --- |
| 0 | 全部执行成功 | 已经在目标集群、本次只做验收（`verify-only`）也算成功 |
| 1 | **真实失败** | 至少一台在执行中失败；**配置文件/注册表非法或缺失也退 1**（不是用法错误） |
| 2 | 用法错误 | 命令行参数/标志写错、用法不对，**什么都没做** |
| 3 | 本次**未执行**（跳过） | 争用或中止。与"失败"严格区分 |

**混合批次里失败优先**：一批里既有跳过又有失败 → 退 **1**（跳过不掩盖失败）。
只有"没有任何失败、但至少有一台被跳过"时才退 3。

**为什么要单独一个 3**：外部只能拿到退出码。若"跳过"也退 1，告警侧必须去读日志文本才知道
是不是真出事；而"跳过"既不该计入成功率分母，也不该触发协调器的熔断计数。按"非 0 即失败"
写的旧脚本会把它读成失败——升级时**必须**同步调整，见 §5。

## 2. 报告（`--report`）

`--report <file>` 写文件，`--report -` 写 stdout（此时抑制表格等人类可读输出，保证 stdout
就是一份完整 JSON）。**报告是纯输出物**：不落工具状态、不参与下一次决策，删掉它下次运行
行为一字不变。**写报告失败不改变退出码**（只告警）——把一次成功的搬运因为写文件失败翻成
失败，会诱导操作者去撤销一次本来就成功的搬迁。

### 2.1 公共头

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| `schema` | string | 格式版本，当前 `nodeferry.report/v1`。见 §4 |
| `tool` | string | 恒为 `nodeferry` |
| `version` | string | 产生这份报告的工具版本 |
| `kind` | string | `apply`（执行/预检）或 `status`（只读现状）。**决定读 `items` 还是 `nodes`** |
| `startedAt` | string | RFC3339 |
| `elapsedMs` | int | **本次实际总耗时**（`startedAt` 到收尾的真实流逝，**不是逐台耗时之和**——并发时二者差 N 倍）。逐台耗时在 `items[].elapsedMs` |
| `to` | string | 目标集群；空表示没到那一步 |
| `plan` | bool | 是否 `--plan`（零副作用预检） |
| `exitCode` | int | 与进程退出码**同源**，供只拿到文件的消费方判定 |
| `batchLockFile` | string | 本次用的批次锁路径；空=没取锁 |
| `concurrency` | int | 本次批量**实际用的并发度**（同时处于不可逆窗口的机器数上限）；单台路径与 `kind=status` 缺省 |

### 2.2 `kind=apply` → `items[]`（逐台结果）

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| `node` | string | 节点名 |
| `nodeIP` | string | 判定出的地址；没判定出来则为空 |
| `path` | string | `source` / `no-source` / `verify-only`；没走到判定则为空。**由节点现状决定，不由用户选** |
| `outcome` | string | `ok` / `failed` / `skipped` / `planned`，**四值互斥且穷尽** |
| `skipReason` | string | 仅 `outcome=skipped` 有值：`busy` / `batch_locked` / `interrupted`。语义见 §3 |
| `plan` | bool | 这台是不是预检 |
| `migrationDone` | bool | 失败发生在**所有破坏性步骤之后**——搬迁动作已走完，只剩验收 |
| `failedAt` | string | 失败发生在哪一步 |
| `error` | string | 失败原因。**`skipped` 项不带它**（带了就会被当失败读） |
| `elapsedMs` | int | 这台耗时 |

> `migrationDone` 是判断"该重跑验收还是该反向搬"的关键，因此必须显式给出，不能让人去猜。

### 2.3 `kind=apply` → `summary`

`total` / `ok` / `failed` / `skipped` / `planned` / `elapsedMs`。

**跳过单独计数，不并进 `failed`**：并了会让成功率分母与熔断计数同时出错。

### 2.4 `kind=status` → `nodes[]`（逐台现状）

`apply` 的字段一个都不出现；`nodes` 里是事实，不是执行结果。

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| `node` / `nodeIP` | string | 节点名/地址 |
| `collectedAt` | string | 采集时刻（RFC3339） |
| `cluster` | string | 当前身份所属注册集群；空=没有可判定的归属 |
| `clusterKind` | string | 身份完不完整：`member` / `half-join` / `bootstrap` / `detached` / `unregistered` |
| `caFingerprint` | string | 节点实际信任的 CA（公钥 sha256） |
| `kubeletState` | string | `active` / `inactive` / `failed` / `unknown` |
| `kubeletConf` | bool | `/etc/kubernetes/kubelet.conf` 是否存在（身份的第二个必要条件） |
| `bootstrapKubeletConf` | bool | 引导残留是否存在 |
| `clientCertCN` | string | kubelet 客户端证书 CN |
| `certDaysLeft` | int | 证书剩余天数，**负=已过期** |
| `hasLocalProxy` | bool | 这台机器**该不该**有本地代理（判据：nginx-proxy 清单在不在） |
| `proxyUpstreams` | []string | 代理实际指向的控制面 |
| `kubeletServer` | string | `kubelet.conf` 里的 server |
| `kubeletVersion` / `containerdVersion` | string | 版本 |
| `gpuDevices` | int | 宿主 `/dev/nvidia*` 个数；0=无 GPU |
| `health` | []string | **问题清单**，空=没发现问题 |
| `notes` | []string | 给人读的事实说明 |
| `error` | string | 采集失败原因 |

**`hasLocalProxy` 与 `proxyUpstreams` 必须成对看**：控制面（不需要代理）与坏掉的计算节点
（该有代理但读不出）的 `proxyUpstreams` 都是空的，只有 `hasLocalProxy` 能把两者分开。

`health` / `notes` 是**人读文本，措辞随时会改，不是契约**——不要拿它做断言。

## 3. 锁与跳过语义

两层锁**叠加**，不是替代：

| 层 | 挡什么 | 争用时 |
| --- | --- | --- |
| **批次锁**（`--lock <file>`） | 同一台执行机上两个批量作业对撞 | 整批 `outcome=skipped` + `skipReason=batch_locked`，退 **3** |
| **节点锁**（工具内，`~/.cache/nodeferry/locks/`） | 同一台机器被两次搬运 | 该台 `outcome=skipped` + `skipReason=busy`，**不计失败** |

`interrupted` = 整批被中止（人为/超时），该批未碰到的节点仍要出现在报告里。

**什么算"一批"**：由**输入形式**决定，与节点个数无关——用 `--nodes <列表文件>` 给的一律是批量
（列表里只有一台也是），因此 `--lock` 一定生效；`--node` 是单台交互式路径，按设计不取批次锁。
（这条曾按"节点个数 == 1"判断，导致单台列表下 `--lock` 被静默忽略。）

**并发度**（`--concurrency` / `move.concurrency`，默认 4、上限 100；超上限是用法错误退 2 而不是钳值）
决定"同时有几台处于不可逆窗口"，**不**决定任何一台内部的步骤顺序——"顺序即安全"说的是单台内部的
`target-prep`（token 等）必须先于破坏性步骤。三条不可动的语义：结果表与 `items[]` 恒按**列表顺序**
（与完成顺序无关）；**一台失败不中断其余**；中断时**已经在跑**的机器算 `failed`（它们被碰过、
可能停在 limbo），只有连 `Run` 都没进的才算 `interrupted`——"没执行"不能被用来掩盖"动过一半"。

三种跳过的处置方式完全不同，因此**不能合并成一个布尔**：
`busy` 常在重跑即可；`batch_locked` 说明另有作业在跑；`interrupted` 要么重跑要么查原因。

**这把锁只属于 `move`**：`move status` 是只读的，不取批次锁（只读查询没有不可逆窗口，
而搬迁进行中恰恰是最该能查现状的时候）。它的"没执行"因此也不会以退出码 3 出现。

**这不是协调器那把锁**：协调器要在"选哪几台 + 决定搬不搬"这个更大的临界区上加自己的锁。
`--lock` 只保证"同一台执行机上的既定搬迁不并发"。

**锁文件不违反"无状态"**：它是临时文件，进程退出（甚至被杀）即由内核释放，可删、不与任何
历史有关。判断标准是"删掉它是否影响下一次决策"——不影响。审计、冷却、熔断、锁定清单才是状态，
一律不在 nodeferry 里。

## 4. 版本策略

- `schema` 是消费方的判据。**字段只增不改语义**；改语义就换 `nodeferry.report/v1` → `v2`。
- 删除字段视为改语义（先标记废弃再换版本）。
- 空值事实带 `omitempty`，**缺省即 false/0**（如 `hasLocalProxy` 缺省=这台机器不需要代理）。
- **但 `error` 非空表示采集失败**，那时其余事实一律缺省——消费方**不得**把缺省读成
  "采到了、值就是假"。一台失联的计算节点不能因为 `hasLocalProxy` 缺省而被读成"不需要代理"。
- `health` / `notes` / 日志文案**不在契约内**，可随时改。

## 5. 明确不在本契约内（冻结的边界）

- **事件名不在契约内**。`p0-checklist.md` 丁节列的那些事件
  （`skipped_batch_locked` 等）是**协调器写入自己审计**的形态，属决策层。
  nodeferry 只交"事实 + 结论"（报告字段与退出码），由 `ferryctl` 自己映射成事件。
  现在就冻结事件名会把协调器的内部设计锁进 nodeferry 的契约里。
- **协调器的内部结构、配置格式、审计与状态落点**不在契约内。
- **调用方式不在契约内**：`ferryctl` 建议在进程内复用 `internal/move`（壳层只能拿到退出码，
  拿不到 `SkipReason` 这类判据），但这是实现建议，不是契约条款。
- **节点的执行步骤与门禁判据**不在契约内。

## 6. 不向后兼容的变更需要做什么

退出码 3 是**行为变更**：按"非 0 即失败"写的脚本/告警会把它误报成失败。
引入时应与文档、示例同步发布，并让消费方按下面三条区分：

| 情况 | 判据 |
| --- | --- |
| 真失败 | 退出码 1（或 `items[].outcome == "failed"`） |
| 没执行 | 退出码 3（或 `items[].outcome == "skipped"`，看 `skipReason` 决定要不要重跑） |
| 部分跳过 | 退出码 3 + `summary.ok > 0`（有成功的，也确有跳过的） |
