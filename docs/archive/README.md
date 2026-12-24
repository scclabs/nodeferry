# 归档

这里是已不描述当前实现、但仍有参考价值的历史文档。归档文档只读，不再更新：它们记录的是当时的决策和实测结果，改写等于篡改历史。发现链接失效只修正路径，不改正文。

| 目录 | 内容 | 归档原因 | 现在该看什么 |
| --- | --- | --- | --- |
| [plans/](plans/) | 去 SSH 重构的方案、示例、开发计划与迁移清单，以及 SSH 化生命周期的设计稿 | 对应的重构已落地，现行规范见 [contracts/](../contracts/) 与 [design.md](../design.md) | [design.md](../design.md)、[contracts/](../contracts/) |
| [proposals/](proposals/) | 时间窗调度 MVP 草案、v0.4.0 SSH 信任模型与高层自动化评估草案 | 已实施或已被现行 hub+agent 架构取代 | [contract-schedule.md](../contracts/contract-schedule.md)、[design.md](../design.md)、[runbook.md](../runbook.md) §4 |
| [records/](records/) | 0.6.1 与 0.7.7、0.7.8 的真机验收记录 | 只追加的历史记录，对应版本已过时 | [acceptance/](../acceptance/) |
| [research/](research/) | 已实现的并发搬运评估，以及 apiserver 并发压测 | 方案已实现，对应代码见 `internal/hub` | [design.md](../design.md) §5 |
| [verification.md](verification.md) | 0.2.x 快照与 0.4.0 复测的真机数据 | 命令与旗标均已变化；仅“约 40 秒/台”的量级仍可参考 | [runbook.md](../runbook.md) |

约定：

- 归档内容不随代码更新。发现笔误只修正链接，不改实测数字与当时的结论。
- 新的事实写进现行文档，不写回归档。
