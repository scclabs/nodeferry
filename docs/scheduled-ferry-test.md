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
| `192.0.2.54` | `mlops-pool` | 0（vcluster 已卸载） | 通过 | **入选** |

> 选型是**基于核对当时的现场快照**。核对初期 `.54` 上有 5 个 `vcluster-mlops` 的控制面组件，
> 预检拒绝；后来 vcluster 全部卸载，该约束消失，三台都过预检。若日后重建 vcluster，
> 本节结论立即失效，必须重新核对（理由见 2.1）。

### 2.1 记一条曾经限制可测节点数的坑：池标签 + nodeSelector

核对初期，`.54` 上的 5 个 Pod 带 `nodeSelector: scclabs.dev/node-pool=mlops-pool`，而**带这个标签的
节点只有 `.53` 与 `.54`**。于是当时干净可测的上限是 **2 台而不是 3 台**：

- 想让 `.54` 变干净，只能把它上面的 Pod 赶走；而它们**只能落到 `.53`**——`.53` 随即变脏，
  同样过不了预检。**drain 只是把约束从一台挪到另一台，买不来第三台测试机。**
- 剩下的选项是每轮加 `--force` 强行搬（等于每 15 分钟打断一次那个 vcluster 的控制面）；
  更麻烦的是"我们把人家的 Pod 杀了"会混进失败原因，让人无法判断是不是 nodeferry 的问题。

**这个约束后来随着 vcluster 卸载而解除**，所以本轮三台一起测。记在这里是因为它是个一般性的坑：
只要目标节点被 `nodeSelector` / 亲和性钉住、而备选节点又不够多，可测节点数就会被**别人的调度设计**
卡死——这不是 nodeferry 的能力问题，但它会直接决定测试规模。

### 2.2 已知副作用：往返会丢掉池标签

nodeferry 迁移的是**节点身份**，不搬运自定义 Node 标签。节点重新 join 后 kubelet 只注册默认标签，
`scclabs.dev/node-pool` 不会回来。因此测试期间每个往返都会让测试节点丢掉自己的池标签，
**测试结束后需要手工补回**：

```sh
kubectl label node <节点名> scclabs.dev/node-pool=<池名>
```

对本测试是低风险（两台节点都没有按池调度的业务负载），但这一点必须在台账之外单独记一笔——
否则事后没人知道标签是被测试弄丢的。

## 3. 任务设计

### 3.1 周期推导

- 单台往返耗时实测 **38.4–43.2 秒**（非 GPU 环境，见 [verification.md](verification.md)）；
- 本测试 3 台串行 ≈ **135 秒**，加上预检与连接开销，一轮按 **≤ 4 分钟**估；
- 两个方向之间留 **7–8 分钟**，余量充足。

**取"每个方向 15 分钟一次"**：两个方向交替，一个完整往返 15 分钟，即 **96 个往返/天**。

### 3.2 两个任务如何交替

| 任务 | 方向 | cron | 触发时刻 |
|---|---|---|---|
| A | 集群 A → 集群 B | `*/15 * * * *` | :00 :15 :30 :45 |
| B | 集群 B → 集群 A | `7-59/15 * * * *` | :07 :22 :37 :52 |

方向严格交替 → 节点归属在两次调用之间必然已经换边，**每次都是真搬**，而不是退化成只验收。
若某次被批次锁挡住（退 3），下一次会自动变成"只验收"（幂等自愈），不会雪崩。

**两个任务共用一把批次锁**：抢不到的那次直接退 3 并记账，两个方向永远不会对撞。

### 3.3 必须用 `--nodes`，不能用 `--node`

批次锁只在**批量路径**里取。判据是**输入形式**而不是节点个数：`--nodes <文件>` 一律走批量路径
（文件里只有一台也是批量作业），`--node` 按设计走单台交互路径、不取批次锁。所以清单必须以文件给出。

## 4. 部署

### 4.1 步骤

```sh
# 0) 先备份（纪律：动 crontab 之前永远先备份）
crontab -l > /root/crontab.bak.$(date +%F)

# 1) 目录
install -d -m 0755 /var/log/nodeferry/runs /etc/nodeferry

# 2) 节点清单（每行一个 IP 或 node 名；# 为注释）
printf '192.0.2.52\n192.0.2.53\n192.0.2.54\n' > /etc/nodeferry/nodes.txt

# 3) 包装脚本（见 4.2），装到 /usr/local/bin/nodeferry-schedtest.sh 并 chmod 0755

# 4) 空环境预演：cron 没有 PATH、没有 SSH_AUTH_SOCK，这一步专门抓这类问题
env -i HOME=/root PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  /usr/local/bin/nodeferry move --nodes /etc/nodeferry/nodes.txt \
  --from maas --to mlops --plan

# 5) 手工跑一个完整往返（阶段 0），确认真能搬过去、也真能搬回来
/usr/local/bin/nodeferry-schedtest.sh A
/usr/local/bin/nodeferry-schedtest.sh B

# 6) 装 crontab（阶段 2）
crontab -e     # 内容见 4.3
```

### 4.2 包装脚本

