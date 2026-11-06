# 定时往返摆渡测试

> **性质**：验证方案 + 持续记录。前半部分说明"怎么测、怎么看"，末尾按日期追加实测结果。
> 不写设计意图（设计见 [design.md](design.md)）。
>
> **地址一律写占位**（集群 A / 集群 B、`192.0.2.0/24`）：具体地址属于环境，不属于项目。真实的
> 节点清单只落在执行机的 `/etc/nodeferry/nodes.txt` 里，不进本文件（与 [verification.md](verification.md) 同一约定）。

## 1. 目的与边界

用两个 `cron` 任务让同一批计算节点在两套集群之间反复往返，回答三个问题：

1. **能不能一直搬**：连续往返下的成功率是多少；
2. **失败在哪、为什么**：失败集中在哪个步骤、原因是什么；
3. **有没有留下半成品**：失败发生在破坏性步骤之后（`migrationDone=true`）的次数——这一项必须为 0。

**本测试证明**：`cron + nodeferry` 这种定时摆渡形态（见 [README 的 crontab 一节](../README.md)）在重复往返下稳定可靠。
**本测试不证明**：上限 / 冷却 / 熔断 / 紧急停止——按设计那些属于上层协调器（见 [ferry/](ferry/README.md)），本轮不覆盖。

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

### 4.1 步骤

```sh
# 0) 先备份（空 crontab 时这条会报 "no crontab for root"，属正常）
crontab -l > /root/crontab.bak.$(date +%F)

# 1) 目录
install -d -m 0755 /var/log/nodeferry/runs /etc/nodeferry

# 2) 节点清单（每行一个 IP 或 node 名；# 为注释）
printf '192.0.2.52\n192.0.2.53\n192.0.2.54\n' > /etc/nodeferry/nodes.txt

# 3) 空环境预演：cron 没有 PATH、没有 SSH_AUTH_SOCK，这一步专门抓这类问题（--plan，零副作用）
env -i HOME=/root PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  /usr/local/bin/nodeferry move --nodes /etc/nodeferry/nodes.txt --from maas --to mlops --plan

# 4) 手工各跑一次 A / B（阶段 0）——否则第一次真搬就是 cron 干的，失败时分不清是配置错还是功能坏

# 5) 装 crontab（阶段 2）
crontab - < crontab 文件
```

**装 cron 时踩到的两个环境坑**（写在这里，省下一次重新踩）：

1. **空值 `MAILTO=` 会被这个 cron 拒绝**，报错是 `bad minute`，且行号定位不准（指向相邻行），
   很容易误判成时间字段写错。因此 crontab 里干脆不写 `MAILTO`——所有输出都已重定向到文件，不需要它。
2. **`--plan` 必须在空环境里验一遍**：cron 没有 `PATH`、没有 `SSH_AUTH_SOCK`。本次用 `env -i` 预演
   通过，说明免密走的是无口令密钥 + `~/.ssh/config`，不依赖 agent。

### 4.2 为什么没有包装脚本

