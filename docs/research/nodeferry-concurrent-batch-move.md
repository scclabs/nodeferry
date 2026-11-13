# 并发批量搬运：评估与设计草案（默认 4 台）

> 评估草案，**未实施**。正式行为仍以 [README.md](../../README.md) / [design.md](../design.md) 为准（这两处现在都写"顺序执行"）。
> 对应 `VERSION` 0.5.2；单台耗时基准见 [verification.md](../verification.md)（38.4–43.2 秒/台，非 GPU 环境）。
> 【事实】= 本仓库代码/文档；【判断】= 评估意见。代码只给**符号名**，行号会漂移。

## 0. 结论

1. **需求成立，收益近似线性**。【事实】串行 100 台按实测 40 秒/台 ≈ 67 分钟；按需求方口径 30 秒/台 = 50 分钟。
   【判断】并发 4 后约 17 分钟 / 12.5 分钟（理想上限）。单台耗时一点没变，省下的是"排队"。
2. **代码层面基本已经就绪**。一次搬运的全部可变状态都在 `Session`（`internal/move/move.go`）里，
   `Run` 每台新建一个；`sshx.Client` 自己写着"无状态，可并发复用"；`logging.textHandler`
   的互斥锁在 `WithAttrs` 副本间**共用**（源码注释即此意）；节点锁本就按节点粒度。
   更关键：**并发不改变任何一台内部的步骤顺序**，所以"顺序即安全"这条不变量完全不受影响。
3. **原设计拒绝并发不是因为做不到，而是为了爆炸半径 = 1**（[design.md](../design.md) §5；§7 第 3 条
   已把"分批 + 并发上限"列为**需要重新论证**的待办）。论证结论：并发把"最坏情况下要人工跟进的台数"
   从 1 提到 N，而恢复手段（幂等重跑、`status` 看现状）一点没变——因为工具本来就在**每台机器内部**
   才存在不可逆窗口，跨台之间没有任何逻辑耦合。因此**默认 4 可接受**，代价必须明码标价。
4. **真正的风险不在并发原语，在两处"并发之后才显形"的东西**：
   ① 目标控制面的**整批重复扇出**——每台节点都会做 6–8 条与节点完全无关的 root SSH（读 `admin.conf`、
   读 CA、问 `$HOME`、采集控制面事实、比对运行时文件哈希…），100 台就是近千条；② 报告 `elapsedMs`
   的口径——[contract.md](../ferry/contract.md) 写的是"本次实际总耗时"，当前实现是**逐台求和**，
   串行时二者近似相等，并发后差 N 倍。**已定：语义一个字不改，只把实现修对**（见 §4 / §6 D1）。
5. **建议分两期**：P1 = 并发执行 + 保序 + 日志归因 + 契约口径（可上线，约 0.5–1 天，含文档纪律）；
   P2 = 批次级共享缓存（把控制面扇出从 O(N) 降到 O(1)，等真上 100 台再做）。
   **fail-fast 有意不做**（已定，见 §6 D2）：默认只 4 台并发，最坏 4 台一起卡，而恢复只是一条幂等重跑。
6. **不建议顺手把 `move status --nodes` 也并发**：它是只读的，慢一点无所谓，而并发会让
   "一边搬、一边查现状"这条能力同时向集群施压。真要做，等 P1 稳定后单独立项。

## 1. 现状：一次一台（【事实】）

| 位置 | 现在的行为 |
| --- | --- |
| `internal/move/batch.go` `RunBatch` | `for i, n := range nodes` 顺序调 `Run`；注释里写明"顺序，不并发"并给出理由 |
| `internal/move/move.go` `Run` | 每台新建 `Session`、解析身份、按现状选路、串行跑 5 步（`DefaultSteps` / `NoSourceSteps` / `VerifyOnlySteps`） |
| `internal/move/lock.go` | 两层锁：批次锁 `AcquireFileLock`（整批一把）+ 节点锁 `AcquireLock`（`flock`，按 `sanitize(node)` 分文件） |
| `internal/cli/move.go` | `--nodes <文件>` 走 `runBatch`，表头写"顺序执行，一台一台进不可逆窗口"；`--node` 走 `runOne`，不取批次锁 |
| `internal/move/nodes.go` `ParseNodeList` | 已按首次出现去重；注释承诺"批量执行按这个顺序一台一台来" |

