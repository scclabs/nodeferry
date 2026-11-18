# 归档：计划与方案

这里是去 SSH 重构阶段的方案、计划和迁移清单。重构已落地，文件内容冻结，只用于追溯“为什么这样设计”。**现行规范以 [contracts/](../../contracts/) 与 [design.md](../../design.md) 为准**，与本目录冲突时以现行文档为准。

| 文件 | 内容 |
| --- | --- |
| [no-ssh-agent-gpu-batch.md](no-ssh-agent-gpu-batch.md) | 重构方案：节点 agent、去 SSH、批量搬运的设计理由 |
| [no-ssh-agent-gpu-batch-workflow.md](no-ssh-agent-gpu-batch-workflow.md) | 重构后的运转示例 |
| [dev-plan-by-boundary.md](dev-plan-by-boundary.md) | 开发计划，按单元（U0–U6）拆分 |
| [action-migration-deltas.md](action-migration-deltas.md) | 旧 SSH 路径与新动作的差异清单，用于删除旧路径时的核对 |
| [design-lifecycle-ssh.md](design-lifecycle-ssh.md) | 安装与生命周期命令（`hub init`、`agent …`、`service`）的设计稿 |
