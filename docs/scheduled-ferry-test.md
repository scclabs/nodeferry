# 定时往返摆渡测试

> **性质**：验证方案 + 持续记录。前半部分说明"怎么测、怎么看"，末尾按日期追加实测结果。
> 不写设计意图（设计见 [design.md](design.md)）。
>
> **地址一律写占位**（集群 A / 集群 B、`192.0.2.0/24`）：具体地址属于环境，不属于项目。真实的
> 节点清单只落在执行机的 `/root/.nodeferry/nodes.txt` 里，不进本文件（与 [verification.md](verification.md) 同一约定）。

## 1. 目的与边界

用两个 `cron` 任务让同一批计算节点在两套集群之间反复往返，回答三个问题：

1. **能不能一直搬**：连续往返下的成功率是多少；
2. **失败在哪、为什么**：失败集中在哪个步骤、原因是什么；
3. **有没有留下半成品**：失败发生在破坏性步骤之后（`migrationDone=true`）的次数——这一项必须为 0。

**本测试证明**：`cron + nodeferry` 这种定时摆渡形态（见 [README 的 crontab 一节](../README.md)）在重复往返下稳定可靠。
**本测试不证明**：上限 / 冷却 / 熔断 / 紧急停止——按设计那些属于上层协调器（见 [ferry/](ferry/README.md)），本轮不覆盖。

**实测结论（2026-11-11 定稿）**：成功率 99.96%、跳过 0，但出现 **1 次危险失败**（见 §10），按 §7 判据
**判决不通过**；测试当日终止，执行机改用按时间窗自动切换的形态（仍见 §10）。

## 2. 选型

选型的决定因素是**预检门禁**：节点上只要还有非 DaemonSet / 镜像 Pod，预检就拒绝（除非 `--force`）。
因此测试节点必须是"搬走也不会打断别人工作"的空闲节点。

| 候选 | 当前池标签 | 非 DaemonSet 负载 | 不加 `--force` 的预检 | 结论 |
|---|---|---|---|---|
| `192.0.2.50` | `maas-pool` | 23 个（istio / slurm / vcluster / prometheus） | 拒绝 | 排除：业务节点 |
| `192.0.2.51` | `maas-pool` | 5 个（registry / vcluster） | 拒绝 | 排除：业务节点 |
| `192.0.2.52` | `maas-pool` | 0（仅 DaemonSet 与镜像 Pod） | 通过 | **入选** |
| `192.0.2.53` | `mlops-pool` | 0（仅 DaemonSet 与镜像 Pod） | 通过 | **入选** |
| `192.0.2.54` | `mlops-pool` | 0（仅 DaemonSet 与镜像 Pod） | 通过 | **入选** |

> 选型是**基于核对当时的现场快照**。核对初期 `192.0.2.54` 上有 5 个 `vcluster-mlops` 的控制面组件，
> 预检拒绝；后来 vcluster 全部卸载，该约束消失，三台都过预检。若日后重建 vcluster，本节结论立即失效，
> 必须重新核对（理由见 2.1）。

### 2.1 记一条曾经限制可测节点数的坑：池标签 + nodeSelector

核对初期，`192.0.2.54` 上的 5 个 Pod 带 `nodeSelector: scclabs.dev/node-pool=mlops-pool`，而**带这个
标签的节点只有 `192.0.2.53` 与 `192.0.2.54`**。于是当时干净可测的上限是 **2 台而不是 3 台**：

- 想让 `192.0.2.54` 变干净，只能把它上面的 Pod 赶走；而它们**只能落到 `192.0.2.53`**——`.53` 随即变脏，
  同样过不了预检。**drain 只是把约束从一台挪到另一台，买不来第三台测试机。**
- 剩下的选项是每轮加 `--force` 强行搬（等于每 15 分钟打断一次那个 vcluster 的控制面）；更麻烦的是
  "我们把人家的 Pod 杀了"会混进失败原因，让人无法判断是不是 nodeferry 的问题。

**这个约束后来随着 vcluster 卸载而解除**，所以本轮三台一起测。记在这里是因为它是个一般性的坑：只要
目标节点被 `nodeSelector` / 亲和性钉住、而备选节点又不够多，可测节点数就会被**别人的调度设计**卡死——
这不是 nodeferry 的能力问题，但它会直接决定测试规模。

### 2.2 已知副作用：往返会丢掉池标签

nodeferry 迁移的是**节点身份**，不搬运自定义 Node 标签（全仓没有抓取/回填 Node 标签的逻辑）。
节点重新 join 后 kubelet 只注册默认标签，`scclabs.dev/node-pool` 不会回来。因此每个往返都会让
测试节点丢掉自己的池标签，**测试结束后需要手工补回**：

```sh
kubectl label node <节点名> scclabs.dev/node-pool=<池名>
```

对本测试是低风险（三台都没有按池调度的业务负载），但这一点必须在记录之外单独写一笔——
否则事后没人知道标签是被测试弄丢的。

## 3. 任务设计

### 3.1 周期推导

- 单台往返耗时实测 **38.4–43.2 秒**（非 GPU 环境，见 [verification.md](verification.md)）；
- 本测试 3 台串行实测 **124–127 秒**，加上 cron 启动与连接开销，一轮按 **≤ 4 分钟**估；
- 两个方向之间留 **7–8 分钟**，余量充足。