文档里"顺序执行"是**公开承诺**，共三处主口径：[README.md](../../README.md)（快速开始）、
[design.md](../design.md) §5、[runbook.md](../runbook.md)（批量结果表后）。

【事实】需求方现在已有的绕过办法写在 [runbook.md](../runbook.md)：*"需要多台并行时，用同一个列表文件
起多个进程、各带自己的 `--node`：每台有独立 `flock` 锁，不会互相踩——但请自己控制同时处于窗口中的台数。"*
这条既证明需求真实存在，也说明**当前形态把并发度交给了人的手**：没有上限、没有进度、没有统一结果表、
没有统一退出码。

## 2. 并发安全审计

逐项过一遍"哪些东西会被 4 台同时碰"。**没有任何一项构成阻塞**，五项需要动手。

| 关注点 | 现状（判据） | 判定 | 动作 |
| --- | --- | --- | --- |
| 每台的执行状态 | `Run` 内 `s := &Session{...}`；`joinEnvRemote` / `joinTokenSecret` / `toolsDirByHost` / `facts` 全在 `Session` 上 | 天然隔离 | 无 |
| 包级可变状态 | `internal/move` 的包级 `var` 只有 `embed` 的脚本字符串、`regexp.MustCompile`、哨兵错误与常量切片 | 只读 | 无 |
| SSH 通道 | `sshx.Client` 每个调用 `exec` 起独立 `ssh` 子进程并自成进程组；客户端本身无字段变更 | 可并发 | 无 |
| 日志 | `logging.textHandler.Handle` 整条记录一次 `Write`，锁是 `*sync.Mutex`，`WithAttrs` 浅拷贝**共用同一把锁** | 行级原子 | **改**：并发下需要每行可归属（见 §3.3） |
| 批次锁 | `AcquireFileLock` 在动任何节点之前取，`defer release()` | 正确，但**必须等所有在跑的收尾** | **改**：`wg.Wait()` 必须在 `release` 之前 |
| 节点锁 | `Run` 内按"解析出的节点名"加锁，粒度即节点 | 与并发正交 | 无 |
| 目标控制面的 join-env | `joinEnvRemotePath(toolsDir, s.NodeName)`，落点含节点名；`stepJoin` 从控制面取回后立刻 `dropJoinEnv` | 不同节点不同文件 | **加固**：`sanitize` 把 `.` `-` `:` 都映射成 `-`，两个不同名字可能撞同一路径（并发下才真正可达） |
| bootstrap token | 每台 `createJoinToken` 各自签发、各自 `dropBootstrapToken` | 天然独立 | 无 |
| staging 推送 | `pushRuntimeConfigToStaging` 只写**该节点自己的** `toolsDir/staging` | 天然独立 | 无 |
| 集群级只读检查 | `checkTargetReady`（CA / `/readyz` / 版本 / 运行时漂移）、`CiliumPool`、`ciliumAgentState` | 并发安全，但**每台重复做一遍** | **改（P2）**：按批次共享（见 §3.5） |
| 报告 | `Report.AddItems` 按 `items` 顺序折算 | 可保序 | **改**：写入按下标而非 append（见 §3.2） |
| 人读输出 | 表头 / 表格 / 汇总在最后统一打印；进度行用 `i+1/len` | 需改文案 | **改** |
| 中断语义 | 顺序时"剩下的根本不会开始"；现在是循环里检查 `ctx.Err()` | 需要新规则 | **改**：区分"在跑"与"未启动"（见 §3.4） |

【判断】这张表就是"这个改动比看上去小"的依据：并发不是把单台逻辑重写，而是**换掉一个 `for` 循环**，
再补上四件外围的事：保序、日志归因、中断规则、契约口径。

## 3. 设计提案

### 3.1 入口：一个标志、一个配置项

| 层 | 名字 | 默认 | 说明 |
| --- | --- | --- | --- |
| 命令行 | `--concurrency N` | 不写 = 取配置（默认 4） | `move` **本地**标志（与 `--lock` 同类，不挂持久标志：`status` 不需要它） |
| 配置 | `move.concurrency` | `4` | `internal/config` 的 `Move` 结构加 `Concurrency int` |
| 环境 | `NODEFERRY_MOVE_CONCURRENCY`（可选） | — | 只有想与既有 `NODEFERRY_STEP_TIMEOUT` 取齐时才加 |