原方案打算用一层包装脚本把退出码汇成一行台账（见[附录 B](#附录-b备选把退出码汇成一行台账的包装脚本)），
但**部署时脚本上传被环境策略拒绝**。因此改为**把 nodeferry 调用直接内联进 crontab**。

这样不损失评审信息：`--report` 写出的 JSON 里本来就有 `exitCode` 与逐台的 `outcome` /
`skipReason` / `failedAt` / `migrationDone` / `elapsedMs`，**全部判据都能从 JSON 里算出来**，
只是评审命令从"读一行台账"变成"扫一批 JSON"（见 §6）。

### 4.3 crontab 内容（实际部署形态）

```cron
SHELL=/bin/sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# 定时往返摆渡测试（方案见 docs/scheduled-ferry-test.md）：A 与 B 交替，共用一把批次锁
*/15 * * * * /usr/local/bin/nodeferry move --nodes /etc/nodeferry/nodes.txt --from maas --to mlops --lock /var/lock/nodeferry-schedtest.lock --config /root/.config/nodeferry/config.yaml --report /var/log/nodeferry/runs/A-$(date +\%Y\%m\%d-\%H\%M).json >> /var/log/nodeferry/runs/A-$(date +\%Y\%m\%d-\%H\%M).log 2>&1
7-59/15 * * * * /usr/local/bin/nodeferry move --nodes /etc/nodeferry/nodes.txt --from mlops --to maas --lock /var/lock/nodeferry-schedtest.lock --config /root/.config/nodeferry/config.yaml --report /var/log/nodeferry/runs/B-$(date +\%Y\%m\%d-\%H\%M).json >> /var/log/nodeferry/runs/B-$(date +\%Y\%m\%d-\%H\%M).log 2>&1
```

两个细节：

- `%` 在 crontab 里有特殊含义（被当成换行），必须写成 `\%`；
- 每次运行产出**一对**文件：`<方向>-<时间>.log`（人读日志）与 `<方向>-<时间>.json`（`--report`）。
  文件名以方向开头，评审时用 `[AB]-*.json` 就能排除阶段 0 的 `canary-*.json`。

**一键停止**：`crontab -l | grep -v nodeferry-schedtest | crontab -`（或用 `crontab -e` 删掉两行后 `crontab -r`）。

## 5. 日志布局

```
/var/log/nodeferry/runs/
├── canary-A.json            阶段 0：手工跑的第一次（A→B）
├── canary-B.json            阶段 0：手工跑回来的那次（B→A）
├── A-20261106-1415.log      cron 驱动：完整人读日志（逐条预检 PASS/FAIL、失败原因原文）
├── A-20261106-1415.json     cron 驱动：--report 的结构化结果
├── B-20261106-1422.log
└── B-20261106-1422.json
```

**日志不自动轮转**：包装脚本被策略拦下后，轮转逻辑也一并没有了。量级很小（每次约几十 KB，
96 次/天），但需要人工偶尔清理——这是本轮已知的操作债，不是疏忽。

## 6. 快速评审

### 6.1 成功率（分母排除跳过）

```sh
jq -r '[.exitCode, .summary.ok, .summary.failed, .summary.skipped] | @tsv' \
  /var/log/nodeferry/runs/[AB]-*.json |
awk -F'\t' '{n++; code[$1]++; ok+=$2; fail+=$3; skip+=$4}
  END {printf "运行 %d 次：ok=%d failed=%d skipped=%d → 成功率 %.2f%%（跳过不计入分母）\n",
             n, ok, fail, skip, (ok+fail) ? ok*100/(ok+fail) : 0;
       printf "退出码分布:"; for (c in code) printf " %s=%d", c, code[c]; print ""}'
```

### 6.2 失败在哪、为什么

```sh
# 失败步骤分布（决定"失败是不是落在破坏性步骤之后"）
jq -r '.items[]? | select(.outcome=="failed") | (.failedAt // "未知步骤")' \
  /var/log/nodeferry/runs/[AB]-*.json | sort | uniq -c | sort -rn

# 失败原因原文（按出现次数归并）
jq -r '.items[]? | select(.outcome=="failed") | (.error // "")[0:90]' \
  /var/log/nodeferry/runs/[AB]-*.json | sort | uniq -c | sort -rn
```

### 6.3 危险失败（决定结论能否成立，必须是 0）

```sh
jq -r '.items[]? | select(.outcome=="failed" and .migrationDone==true)
       | "\(.node) \(.failedAt)"' /var/log/nodeferry/runs/[AB]-*.json
```

非空就意味着留下了"搬完一半"的节点：先反向搬回，再查原因，不能只看成功率。

### 6.4 跳过原因

```sh
jq -r '.items[]? | select(.outcome=="skipped") | .skipReason' \
  /var/log/nodeferry/runs/[AB]-*.json | sort | uniq -c
```

`batch_locked` 偏多说明周期太密；`interrupted` 说明有作业被中断。

### 6.5 耗时趋势（看是否退化）

```sh
jq -r '[.startedAt[0:16], (.summary.elapsedMs/1000|floor)] | @tsv' \
  /var/log/nodeferry/runs/[AB]-*.json | tail -40
```

### 6.6 方向是否正确交替

```sh
jq -r '[.startedAt[0:16], (input_filename | split("/") | last | .[0:1]),
        (.items[]? | .node + " " + (.path // "?"))] | @tsv' \
  /var/log/nodeferry/runs/[AB]-*.json | tail -20
```

`path` 取值：有源为真搬，`verify-only` 为只验收（上一轮已被对面搬走）。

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

**止损线**（命中任意一条立即停，`crontab -l | grep -v nodeferry-schedtest | crontab -`）：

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
- **日志不轮转**：见 §5，需人工清理。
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
- 空环境（`env -i`）预演通过，说明 cron 的免密路径不依赖 ssh-agent；
- 阶段 0 报告留在 `runs/canary-A.json` / `canary-B.json`。

### 2026-11-06 阶段 2 上线：cron 生效后的头两次运行

| 时间 | 任务 | 路径 | 结果 | 耗时 |
|---|---|---|---|---|
| 14:07 | B（集群 B → 集群 A） | 三台 `verify-only` | 3/3 成功，退出码 0 | 7.6 s |
| 14:15 | A（集群 A → 集群 B） | 三台 `source` | 3/3 成功，退出码 0 | 129.5 s |

- 头一次 B 是 `verify-only` 而不是真搬：阶段 0 结束时三台被留在起点集群，而 B 的断言是"节点属于集群 B"——
  节点已在**目标**集群，于是按设计只做验收（零副作用），7.6 秒结束。这顺带证明了断言与幂等路径在 cron
  环境下也按预期工作；下一个交替周期即恢复真搬（14:15 的 A 就是三台 `source`）。
- 上线后由 cron 常驻运行（每方向 15 分钟），评审按 §6 的命令进行。事故时的止损见 §7。

（后续按日期追加。每条至少记：时间窗、往返次数、成功率、失败步骤分布、危险失败数、跳过分因、耗时区间。）

## 附录 A：故障排查备忘

- **`bad minute`**：先怀疑 `MAILTO=` 空值（见 4.1 第 1 条），而不是时间字段；
- **一次都没跑**：`systemctl is-active cron`；再确认 `crontab -l` 里 `PATH` 与绝对路径都在；
- **跑了但没产物**：看同目录的 `.log`，最可能是节点清单为空或 `--config` 指错；
- **两个方向同时被跳过**：锁被占着（`batch_locked`），说明上一轮还没结束，属预期行为。

## 附录 B：备选——把退出码汇成一行台账的包装脚本

**本轮未采用**（脚本上传被环境策略拒绝，见 4.2）。若日后允许在目标机放脚本，这个形式更好评审：
它把退出码也写进台账，评审时只读一个 `tally.tsv` 即可，无需扫一批 JSON。

```sh
#!/bin/sh
# 用法: nodeferry-schedtest.sh A|B
set -u

DIR=${1:-}
case "$DIR" in
  A) FROM=maas;  TO=mlops ;;
  B) FROM=mlops; TO=maas  ;;
  *) echo "用法: $0 A|B" >&2; exit 2 ;;
esac

PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH

NODEFERRY=/usr/local/bin/nodeferry
NODES=/etc/nodeferry/nodes.txt
LOCK=/var/lock/nodeferry-schedtest.lock
CONFIG=/root/.config/nodeferry/config.yaml
BASE=/var/log/nodeferry
TALLY=$BASE/tally.tsv

TS=$(date +%Y%m%d-%H%M%S)
RUN="$BASE/runs/$(date +%Y-%m-%d)"
LOG="$RUN/$TS-$DIR.log"
JSON="$RUN/$TS-$DIR.json"

mkdir -p "$RUN" || exit 1
if [ ! -s "$NODES" ]; then
  echo "$TS 方向 $DIR：节点清单 $NODES 不存在或为空，未执行" >> "$RUN/errors.log"
  exit 2
fi

echo "===== $TS 方向 $DIR：$FROM → $TO =====" >> "$LOG"

"$NODEFERRY" move \
  --nodes "$NODES" \
  --from "$FROM" --to "$TO" \
  --lock "$LOCK" \
  --config "$CONFIG" \
  --report "$JSON" >> "$LOG" 2>&1
CODE=$?
echo "退出码=$CODE" >> "$LOG"

if [ -s "$JSON" ]; then
  jq -r --arg ts "$TS" --arg dir "$DIR" --argjson code "$CODE" '
    [ $ts, $dir, $code,
      (.summary.ok // 0), (.summary.failed // 0), (.summary.skipped // 0),
      (.summary.elapsedMs // .elapsedMs // 0),
      ([.items[]? | select(.outcome == "failed") | .failedAt] | first // ""),
      ([.items[]? | select(.outcome == "failed") | .error]   | first // "" | .[0:60]),
      ([.items[]? | select(.outcome == "failed" and .migrationDone == true)] | length)
    ] | @tsv' "$JSON" >> "$TALLY" 2>/dev/null || \
    printf '%s\t%s\t%s\t?\t?\t?\t?\t?\t台账解析失败\t?\n' "$TS" "$DIR" "$CODE" >> "$TALLY"
else
  printf '%s\t%s\t%s\t-\t-\t-\t-\t-\t无报告文件\t-\n' "$TS" "$DIR" "$CODE" >> "$TALLY"
fi

exit "$CODE"
```