为什么要这层包装：**cron 不记录退出码**，而"没执行（3）"与"失败（1）"是两种必须分开统计的事实；
另外 `crontab` 里的 `%` 要转义、长命令难读、停的时候要能一行删掉。脚本全文见
[附录 A](#附录-a包装脚本全文)。

它做四件事：定方向 → 调 nodeferry（带 `--lock` 与 `--report`）→ 把退出码写进日志 →
从 JSON 抽一行台账。日志目录自动按天分目录，`runs/` 保留 3 天，台账永久保留。

### 4.3 crontab 内容

```cron
SHELL=/bin/sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
MAILTO=""

# 定时往返摆渡测试：A 与 B 交替，共用一把批次锁。方案见 docs/scheduled-ferry-test.md
*/15 * * * *    /usr/local/bin/nodeferry-schedtest.sh A
7-59/15 * * * * /usr/local/bin/nodeferry-schedtest.sh B
```

**一键停止**：`crontab -l | grep -v nodeferry-schedtest | crontab -`

## 5. 日志与台账

```
/var/log/nodeferry/
├── runs/2026-11-06/132000-A.log   完整人读日志（逐条预检 PASS/FAIL、失败原因原文）
├── runs/2026-11-06/132000-A.json  --report 的结构化结果
└── tally.tsv                      每次一行台账 ← 评审只读这一个文件
```

台账列（制表符分隔）：

| 列 | 含义 |
|---|---|
| 1 | 时间戳 `YYYYmmdd-HHMMSS` |
| 2 | 方向 `A` / `B` |
| 3 | 退出码（0 成功 / 1 失败 / 2 用法 / 3 未执行） |
| 4 | `summary.ok` |
| 5 | `summary.failed` |
| 6 | `summary.skipped` |
| 7 | 耗时毫秒 |
| 8 | 首个失败步骤 `failedAt`（无则空） |
| 9 | 首个失败原因（截断 60 字，无则空） |
| 10 | `migrationDone=true` 的失败数（**危险失败**，应恒为 0） |

## 6. 快速评审

### 6.1 成功率与失败原因（读台账，不需要 jq）

```sh
awk -F'\t' '{n++; ok+=$4; fail+=$5; skip+=$6; if($5>0) reason[$8]++}
  END {printf "运行 %d 次：ok=%d failed=%d skipped=%d → 成功率 %.2f%%（跳过不计入分母）\n",
        n, ok, fail, skip, (ok+fail) ? ok*100/(ok+fail) : 0;
        print "\n失败步骤分布:"; for (k in reason) printf "  %-30s %d\n", k, reason[k]}' \
  /var/log/nodeferry/tally.tsv
```

### 6.2 危险失败与跳过原因（决定结论能否成立）

```sh
# 危险失败：搬完了、只是验收没过 —— 必须是 0
awk -F'\t' '$10>0 {print}' /var/log/nodeferry/tally.tsv

# 跳过分别是什么原因（batch_locked 偏多说明周期太密）
jq -r '.items[]? | select(.outcome=="skipped") | .skipReason' \
  /var/log/nodeferry/runs/*/*.json | sort | uniq -c
```

### 6.3 耗时趋势（看是否退化）

```sh
awk -F'\t' '{printf "%s %s %6.1fs\n", $1, $2, $7/1000}' /var/log/nodeferry/tally.tsv | tail -40
```

### 6.4 方向是否正确交替

```sh
jq -r '[.startedAt, (.items[]? | .node + " " + (.path // "?"))] | @tsv' \
  /var/log/nodeferry/runs/*/*.json | tail -20
```

`path` 取值：有源为真搬，`verify-only` 为只验收（上一轮已被对面搬走）。

### 6.5 两侧集群交叉验证（每次评审抽一次）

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

本轮直接配到阶段 2 并常驻运行；阶段 0 的一次手工往返仍然要做——否则第一次真搬就是 cron 干的，
失败时无法区分是"配置错"还是"功能坏"。

## 9. 风险与限制

- **非 GPU 环境**：只覆盖非 GPU 路径；GPU 栈就绪耗时仍未测（PRD 的 A10 缺口）。
- **标签丢失**：见 2.2，测试结束后需手工补回池标签。
- **环境归属可能被别人改动**：本方案选型是基于核对当时的现场快照。若期间有人改了节点归属或
  池标签，选型结论立即失效，必须重新核对 §2 的表。
- **持续 churn**：反复 join/leave 会持续产生 etcd 写入与 bootstrap token 签发（token 用完即删，
  见 [../CHANGELOG.md](../CHANGELOG.md)）。
- **控制面不参与**：nodeferry 针对计算节点，控制面节点不在测试范围内。
- **`--plan` 零副作用**，可以在任何阶段用来验证配置而不动集群。

## 附录 A：包装脚本全文

```sh
#!/bin/sh
# 定时往返摆渡测试的包装脚本（方案见仓库 docs/scheduled-ferry-test.md）。
#
# 用法: nodeferry-schedtest.sh A|B
#   A = 正向（集群 A → 集群 B）；B = 反向。
set -u

DIR=${1:-}
case "$DIR" in
  A) FROM=maas;  TO=mlops ;;
  B) FROM=mlops; TO=maas  ;;
  *) echo "用法: $0 A|B" >&2; exit 2 ;;
esac

# cron 的环境是空的：没有 PATH、没有 SSH_AUTH_SOCK。
# 免密必须靠无口令密钥 + ~/.ssh/config 里的 IdentityFile，不能靠 ssh-agent。
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH

NODEFERRY=/usr/local/bin/nodeferry
NODES=/etc/nodeferry/nodes.txt
LOCK=/var/lock/nodeferry-schedtest.lock
CONFIG=/root/.config/nodeferry/config.yaml
BASE=/var/log/nodeferry
TALLY=$BASE/tally.tsv
KEEP_DAYS=3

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

# 台账：每次一行。评审只读这一个文件，不必翻日志。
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

# runs/ 只留 KEEP_DAYS 天；tally.tsv 永久保留（很小）。
find "$BASE/runs" -mindepth 1 -maxdepth 1 -type d -mtime +$KEEP_DAYS -exec rm -rf {} + 2>/dev/null

exit "$CODE"
```

## 实测记录

（按日期追加。每条至少记：时间窗、往返次数、成功率、失败步骤分布、危险失败数、跳过分因、耗时区间。）