- 取值判据沿用仓库既有纪律：**"给过"才覆盖配置**，用 `cmd.Flags().Changed("concurrency")`，
  与 `resolveTimeouts` 同一套写法；`Options.Concurrency` 加注释声明"仅批量路径使用"（`LockFile` 已是先例）。
- `--node` 单台路径收到 `--concurrency` 时**明确提示本路径不适用**，不静默忽略——`batchLock`
  已经为 `--lock` 建立了这个先例（"旗标被静默忽略比拒绝更糟"）。
- 合法区间 `1 ≤ N`；`N > len(nodes)` 时只启动 `len(nodes)` 个（不报错，等于"全并发"）。
- **上限 16**（2026-11-11 已定，**2026-11-13 改为 100**）：`N > 上限` 直接按用法错误拒绝（退 2），而不是静默钳到上限——静默钳值会让人以为"我设的 100 生效了"。
  理由：这个数字直接等于"最坏情况下同时卡在窗口里的机器数"，写错一个零的代价是 100 台一起进 limbo（见 §6 D3）。

### 3.2 执行模型：索引保序的 worker 池

```
items := make([]BatchItem, len(nodes))          // 按下标写 → 顺序天然等于列表顺序
sem   := make(chan struct{}, n)                 // n = 归一化后的并发度
var wg sync.WaitGroup
for i, node := range nodes {
    select {
    case <-ctx.Done():                          // 停止投喂，未启动的标 SkipInterrupted
        markRestSkipped(items, nodes[i:]); break loop
    case sem <- struct{}{}:
    }
    wg.Add(1)
    go func(i int, node string) {
        defer wg.Done()
        defer func() { <-sem }()
        ... Run(...) → items[i] = BatchItem{...}
    }(i, node)
}
wg.Wait()                                       // ★ 必须在 release() 之前
```

四条硬约束，每条都有前例可循：

1. **保序**：结果写 `items[i]`，不用 channel 收结果。顺序是契约的一部分——表尾的逐台重跑命令、
   `--report` 的 `items[]` 都按列表顺序被人读、被 `jq` 读。测试要**故意让第 1 台慢于第 3 台**来钉住它。
2. **`wg.Wait()` 先于批次锁释放**：否则进程"看起来结束了"却还有机器在窗口里动，而锁已经放给别人。
   这是并发版**最容易写错且后果最难查**的一条。
3. **一台失败不打断其余**：worker 只记录自己的失败，不 `cancel()` 共享 ctx（与现状语义一致）。
4. **中断只掐"未启动"**：这里说的"只掐未启动"指的是**投喂**——不再起新的；已经在跑的 worker 会
   被取消 ctx、当前步骤**立刻中止**（不是"让它跑完"），凭据清理（`dropJoinEnv` / `dropBootstrapToken`）
   走 `WithoutCancel`、中断后照样执行完。未启动的标 `SkipInterrupted`，在跑的记 `failed`，
   `RunBatch` 返回 `ctx.Err()` → CLI 退 **1**（有失败时失败优先于跳过；真机数据见
   [verification.md](../verification.md) §0.1）。**不能"返回了但还在动"**。

   > 真机修正（2026-11-11）：本节初稿写的是"已在跑的继续走完"，实测是**在跑的步骤会被取消**——SIGINT
   > 落在 `cutover` 里会把节点停在"kubelet 已停、身份还在"的中间态，重跑前得先 `systemctl start kubelet`
   > （恢复步骤已写进 [runbook.md](../runbook.md) §3.4）。

进度日志改成"两个口径"：`开始 3/100`（投喂时）与 `完成 7/100 成功`（收尾时），用 `atomic.Int64` 或
一个小互斥计数器。人读表尾补一行"并发 4，实际总耗时 16m42s"，否则并发之后"耗时"这个词会读不懂。
### 3.3 日志归因（必做，否则并发下日志不可读）

【事实】现在 `Run` 把调用方传进来的 logger 直接塞进 `Session`，大量日志**不带节点**：

- `move.go`：`log.Info("步骤完成", "step", st.ID, "elapsed", ...)`
- `steps.go`：`s.Log.Info("旧身份已删除（节点上不留任何副本…）")`、`s.Log.Info("token 已生成并校验…", ...)`