**取"每个方向 15 分钟一次"**：两个方向交替，一个完整往返 15 分钟，即 **96 个往返/天**。

### 3.2 两个任务如何交替

| 任务 | 方向 | cron | 触发时刻 |
|---|---|---|---|
| A | 集群 A → 集群 B | `*/15 * * * *` | :00 :15 :30 :45 |
| B | 集群 B → 集群 A | `7-59/15 * * * *` | :07 :22 :37 :52 |

方向严格交替 → 节点归属在两次调用之间必然已经换边，**每次都是真搬**，而不是退化成只验收。
若某次被批次锁挡住（退 3），下一次会自动变成"只验收"（幂等自愈），不会雪崩。

**两个任务共用一把批次锁**：抢不到的那次直接退 3 并留痕，两个方向永远不会对撞。

### 3.3 必须用 `--nodes`，不能用 `--node`

批次锁只在**批量路径**里取。判据是**输入形式**而不是节点个数：`--nodes <文件>` 一律走批量路径
（文件里只有一台也是批量作业），`--node` 按设计走单台交互路径、不取批次锁。所以清单必须以文件给出。

## 4. 部署

### 4.1 一切都在一个目录里

执行机上**所有** nodeferry 相关的文件都收在 `/root/.nodeferry` 下：配置、节点清单、锁、日志，
脚本的预留位置也在那里。散落在 `/etc`、`/var/log`、`/var/lock`、`~/.config` 的旧位置会被清空。

```
/root/.nodeferry/
├── README.md          目录说明与统计命令（就地可查）
├── install.sh         安装 / 更新 / 卸载二进制的脚本（留在该目录，升级就地执行）
├── config.yaml        主配置：集群短名、控制面 IP、CA 指纹（不含密钥）
├── nodes.txt          测试节点清单，每行一个 IP
├── lock               批次锁
├── crontab.bak        改 crontab 之前的那一份（要回退就 crontab crontab.bak）
├── bin/               nodeferry 二进制（旧版备份 nodeferry.bak）+ tick-a.sh / tick-b.sh / tick-win.sh + summarize.sh
└── logs/              见 §5
```

`nodeferry` 二进制**也在 `bin/` 里**（按要求从 `/usr/local/bin/nodeferry` 迁入），因此它不再在
`PATH` 上——临时排查要用绝对路径 `/root/.nodeferry/bin/nodeferry`。升级：把新产物与同名 `.sha256`
放进 `/root/.nodeferry/`，然后 `cd /root/.nodeferry && sh install.sh update`（旧版自动备份成
`bin/nodeferry.bak`），装完脚本会自己跑一次 `version` 自检。

`config.yaml` 内部**不含任何路径引用**（只有集群短名、控制面 IP、CA 指纹），所以搬动它不会
连带改任何东西；原有的默认位置 `~/.config/nodeferry/config.yaml` 不再使用，所有调用都显式
`--config /root/.nodeferry/config.yaml`。（后来工具的默认位置也改成了 `~/.nodeferry/config.yaml`
——对 root 就是这个路径，不带 `--config` 也能读到；定时脚本仍显式指定，不吃默认值。）

### 4.2 脚本为什么在仓库里、落盘要人做一次

> **历史（2026-11-06）**：原方案打算用一层包装脚本（把退出码汇成一行台账），但当时的环境策略会
> 自动拒绝"把可执行脚本落到目标机并挂上定时"这一类命令（`scp` + `chmod`、`cat > …/x.sh` 都算），
> 而且审批通道关闭，也不该用编码/混淆去绕。**该限制自 2026-11-11 起已不适用**——当天就是直接
> `scp` 落盘成功的，所以上面这些步骤现在都可以正常执行。保留这段只为解释"脚本当初为什么必须
> 作为仓库产物版本化"（可评审、可追溯），以及落盘为什么一直由人执行一次。

于是分两步走。**本机已经走完两步，现在跑的就是脚本形态**：

1. **脚本作为仓库产物版本化**：`deploy/scheduled-ferry/tick-a.sh` 与 `tick-b.sh`（A、B 各一个），
   可评审、可版本控制；
2. **落盘由人执行一次**（`scp` + `chmod`，命令见
   [deploy/scheduled-ferry/README.md](../deploy/scheduled-ferry/README.md)），再把 crontab 换成
   `sh /root/.nodeferry/bin/tick-a.sh` / `tick-b.sh`（见 §4.4）。

两种形态的对照。内联形态是落盘前的临时形态，命令保留在 §4.4 里以便理解历史产物：

| | 内联形态（落盘前） | 脚本形态（当前） |
|---|---|---|
| 统计入口 | 扫 `logs/[AB]-*.jsonl`（命令见 §6） | 读 `logs/tally.tsv`，一行一次运行 |
| 退出码 | 写进人读日志（`退出码=N`） | 写进台账第 3 列 |
| 危险失败计数 | 由 §6.3 的命令算出 | 台账第 11 列，`awk` 一眼看出 |
| 可读性 | crontab 两行极长、易错 | 任务行一行一个脚本 |

