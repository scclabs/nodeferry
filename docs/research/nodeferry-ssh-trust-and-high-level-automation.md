# SSH 信任模型与高层自动化：评估草案

> **状态**：评估草案，**未实施**。本文不是规范，也不构成本仓库对任何行为的承诺。
> `docs/requirements.md` 与 `docs/compatibility.md` 仍是规范；本文只回答"这两个方向值不值得做、按什么顺序做"。
> **日期**：2026-10-26　**对应代码版本**：`VERSION` 0.3.1
> **方法**：结论分三类标注——【事实】来自本仓库代码/文档，【上游】来自外部资料（附链接），【判断】是评估意见。
> 涉及行号处一律同时给出符号名：行号会漂移，符号名不会。

## 0. 待评估的两个建议

1. 当前需要一个执行触发节点、依赖 SSH 打通：**能否进一步提高安全性、不依赖 SSH**；
2. 底层自动化已做完，缺**高层自动化**：定时执行，以及未来**按资源空闲度与优先级迁移节点**。

伴随一份参考实现草案（原文三条 + 一句自评）：

1. 找 1 或者 3 台搭建底层资源管理 k8s，然后每个计算节点部署 systemd 托管 agent
   （负责 kubelet 切换工作）连接资源管理 k8s；
2. 开发 operator 负责下发任务给 agent：支持指定节点列表一次性切换（适合人工切换），
   支持定时任务切换（满足当前需求）；
3. 每个业务 k8s 平台部署社区搞的那个按照资源空缺度是否扩缩容，然后开发插件把需求提交给
   资源管理 k8s operator 负责切换；
4. 自评："不过这样搞变复杂了，只是按照社区正规思路设计的。"

**关于第 3 条的指代**：本文把"社区搞的那个按照资源空缺度是否扩缩容"读作
**cluster-autoscaler**。这是**本文的读法，原建议并未点名**；本文一律写全名而不用缩写，
以免与"证书颁发机构 CA"混淆。若实际指代不同，§5.4 的结论需要重估。

第 4 条那句自评是对的——§6 的复杂度账基本就是在给它做量化。

## 1. 结论速览

| # | 建议 | 评估 | 一句话结论 |
|---|---|---|---|
| ① | 不依赖 SSH 以提高安全性 | 方向对，**目标表述需要改写** | 80% 收益来自"控制面动作转 API + 节点侧收敛为受限通道"，**不是**先上 agent |
| ② | 定时执行 | 完全不需要参考架构 | crontab / timer / CI 定时 + 一把分布式锁 + 通知，**1~2 天** |
| ③ | 按空闲度/优先级迁移 | 真问题，但**难度被低估** | 先拆成 drain（点名用 cordon+drain，池化用 descheduler）+ move（nodeferry）；"优先级"本质是**调度竞争** |
| ④ | 管理 k8s + agent + operator | 社区正规，**与当前规模不匹配** | 不要用它解 ②；只在"跨机并发 / 多方竞争 / 自助审计"真的出现时再上 |
| ⑤ | cluster-autoscaler + 写插件提交需求（原建议第 3 条） | **不建议** | 它扩缩的是 node group、scale-down 即删节点，与"移动同一台物理机"不匹配 |

## 2. 前置：两个建议里藏着四个独立目标

这是整篇评估最重要的一步。把 A/B 混成"不依赖 SSH"、把 C/D 混成"高层自动化"，
就会得出"要上一整套管理集群 + agent + operator"的结论；而四者的成本差一个数量级。

| 目标 | 真正的技术问题 | 需要新架构吗 |
|---|---|---|
| A. 降低权限面 | 从"任意 root shell"收敛到"有限动作" | 不需要（改凭据模型） |
| B. 去掉 SSH 运维依赖 | 免密互信、known_hosts、密钥轮转、入向可达性 | 半需要（取决于网络拓扑） |
| C. 定时执行 | 触发、互斥、留痕、通知 | **完全不需要** |
| D. 按空闲度/优先级迁移 | 跨集群供需判断 + 长事务状态机 + 竞争仲裁 | 部分需要（且方向不是 cluster-autoscaler） |

**C 只要 1~2 天，A 只要改凭据模型，只有 D 才值钱。**