串行时靠上下文能读懂，并发时这些行会与另外三台的输出交错，**读者无法判断是哪台**。

【建议】`Session` 一律持有**已带节点属性**的 logger：

```
s.Log = log.With("node", strings.TrimSpace(opts.Node))   // 构造时
... resolve 后 ...
s.Log = s.Log.With("nodeName", s.NodeName, "nodeIP", s.NodeIP)
```

`textHandler.WithAttrs` 返回的副本共用同一把锁（源码注释明写），因此**派生 logger 仍是行级原子**，
不会因为加了属性而串行化变差。注意 `internal/move/output_test.go` 里那些直接构造
`&Session{Log: ...}` 的用例不受影响（它们断言的是子串，属性由 `Run` 加）。

### 3.4 中断与失败：一句话规则 + 一处文案

| 情形 | 分类 | 依据 |
| --- | --- | --- |
| 未启动（连 `Run` 都没进） | `outcome=skipped` + `skipReason=interrupted` | 契约 §3 原义："该批未碰到的节点仍要出现在报告里" |
| 已在跑、被 ctx 掐断 | `outcome=failed`（**不是** skipped） | 它确实被动过，可能停在 limbo；说成"没执行"是撒谎 |
| 已在跑、某步真失败 | `outcome=failed` + `failedAt` | 不变 |

【建议】第二类的 `error` 要加一句人话，例如
`整批被中断：本台已在执行中，状态以 status 为准: <原错误>`——否则报告里只有一行 `context canceled`，
看表的人不知道该重跑还是该去看现状。**分类与退出码都不用动**，动的只是文案。

### 3.5 目标控制面扇出（P2，也是安全性收益）

【事实】一次单台搬运打向**目标控制面**的 root SSH，按符号名数一遍（每台都重做一遍）：

| 调用点 | 条数 | 是否与节点有关 |
| --- | --- | --- |
| `cluster.FromControlPlane`（读 `admin.conf`） | 1 | 无关 |
| `controlPlaneCA`（preflight，读 `ca.crt`） | 1 | 无关 |
| `targetCPToolsDir`（`toolsDir` 含 `~` 时问 `$HOME`） | 0–1 | 无关（但缓存是**会话级**，每台重问） |
| `nodefacts.Collect`（目标控制面事实） | 1 | 无关 |
| `checkRuntimeDrift` → `fileSHA256` ×2 | 2 | 无关 |
| `controlPlaneCACertHash`（target-prep） | 1 | 无关 |
| `pushRuntimeConfigToStaging`（仅漂移时） | 0–1 | 无关 |
| `kubeadm token create` / 写 join-env / `test -s` / 读回 / `rm` | 5 | 有关，每台必须做 |

即**每台 6–8 条与节点完全无关的控制面 SSH**。100 台 ≈ 600–800 条重复的 root 登录；并发 4 时这
不再是"分摊在 50 分钟里"，而是稳态 1 条/秒量级（单台全程约 11–13 条控制面 SSH 摊在 40 秒的一辈子里，×4）。单看 4 台毫无压力，但它随并发度线性上涨、且全叠在同一个 sshd 上，带来两个后果：
① 并发度一提高（8、16）就先在控制面的 sshd 上撞墙（`MaxStartups` 默认 10:30:100）；
② **同一个集群级故障会被 N 台同时发现**，而在窗口内暴露时，就是 N 台同时卡住。

【建议】P2 引入一个 `BatchShared`（`nil` = 单台路径，行为一字不变），用 `sync.Once` 缓存
"与节点无关"的那几项：目标控制面 `toolsDir` / `Facts` / CA 指纹 / CA hash / 运行时文件摘要 /
`CiliumPool` / 两个 `cluster.Client`。缓存规则要保守：**失败不缓存**（一次抖动不该污染整批）。
顺带把 `cluster.New` 里 `QPS=50` 从"每台一份"收成"全批一份"，让 apiserver 的压力可预测。

这一步真正的价值不是省时间，而是**把"集群级门禁"与"节点级门禁"分开**：前者的结论对整批相同，
本该只判一次、且在打开任何窗口之前判。

### 3.6 安全：并发换掉的到底是什么