**两种形态产物同源**（都来自 `--report`），所以中途切换不换统计口径——15:54 那次手工运行就是
切换点，台账在切换前后连续。

### 4.3 步骤

```sh
# 0) 先备份
crontab -l > /root/.nodeferry/crontab.bak

# 1) 目录
install -d -m 0755 /root/.nodeferry/bin /root/.nodeferry/logs

# 2) 把散落的文件收进来（配置文件内无路径引用，可安全搬动）
mv /root/.config/nodeferry/config.yaml /root/.nodeferry/config.yaml
mv /etc/nodeferry/nodes.txt            /root/.nodeferry/nodes.txt
mv /var/lock/nodeferry-schedtest.lock  /root/.nodeferry/lock

# 3) 空环境预演：cron 没有 PATH、没有 SSH_AUTH_SOCK，这一步专门抓这类问题（--plan，零副作用）
env -i HOME=/root PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  /usr/local/bin/nodeferry move --nodes /root/.nodeferry/nodes.txt --from maas --to mlops --plan

# 4) 手工各跑一次 A / B（阶段 0），确认真能往返

# 5) 装 crontab（先装，再清理旧路径 —— 顺序错了会有一次空档，见 §10）
crontab - < crontab 文件
```

> **顺序教训**：搬路径与换 crontab 之间**不能留时间差**。本次先搬路径、几分钟后才换 crontab，
> 结果中间那次 cron 仍按旧路径执行，打了一个"读取节点列表失败"的参数错误（**零集群改动**，
> 但时间线上留下一个缺口）。要么先换 crontab 再搬文件，要么把两步放进同一个脚本里。

**装 cron 时踩到的两个环境坑**（写在这里，省下一次重新踩）：

1. **空值 `MAILTO=` 会被这个 cron 拒绝**，报错是 `bad minute`，且行号定位不准（指向相邻行），
   很容易误判成时间字段写错。因此 crontab 里干脆不写 `MAILTO`——所有输出都已重定向到文件。
2. **`--plan` 必须在空环境里验一遍**：cron 没有 `PATH`、没有 `SSH_AUTH_SOCK`。本次用 `env -i` 预演
   通过，说明免密走的是无口令密钥 + `~/.ssh/config`，不依赖 agent。

### 4.4 crontab 内容（实际部署形态）

**历史形态（2026-11-06 → 2026-11-11）：A、B 各一个脚本**：

```cron

# 定时往返摆渡测试（方案见仓库 docs/scheduled-ferry-test.md）
# A、B 各一个脚本；配置/清单/锁/日志/二进制都在 /root/.nodeferry 下（见该目录 README.md）
*/15 * * * * sh /root/.nodeferry/bin/tick-a.sh
7-59/15 * * * * sh /root/.nodeferry/bin/tick-b.sh
```

（`SHELL=` / `PATH=` 两行对脚本形态是冗余的：脚本自己 `export PATH`，所以示例里不再列出。
2026-11-11 起执行机实际跑的是 [deploy/scheduled-ferry/README.md](../deploy/scheduled-ferry/README.md)
文末的窗口形态：`0 7` / `0 20` 两条，收尾记录见 §10。）

**历史形态：落盘前用过的内联命令**（产物一致，仅作参考）：

```cron
SHELL=/bin/sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# 定时往返摆渡测试（方案见 docs/scheduled-ferry-test.md）：A 与 B 交替，共用一把批次锁
*/15 * * * * sh -c 'D=A; R=/root/.nodeferry; B=$R/bin/nodeferry; K=$R/logs/$D-$(date +\%Y-\%m-\%d); $B move --nodes $R/nodes.txt --from maas --to mlops --lock $R/lock --config $R/config.yaml --report $R/logs/.last-$D.json >> $K.log 2>&1; C=$?; echo "退出码=$C" >> $K.log; [ -s $R/logs/.last-$D.json ] && cat $R/logs/.last-$D.json >> $K.jsonl'
7-59/15 * * * * sh -c 'D=B; R=/root/.nodeferry; B=$R/bin/nodeferry; K=$R/logs/$D-$(date +\%Y-\%m-\%d); $B move --nodes $R/nodes.txt --from mlops --to maas --lock $R/lock --config $R/config.yaml --report $R/logs/.last-$D.json >> $K.log 2>&1; C=$?; echo "退出码=$C" >> $K.log; [ -s $R/logs/.last-$D.json ] && cat $R/logs/.last-$D.json >> $K.jsonl'
```

细节：

- `%` 在 crontab 里有特殊含义（被当成换行），内联形态必须写成 `\%`；脚本形态没有这个问题；
- 报告先落到 `.last-<任务>.json`（每次覆盖），再追加进当天的 `.jsonl`——**不产生按次堆积的文件**；
- 内联形态把退出码显式写进人读日志（`退出码=N`），因为 cron 自己不留退出码；脚本形态写进台账。

**一键停止**：`crontab -l | grep -v nodeferry | crontab -`（注释行与两条任务行都会被过滤掉）。

## 5. 日志布局

**一个任务一天一对文件**，不再"每次运行一堆文件"（旧形态是每次运行 2 个，96 次/天 → 一天近 200 个文件，
根本没法统计）：