---

## 3. 建议 ① 评估：SSH 与安全性

### 3.1 SSH 现在究竟承担了什么

【事实】按代码清点，SSH 有三条通道：

| 通道 | 用途 | 能否不走 SSH |
|---|---|---|
| 执行机 → 计算节点（root） | 采集事实、停 kubelet、删旧身份、渲染 nginx、下发 join-env、`kubeadm join`、自检 | 需要 root，但可换通道 |
| 执行机 → 控制面（root） | 读 CA、`kubeadm token create`、`tar containerd 配置` 到 staging、算文件 sha256 | **2/3 可去掉**（见 §3.5） |
| **节点 → 控制面（root）** | `join`/`verify` 里比对 CA 指纹 | **可以直接去掉（冗余）** |

第三条是参考草案里没提到的事实：**节点自己也在 SSH 控制面**。
`internal/move/scripts/nodeferry-node-join.sh` 的 `ssh_master()`（脚本中 `master_ca_fp()` 的唯一通路）
被 `cmd_join` 与 `cmd_verify` 调用，走的是 `StrictHostKeyChecking=accept-new`（TOFU）。
【事实】`docs/verification.md` §5 第 6 条记录的正是这条路径上的历史问题
（"节点脚本第二跳曾用 `StrictHostKeyChecking=no`"）。多一条信任边就多一个中间人面。

### 3.2 真实风险 vs 被高估的部分

**真实且具体的风险**（【事实】+【判断】）：

- **能力过剩**：nodeferry 需要的动作是有限的（停 kubelet、换 4 类文件、跑 join、验收），
  但 SSH 给的是**任意 root shell**。执行机被攻破时，攻击者拿到的不是"能搬节点"，而是整机队的 root；
- **凭据长期有效**：免密密钥无过期时间、不绑定用途、不绑定来源地址。
  【事实】`docs/verification.md` §2 已暴露这一点：旧工具链长期用 `StrictHostKeyChecking=no`，
  "**从未校验对端是谁**"；
- **集中式单点 + 零不可否认性**：一份私钥 → 全机队 root，而工具明确声明"历史只在日志里"
  （`docs/design.md` §6）；
- **跨执行机无互斥**：【事实】`internal/move/lock.go` 的注释自己写明 `flock` 只在同一台执行机上生效。

**被高估的部分**（【判断】）：

> **"去掉 SSH" ≠ "更安全"。** `kubeadm join` 必须以 root 运行。换成 agent，agent 就是一个
> **新的常驻 root 面**——节点上的绝对权限一点没少，只是换了条通道，同时新增了
> "这个常驻进程要装、要升级、要监控、要轮转凭据"的负担。

真正要收敛的是两件事：**能力**（能做什么）与**凭据寿命**（能用多久）。SSH 只是手段，不是问题本身。

### 3.3 参考草案没有收敛"集群 admin 面"

【判断】今天执行机持有两套集群的 kubeconfig（cluster-admin 量级）。参考草案里这个集中度
**原封不动地转移到了管理集群的 operator 上**：controller 要读各业务集群的 pending pod、
要签发 token、要清理 Node/CiliumNode，就需要每套集群的宽权限凭据。

所以：**agent 方案收敛的是"节点 root 面"，不是"集群 admin 面"**。后者在参考草案里甚至更集中
（从"运维手上的 kubeconfig"变成"一个长期在线的服务账号"）。评估安全收益时必须把这两笔分开算。

### 3.4 四档路线与性价比

| 档 | 做法 | 收益 | 成本 | 建议 |
|---|---|---|---|---|
| **L0** | 现状 | — | — | 基线 |
| **L1** | **控制面侧动作从 SSH 改为 Kubernetes API** | 执行机不再需要**控制面 root SSH**；凭据变成可 RBAC 限权、可审计、可轮转的 kubeconfig | 小（`docs/design.md` §7.2 已立项） | **立刻做**，性价比最高 |
| **L2** | **保留 SSH 作传输、收敛授权**：SSH 证书（短时、`force-command`、来源地址绑定）+ 动作白名单 wrapper | "任意 root shell" → "只能触发一个受控动作"；执行机被攻破也拿不到 shell；凭据自动过期 | 中（需要一台 SSH CA：step-ca / Vault / Teleport，可能已有） | **推荐**：最低成本达到"不依赖长期信任" |
| **L3** | 节点常驻 agent + pull 模型 | 去掉**入向** SSH；支持调度与本地强制 | 大（见 §5） | 只在 §3.6 三个条件成立时才做 |

