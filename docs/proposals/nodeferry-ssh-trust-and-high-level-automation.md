# SSH 信任模型与高层自动化：评估结论

> 评估草案，**未实施**；规范仍是 `requirements.md` / `compatibility.md`。对应 `VERSION` 0.4.0，实测环境 2 套集群 / 5 台节点。
> 【事实】= 本仓库代码/文档，【上游】= 外部资料，【判断】= 评估意见。行号会漂移，只给符号名。

## 0. 结论

1. **目标要改写**：不是"不依赖 SSH"，而是"自动化通道不再需要通用 root 权限与长期凭据"。`kubeadm join` 必须 root，换 agent 只是换通道——绝对权限没少，还多一个常驻 root 进程要养。
2. **最值钱的是减法**（0.5~1 天）：信任锚点从"运行时向对端现取"改成"配置期离线算好的权威值"，删一条信任边 + 一次控制面 root SSH，不新增任何权限。现在就做。
3. **定时执行不需要新架构**（1~2 天）：cron/timer/CI + 一把锁 + 通知 + 护栏。
4. **空闲度/优先级迁移是真问题、且难度被低估**：它是长事务状态机（drain 一台 GPU 节点以小时~天计）+ 跨集群供需 + 竞争仲裁，不是定时任务。
5. **不做**：cluster-autoscaler 插件、为这事单建 k8s、把"上 agent"当第一个动作。

参考草案方向正规但与规模不匹配，它自评"搞复杂了"是对的。

## 1. 支点：两个建议里藏着四个目标

| | 技术问题 | 要新架构吗 | 成本 |
|---|---|---|---|
| A 降低权限面 | 任意 root shell → 有限动作 | 否（改凭据模型） | 小 |
| B 去掉 SSH 依赖 | 互信、known_hosts、轮转、入向可达 | 半 | 中 |
| C 定时执行 | 触发、互斥、留痕、通知 | 否 | 1~2 天 |
| D 空闲度/优先级迁移 | 跨集群供需 + 长事务 + 竞争仲裁 | 部分 | 大 |

A/B 混成"不依赖 SSH"、C/D 混成"高层自动化"，就会得出"要上一整套管理集群 + agent + operator"；四者成本差一个数量级。

## 2. 安全

### 2.1 SSH 承担三条通道

- 执行机 → 节点（root）：采集、停 kubelet、换身份、join、验收。需要 root，L2/L3 可换通道。
- 执行机 → 控制面（root）：签发 token、算 CA hash、`tar` containerd 配置。**两处可去掉**。
- 节点 → 控制面（root）：`join`/`verify` 比对 CA 指纹（`ssh_master()`，TOFU）。**工具路径上可整条去掉**。

### 2.2 真实风险 vs 被高估

- 真实：**能力过剩**（要的是有限动作，给的是任意 root shell；执行机被攻破 = 整机队 root）；**凭据永不过期**、不绑用途/来源；**单点且零不可否认性**（一份私钥 + "历史只在日志里"）；**跨执行机无互斥**（`lock.go` 的 `flock` 只在本机）。
- 被高估："去掉 SSH ≠ 更安全"——要收敛的是**能力**与**寿命**。
- 常漏算：执行机持两套 cluster-admin kubeconfig；agent 方案只是把集中度换到长期在线服务账号，收敛的是"节点 root 面"，**不是"集群 admin 面"**。

### 2.3 现在就能做的两处减法（最值钱）

1. **删第二跳**：Go 只调用 `hygiene`/`purge`/`detach`/`join`/`verify`，`check`/`prepare` 从不被 Go 调用，所以工具路径上它只剩 `cmd_join`/`cmd_verify` 两处 CA 比对；而 `registry.caFingerprint` 已由 `config init` 从 kubeconfig 离线算出，`gates.go` 本就用它判定——把指纹作 env 传进脚本即可整条删掉，判据更强且少一个中间人面。（手工直跑时 `prepare` 会用它回退拉配置，文档写明即可。）
2. **删执行机侧那次"读 CA"**：`controlPlaneCACertHash()` 与注册表指纹是同一个值（`KubeadmJoinTokenHashFromPEM` = `FingerprintFromCertPEM` + `sha256:`），改用注册表指纹即少一次控制面 root SSH，判据不变。

**为什么不先做"控制面转 API"**：那是换形状不是减权限（root SSH → cluster-admin kubeconfig），且 `pushRuntimeConfigToStaging` 仍要读控制面主机文件，一次拿不干净。另外 0.3.1→0.3.2 已为这条冗余第二跳付过两次工程成本——**它已经在持续收费**。

### 2.4 三档路线