```sh
/root/.nodeferry/logs/
├── A-<日期>.log       A 任务当天的人读日志（逐条预检 PASS/FAIL、失败原因原文）
├── A-<日期>.jsonl     A 任务当天的报告流（追加，jq -s 可聚合）
├── B-<日期>.log
├── B-<日期>.jsonl
├── .last-<任务>.json  上一次运行的报告（每次覆盖），排查单次事故用
├── tally.tsv          台账（一行一次运行，12 列，列序见 deploy/scheduled-ferry/README.md）；统计以报告流为准
├── errors.log         脚本自身启动前失败（清单/二进制缺失等），正常时不存在
└── legacy/            迁移前的旧日志与旧报告，一次性归档，不再新增
```

分工：

- **统计看 `tally.tsv`**（脚本形态）或**扫报告流 `[AB]-*.jsonl`**（内联形态，命令见 §6）——
  两者同源，都来自 `--report`，所以换形态不会换口径；
- **人读日志只用于单个事故的深挖**——它记录了每一步的原文与失败原因。

**清理**：按天成文件之后，"删掉 N 天前"就是删一批日期明确的文件，不再需要在海量按次文件里挑。
目前没有自动轮转（轮转逻辑随包装脚本一起没了），需要人工偶尔清理，属已知操作债。

## 6. 快速评审

首选 `deploy/scheduled-ferry/summarize.sh`：只读日志目录，输出一份八段式终端报告（加 `--list` 时多一段"逐次运行"，共九段），末尾按 §7 的判据
直接给出 ✅ / ⚠ / ❌，并把不达标的判据原文列出来。

```sh
# 放在执行机上（唯一要人做的一步，理由见 deploy/scheduled-ferry/README.md）
scp deploy/scheduled-ferry/summarize.sh root@<执行机>:/root/.nodeferry/bin/
ssh root@<执行机> 'chmod 0755 /root/.nodeferry/bin/summarize.sh &&
  /root/.nodeferry/bin/summarize.sh --list | tee /root/.nodeferry/logs/summary.txt'
```

常用参数：`--days N`（默认 7）、`--since/--until`、`--dir-filter A|B`、`--node <IP>`、
`--exclude-verify`（只看真搬）、`--list`（逐次明细）、`--explain <时刻>`（打印该次的人读日志片段）。

> **已知折扣与已修缺陷（2026-11-11 用真实产物复核过）**：执行机时区从 `Etc/UTC` 改成 `Asia/Shanghai`
> 后，报告流 `startedAt` 变成带本地偏移的写法（`2026-11-11T03:59:20.003557476+08:00`；UTC 时期是 `Z`）。
> **它不是 UTC**。由此真正出过两处错数，都已在 `summarize.sh` 里修掉，并有实测证据：
> ① **数据新鲜度曾算出负数**（真机上出现 `-431 分钟前`，并附`末次运行时间晚于本机时钟`）：`startedAt` 被
> 截成 19 个字符丢掉了偏移，本地墙钟被当成 UTC 用。现在按 `startedAt` 自带的偏移还原真 epoch，
> "刚跑完"就是 0 分钟左右；万一没有偏移，则按本机墙钟兜底并在 stderr 告警。
> ② **"台账 vs 报告"每次跨秒都产生一对假错位**：台账第 1 列（`03:59:19`）在启动 `nodeferry` **之前**取，
> 报告的 `startedAt`（`03:59:20`）晚约 1 秒；此前逐字比对，于是每次运行都多出一条"只在台账"和一条
> "只在报告"。现在按 ±2 秒容差配对（真实产物实测：11-09 那 96 条 A 行差值全为 0 秒，11-11 那条差 1 秒）。
> ③ **`DRY_RUN=1` 的 `--plan` 报告曾被当成真搬计入统计**：预演项是 `planned`，既不计 ok 也不计
> failed/skipped，计进来会打破"台次 = ok + failed + skipped"、造出假的"连续同向真搬"，并把往返均耗时
> 从 540 秒拉低到 120 秒。现在运行/台次/往返/耗时一律排除预演，输出里单列"预演排除 N 次"。
> ④ 曾经写在这里的"窗口首日本地 00:00–07:59 的运行会被 `--days` 丢掉"**已证伪并删除**：报告自带偏移，
> 脚本按它自己的墙钟（去掉偏移后的 19 个字符）与文件名日期比"哪一天"，两者同源，窗口本来就把本地
> 凌晨那次算在当天（实测 `--since 2026-11-11 --until 2026-11-11` 纳入 1 次、`--since 2026-11-09` 纳入
> 96 次，修前修后完全一致）。
> ⑤ 一批"静默降级"也一并修了：`--known-gaps` 指向不存在的文件、`--node` 未命中任何台次、`--days 0` /
> `--days 08`（此前会静默改成扫描全部文件）现在都明确报错退出（退出码 2）；`--dir` 含空格此前会把
> 路径按空白拆开并报"没有运行记录"，现在能正确处理。
>
> **仍然成立的折扣（本轮未动）**：900 秒缺口网格与 30 分钟新鲜度阈值只适用于 15 分钟测试节奏，
> 2 次/天的窗口形态下会产出大量幻影缺口与"未对齐"（预演行仍留在缺口网格里，同样会占掉一个时隙）。
> 窗口形态的验收口径仍然只有"每天两次是否成功、危险失败是否为 0"这两条；**其余段落不要当判据**。