【上游】L2 的可行性依据：SSH 证书的 `force-command` 语义是"即使证书允许登录，也只准执行指定命令、
不给 shell"，配合短 TTL 即"最小权限 + 时间受限"
（[Implementing SSH Certificates](https://docs.keyfactor.com/solution-areas/latest/implementing-ssh-certificates-for-cra)）。
若要更彻底的工作负载身份，[SPIFFE/SPIRE](https://spiffe.io/docs/latest/spire-about/spire-concepts/)
是标准答案，但**它的节点 attestation 在裸金属/自建环境是最难的部分**（云上有签名实例元数据，
自建没有），引入成本不要低估。

### 3.5 可以立刻拿到的两处具体收益

**【事实】收益一：去掉"节点 → 控制面"这条 SSH 第二跳。**

`nodeferry-node-join.sh` 的 `cmd_join` 与 `cmd_verify` 调用 `master_ca_fp()`，它 `ssh` 到 `MASTER`
去算 CA 指纹，用于：

1. 交叉校验 `JOIN_TOKEN_CACERT_HASH` 是否来自这套集群；
2. `verify` 里"与 MASTER 的集群 CA 一致"（脚本自己注明"只在调用方显式给出 MASTER 时才比对"，
   而 Go 侧 `nodeScriptCmd` **总是**传 `MASTER`，所以这条总会跑）。

而这两件事的权威值 **Go 侧本来就有**：`registry` 的 `caFingerprint` 是 `config init`
从 kubeconfig **离线算出**的；`docs/design.md` §5 也已确认 Go 侧会校验
"`kubeadm` 给出的 `--discovery-token-ca-cert-hash` 属于目标集群 CA"。
把注册表里的指纹作为环境变量传进脚本，这条 SSH 边就可以整条删掉——
**等价甚至更强（离线权威值 vs 从对端现取），同时少一个中间人面**。

**收益二：控制面侧三件事里有两件能去掉 SSH。**

- **读 CA**：kubeconfig 里就有（`config init` 已在用）；
- **签发 token**：直接写 `bootstrap.kubernetes.io/token` Secret + 本地算
  `--discovery-token-ca-cert-hash`——这正是 `docs/design.md` §7.2 列的方向。
  【上游】该 Secret 格式是官方文档化 API
  （[Authenticating with Bootstrap Tokens](https://kubernetes.io/docs/reference/access-authn-authz/bootstrap-tokens/)）。

**唯一真正残留**的是 `steps.go` 的 `pushRuntimeConfigToStaging`（从控制面 `tar` containerd 配置到节点
做漂移比对）。它读的是**控制面主机的文件**，kubeconfig 拿不到：这条要么保留、要么改判据。
**这才是"控制面 root SSH"里真正需要论证的那一件事**，其余两件都可以拆掉。

### 3.6 L3（agent）真正的理由

不是"更安全"本身，而是这三个（按优先级）：

1. **入向不可达**：计算节点到执行机没有反向 SSH 通路（网络分区 / NAT / 安全域），只能由节点主动出向；
2. **本地强制**：希望门禁在节点上执行，而不是"执行机说检查过了"（今天的检查在远端，事实经 SSH 传回）；
3. **规模**：节点数大到 SSH 扇出在运维上不可接受。

三条都不成立时，L2 就够了。

---

## 4. 建议 ② 评估：高层自动化

### 4.1 定时执行：今天就能做，不需要新架构

【事实】`nodeferry move --nodes nodes.txt --to B` 已具备无人值守所需的大部分安全属性：

- **幂等、无状态**：中断后重跑同一条命令就是续跑；
- **门禁不过就拒绝**：不满足前提的节点根本不会被碰；
- **退出码可判**：0/1/2 语义清晰，`--log-format json` 直接接日志系统；
- **半径 1 台**：顺序执行、不并发。

所以"定时"本身用**系统 crontab** 就够了（单执行机场景最简），`systemd timer` 与
**CI 定时流水线**是它的两个升级选项：

| 触发器 | 简单度 | 多给什么 | 代价 |
|---|---|---|---|
| **crontab** | 一行 | — | 不补跑、日志要自己重定向、环境极简 |
| `systemd timer` | 一个 `.service` + 一个 `.timer` | journald 收日志、`RandomizedDelaySec`、`Persistent=true` 补跑 | 多两个单元文件 |
| **CI 定时流水线** | 一条流水线 | 调度、审批门、审计日志、通知、密钥托管、并发互斥几乎全部现成 | 依赖 CI 系统可用 |

CI 那条最值：GitLab resource group / Jenkins lockable resources 等，几乎 1:1 命中下面的缺口；
这些缺口也不因换了触发器而消失。

**crontab 有两个针对 nodeferry 的坑（不知道就一定踩）：**

1. **环境不是你的登录环境**：cron 会给 `HOME`（来自 passwd），但**不会给 `PATH` 与
   `SSH_AUTH_SOCK`**。nodeferry 调系统 `ssh` 且用 `BatchMode=yes`，所以**依赖 ssh-agent 的
   免密会直接失效**——必须改用带 `IdentityFile` 的**无口令密钥**（写进 `~/.ssh/config`）。
2. **并发不是"干净跳过"，而是"中途失败"**：nodeferry 自己有 per-node `flock`
   （`internal/move/lock.go`），所以同机重叠**不会互相踩**；但第二轮会报业务失败（退出码 1），
   而且可能已经搬完前几台才卡住。用 `flock -n` 把整批包起来才是干净的跳过：

   ```
   */30 * * * * flock -n /var/lock/nodeferry.lock /usr/local/bin/nodeferry move \
     --nodes /etc/nodeferry/nodes.txt --to <目标集群> \
     >> /var/log/nodeferry/$(date +\%F).log 2>&1
   ```

**只有需要"关机期间漏跑要补"或"用 journald 收日志"时才值得换 `systemd timer`。**
注意方向：对定向搬迁这种不可逆动作，"开机后补跑一次搬迁"未必是想要的
——crontab 默认不补跑，在这里反而更合适。

【判断】真正的缺口只有三个，**这才是要写的代码**：

| 缺口 | 为什么是真问题 | 最小解法 |
|---|---|---|
| **跨执行机互斥** | `internal/move/lock.go` 自己写明 `flock` 只在本机生效；无人值守后"定时器"与"人工"完全可能重叠 | 一把分布式 lease（k8s `Lease` / etcd / Redis / ConfigMap） |
| **留痕与通知** | 工具**刻意不落状态**，"历史只在日志里"；无人值守必须外送并可查询 | webhook/告警 + 结构化 JSON 报告落盘或入库 |
| **护栏** | 维护窗口、单次最多搬 N 台、禁搬时段、需人工批准 | 纯策略，不需要 operator |

### 4.2 空闲度/优先级：先纠正一个概念混淆

【判断】**"空闲度"不是节点属性，是跨集群的供需判断。** 它必须拆成两级，而这两级是两件事：

另外，原建议里有两个方向相反的词，必须先分开——这是同一处混淆的另一半：

| 出处 | 用词 | 方向 |
|---|---|---|
| 建议 2 | 基于资源**空闲度**和优先级迁移节点 | **供给侧**：这台机器闲不闲 |
| 参考设计第 3 条 | 按照资源**空缺度**是否扩缩容 | **需求侧**：这个集群缺多少 |

cluster-autoscaler 工作在**需求侧**（信号是 Pending / 不可调度的 pod），不是"空闲度"。

| 问题 | 归属 | 社区已有答案 |
|---|---|---|
| 集群内哪些 pod 该挪走（rebalance） | 集群内调度 | **descheduler** 的 `HighNodeUtilization`（把低负载节点上的 pod 压紧到最少节点，从而腾空节点）；点名腾空某一台则用 `cordon + drain`。两者的阈值参数是同一套，可含 `nvidia.com/gpu`（[descheduler](https://github.com/kubernetes-sigs/descheduler)） |
| 哪台物理节点该换归属 | 跨集群 | nodeferry |

正确分解：

```
drain（集群内：点名 = cordon+drain；池化 = descheduler HighNodeUtilization） → 确认为空（nodeferry 现有门禁）
  → move（约 30s） → 接入 → verify → uncordon
```

**四个必须写进设计判断的坑：**

1. **时间尺度完全不同（最容易被低估）**：【事实】`move` 实测约 26~30 秒
   （`docs/verification.md` §3）；drain 一台 GPU 节点要等训练 job 结束，可能是**小时到天**。
   所以这不是"定时任务"，而是一个**长事务状态机**，必须处理 PDB、优先级、抢占、job 完成。
   参考草案里的"定时任务切换"覆盖不了这个。
2. **"优先级"意味着竞争**：两个业务集群同时要同一台空闲节点，谁赢？一旦要回答这个问题，
   就已经不是"自动化"而是**调度/配额**问题——需要全局资源视图 + 队列 + 优先级 + 公平性。
   **先问：现在真的有几个消费方会抢？** 只有一个池主人、没有竞争时，
   一个策略文件 + 顺序处理就够，引入调度器纯属浪费。
3. **"空闲"的判据你已经有了**：【事实】`steps.go` 的 `nonDaemonSetWorkloads`
   （非 DaemonSet 负载即视为占用）**就是**这个判据，且默认拒绝、需 `--force` 放行。
   这是现成的、正确的、保守的默认值——**不要另发明一套空闲度定义**。
4. **别把 descheduler 的策略用反**：腾空节点要用 `HighNodeUtilization`（把低负载节点的 pod 压紧到
   最少节点）；`LowNodeUtilization` 是"把高负载节点的 pod 赶到低负载节点"，即**摊平**——
   它会把空节点填满，与"腾空节点好搬走"的目标相反（[上游语义](https://github.com/kubernetes-sigs/descheduler/blob/master/docs/user-guide.md#balance-cluster-by-node-memory-utilization)）。
   另外它是"整簇压紧"的启发式，**不能点名腾空某一台**——点名用 `cordon + drain`；
   用 `HighNodeUtilization` 时调度器还应配 `NodeResourcesFit` 的 `MostAllocated` 打分，
   否则被驱逐的 pod 会排回原处。

### 4.3 最小可行的第一版

【判断】信号只用两个，都从 Kubernetes API 拿，且与现有门禁天然对齐：

- **需求**：目标集群有 **Pending 且请求 `nvidia.com/gpu` 的 pod** → 明确的"缺几张卡"
  （这也正是 cluster-autoscaler 用的信号）；
- **供给**：源集群有 **无非 DaemonSet 负载的节点**（复用现有门禁），或无归属的空闲节点。

一个"搬运提案器"：`(需求, 供给) → 生成 move 计划 → 人工批准（或按策略自动）→ 调 nodeferry`。
**先跑通决策逻辑，再决定要不要 operator 化。** 一个 CronJob + 一份 ConfigMap 状态就够验证假设，
不需要 CRD。

---

## 5. 参考架构逐条评估

| 组件 | 是否必要 | 主要价值 | 主要代价 |
|---|---|---|---|
| 管理 k8s（1 或 3 台） | **不要为此单建** | CRD 作期望状态 + 审计 + 调度原语 | 新的关键依赖、etcd 备份、运维 |
| 节点 systemd agent | 看 §3.6 三条件 | 去入向访问、支持调度、本地强制 | 常驻 root 面、装机/升级/轮转/监控 |
| Operator + CRD | 阶段 3 才需要 | 声明式 + 审计 + kubectl 原生 UX | CRD 版本化、reconcile 语义、新失败模式 |
| cluster-autoscaler + 自写插件 | **不建议** | 需求信号 | 语义不匹配（见 §5.4） |

### 5.1 管理 k8s：不要为这件事单建

【判断】关键点是：**管理集群会成为"做任何事"的前置依赖**，包括"某套业务集群坏了、要搬节点去救"
的时候。今天 nodeferry 是一个静态二进制，**几乎没有运行时依赖**——这是它最大的可靠性资产。

- 已有运维/管理集群 → 把 controller 放进去，**零新增基础设施**；
- 必须单建 → "1 台"是 SPOF，但失效模式只是"暂时不能自动搬"，**可以接受**；
  关键是 etcd 备份与恢复演练；
- 无论哪种：**nodeferry CLI 必须保留为 break-glass 通道**。管理面全挂时人还能 `move`。

### 5.2 agent：参考草案有两点是对的，但要补三条硬约束

**对的地方（值得写进设计）：**

1. **"systemd 托管"是必须的，不只是可选。** 因为 agent 的核心动作之一就是"停 kubelet + 换身份"——
   如果它是静态 Pod 或 DaemonSet，它会在自己执行的动作里**把自己杀掉**。
   这台机器在切换期间不属于任何集群，agent 必须活在 Kubernetes 之外。
2. **pull（连管理 k8s）比 push 好**：无入向端口、能穿 NAT、agent 重启不丢任务、
   CR 本身即是持久状态与审计记录。

**要补的硬约束：**

3. **网络依赖必须与业务集群完全解耦**：agent 必须 `hostNetwork` + **直连管理集群 apiserver 的
   IP/VIP**，**绝不能依赖业务集群的 CNI / CoreDNS / kube-proxy / NetworkPolicy**——
   这些在切换过程中全都会变。管理面入口要用稳定 VIP/DNS 名。
4. **凭据与最小 RBAC**：向管理集群 bootstrap（token → CSR → client cert，自动轮转）；
   RBAC 只允许 watch **自己那一台**的 CR + 写 status。
5. **不要盲目执行**：把现有门禁（`preconditions.go` / `gates.go` / `residue.go`）搬进 agent 做
   **本地复核**。operator 说"搬" ≠ agent 无条件搬。这是 defense in depth，
   也是唯一能在"管理面被攻破"时保住机队的东西。

**最重要的一条工程建议：执行语义只能有一份。**

【事实】`docs/design.md` §7.1 已计划"节点侧动作原生移植进 Go"。**做 agent 正好是这件事的自然归宿**——
把 `internal/move` 的节点侧动作抽成可独立运行的入口（`nodeferry agent`），**两种传输共用它**：

```
现在:  执行机 ──ssh──▶ 节点脚本（约 865 行 shell）
L2 :  执行机 ──ssh(受限)──▶ nodeferry agent --once    ← 同一份 Go 代码
L3 :  agent 常驻 ──pull──▶ nodeferry agent 循环       ← 同一份 Go 代码
```

**不要让 agent 重新实现一套节点侧逻辑**——那正是当年"内嵌脚本 + sha256 校验"要避免的漂移问题，
会在 CLI 与 agent 之间以更糟的形式重现。

### 5.3 Operator + CRD：这次是真正契合的

【判断】Operator 模式的核心是幂等 reconcile（[Operator pattern](https://kubernetes.io/docs/concepts/extend-kubernetes/operator/)），
而 nodeferry 的 `move` **天然就是一个 reconcile 动作**：

| CRD 字段 | 对应的现有实现 |
|---|---|
| `spec.node` / `spec.targetCluster` | `--node` / `--to` |
| `spec.force` / `spec.reset` / `spec.tokenTTL` | 现有 flag |
| `status.phase` | `locate.go` 的选路结果 |
| `status.observedCA` | `nodefacts` 采到的 CA 指纹 |
| `status.conditions` | `verify` / `move status` 的判据 |

**最关键的设计规则**：status 必须**从观测到的节点事实推导**（`locate` + `verify`），
而**不是**"我发过命令所以完成了"。这样人工绕过 operator 直接跑 CLI 之后，
agent 下一次心跳会把 CR 自动纠正回来——两套真相源不会打架。这条规则直接复用现有的
`status.go` / `verifyFinal`。

**定时要注意**【判断】：不要让 k8s `CronJob` 直接触发不可逆操作。CronJob 的**重叠/重试语义**
（默认允许并发、失败会重建 Job）与"不可逆 + 半径 1"冲突。要么
`concurrencyPolicy: Forbid` + 一次性 Job 语义 + 全局 lease，要么由 controller 自己在 CR 上判时间窗口。
**RBAC 上，创建 `NodeSwitch` 应当被当作与删除 Node 同级的敏感权限看待。**

### 5.4 cluster-autoscaler + 自写插件：不建议做

本节评的是原建议第 3 条（"每个业务 k8s 平台部署社区搞的那个按照资源空缺度是否扩缩容，
然后开发插件把需求提交给资源管理 k8s operator 负责切换"）。这句其实是两件事，分开评。

**前半："部署社区扩缩容组件"——本文读作 cluster-autoscaler。** 四条理由：

1. **语义不匹配**：【上游】cluster-autoscaler 的抽象是"**node group 的扩缩**"，
   扩展点是云 provider / machine 模板；官方对接裸金属/自建方式是 `--cloud-provider=clusterapi`
   + node group 的 min/max size 注解（[Cluster API autoscaling](https://cluster-api.sigs.k8s.io/tasks/automated-machine-management/autoscaling)）。
   **它没有"把某台具体物理节点从 A 挪到 B"的概念。**
2. **scale-down 是删节点，不是转移再利用**。而这里的机器是**同一台物理机**，要保留
   kubelet/containerd/runc/镜像缓存——**这正是 nodeferry 存在的全部理由**（`docs/design.md` §1）。
3. **时间假设相反**：cluster-autoscaler 面向"分钟级弹性的 VM"（`scale-down-unneeded-time` 等）；
   GPU 节点的 drain 是"小时级、要等 job 结束"，与它的乐观扩缩循环严重不匹配。
4. **它回答的是"缺多少"，不是"这台闲不闲"**：cluster-autoscaler 的信号是 Pending / 不可调度的
   pod（需求侧），而"资源空闲度"是供给侧——原建议里这两个词指向相反（见 §4.2）。

**后半："开发插件把需求提交给 operator"——这句描述的工作本身不成立。**
cluster-autoscaler 没有"插件"这一扩展点：能写的只有 cloud provider，
而那等于**实现一个 CAPI infrastructure provider**，不是"给它写个插件"。
换句话说，这句话的工作量与它想达到的目标不成比例。

【判断】若真要"正规思路"，正确的社区抽象是 **Cluster API + 裸金属 infra provider**
（[Metal3/CAPM3](https://book.metal3.io/capm3/introduction.html) 等），把 nodeferry 做成
"Machine 的 provisioning / reconfiguration 步骤"——**但复杂度远高于当前需要**。

**务实结论：短期不碰 cluster-autoscaler / CAPI。** 直接读"Pending 的 GPU pod"作需求信号即可——
那本来就是 cluster-autoscaler 用的信号，没必要为了拿这个信号把它引进来。

---

## 6. 复杂度账

| 项 | 现在 | 参考架构落地后新增 |
|---|---|---|
| 代码/组件 | 约 9,596 行 Go + 865 行脚本，**一个静态二进制** | 管理集群（etcd/HA/备份）+ CRD（版本化）+ controller（leader election/reconcile）+ agent（装机/升级/轮转/监控） |
| 运行时依赖 | **零**（能 SSH 就能跑） | 管理集群可用、agent 在线、CR 与节点一致 |
| 失败模式 | 幂等重跑 / 反向再搬 | + 管理面不可用、agent 卡死、CR 与实况不一致、重复调度、并发搬运 |
| 安全面 | 长期 root SSH | + 常驻 root agent、集中式全集群 admin 凭据 |

**关键结论：参考架构要解决的两个问题里，"定时执行"用 20% 的成本就能解决。
所以不要用它去解 ②。**

---

## 7. 推荐演进路线

### 阶段 0：定时执行（1~2 天，不动架构）

`crontab`（最简：一行 + `flock -n`）、`systemd timer`，或 **CI 定时流水线**（能力最全：
免费得到审批门、审计、通知、密钥托管、并发互斥）→ 调 `nodeferry move --nodes`。
补齐三个真缺口：**分布式 lease + 通知/报告 + 护栏策略**。

### 阶段 1：安全收敛（1~2 周，与阶段 0 并行）

- **1a 控制面转 API**：bootstrap token Secret + CA 取自 kubeconfig → 执行机不再需要控制面 root SSH；
- **1b 删掉"节点 → 控制面"第二跳**：把注册表 `caFingerprint` 作为 env 传进脚本（见 §3.5）；
- **1c 节点侧动作原生移植进 Go**，加一个 `nodeferry agent --once` 入口；
  SSH 侧收敛为 **SSH 短时证书 + `force-command` 白名单 wrapper**。

目标：把"执行机持有全机队长期 root shell"降为"执行机持有可过期、可限定动作的凭据"。
副产品：阶段 2/3 需要的 agent 入口**在这一步就绪**，后续只是换传输。

### 阶段 2：空闲度驱动的最小版（2~4 周）

一个"搬运提案器"（**不是 operator**）：观察 pending GPU pods + 空节点 → 生成 move 计划 →
视风险人工批准或按策略自动 → 调 nodeferry。
**先跑通决策与状态机（含 drain/等待），不引入 CRD。**

### 阶段 3：需要时才 operator 化

只有当出现 **(i) 跨执行机并发、(ii) 多方竞争、(iii) 需要审计与自助服务**时，
才把阶段 2 的提案器升级为 **CRD + operator**，并在节点上落 agent。
此时因为阶段 0–2 已建立策略与幂等语义，operator 只是"把它表达成声明式"——**成本低得多，风险也小得多**。

### 明确不要现在做的

- ❌ cluster-autoscaler 插件；
- ❌ 为这件事单独建 k8s 集群；
- ❌ 把"上 agent"当成第一个动作。

### 横切原则

> **无论走到哪一步，`nodeferry` CLI 必须始终保留且能独立运行**——它是管理面全挂时唯一的出路。
> 自动化层只做"触发 + 决策 + 记录"，**执行语义只有一份实现**。

---

## 8. 需要确认的问题（直接决定路线）

1. **有没有现成的管理/运维 k8s 集群**可以放 controller？（决定要不要建 1/3 台）
2. **计算节点到管理集群方向可达吗**？（决定 pull 模型是否可行；不可达则 L3 是唯一路）
3. **GPU 节点上的负载能不能被驱逐**、典型 job 时长多长？（决定 drain 是分钟还是天，
   直接决定"定时"是否成立）
4. **未来有几个消费方会竞争同一批 GPU 节点**？（决定要不要优先级/配额/调度器）
5. **无人值守时"搬错一台"的代价**有多大？（决定是否必须人工批准）
6. **现在 SSH 互信由谁管、多久轮转一次**？（决定阶段 1 的收益大小）

【事实】`docs/verification.md` §1 的实测环境是 **2 套集群 / 5 台计算节点**这个量级。
若目标规模同量级，"管理集群 + agent + operator"几乎确定是过度设计；
若是**几十上百台、且节点频繁换归属**，阶段 3 才真正划算。

---

## 9. 一句话总结

- **建议 ①**：方向对，但目标要改写为"**自动化通道不再需要通用 root SSH**"。
  性价比最高的是「控制面转 API + 节点侧短时凭据/受限命令 + 删掉节点→控制面那条冗余第二跳」，
  而不是先上 agent。agent 的真正理由是"去掉入向访问 / 本地强制 / 规模"，不是"更安全"本身。
- **建议 ②**：**拆成两件事**。定时执行用 crontab/timer/CI + 一把分布式锁 + 通知就够；
  空闲度/优先级迁移是**长事务状态机 + 跨集群供需决策 + 竞争仲裁**，先跑通信号与状态机再谈 operator。
- **参考架构**：**方向是社区正规的（CAPI/Metal3 那条线），但与当前问题规模不匹配**——
  用管理集群 + agent + operator + cluster-autoscaler 去解"定时"是杀鸡用牛刀；用它去解"优先级竞争"又可能不够
  （那其实是 CAPI + 裸金属 provider 的领域）。建议按阶段演进，并**始终保留 CLI 作为 break-glass**。
- **两条来自本仓库代码的硬提醒**：agent **必须 systemd 托管**（否则切换时会自杀）
  且 **hostNetwork 直连管理集群**（否则切换时失联）；
  **执行语义只能有一份**（`docs/design.md` §7.1 的"节点侧动作原生移植进 Go"正好是 agent 的自然归宿）。
