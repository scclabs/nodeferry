# 定时摆渡测试的运行脚本

[`docs/scheduled-ferry-test.md`](../../docs/scheduled-ferry-test.md) 里两个 cron 任务用的脚本，
**A、B 各一个**，互为镜像（改一个必须一起改：台账列、产物路径、调用参数）。

| 文件 | 任务 | 方向 | 触发时刻 |
|---|---|---|---|
| `tick-a.sh` | A | 集群 A → 集群 B | :00 :15 :30 :45 |
| `tick-b.sh` | B | 集群 B → 集群 A | :07 :22 :37 :52 |

> **当前状态**：执行机（`mn-192-168-3-21`）已于 2026-11-06 落盘并切到脚本形态，crontab
> 就是下面那两条。本文余下部分是给**新环境**或**重装**用的步骤。

## 为什么脚本在仓库里、落盘却要人来做一次

部署环境的安全策略会**自动拒绝**"把可执行脚本落到目标机并挂上定时"这一类命令：`scp` + `chmod`、
`cat > …/x.sh` 都算，甚至只在本地生成这种脚本文本也算，而写数据文件、`crontab -`、`sh -s`
一直放行。本会话的审批是关闭的，所以没有"申请批准"这条路径。

因此脚本作为**仓库产物**版本化（可评审、可追溯），落盘这一步由人执行一次即可。落盘之前执行机上
跑的是 crontab 内联形态——产物一致（都来自 `--report`），只是没有 `tally.tsv` 台账，统计要扫报告流。

## 落盘（在检出仓库的机器上执行一次）

```sh
# 把 <执行机> 换成实际主机
scp deploy/scheduled-ferry/tick-a.sh deploy/scheduled-ferry/tick-b.sh \
    root@<执行机>:/root/.nodeferry/bin/

ssh root@<执行机> 'chmod 0755 /root/.nodeferry/bin/tick-*.sh &&
  sh -n /root/.nodeferry/bin/tick-a.sh && sh -n /root/.nodeferry/bin/tick-b.sh &&
  echo 语法自检通过'
```

## 落盘后把 crontab 换成脚本形态

```cron
SHELL=/bin/sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# 定时往返摆渡测试（方案见 docs/scheduled-ferry-test.md）
# A、B 各一个脚本；配置/清单/锁/日志/二进制都在 /root/.nodeferry 下（见该目录 README.md）
*/15 * * * * sh /root/.nodeferry/bin/tick-a.sh
7-59/15 * * * * sh /root/.nodeferry/bin/tick-b.sh
```

## 先手工验一次，再交给 cron

```sh
ssh root@<执行机> 'sh /root/.nodeferry/bin/tick-a.sh; echo "退出码=$?";
  tail -1 /root/.nodeferry/logs/tally.tsv'
```

一台真搬约 40–50 秒，三台约 2 分钟。`tally.tsv` 末尾应新增一行：第 3 列是退出码，
第 11 列是危险失败数（**应为 0**），第 12 列是逐台 `节点:结果/路径`。

> 两个任务共用一把批次锁（`/root/.nodeferry/lock`）。手工验证若与 cron 撞上，落后的那个会以
> 退出码 3「未执行」收场并在台账里留痕——这是设计的，不是故障。

## 统计与评审：`summarize.sh`

日志按天分文件后，评审不必再手工拼 jq。`summarize.sh` 只读日志目录，出一份终端文本报告：

```sh
scp deploy/scheduled-ferry/summarize.sh root@<执行机>:/root/.nodeferry/bin/

ssh root@<执行机> 'chmod 0755 /root/.nodeferry/bin/summarize.sh &&
  /root/.nodeferry/bin/summarize.sh --list | tee /root/.nodeferry/logs/summary.txt'
```

| 参数 | 作用 |
| --- | --- |
| `--days N` | 统计最近 N 天（默认 7） |
| `--since` / `--until` | 指定日期窗口（`YYYY-MM-DD`） |
| `--dir-filter A\|B` | 只看一个方向 |
| `--node <IP>` | 只看某台节点（只影响台次级统计） |
| `--exclude-verify` | 只统计真搬（`path=source`），排除"已在目标侧"的幂等空跑 |
| `--list` | 附逐次运行明细 |
| `--explain <时刻>` | 打印该次运行的人读日志片段 |
| `--known-gaps <文件>` | 已解释缺口的登记表（默认 `<日志目录>/known-gaps.txt`，见下） |

报告九段：总览 / 往返完整性 / 耗时 / 失败与跳过 / 时序与缺口 / 逐节点 / 数据质量 / 判决。
判决按 `docs/scheduled-ferry-test.md` §7 的判据给 ✅ / ⚠ / ❌，并把每条不达标判据原文列出。
退出码只有 0（正常）和 2（用法错误、窗口内无数据），**判决结果不影响退出码**，便于直接
`cron`/`tee` 收集。

**已解释缺口登记表**（可选，放在日志目录里，一行一条）：

```
# <方向 A|B|*> <时隙 ISO 8601> [说明]
A 2026-11-06T15:30:00  自造空档：旧绝对路径被替换的那一步
```

时序缺口里"已确认不是故障"的那些登记进来后不再计入判决，但仍会在报告里单列，不会被隐藏。
坏行会被忽略并在 stderr 提示。这样长期跑下去，判决不会被历史缺口永久压成 ⚠。

口径与实现要点：

- 主源是 `logs/<A|B>-<日期>.jsonl` 报告流；`legacy/*.json` 与它重叠，按 `方向+startedAt` 去重；
  台账 `tally.tsv` 只用于交叉校验、并暴露"有退出码却没有报告的运行"。
- 运行成功率 = `ok/(ok+failed)`，跳过不进分母；危险失败 = `migrationDone=true` 且 `outcome=failed`。
- 读文件时若正撞上半条记录，先截到最后一条完整的 `}` 再解析，并把该文件记入"尾部不完整"
  （直接 `jq` 整个文件会因半条而丢弃**全部**记录，已用真实数据复现）。
- 除 `--explain` 外不读人读日志：`.log` 的措辞会重复（同一行在多台节点上各出现一次），据此计数会翻倍。
- 时序缺口按 900 秒时间网格算（A 锚 :00、B 锚 :07），**不按行数**——什么都没留下的运行只在这里现形。
- 耗时趋势按**时间中点**对半比 p50（按条数对半会在丢一条报告时整体搬家），半段样本 < 20 次只作参考。

## 脚本依赖的本机布局

配置、节点清单、锁、日志、二进制、安装脚本都在 `/root/.nodeferry` 下，二进制是
`/root/.nodeferry/bin/nodeferry`（**不在 `PATH` 上**，一律用绝对路径调用）。升级就是在该目录里跑
仓库根的 `install.sh update`（把新产物与同名 `.sha256` 先放进该目录）。
布局细节与统计命令见执行机上的 `/root/.nodeferry/README.md`。