脚本覆盖下面 6.1–6.6 的全部口径，并额外给出往返配对、时序缺口、数据质量三类判据。以下的 jq 命令
保留作**手工复核口径**：脚本给了数字、要复核时用它们对一遍。注意任何数字都不应来自人读日志
（`--explain` 是唯一读 `.log` 的入口）。

> 在拷出来的副本上跑（`--dir <副本目录>`）时，口径不变，只有"数据新鲜度"按分析机时钟判断。
> 时序缺口里"已确认不是故障"的那些，写进 `<日志目录>/known-gaps.txt`（一行一条
> `<方向 A|B|*> <时隙 ISO> [说明]`）后不再计入判决，但仍会在报告里单列。时隙照抄报告里显示的时刻
> （**本地墙钟**域，与台账第 1 列、文件名日期同域），不用换算成 UTC。
> 以下命令都在 `/root/.nodeferry/logs` 下执行。`[AB]-*.jsonl` 覆盖所有日期、排除 `legacy/`。

### 6.1 成功率（跳过不计入分母）

```sh
# 注意：jq 的裸对象键不能是非 ASCII 标识符（写 {运行: …} 会报 INVALID_CHARACTER），键用 ASCII
jq -s '{run:(map(.summary.total)|add), ok:(map(.summary.ok)|add),
        failed:(map(.summary.failed)|add), skipped:(map(.summary.skipped)|add)}
       | . + {success_rate_pct: (if (.ok+.failed)>0 then (.ok*100/(.ok+.failed)) else 0 end)}' [AB]-*.jsonl
```

### 6.2 失败在哪、为什么

```sh
# 失败步骤分布（决定"失败是不是落在破坏性步骤之后"）
jq -rs '.[] | .items[]? | select(.outcome=="failed") | .failedAt' [AB]-*.jsonl |
  sort | uniq -c | sort -rn

# 失败原因原文
jq -rs '.[] | .items[]? | select(.outcome=="failed") | (.error // "")[0:90]' [AB]-*.jsonl |
  sort | uniq -c | sort -rn
```

### 6.3 危险失败（决定结论能否成立，必须是 0）

```sh
jq -s '[.[] | .items[]? | select(.outcome=="failed" and .migrationDone==true)] | length' [AB]-*.jsonl
```

非空就意味着留下了"搬完一半"的节点：先反向搬回，再查原因，不能只看成功率。

### 6.4 跳过原因

```sh
jq -rs '.[] | .items[]? | select(.outcome=="skipped") | .skipReason' [AB]-*.jsonl |
  sort | uniq -c
```

`batch_locked` 偏多说明周期太密；`interrupted` 说明有作业被中断。

### 6.5 耗时趋势（看是否退化）

```sh
jq -rs '.[] | [.startedAt[0:16], (.summary.elapsedMs/1000|floor)] | @tsv' [AB]-*.jsonl | tail -40
```

### 6.6 方向是否正确交替

```sh
jq -rs '.[] | [.startedAt[0:16], (.items[0].path // "-"), (.exitCode|tostring)] | @tsv' \
  [AB]-*.jsonl | tail -20
```

`path` 取值：`source` 为真搬，`verify-only` 为只验收（已经在对岸，属设计的幂等行为）。

### 6.7 两侧集群交叉验证（每次评审抽一次）

在两套集群各跑一次 `kubectl get nodes`，确认：目标侧节点 Ready、源侧**没有残留的同名 Node 对象**。
这一条 `verify` 已经覆盖，人工抽查是为了不把结论完全建立在被测对象自己的自述上。

## 7. 通过判据与止损线

| 判据 | 阈值 | 依据 |
|---|---|---|
| 成功率 | **≥ 99%**（分母 = ok + failed） | PRD §11 的验收口径 |
| 危险失败 | **= 0** | 有半成品就必须先反向搬，不能只看成功率 |
| 跳过率 | **< 5%** | 偏高说明周期太密或锁设计有问题 |
| 耗时 | 无退化趋势 | 中位数/最大值不随时间抬头 |

**止损线**（命中任意一条立即停，`crontab -l | grep -v nodeferry | crontab -`）：

> 注意：该停止命令按"行里含 `nodeferry`"过滤，crontab 里的**注释行如果没写这三个字就会留下来**
> （无害，但别以为 crontab 变空了）。实际执行情况见 §10——11-09 曾命中第一条，当时没有立即停。

- 出现 `migrationDone=true` 的失败；
- 连续 2 次失败；
- 任一集群 apiserver 不健康，或节点 `NotReady` 超过 5 分钟。

## 8. 阶段

| 阶段 | 周期 | 时长 | 目的 |
|---|---|---|---|
| 0 预演 | 手工各跑一次 A / B | 10 分钟 | 确认真能往返；校准真实耗时 |
| 1 低频 | 30 分钟一方向 | 4–6 小时 | 约 8–12 个往返，先排除方向性缺陷 |
| 2 加压 | **15 分钟一方向**（本方案上线档） | 常驻 | 96 个往返/天 |
| 3 长稳 | 维持阶段 2 | 3–7 天 | 真正的"稳定可靠"结论 |