| 并发度 N | 最坏同时处于窗口中的台数 | 一次集群级故障的代价 | 100 台实际总耗时（40s/台） |
| --- | --- | --- | --- |
| 1（现状） | 1 | 1 台待跟进 | ≈ 67 min |
| 4（需求默认） | 4 | ≤ 4 台待跟进 | ≈ 17 min |
| 8 | 8 | ≤ 8 台 | ≈ 8.5 min |
| 16 | 16 | ≤ 16 台 | ≈ 4.3 min |

【判断】"爆炸半径"这个词在跨台场景里其实被误用了：**同一台机器内部的窗口才是真不可逆的**，
跨台的窗口彼此独立——A 卡住不会让 B 卡住，`--reset`、源集群记录、代理 upstream 全是每台各一份。
所以并发真正的代价是**"待人工跟进的台数"**，而不是"正确性"。而待跟进的处理动作本来就只是一条命令：
重跑同一份列表（幂等）或 `status` 看现状。这让默认 4 的代价可以接受。

三条配套措施（按性价比排序）：

1. **窗口宽度可见**：批次开始时打一条 `并发 4（最坏 4 台同时处于不可逆窗口）`，并在 `--report` 里给出
   `concurrency`。不写在报告里，事后就没法解释"为什么那天 4 台一起坏"。
2. **`--concurrency 1` 必须是真正的一台**：运维遇到集群抖动时，回退手段就是一个数字，而不是换一版二进制。
3. **可选 fail-fast**：首次出现"窗口内失败"后**停止投喂新的**，已在跑的不打断。它直接违背现有承诺
   "一台失败不中断其余"，所以**只能做成开关、不能当默认**（见 §6 D2）。

还有一条既有局限要在文档里说清：`flock` 只管**同一台执行机**。并发度提高会放大"两台执行机各带 4 台"
的碰撞面，批次锁对此无能为力——这一点现在写在 `lock.go` 与 `design.md` 里，改完要重新强调一遍。

## 4. 契约影响（[contract.md](../ferry/contract.md)）

| 字段 | 现状 | 并发后 | 处理 |
| --- | --- | --- | --- |
| `elapsedMs`（头 + `summary`） | 契约写"本次实际总耗时"，实现是**逐台求和** | 求和在并发后差 N 倍 | **只改实现**：改成 `startedAt` 到收尾的真实流逝；字段名、类型、词义一字不动，不加同义新字段 |
| `elapsedMs`（`items[]`） | 这台耗时 | 不变 | 无 |
| `outcome` | `ok/failed/skipped/planned` 四值穷尽 | 不变 | 无 |
| `skipReason` | `busy/batch_locked/interrupted` | 不变 | 无 |
| `concurrency` | 无 | 可选新增（头） | 想事后解释"为什么那天 N 台一起坏"就加；不加也不影响任何既有字段（§6 D1b） |
| `endedAt` | 无 | **不加** | `startedAt` + `elapsedMs` 已经够了，多一个字段就多一份契约面 |

说明：

- **为什么是"改实现"而不是"改语义"**：契约原文就是"本次实际总耗时"，而逐台求和只是**串行实现下碰巧
  等于它**。并发把这个"碰巧"戳破了，所以把实现对齐契约原文——字段名不改、词义不改、`schema` 不升，
  也不新增同义字段（"节点秒"没有消费方；要看逐台耗时，`items[].elapsedMs` 与结果表的"耗时"列都还在）。
- **`schema` 保持 v1**：字段名、类型、词义都没动，只是把实现修对（若坚持"实现即契约"的严格读法，才需要升 v2——这是 §6 D1）。
- **契约里补一句**：`summary.elapsedMs` 恒等于报告头 `elapsedMs`，**不等于**逐台耗时之和（并发时二者不同）。
- 工具侧连带：`tools/docscheck` 的 **检查 C** 要求 `report.go` 里每个 JSON 字段都出现在 contract.md，
  漏写就是 `make ci` 红；**检查 E** 要求 `tick-a/b/win.sh` 三份台账 jq 程序逐字一致，
  改列必须三份同改。这两条会把"忘了同步"从一个礼拜后的困惑变成提交前的红灯。

## 5. 测试计划

现有批次测试（`internal/move/batch_test.go`）在并发版下**语义不变、应该继续通过**：
"一台失败不中断其余"、"中断时未碰到的标 skipped"、"批次锁被占整批跳过"、"跳过 ≠ 失败"。

