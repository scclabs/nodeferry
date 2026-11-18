# 文档

按读者选文档。每个文档只描述当前代码的行为；历史与未落地的内容分别放在 `archive/` 与 `proposals/`。

## 运维

| 文档 | 内容 |
| --- | --- |
| [runbook.md](runbook.md) | 部署、入网、日常操作、故障处置 |
| [requirements.md](requirements.md) | 前提条件与门禁判据 |
| [compatibility.md](compatibility.md) | 支持的版本与形态 |
| [acceptance/](acceptance/) | 实测验收：方法、六个动作的判据、执行步骤 |

## 开发

| 文档 | 内容 |
| --- | --- |
| [design.md](design.md) | 架构、决策拍、状态与不变量、护栏、日志约定，以及后续方向 |
| [contracts/](contracts/) | 现行契约：动作、身份与协议、命令行与退出码、本机提交面、机器可读报告。代码以之为准 |

## 其他

| 目录 | 内容 |
| --- | --- |
| [research/](research/) | 调研底稿：规范断言的证据来源，不是规范 |
| [proposals/](proposals/) | 未实施的草案（SSH 信任模型评估、时间窗调度 MVP），尚未定稿，规范仍以现行文档为准 |
| [archive/](archive/) | 历史文档：已完成的方案与计划、旧的验收记录、已不描述现状的测量。只读，不再更新 |
| [assets/](assets/) | 图片资源 |

## 约定

- 文档只写当前代码的行为。实现变了，文档随之修改；不再适用的整篇移入 `archive/`。
- 契约（`contracts/`）是代码的规范来源。代码注释引用规范时指向现行文档（`contracts/`、`requirements.md`、`compatibility.md`）；指向归档只用于说明历史来由。
- 草案未实施时放 `proposals/`，实施完成后将其内容并入现行文档，原稿移入 `archive/`。