本轮跳过阶段 1、直接配到阶段 2 并常驻；阶段 0 的手工往返已实际执行（见 §10）。

## 9. 风险与限制

- **非 GPU 环境**：只覆盖非 GPU 路径；GPU 栈就绪耗时仍未测（PRD 的 A10 缺口）。
- **标签丢失**：见 2.2，测试结束后需手工补回池标签。
- **日志需人工清理**：按天成文件后不再是"海量按次文件"，但仍无自动轮转（见 §5）。
- **（历史：内联形态）crontab 那两行很长**：可读性差，改动时容易引号出错；换来的是不必往目标机落脚本（见 4.2）。
- **环境归属可能被别人改动**：本方案选型是基于核对当时的现场快照。若期间有人改了节点归属或
  池标签，选型结论立即失效，必须重新核对 §2 的表。
- **持续 churn**：反复 join/leave 会持续产生 etcd 写入与 bootstrap token 签发（token 用完即删，
  见 [../CHANGELOG.md](../CHANGELOG.md)）。
- **控制面不参与**：nodeferry 针对计算节点，控制面节点不在测试范围内。
- **`--plan` 零副作用**，可以在任何阶段用来验证配置而不动集群。

## 10. 实测记录

### 2026-11-06 阶段 0：手工往返（三台）

| 方向 | 结果 | 逐台耗时 | 总计 |
|---|---|---|---|
| A（集群 A → 集群 B） | 3/3 成功，退出码 0 | 39.0 / 38.4 / 49.9 s | 127.2 s |
| B（集群 B → 集群 A） | 3/3 成功，退出码 0 | 41.6 / 47.4 / 34.5 s | 124.0 s |

- 三台连续往返后归属正确回到起点，`move status` 五台均"正常"；
- 空环境（`env -i`）预演通过，说明 cron 的免密路径不依赖 ssh-agent。

### 2026-11-06 阶段 2 上线：cron 驱动（三台）

上线后连续运行，报告流逐条如下（`path` 全为 `source`，即每次都是真搬）：

| 时刻 | 任务 | 结果 | 耗时 |
|---|---|---|---|
| 14:07 | B | 3/3 成功（`verify-only`） | 7.6 s |
| 14:15 | A | 3/3 成功 | 129.5 s |
| 14:22 | B | 3/3 成功 | 105.7 s |
| 14:30 | A | 3/3 成功 | 142.9 s |
| 14:37 | B | 3/3 成功 | 115.6 s |
| 14:45 | A | 3/3 成功 | 120.2 s |
| 14:52 | B | 3/3 成功 | 121.9 s |
| 15:00 | A | 3/3 成功 | 111.0 s |
| 15:07 | B | 3/3 成功 | 105.6 s |
| 15:15 | A | 3/3 成功 | 126.5 s |
| 15:22 | B | 3/3 成功 | 120.7 s |

- 14:07 那次是 `verify-only`：阶段 0 结束时三台被留在起点集群，而 B 的断言是"节点属于集群 B"——
  节点已在**目标**集群，于是按设计只做验收（零副作用），7.6 秒结束。这顺带证明了断言与幂等路径
  在 cron 环境下也按预期工作。
- 截至上表，**11 次连续运行全部成功，危险失败 0**，耗时稳定在 105–143 秒（无退化趋势）。

### 2026-11-06 15:30：一次自造的空档（记录在案）

把文件收进 `/root/.nodeferry`（§4.1）与更换 crontab（§4.4）之间隔了几分钟，15:30 那次 cron
仍按**旧路径**执行，报：

```
参数错误: 读取节点列表 /etc/nodeferry/nodes.txt: open /etc/nodeferry/nodes.txt: no such file or directory
```

**属参数错误、退出码非 0 的"未执行"类，集群零改动**（节点归属未变，后续运行照常往返）。
教训已写进 §4.3：搬路径与换 crontab 必须原子完成，不能留时间差。

### 2026-11-06 15:45 起：目录收敛与二进制迁移

按要求把执行机上所有 nodeferry 文件收进 `/root/.nodeferry`，并把二进制也迁进去：

| 原位置 | 现位置 |
|---|---|
| `/root/.config/nodeferry/config.yaml` | `/root/.nodeferry/config.yaml` |
| `/etc/nodeferry/nodes.txt` | `/root/.nodeferry/nodes.txt` |
| `/var/lock/nodeferry-schedtest.lock` | `/root/.nodeferry/lock` |
| `/var/log/nodeferry/runs/*`（按次一堆文件） | `/root/.nodeferry/logs/<任务>-<日期>.*`（按天一对） |
| `/usr/local/bin/nodeferry` | `/root/.nodeferry/bin/nodeferry` |

