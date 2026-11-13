# nodeferry 批量搬运并发度与总耗时估算

调研时间：2026-11（以仓库现状与检索到的内容为准）
关联文档：[nodeferry-concurrent-batch-move.md](nodeferry-concurrent-batch-move.md)（并发设计评估）、[../design.md](../design.md) §5、[../verification.md](../verification.md) §0 / §0.1

标注约定：**【事实】**＝可在仓库或来源中查证；**【推断】**＝基于事实的工程估算，未经真机验证。

---

## 0. 结论

1. **Kubernetes 没有"同时 join 节点数"的官方上限**。【事实】官方限制是单集群总节点数：v1.37 支持最多 5,000 个节点，并称其为推荐值而非硬性限制（[Considerations for large clusters](https://kubernetes.io/docs/setup/best-practices/cluster-large/)）。
   > ⚠️ **2026-11-13 更正**：本文原先写"并发 join 的真实瓶颈是 kube-apiserver 的并发请求数"，**实测不支持这个判断**。在本集群上 apiserver 侧余量极大——
   > 启用 APF 后 SCL = 400+200 = 600，按实测延迟（PUT/leases 10.8 ms、PATCH/nodes 18.2 ms）用 Little 定律反推，要打到队列饱和需要 **3.4 万~4.9 万并发**，而
   > 几百并发时 `global-default`(49 seats) 与 `node-high`(98 seats) 的占用都**不到 1 个 seat**；apiserver CPU 实测仅 73–89 m（20 核的 <0.5%）。
   > **真正会先卡住的是非集群约束**，其中最硬的是 **SSH 扇出**：nodeferry 的 `APIServer` 钉在 `ControlPlanes[0]` 单台，且每次 SSH 都新建连接，
   > 而 sshd 默认 `maxstartups 10:30:100`。详见 [apiserver-concurrency-test/README.md](apiserver-concurrency-test/README.md) §2。
2. **并发硬上限已于 2026-11-13 由 16 提到 100**。【事实】`internal/config/config.go:76` 现为 `MaxConcurrency = 100`（工作区改动），超过按用法错误拒绝（退出码 2）；
   `deploy/scheduled-ferry/tick-win.sh` 的 `CONCURRENCY_MAX` 同步为 100，crontab 两格显式给 `CONCURRENCY=100`。设计文档明确该上限是硬的，不会静默钳值。
3. **单台耗时基准**。【事实】非 GPU 环境实测 38.4–43.2 秒/台（[verification.md §0](../verification.md)）；并发 3 时 44.7–50.5 秒，并发 5 时 33–49 秒，低并发下单台基本不被拖慢（[verification.md §0.1](../verification.md)）。GPU 路径尚未真机验证。
4. **100 台的总耗时估算**（单台按约 40 秒，并发拖慢按 +20%~+75%）：

| 并发度 | 方式 | 理想耗时 | 含并发拖慢 | 备注 |
|---|---|---|---|---|
| 1（串行） | 100 台逐台 | ~67 分钟 | ~67 分钟 | 基准 |
| 4（默认） | 25 波 | ~17 分钟 | ~17–20 分钟 | 与设计文档一致 |
| **16（当前上限）** | 滑动池，约 7 个周期 | ~4.7 分钟 | **~6–8 分钟** | 当前可执行的最优解 |
| 150（假设上限放开） | 一次性全部并发 | ~45 秒 | **~1–5 分钟** | 需改代码与设计决策 |

5. **推荐做法**：
   - 现状下直接用 `--concurrency 16` 执行，预计 6–8 分钟完成。
   - 若要放开上限，不建议直接一次性 100 并发。应先用 20–30 台做真机压测（如并发 30），观察 apiserver 429 比例、etcd 延迟和单台耗时变化；通过后把上限调到 32–50，分 2–3 批完成，墙钟约 3–5 分钟。

---

## 1. 并发 150 的风险

【推断】

- **爆炸半径变大**：设计文档的核心论断是"同时处于不可逆窗口的台数 = 并发度"。并发 150 时，100 台 GPU 节点可能同时离线，共享依赖（代理 upstream、目标集群 token、镜像仓库）出问题时影响整批。
- **失败面变大**：并发 4 时失败需人工跟进 4 台，并发 100 时可能数十台，结尾的重跑清单会很长。
- **控制面尖峰**：100 台同时注册会产生瞬时写尖峰。**但 2026-11-13 的实测量下来这个担心不成立**——
  见第 1 条的更正：几百并发时 APF 队列占用不到 1 个 seat，apiserver CPU 仅 73–89 m。真正要盯的是
  SSH 扇出（`maxstartups`）与镜像拉取。
- **设计决策需同步修改**：`MaxConcurrency` 常量及其校验会自动跟随（三处校验都读常量，无硬编码）。

## 2. 同步修改的位置（**已于 2026-11-13 执行完毕**）

| 位置 | 状态 |
|---|---|
| `internal/config/config.go:76`（常量 16→100）与 `:304`（校验，自动跟随） | ✅ |
| `internal/config/config_test.go` 的边界用例 | ✅ |
| `internal/cli/move.go:244,287,288` 的 "1-16" 帮助文案（改为引用常量，杜绝再漂移） | ✅ |
| `internal/cli/move_test.go` 的 `TestConcurrencyRangeIsUsageError`（原断言 17/100 是用法错误） | ✅ |
| `README.md`、`docs/design.md`（2 处）、`docs/runbook.md`、`docs/ferry/{prd,contract,control-plane,p0-checklist}.md` | ✅ |
| `deploy/scheduled-ferry/{tick-win.sh,README.md}`（新增 `CONCURRENCY_MAX=100`；crontab 给 `CONCURRENCY=100`） | ✅ |
| `docs/verification.md` 补一次真机并发压测记录 | ❌ **仍缺**，见 §3 |

> 历史记录类文档（`CHANGELOG.md`、`docs/verification.md` §0.1、`docs/research/nodeferry-concurrent-batch-move.md` 的决策条目）
> **按原样保留**——它们记的是当时的事实，改写等于篡改历史。新值以本节与代码为准。

## 3. 待验证项

- 并发 > 5 的真机数据缺失（单测覆盖到 16）。
- 100 台级别的 apiserver 429 比例与 etcd 延迟未测。
- GPU 节点路径未真机验证。