新增（关键是**不要引入全局可变状态**做测试钩子，否则 `-race` 与并行测试都会咬人）：

| 测试 | 判据 |
| --- | --- |
| 保序 | 注入慢的第 1 台、快的第 3 台，断言 `items` 顺序 == 列表顺序 |
| 真并发 | 注入一个记录"同时在跑的最大值"的 `runOne`，断言 == 4（而不是 1） |
| 中断分类 | 取消 ctx 后：未启动的 `Skipped/SkipInterrupted`，在跑的以 `failed` 出现在结果里（当前步骤被取消），`RunBatch` 返回 `ctx.Err()` |
| 锁释放时机 | 注入的 `runOne` 阻塞到被测函数返回前一刻，断言批次锁仍被持有（"返回了但还在动"= 红） |
| 并发度归一化 | `N=0/-1` 报用法错误；`N > 16` 被拒（退 2）；`N > len(nodes)` 只起 `len(nodes)` 个（等于全并发，不算错） |
| `elapsedMs` 口径 | 4 台并发、每台注入 200ms 的假 `runOne`：断言报告 `elapsedMs` ≈ 200ms（真实流逝），不是 800ms（求和） |
| 单台路径不受影响 | `--node` + `--concurrency` 给出提示且不改行为（与 `--lock` 同款） |

做法建议：把 `RunBatch` 的循环抽成一个内部的 `batchRunner` 结构体，`runOne func(...)` 是它的字段，
默认指向 `Run`。测试构造 `batchRunner` 时换成假函数——**确定、无锁、不影响其它包**。
比"让假 ssh 睡 200ms 再看墙钟"稳得多（后者在 CI 上必然偶发）。

`make ci` 已经包含 `test-race`（`Makefile` 的 `test-race` 目标），并发代码必须在它下面通过。

## 6. 待决策

| # | 问题 | 建议 |
| --- | --- | --- |
| D1 | （**已定 2026-11-11**）`elapsedMs` 改成真实流逝还是升 `schema` v2？ | **语义不变**（"本次实际总耗时"），只把实现改成真实流逝；`schema` 保持 v1；不新增同义字段 |
| D1b | （**已定 2026-11-11**）报告头要不要加 `concurrency`？ | **加了**（`omitempty`，单台路径与 `status` 缺省）：一个字段换事后能解释"为什么那天 N 台一起坏"，且不动任何既有字段 |
| D2 | （**已定 2026-11-11**）要不要 `--fail-fast`（首次窗口内失败就停止投喂）？ | **P1 不做**，保持"一台失败不中断其余"。理由：默认并发只有 4，最坏也就是 4 台一起卡，而恢复只是一条幂等重跑；常见失败是单台的，fail-fast 会把一次作业拆成好几次。规则本身（"窗口内失败才停"优于"任何失败都停"）留档，等有真实失败样本再评估 |
| D3 | （**2026-11-11 已定**，**2026-11-13 改**）`--concurrency` 要不要硬上限？ | **上限 16 → 100**；`N > 上限` 按用法错误退 2（什么都还没做）。改的理由：生产要迁几百台节点，16 会成为工具层的硬堵点；100 是"最坏同时进不可逆窗口的台数"这一语义下业务方已确认接受的值 |
| D4 | 是否立刻做 P2 共享缓存？ | **不做**：P1 先上；100 台是 P2 的触发条件，但实测 4 并发已把 100 台压到分钟级 |
| D5 | `move status --nodes` 是否也并发？ | **不做**：只读查询没有不可逆窗口，快的需求不值当为它再开一条并发路径 |
| D6 | 是否加 `NODEFERRY_MOVE_CONCURRENCY`？ | **不加**：它只是一个运营旋钮，`--concurrency` / `move.concurrency` 已够；少一个"到底哪层生效"的疑点 |

## 7. 落地记录（2026-11-11 已完成）

P1 已按下面的清单实现并过了 `make ci`（含 `-race`）：

