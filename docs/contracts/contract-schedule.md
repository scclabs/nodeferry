# 契约：时间窗调度（schedule）

> 本文定义 hub 内置时间窗调度的行为契约：期望集群怎么算、决策结论有哪些、act 模式的
> 不变量、以及三个落盘文件（决策日志、已发起账本、hold 文件）的格式与语义。
> 配置字段见[运行手册](../runbook.md) §4；提交面的准入（含边界保护期）见
> [本机提交面契约](contract-submit.md) §3.2 第 7 条。

## 0. 名词

| 名词 | 含义 |
|---|---|
| 窗口 | 每日工作时段 `window.start`–`window.end`（按配置时区，不支持跨午夜） |
| 边界 | 窗口起点与终点两个时刻；起点边界方向为 `work`，终点边界为 `off` |
| 期望集群 | `Desired(now)`：工作日且窗口内 → `workCluster`，否则 → `offCluster` |
| 漂移 | 一台 `membership == assigned` 的受控节点当前不在期望集群 |
| 评估 | 每 `evaluateInterval` 一次的只读计算；结论写入决策日志 |

## 1. 期望与判定（纯函数）

| 项 | 决定 |
|---|---|
| 期望集群 | `Desired(now, loc, window, calendar)`：纯函数，可回放历史时刻 |
| 工作日 | 日历标记优先（`holiday` / `workday`），无标记按星期；查询日期超出"覆盖至"即 `guard_failed`，不猜 |
| 可搬条件 | `membership == assigned` 才可能被判为漂移；其余状态记 `skipped`，由人处理 |
| 离线节点 | 清单里的节点在 hub 视图中但处于离线（`Online == false`）时单列为 `offline`，隔离在本次搬动名单之外（不连坐在线漂移节点）；存在离线受控节点时整体不判 `converged`（截止前为 `waiting`，超截止为 `deadline_miss`） |
| 视图完整性 | 清单里的节点不在 hub 视图中 → 该台记 `unknown`，整体不得判 `converged` |
| 窗口两端 | 边界时刻本身属于窗口之后（右开）：07:00:00 已是工作时段，20:00:00 已是其余时段 |
| 热加载 | 日历文件（`calendar`）与节点清单文件（`nodes`）按文件元数据（修改时间与大小）变化在评估周期自动热加载，无需重启 hub；加载或解析失败进入 `guard_failed`，修复后自动恢复 |

## 2. 决策结论（verdict）

每次评估恰好一个结论，日志只用这一组值：

| 值 | 含义 | 会搬动吗 |
|---|---|---|
| `disabled` | `schedule.enabled: false` | 否 |
| `held` | hold 文件存在 | 否 |
| `guard_failed` | 守卫不过：时区、日历（缺失/格式错/过期）、清单（缺失/空） | 否 |
| `converged` | 全部受控节点已在期望集群 | 否 |
| `waiting` | 有漂移但 hub 忙，或存在离线/未知受控节点，未超截止 | 否 |
| `deadline_miss` | 有漂移且忙，或存在持续离线的受控节点，超过截止（最近边界 + `deadlineWait`），本次放弃 | 否 |
| `act` | 有漂移、可以发起（非终态） | act 模式下是 |

`busy` 不再作为独立结论：忙且未超截止即 `waiting`，超过即 `deadline_miss`。

## 3. act 模式的不变量

1. **每个边界至多发起一次**：已发起的边界记入账本（`<decisionLog>.fired`），
   重启后仍生效。账本在提交**之前**写入——提交途中崩溃，重启后也不会重复发起。
2. **只在发起窗口内动手**：边界之后 `deadlineWait` 之内。超过不补跑，留给下一次边界。
3. **方向由窗口配置决定**：起点边界只搬向 `workCluster`，终点边界只搬向 `offCluster`。
   边界与窗口对不上（窗口被改过）时方向不明，不发起。
4. **复用人工路径**：搬动经进程内 `Submit` 提交，冷却、批次锁、就绪核对全部沿用；
   审计中以 `scheduler` 身份记录。批次被拒（如批次锁冲突）时该边界视为已消耗，交给人工。
5. **不放行业务负载**：定时提交固定不启用 `allow_workloads`，源节点上仍有非 DaemonSet、非静态、未结束的业务 Pod 时，决策拍按台跳过该节点；后台批次结束时若存在被跳过或执行失败的节点，hub 向 `notifyCmd` 补发一次 `move_failed` 异常告警。

## 4. 边界保护期（对人工批次的约束）

边界前 `protectLead` 到边界后 `deadlineWait` 之间，人工 `move` 整批拒绝（两侧都拦，
细则见[本机提交面契约](contract-submit.md) §3.2 第 7 条）。定时器自身的提交不受此限。
该保护在 `schedule.enabled: true` 即生效，**含 observe 模式**——observe 也要保护：
它证明的是"这个时段该留 lock 给收敛动作"这一运维承诺，与是否真的自动搬动无关。

## 5. 落盘文件

| 文件 | 格式 | 语义 |
|---|---|---|
| 决策日志 `decisionLog` | JSON Lines，每评估一行：`time`（RFC3339）、`desired`（`work`/`off`）、`verdict`、`rows`（逐节点）、`act`（仅 act 模式） | 只追加不改写；按 `decisionLogRetentionDays` 清理，无法解析的行拒绝清理 |
| 已发起账本 `<decisionLog>.fired` | 每行一个边界的 RFC3339（UTC） | 追加写；存在即"该边界已消耗" |
| hold 文件 `holdFile` | 内容被忽略，存在即开关 | 存在 = 冻结（`held`）；删除即恢复 |

写失败只记录到 hub 标准日志，不中止循环；下一个周期重试。

## 6. 告警（`notifyCmd`）

`schedule.notifyCmd` 是一条固定的外部命令（绝对路径、可执行文件，启用时配置校验把关）。
hub 以 argv 形式 `exec` 它（不经 shell、无参数替换），事件以一行 JSON 从 stdin 传入：

```json
{"time":"2026-11-20T07:02:00+08:00","verdict":"guard_failed","reason":"guards failed: calendar does not cover this date"}
```

| 项 | 决定 |
|---|---|
| 告什么 | `guard_failed`（调度停摆，须修配置）、`deadline_miss`（本次收敛放弃）、`moved`、`move_failed`（act 发起被拒，或后台批次结束时存在被跳过/失败节点） |
| 不告什么 | `converged` / `waiting` / `disabled` / `held`——它们是正常运行 |
| 去重 | 同一 verdict 连续出现只告一次；verdict 翻转后才再告。去重状态不持久化：hub 重启会再告一次（多告比漏告安全） |
| 失败语义 | 命令非零退出、超时（5s）都只记 hub 日志，不影响评估与搬动 |
| 原因字段 | `reason` 必须可行动：守卫错误本身、被拒原因、发起的节点与方向 |

告警在 `schedule.enabled: true` 时生效（含 observe——`guard_failed` 与搬不搬动无关）。
