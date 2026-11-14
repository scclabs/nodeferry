# 归档文档

这里放**已经不描述当前实现**、但作为历史记录仍然有价值、且不再随代码更新的文档。
归档不等于删除：它们记的是"当时真机上/当时决策下发生了什么"，改写等于篡改历史，
所以内容按原样保留，只在搬家时同步过相对链接。

| 文档 | 内容 | 归档原因 | 现在该看什么 |
| --- | --- | --- | --- |
| [verification.md](verification.md) | 0.2.x 快照与 0.4.0 复测的真机数字与结论 | v0.7 重构把执行链换成 hub + agent（无 SSH），文中的命令名、步骤数、`--plan`/`--force` 之类的旗标都已不存在；只有"约 40 秒/台"这个身份平移本身的量级仍然可用 | [../runbook.md](../runbook.md)（部署与运行）、[../refactor/agent-acceptance-runbook.md](../refactor/agent-acceptance-runbook.md)（当前验收） |

约定：

- 归档目录里的文档**不再改内容**——发现笔误也只改路径链接，不动实测数字与当时的结论。
- 新的事实写进当前文档：[../requirements.md](../requirements.md)、[../design.md](../design.md)、
  [../runbook.md](../runbook.md)，或按既有做法另起 [../research/README.md](../research/README.md) 里的调研文档。