| 文件 | 改了什么 |
| --- | --- |
| `internal/config/config.go` | `Move.Concurrency` + `DefaultConcurrency`/`MaxConcurrency` 常量 + `ValidateShape` 区间校验 |
| `internal/move/batch.go` | `runBatchWith` 保序并发 worker 池（先取槽位再起 goroutine）、`wg.Wait()` 先于放锁、中断分类（未启动=interrupted、在跑=failed）、`EffectiveConcurrency`；`runOne` 作为**参数**注入（不用包级钩子） |
| `internal/move/move.go` | `Options.Concurrency`；`Session.Log` 先带 `node`（输入）、resolve 后补 `nodeName`/`nodeIP`；`Run` 内全部日志改走 `s.Log` |
| `internal/move/report.go` | `finish()` 按 `startedAt` 算真实流逝（`StartedAt` 为零时回退求和）；新增 `concurrency` 字段 |
| `internal/cli/move.go` | `--concurrency` 标志（本地）、`Args` 里拦超限（退 2）、`--node` 路径提示不适用、表头/表尾文案、报告写 `concurrency`、中断时失败优先于跳过 |
| 测试 | `EffectiveConcurrency` 取值链/上限；同时在跑恰好 = N（屏障断言）；极端失序下仍保序；worker 未收尾时批次锁仍被持有；中断分类；4 台并发墙钟 ≈ 单台耗时而不是求和；CLI 超限退 2 与单台提示 |

**有意没做**：fail-fast（D2）；P2 共享缓存（D4）；`status` 并发（D5）；环境变量（D6）；
把执行机上的跨进程并发拼装成官方用法（旧办法已在 `runbook.md` 里降级为"不再需要"）。

**文档口径**：`docs/verification.md` 与 `docs/ferry/dev-plan.md` 里"经 `--force` 顺序执行"的 **0.4.0 实测记录保持原样**——那是历史测量条件，不是当前行为的承诺。并发后的真机数据另起一节（verification.md §0.1），旧数字一个字没改。

## 8. 原始改动清单（存档）

**代码**（P1）

- `internal/move/batch.go`：worker 池、保序、`wg.Wait()`、中断规则、进度计数、注释重写（现在的注释
  明确否定了并发，必须换成"为什么改、代价是什么"）。
- `internal/move/move.go`：`Options.Concurrency`（注释标明仅批量）；`Session.Log` 带节点属性。
- `internal/config/config.go`：`Move.Concurrency` + `Default()` = 4 + `ValidateShape` 校验。
- `internal/cli/move.go`：`--concurrency` 标志、`Changed` 判据、`--node` 路径的提示、表头/表尾文案。
- `internal/move/report.go`：`finish()` 把 `elapsedMs` 改成 `startedAt` 到收尾的真实流逝（头与 `summary` 同值）；头可选加 `concurrency`。**不新增任何计时字段**。

**文档**（"顺序执行"是公开承诺，一处不改就是撒谎）

- [README.md](../../README.md)（快速开始 + 只有一条编排命令一节的批量说明）
- [design.md](../design.md) §5 与 §7 第 3 条
- [runbook.md](../runbook.md)（批量结果表后的五条要点；"起多个进程"那条要降级/删除）
- [verification.md](../verification.md)（实测口径注明"顺序执行"）
- [ferry/prd.md](../ferry/prd.md)、[ferry/p0-checklist.md](../ferry/p0-checklist.md)、
  [ferry/control-plane.md](../ferry/control-plane.md)、[ferry/dev-plan.md](../ferry/dev-plan.md)
- [ferry/contract.md](../ferry/contract.md)（字段表）
- `deploy/scheduled-ferry/README.md` + `summarize.sh` + `tick-a/b/win.sh`（若采纳 D1b 的 `concurrency`；
  `docs/scheduled-ferry-test.md` 里的 `jq` 示例一并改）
- `CHANGELOG.md` 的 `[Unreleased]`

**验收**：`make ci`（格式 / vet / `-race` / 文档一致性 / 构建）已通过；并发行为由单元测试钉住
（同时在跑恰好 N、保序、锁释放时机、中断分类、墙钟耗时）。**真机已测**（2026-11-11，执行机 = 集群 A
控制面，清单 3 台、并发度钳到 3）：往返各一次真搬 —— A 向（无 `--force`）墙钟 **50.5 s**、
B 向（带 `--force`）墙钟 **44.7 s**，同日串行基线 126.1 s / 130.8 s；`--plan` 并发 **3.5 s** vs
`--concurrency=1` **6.8 s**。完整记录（含报告头字段与产物路径）见
[verification.md](../verification.md) §0.1，上线记录见
[deploy/scheduled-ferry/README.md](../../deploy/scheduled-ferry/README.md)。