| 档 | 做法 | 收益 | 建议 |
|---|---|---|---|
| L1 | 控制面动作改走 k8s API（写 [bootstrap token Secret](https://kubernetes.io/docs/reference/access-authn-authz/bootstrap-tokens/) + 本地算 hash） | 免控制面 root SSH | 可与 §2.3 并行，不必抢先 |
| L2 | SSH 短时证书 + `force-command`，或 authorized_keys `command=`/`from=`/`restrict` | 任意 shell → 受控动作；凭据会过期 | **推荐**；后者不需要 SSH CA，前置是节点侧动作收敛成单一入口 |
| L3 | 节点常驻 agent + pull | 去入向 SSH、本地强制、可调度 | 仅当三条理由成立 |

【上游】`force-command`：登录被允许也只准执行指定命令、不给 shell（[SSH 证书](https://docs.keyfactor.com/solution-areas/latest/implementing-ssh-certificates-for-cra)）；更彻底的 [SPIFFE/SPIRE](https://spiffe.io/docs/latest/spire-about/spire-concepts/) 在裸金属上最难的正是节点 attestation，成本别低估。

L3 的真正理由是三条，没有一条是"更安全"：① 节点 → 执行机没有反向通路；② 门禁要在节点本地强制；③ 规模大到 SSH 扇出不可运维。三条都不成立时 L2 就够。

## 3. 定时执行

`move --nodes … --to …` 已经幂等、门禁不过不碰、退出码可判（`--log-format json`）、半径 1 台。缺的只有三样：

| 缺口 | 最小解法 |
|---|---|
| 跨执行机互斥（`flock` 只在本机，"定时"与"人工"必重叠） | 一把分布式 lease（k8s `Lease` / etcd / Redis） |
| 留痕与通知（工具刻意不落状态） | 结构化报告落盘/入库 + webhook 告警 |
| 护栏（搬迁不可逆） | 维护窗口、单次上限、禁搬时段、人工批准（纯策略，不需要 operator） |

触发器：`crontab` → `systemd timer`（journald、补跑）→ **CI 定时流水线**（审批门、审计、通知、密钥托管、并发互斥现成）。**CI 最值。**

crontab 两个必踩的坑：

1. cron 有 `HOME`，**无 `PATH`、无 `SSH_AUTH_SOCK`** → 靠 agent 的免密失效，必须用带 `IdentityFile` 的无口令密钥。
2. 重叠不是干净跳过：per-node `flock` 只防互相踩，第二轮仍报失败且可能已搬完前几台 → 用 `flock -n` 包整批。

```
*/30 * * * * flock -n /var/lock/nodeferry.lock /usr/local/bin/nodeferry move \
  --nodes /etc/nodeferry/nodes.txt --to <目标集群> >> /var/log/nodeferry/$(date +\%F).log 2>&1
```

对不可逆搬迁，"关机补跑"未必想要——crontab 默认不补跑反而更合适。

## 4. 空闲度与优先级

- **空闲度是供给侧（这台闲不闲），空缺度是需求侧（缺多少）**；原建议两个词方向相反，cluster-autoscaler 在需求侧。
- 正确分解：`drain（点名 = cordon+drain；池化 = descheduler HighNodeUtilization）→ 确认为空（现有门禁）→ move（实测 26.1 s）→ 接入 → verify → uncordon`
- 四个坑：
  1. **时间尺度**：move 26 秒，drain GPU 节点要等 job 结束（小时~天）→ 是长事务状态机（PDB、优先级、抢占），不是定时任务。
  2. **优先级 = 竞争**：谁赢是调度/配额问题；只有一个池主人时，一份策略文件就够。
  3. **判据已有**：`nonDaemonSetWorkloads`（非 DaemonSet 即占用、默认拒绝、需 `--force`），别另发明。
  4. **别用反 descheduler**：腾空用 `HighNodeUtilization`；`LowNodeUtilization` 是摊平、会把空节点填满；它不能点名腾空某台，还需配 `NodeResourcesFit` 的 `MostAllocated`，否则被驱逐的 pod 会排回原处（[语义](https://github.com/kubernetes-sigs/descheduler/blob/master/docs/user-guide.md#balance-cluster-by-node-memory-utilization)）。
- 最小第一版：需求 = 目标集群 Pending 且请求 `nvidia.com/gpu` 的 pod；供给 = 源集群无非 DaemonSet 负载的节点。`(需求, 供给) → 计划 → 人工批准 → 调 nodeferry`，一个 CronJob + 一份 ConfigMap 就够验证，不需要 CRD。

## 5. 参考架构逐条

- **管理 k8s：不要为此单建。** 它会让管理面成为"做任何事"（含"业务集群坏了去救"）的前置依赖；今天的静态二进制、零运行时依赖是最大的可靠性资产。已有就放进去，必须单建时练好 etcd 恢复。
- **节点 systemd agent：** 仅当 §2.4 三条成立。对的两点：**必须 systemd 托管**（它要停 kubelet、换身份，静态 Pod/DaemonSet 会自杀）、**pull 优于 push**。硬约束：hostNetwork **直连管理集群 apiserver，不依赖业务集群 CNI/CoreDNS/kube-proxy**；只 watch 自己那台的最小 RBAC；**门禁搬进 agent 本地复核**（管理面被攻破时唯一能保住机队的东西）。
- **Operator + CRD：** 阶段 3 才需要。`move` 天然是 reconcile，但**status 必须由观测事实推导**（`locate` + `verify`），不能是"我发过命令所以完成了"，否则人工跑 CLI 后两套真相源打架；别让 `CronJob` 直接触发不可逆操作。
- **cluster-autoscaler + 自写插件：不建议。** 它扩缩的是 node group、scale-down 是删节点，没有"把某台物理机从 A 挪到 B"的概念；时间假设相反（分钟级 VM vs 小时级 drain）；它答"缺多少"不是"这台闲不闲"；而且它没有"插件"扩展点——只能写 cloud provider，等于实现一个 CAPI infra provider。真走正规路线是 [Cluster API + Metal3](https://book.metal3.io/capm3/introduction.html)，复杂度远超当前需要。

## 6. 路线

| 阶段 | 内容 | 工时 | 触发 |
|---|---|---|---|
| P0 | cron/timer/CI + 整批互斥 + 通知 + 护栏 | 1~2 天 | 现在 |
| P1 | §2.3 的两处减法 | 0.5~1 天 | 现在，与 P0 并行 |
| P2 | 节点侧动作原生移植成 `nodeferry agent --once`，再配 authorized_keys `command=`/`from=` 白名单 | 1~2 周 | P0 之后（见 §7） |
| P3 | 搬运提案器（不是 operator） | 2~4 周 | §8 第 3、4 问有答案 |

- **执行语义只能有一份**：`design.md` §7 第 1 项已在做原生移植，L2/L3 必须共用同一入口，别让 agent 重写一套（那正是"内嵌脚本 + sha256"要避免的漂移）。这也是白名单 wrapper 的前置。
- **CLI 必须始终能独立跑**——管理面全挂时唯一的出路；自动化层只做触发、决策、记录。

## 7. 做 P0 + P1 的账

收益：少一条信任边、少一次控制面 root SSH；定时可无人运行且互斥/留痕/护栏齐备；第二跳的 WARN 噪声消失。
边界：**执行机的能力面不会因此改善**（全机队长期 root 要 L2）。

| 风险 | 对策 |
|---|---|
| 无人值守 × 不可逆（重叠、补跑、方向写错） | 整批 `flock -n`、窗口、单批上限、默认 `--plan`、报告外送；先空跑一周 |
| P0 引入落盘的无口令密钥，与目标反向 | 专用密钥 + `from=`/`command=` 限制 + 定期轮转，用 P2 对冲；这是**净增**的信任面，要写进文档 |
| P1 让 CA 判据只剩一个来源（CA 轮转/多 bundle 时从侥幸通过变成 FAIL） | 按集合成员比对；需要时保留现取作 WARN 级交叉核对 |
| 删错东西（`MASTER` 还用于 `JOIN_URL` 推导与 nginx upstream） | 只删 `ssh_master`/`master_ca_fp`，不动 `MASTER` 作为地址 |
| break-glass 退化 | CLI 始终能独立跑；P1 不改执行路径 |

验收判据：① 第二跳不通时 `verify` 仍 `[OK]` 且理由为离线权威值；② 改坏注册表指纹必须 FAIL；③ 预检不再探第二跳、`grep ssh_master` 不命中；④ README 里"第二跳也要能免密 SSH"删除。

## 8. 待确认（决定路线）

1. 有现成管理 k8s 吗？（决定要不要建 1/3 台）
2. 节点 → 管理集群方向可达吗？（决定 pull 是否可行；不可达则 L3 是唯一路）
3. GPU 负载能驱逐吗、job 多长？（决定 drain 是分钟还是天，进而决定"定时"是否成立）
4. 几个消费方会抢同一批节点？（决定要不要优先级/配额/调度器）
5. 搬错一台的代价？（决定是否必须人工批准）
6. SSH 互信谁管、多久轮转？（若已有集中 SSH CA，P2 从白名单升级为短时证书，工时不变）

**这个量级（2 套集群 / 5 台节点）下，"管理集群 + agent + operator"几乎确定是过度设计。**
