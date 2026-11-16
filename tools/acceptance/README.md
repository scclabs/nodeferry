# 验收采集壳 `run.sh`

按 [验收手册](../../docs/acceptance/procedure.md) 的阶段跑命令、留证据、机械判退出码与关键串、末尾汇总。
**在执行机上运行**。它不代替人判，也不猜——不确定的一律标 `未判定`。

## 结论的三类

| 结论 | 含义 | 计入 |
| --- | --- | --- |
| `PASS` / `不过` | 机械判定：退出码与关键串符合或不符合 | 步骤数 |
| `未判定` | 需要人看的判据（`manual_step`）。证据可能已在，但判定要人做 | 未判定（人工） |
| `仅记录` | 明确**不进自动化**的条目（`note_step`）：如窗口内打断 cutover、卸载时撤名单这类破坏性演练。只在摘要里留一行，不执行、不判定 | 仅记录 |

要把一个 `未判定` 改成自动判定，先确认证据是否已在 `runs/` 里、判据能否写成退出码或关键串。

用法与选项见文件头注释（`sh tools/acceptance/run.sh --help`）。

## 文件布局（执行机）

与本项目测试相关的所有临时文件统一收在一个根目录 `--root`（默认 `/root/nodeferry-acceptance`），
`/root` 下只保留 `.nodeferry`（产品目录）与 `.kube`、`.ssh` 等系统/工具目录。

| 子目录 | 内容 |
| --- | --- |
| `inputs/` | 人工放好的输入：`install.sh`、待测产物 `nodeferry-linux-amd64`（及 `.sha256`）、`prev/nodeferry`（上一发布版） |
| `runs/<run-id>/` | 每轮证据：各步 `.out`/`.err`/`.all`、`summary.tsv`、`baseline.tsv` |
| `staging/` | 装机暂存（`p1-prev/`、`p1-zero/`、`p2/`） |
| `tmp/` | 判定用的临时文件（每步用完即删） |
| `logs/` | 外层包装的整轮输出，如 `acc-<run-id>.log` |

**测试环境不做备份**：P0 清零直接删除旧的 `.nodeferry`（执行机与节点都是）。

## 常用命令

```sh
# 自检：判定逻辑本身还对不对（只用 true/false/echo，不碰 nodeferry、不碰节点）
sh tools/acceptance/run.sh selftest --root /root/nodeferry-acceptance

# 升级路径全流程（P0 → P2 → P3…P9 → P10）
sh tools/acceptance/run.sh all --path upgrade \
  --prev-binary /root/nodeferry-acceptance/inputs/prev/nodeferry --run-id <run-id> --confirm

# 从零路径
sh tools/acceptance/run.sh all --path zero --run-id <run-id> --confirm

# 单跑一个阶段（可续跑）；动节点的阶段要显式 --confirm
sh tools/acceptance/run.sh p3-views --run-id <run-id>

# 先空跑看要执行什么（不动任何机器；动节点的阶段仍要显式 --confirm）
sh tools/acceptance/run.sh all --path zero --run-id <run-id> --dry-run --confirm
```

`PLACEHOLDERS.md` 不由脚本生成：本仓库记录保留真实地址，无需对照表。