- 日志形态从"每次运行 2 个文件"改为"每任务每天 2 个文件"：一天从近 200 个降到 4 个；
- 迁移中报告流被重复追加过一次，已按 `startedAt` 去重（13 次运行，去重后 A 6 条 / B 7 条，无丢失）；
- 二进制迁移与 crontab 换代在**同一步**完成，避免再出现上面那种空档；
- 之后 `nodeferry` 不再在 `PATH` 上，临时排查要用绝对路径 `/root/.nodeferry/bin/nodeferry`；
- 迁移后台账接续为 `logs/tally.tsv`（13 行历史，12 列），二进制新路径经 **15:45 的 A 运行实测生效**
  （3/3 成功，退出码 0，50.6 / 41.3 / 32.2 s）；截至 15:47 共 15 次运行、45 个节点次、失败 0。
- **脚本落盘与切换**：两个脚本经 `scp` 落盘、`sh -n` 自检通过后，先手工跑一次 `sh tick-a.sh` 验证端到端
  （退出码 0，3/3 成功，130.2 s，台账新增一行、12 列不变），再把 crontab 切成脚本形态；此后由 cron 驱动。
  切换前后产物同源，台账连续。

### 2026-11-07 统计脚本上线，并首次全量复核

[`deploy/scheduled-ferry/summarize.sh`](../deploy/scheduled-ferry/summarize.sh) 落盘到
`/root/.nodeferry/bin/`（0755，sha256 与仓库一致）。首次全量复核（窗口 11-01 → 11-07，`--list`）：

| 指标 | 数值 |
|---|---|
| 运行次数 | 109（真搬 106 / 仅验收 3） |
| 台次 | 327（ok 327 / failed 0 / skipped 0） |
| 运行成功率 | 100.00%，危险失败 0 |
| 完整往返 | 53 次；连续同向 0 次；末尾悬挂 1（最后是 B） |
| 耗时 | 运行级 p50 125.4 s / p90 143.9 s / max 158.0 s；台次级 p50 41.8 s |
| 耗时趋势 | 前半 p50 124.1 s → 后半 126.7 s（+2.1%，无退化） |
| 时序缺口 | 2 处：A 方向 14:00 与 15:30（后者是本节上面那次自造空档） |
| 数据质量 | 按 方向+秒 去重 13 条（legacy 与报告流重叠）；台账比报告少 3 条（内联形态那段，属已知） |
| 判决 | 两处缺口登记进 `logs/known-gaps.txt` 后为 ✅ 通过 |

- **独立复核**：在同一份日志快照上（截到 11-07T03:07）用 jq 手工重算、不经过脚本逻辑，得到
  107 次运行 / 321 台次 / 104 真搬 / 3 仅验收 / 危险失败 0 / 真搬耗时 max 158.0 s，与脚本输出逐项一致。
- 缺口按 900 秒时间网格算（A 锚 :00、B 锚 :07），**不按行数**，因此"既没台账也没报告"的运行也会现形——
  15:30 那次正是如此被发现的。14:00 那处经核对不是漏跑：crontab 是在 14:00 与 14:07 之间装上的，
  第一个 A 时隙从 14:15 起，14:00 从未被调度；两处都已登记为已解释。
- 可靠性等级：报告流（逐台、契约冻结）> 台账（只有汇总）> 人读日志（措辞会在每台节点上重复，不参与计数）。

（以下按日期追加。每条至少记：时间窗、往返次数、成功率、失败步骤分布、危险失败数、跳过分因、耗时区间。）
### 2026-11-08 → 11-11 全期复核（测试终止前的最终数字）

`summarize.sh --since 2026-11-06 --until 2026-11-11`（脚本形态）：

| 指标 | 数值 | 判据 |
|---|---|---|
| 运行次数 / 台次 | 819 / 2453（ok 2452、failed 1、skipped 0） | — |
| 真搬成功率 | 99.96% | ≥ 99% ✅ |
| 危险失败 | **1** | = 0 ❌ |
| 跳过率 | 0.00% | < 5% ✅ |
| 判决 | **❌ 不通过** | 唯一原因是危险失败 1 ≠ 0 |

> **口径待核对**：清单固定 3 台且 skipped=0 时，台次本应等于运行次数 × 3（819 × 3 = 2457），而实测 2453，差 4 个台次。差异来源尚未定位（报告去重、缺失报告、清单台数变化都有可能）。两个数字均按 `summarize.sh` 的原始输出照抄，定位后请在此补一句口径说明。

危险失败那一次（`A-2026-11-09.jsonl`，台账 `2026-11-09T16:30:01`）：

- 节点 `192.0.2.53`，`path=source`、`failedAt=verify`、`migrationDone=true`；
- 错误原文：`步骤 verify 失败: 节点侧自检未通过: … [FAIL] 10250 未监听  PASS=9 WARN=0 FAIL=1`
  —— **搬迁已完成，收尾自检抢在 kubelet 起来之前跑**；
- 该节点随后恢复：2026-11-11 只读 `move status --node 192.0.2.53` 显示它是 mlops 的完整成员、
  Ready、客户端证书剩 364 天、"未发现问题"。

**为什么是"不通过"而不是"通过但有瑕疵"**：§7 把 `migrationDone=true` 的失败定为止损线、判据写的是 = 0，
这一条没能满足。本轮结论只能写成"往返稳定性达标（99.96%），但收尾验收存在一次瞬时失败，未通过验收门"。
事后复盘另记两条流程问题：

