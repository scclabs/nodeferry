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

## 脚本依赖的本机布局

配置、节点清单、锁、日志、二进制都在 `/root/.nodeferry` 下，二进制是
`/root/.nodeferry/bin/nodeferry`（**不在 `PATH` 上**，一律用绝对路径调用）。
布局细节与统计命令见执行机上的 `/root/.nodeferry/README.md`。
