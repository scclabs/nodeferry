# 实测验收

nodeferry 每轮改动/发版后，在测试环境把完整流程跑一遍。这里是入口。

| 文件 | 用途 |
| --- | --- |
| [procedure.md](procedure.md) | **方案**：环境与角色、两条入口路径、阶段（P0–P10）与判据、版本专项。长期复用，阶段与判据改动只改这里。 |
| [agent-runbook.md](agent-runbook.md) | **六个动作的逐项判据**（`facts` / `prep` / `cutover` / `join` / `verify` / `reset`）。 |
| [records/](../archive/records/) | **记录**：每轮跑完的结果，只追加、不回改。约定与模板见 [records/README.md](../archive/records/README.md)。 |
| [tools/acceptance/README.md](../../tools/acceptance/README.md) | 采集壳 `run.sh` 的用法、执行机目录布局与常用命令。 |

## 怎么跑

1. 先读 [procedure.md](procedure.md) §2 选路径：默认**升级路径**（从上一发布版升到待测版）；只有明确要求"从零开始"时才走从零路径。
2. 在执行机上按 [tools/acceptance/README.md](../../tools/acceptance/README.md) 跑自检与空跑。
3. 跑完把结论写进 `records/` 下的新记录文件。

## 与其它文档的分工

- [运行手册](../runbook.md)：部署、运行与现场处置。
- [契约](../contracts/)：协议、CLI、报告的设计契约（验收结果不写在那里）。
- [归档](../archive/)：已不描述当前实现的历史文档，不再更新。