1. **止损线命中后没有立即停**：11-09 命中，实际继续跑到 11-11 才因形态切换停止。期间没有第二次失败，
   但 §7 规定的"立即停 + 反向核对"没做。当时的判断是"节点已自愈、这条告警不显眼"——这恰恰说明
   告警链路缺失，已在新形态里补上 `NOTIFY_CMD` 的失败通知（退出码非 0 也通知）。
2. **测试结束没有收尾记录**：11-08 → 11-11 的数据、这次危险失败、以及形态切换，都是事后补记的。

### 2026-11-11 测试终止：执行机改用按时间窗自动切换

生产要求是"工作日 07:00–20:00 GPU 节点在 maas、其余时间（含节假日、周末）在 mlops"，与往返压测形态
（每 7 分钟真搬一次）不是一回事。当天完成的切换：

- **时区**：执行机原为 `Etc/UTC`，而窗口语义是北京时间 → `timedatectl set-timezone Asia/Shanghai`
  （不改的话整张时间表偏 8 小时：`0 7` 会在北京时间 15:00 触发）；
- **时区切换的连带影响（已核对）**：`OnCalendar` 按本地墙钟的 systemd 定时器会整体挪 8 小时。核对结果：
  主机上除这两条 cron 外**没有别的 nodeferry 自动化**；`/etc/crontab` 里的 anacron 日/周/月与
  `sysstat`、`apt-daily` 等都是 OS 维护（本地墙钟语义，挪动无害）；唯一与节点状态相关的是
  `mc01-node-audit.timer`（每日 06:10 + 最多 10 分钟随机、**只读**巡检），现在跑在 07:00 摆渡前
  约 50 分钟，不冲突，反而可作为独立旁证。另：切换瞬间 `logrotate` 与 `dpkg-db-backup`（目标 = 本地
  00:00）立刻各触发过一次（日志里能看到），无害。
- **crontab**：摘掉 `*/15` + `7-59/15` 两条，换成 `0 7` / `0 20` 两条 `sh /root/.nodeferry/bin/tick-win.sh`
  （旧 crontab 备份在 `crontab.bak-20261110T195840`）；
- **脚本**：`tick-win.sh` 落盘（方向由"时刻 + 日历"算出；`→ maas` 加 `--force`、`→ mlops` 不加），
  三个脚本里 `$DIR：` 这类"变量紧贴全角字符"的写法统一改成 `${DIR}：`（在把高位字节吃进变量名的 `sh`
  实现上会炸，macOS 的 bash 3.2 已复现）；
- **日历**：`calendar.tsv` 落盘（2026-11-10 起已无法定假日，故当年无例外行），并加了 `# 覆盖至` 硬门槛；
- **验证**：`DRY_RUN=1` 预演（3 台 `planned/verify-only`、零改动）+ 一次真搬（`A`：maas→mlops，3/3 成功、
  退出码 0），节点收敛到 mlops；
- **产物连续性**：`A`/`B` 命名与台账列数不变；**台账时间戳从此是本地时间**，报告流 `startedAt` 也随之
  带上本地偏移（`+08:00`；UTC 时期是 `Z`）——两者同源，都按执行机的本地墙钟记。§6 里那条"台账与报告
  差 8 小时"的旧结论由此**证伪**：真正的错位只是台账比报告早约 1 秒（已在 `summarize.sh` 里按容差配对），
  以及新鲜度曾把本地墙钟当成 UTC 用（已修）；窗口纳入范围修前修后完全一致。

> 测试形态到此终止。窗口形态每天只有两次运行，**不要套用本文件的判据**（缺口网格、新鲜度、往返配对都是
> 为 15 分钟节奏设计的）；它的验收口径是"每天两次是否成功、危险失败是否为 0"，建议另开一节或交给监控。
## 附录 A：故障排查备忘

- **`bad minute`**：先怀疑 `MAILTO=` 空值（见 4.3 注 1），而不是时间字段；
- **一次都没跑**：`systemctl is-active cron`；再确认 `crontab -l` 里 `PATH` 与绝对路径都在；
- **跑了但没产物**：看当天的 `.log`，最可能是节点清单为空、`--config` 指错，或**路径刚被搬过**；
- **两个方向同时被跳过**：锁被占着（`batch_locked`），说明上一轮还没结束，属预期行为；
- **`.jsonl` 里的条数比预期多**：报告流是追加的，历史迁移/重复导入会造成重复；按 `startedAt` 去重即可：
  `jq -s 'unique_by(.startedAt) | .[]' A-<日期>.jsonl > t && mv t A-<日期>.jsonl`。

## 附录 B：脚本形态（推荐目标）

两个任务的脚本已作为仓库产物版本化：

- [`deploy/scheduled-ferry/tick-a.sh`](../deploy/scheduled-ferry/tick-a.sh)（集群 A → 集群 B）
- [`deploy/scheduled-ferry/tick-b.sh`](../deploy/scheduled-ferry/tick-b.sh)（集群 B → 集群 A）
- [`deploy/scheduled-ferry/summarize.sh`](../deploy/scheduled-ferry/summarize.sh)（日志统计与评审，见 §6）

落盘命令与部署说明见 [`deploy/scheduled-ferry/README.md`](../deploy/scheduled-ferry/README.md)。
为什么落盘这一步要人工执行一次：见 §4.2。

