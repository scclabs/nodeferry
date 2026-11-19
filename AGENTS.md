# AGENTS.md — nodeferry

## 目标
nodeferry：Kubernetes 控制面与节点的调度/迁移工具（见 `docs/design.md`、`docs/requirements.md`）。

## 命令
- `make fmt-check` 格式检查
- `make vet` / `make test-race` 静态检查与单元测试
- `make docs-check` 文档一致性
- `make ci` 以上全部加构建，提交前必须通过
- `make hooks` 启用仓库自带的提交信息钩子（`make ci` 会自动执行）

## 决策分级

| 级别 | 范围 | Agent 行为 |
|---|---|---|
| A 自动 | 提交；修复缺陷且不改变既有行为；补充或修正文档；更新 CHANGELOG `[Unreleased]`；`make ci` 通过后的分支推送 | 直接执行，完成后报告改了什么、运行了什么命令、结果如何 |
| B 确认 | 新增依赖；修改契约（`docs/contracts/`）或协议（线格式、`proto/`）；修改门禁文件（`Makefile`、`.github/`、`.githooks/`、`docs/acceptance/` 判据）；发布版本号 | 先输出方案（改动文件、影响范围、测试计划），等待确认 |
| C 禁止 | 见下方禁止事项 | 拒绝并说明原因 |

## 禁止事项（硬性）
1. 不得读取或输出 Secret 内容、私钥、token、内网真实地址与 SSH 凭据。
2. 不得擅自修改门禁文件，须先经人工确认。
3. 不得删除或放宽测试来让构建通过；失败如实报告。
4. 不得跳过 `make ci`，不得在它失败时提交或打 tag。
5. 不得为单次需求引入新依赖。
6. 不得手写版本号以外的发布产物；版本号只改 `VERSION`，正式 tag 由人确认后执行。

## 工作方式
1. 小步提交：一次只做一个可验证的切片。
2. 改动产品行为时，同步更新对应文档与 `CHANGELOG.md` 的 `[Unreleased]`。
3. 未运行的命令要明确说明。
4. 不确定时提问，不要猜。

## 分支与提交
- 当前仓库只使用 `main`，可直接提交到 `main`。
- 如需分支：`<type>/<slug>`，从最新 `main` 切出，合并后删除。
- 提交信息遵循 Conventional Commits：`feat`、`fix`、`docs`、`chore`、`refactor`、`test`、`ci`、`build`，scope 可选。
  - 示例：`docs(governance): 新增 AGENTS.md`
- 首行格式由 `.githooks/commit-msg` 强制校验，不合规的提交会被拒绝。
- 破坏性变更在提交脚注中写 `BREAKING CHANGE:`。

## 版本与发布
- 版本号唯一来源是仓库根的 `VERSION`（`x.y.z`，无 `v` 前缀）。
- 发版流程：
  1. 把 `CHANGELOG.md` 的 `[Unreleased]` 改为 `## [x.y.z] - YYYY-MM-DD`，并在上方新开空的 `[Unreleased]`；
  2. 同一提交中更新 `VERSION`，执行 `make ci`；
  3. 提交后执行 `make tag`，再 `git push origin v<x.y.z>`。
- `release.yml` 会校验标签、`VERSION`、CHANGELOG 与产物自报版本，任一不一致即拒绝发布。
- 不按日历发版；有行为变更或缺陷修复时发版。

## CHANGELOG
- 格式：Keep a Changelog，分 Added / Changed / Deprecated / Removed / Fixed / Security。
- 仅记录影响产品行为的改动；纯仓库流程、文档整理可不记（PR 或提交信息中说明）。

## 文档风格
简明，正向陈述，一个概念只定义一次。写"要做什么"，少写"不要做什么"（禁止项除外）。
