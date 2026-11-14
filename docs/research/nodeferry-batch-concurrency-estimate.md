# nodeferry 批量搬运并发度与总耗时估算

调研时间：2026-11（以仓库现状与检索到的内容为准）
关联文档：[nodeferry-concurrent-batch-move.md](nodeferry-concurrent-batch-move.md)（并发设计评估）、[../design.md](../design.md) §5、[../archive/verification.md](../archive/verification.md) §0 / §0.1、[apiserver-concurrency-test/README.md](apiserver-concurrency-test/README.md)（SSH 扇出调研）

标注约定：**【事实】**＝可在仓库或来源中查证；**【推断】**＝基于事实的工程估算，未经真机验证。

---

## 0. 结论

1. **Kubernetes 没有"同时 join 节点数"的官方上限**。【事实】官方限制是单集群总节点数：v1.37 支持最多 5,000 个节点，并称其为推荐值而非硬性限制（[Considerations for large clusters](https://kubernetes.io/docs/setup/best-practices/cluster-large/)）。
   - 【事实】2026-11-13 实测：apiserver 侧余量很大，几百并发时 APF 占用不到 1 个 seat，apiserver CPU 仅 73–89 m。集群侧不是瓶颈。
   - 【事实】**真正先卡住的是 SSH 扇出**：nodeferry 的 `APIServer` 钉在 `ControlPlanes[0]` 单台，所有节点操作都经由它的 sshd。详见 [apiserver-concurrency-test/README.md](apiserver-concurrency-test/README.md)。

2. **并发硬上限已提到 100**。【事实】`internal/config/config.go` 的 `MaxConcurrency = 100`，已提交（`e2702ce`），超过按用法错误拒绝（退出码 2），不静默钳值。`deploy/scheduled-ferry/tick-win.sh` 的 `CONCURRENCY_MAX` 同为 100，crontab 显式给 `CONCURRENCY=100`。

3. **实际可执行并发受 SSH 限制，不等于 100**。【事实】实测（`maas-mc01` 上 30 并发）：
   - 默认 `MaxStartups 10:30:100` 下，即使启用 ControlMaster 复用，冷启动仍有丢连（6/30）。
   - 预热 master 后，`MaxSessions`（10）限制使并发会话被拒（5/30）。
   - `.21` 已设为 `MaxStartups 100:30:500`，并保持。
   - 【推断】在会话限流（每个 ControlPath 上限约 8，超出排队）实现并实测通过之前，**建议并发不超过约 10**。更高并发需以 apiserver 调研文档 §4 的分级爬坡结果为准。

4. **单台耗时基准**。【事实】非 GPU 环境实测 38.4–43.2 秒/台（[verification.md §0](../archive/verification.md)）；并发 3 时 44.7–50.5 秒，并发 5 时 33–49 秒，低并发下单台基本不被拖慢（[verification.md §0.1](../archive/verification.md)）。GPU 路径尚未真机验证。

5. **总耗时估算**（单台按约 40 秒，并发拖慢按 +20%~+75%，**假设并发已可稳定执行**）：

| 并发度 | 方式 | 理想耗时 | 含并发拖慢 | 备注 |
|---|---|---|---|---|
| 1（串行） | 100 台逐台 | ~67 分钟 | ~67 分钟 | 基准 |
| 4（原默认） | 25 波 | ~17 分钟 | ~17–20 分钟 | 与设计文档一致 |
| 10（SSH 安全上限，推断） | 10 波 | ~7 分钟 | ~7–9 分钟 | 未经 SSH 层爬坡验证 |
| 100（工具上限） | 1 波 | ~40 秒 | 未知 | **受 SSH 限制，当前不可直接执行** |

6. **推荐做法**：
   - 现状下，建议以 `--concurrency` 不超过约 10 执行，并在执行前确认 `.21` 的 `MaxStartups` 为 `100:30:500`。
   - 若要提高并发，先完成 SSH 层的会话限流，再按 apiserver 调研文档 §4 的档位（10 → 25 → 50 → 100）逐档压测，每档观察单步耗时是否变长、sshd 日志是否出现 `drop connection` 或 `Session open refused`。
   - 不建议直接一次性 100 并发。

---

## 1. 并发 100 的风险

【推断】

- **爆炸半径变大**：设计文档的核心论断是"同时处于不可逆窗口的台数 = 并发度"。并发 100 时，100 台 GPU 节点可能同时离线，共享依赖（代理 upstream、目标集群 token、镜像仓库）出问题时影响整批。
- **失败面变大**：并发 4 时失败需人工跟进 4 台，并发 100 时可能数十台，结尾的重跑清单会很长。
- **SSH 扇出**：这是当前最主要的风险，见 §0 第 3 条。镜像拉取与 APF 在本集群不构成瓶颈。
- **设计决策**：`MaxConcurrency` 常量及其校验自动跟随（三处校验都读常量，无硬编码）。**但"上限 100"只是工具允许的值，不代表稳定可用的值。**

---

## 2. 同步修改的位置

| 位置 | 状态 |
|---|---|
| `internal/config/config.go`（常量 16→100）与校验（自动跟随） | ✅ 已提交 `e2702ce` |
| `internal/config/config_test.go` 的边界用例 | ✅ 已提交 `e2702ce` |
| `internal/cli/move.go` 的 "1-16" 帮助文案（改为引用常量） | ✅ 已提交 `e2702ce` |
| `internal/cli/move_test.go` 的 `TestConcurrencyRangeIsUsageError` | ✅ 已提交 `e2702ce` |
| `README.md`、`docs/design.md`、`docs/runbook.md`、`docs/ferry/*` | ✅ 已提交 `e2702ce` |
| `deploy/scheduled-ferry/{tick-win.sh,README.md}`（`CONCURRENCY_MAX=100`；crontab 给 `CONCURRENCY=100`） | ✅ 已提交 `e2702ce` |
| SSH 连接复用（`ControlDir` → `~/.nodeferry/ssh`） | ✅ 已提交 `66d9e58` |
| `docs/archive/verification.md` 补一次真机并发压测记录 | ❌ **仍缺**，见 §3 |

> 历史记录类文档（`CHANGELOG.md`、`docs/archive/verification.md` §0.1、`docs/research/nodeferry-concurrent-batch-move.md` 的决策条目）**按原样保留**——它们记的是当时的事实，改写等于篡改历史。新值以本文与代码为准。

---

## 3. 待验证项

- **SSH 层**：会话限流（ControlPath 信号量）未实现；`MaxSessions` 对爬坡的影响未在 nodeferry 实际路径上验证。
- **并发 > 5 的真机数据缺失**（单测覆盖到 100，但真机只到 3–5）。
- **100 台级别的 apiserver 429 比例与 etcd 延迟未测**（当前判断集群侧不是瓶颈，需爬坡确认）。
- **GPU 节点路径未真机验证**。
- **同机前提**：执行机与控制面为同一台机器（`maas-mc01` = `192.168.3.21`），跨机场景的网络特征未测。
