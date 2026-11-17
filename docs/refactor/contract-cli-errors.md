# U0 契约：命令行、配置落点与退出码

> 本文是 [开发计划](dev-plan-by-boundary.md) §4 U0 的冻结物，覆盖按角色取子集的配置 schema、日志格式、退出码契约、路径/端口默认值与 CLI 骨架。
> **已冻结**（2026-11-14）。变更规则见 §7。
> 分工：[身份与协议契约](contract-identity-protocol.md) 冻结"凭什么让节点做、走什么线"；本文冻结**人机界面**——命令形态、三个角色各自的配置、退出码、落点与默认值。
> 冲突时以两份契约文档为准；[方案](no-ssh-agent-gpu-batch.md) 与 [运行示例](no-ssh-agent-gpu-batch-workflow.md) 只解释来历。

## 0. 名词

| 名词 | 含义 |
|---|---|
| 角色 | 三个进程形态之一：`hub`（决策与调度）、`agent`（节点执行）、`move`（提交任务的瘦客户端） |
| 角色配置 | 每个角色**各自**的一份 YAML；文件不共用，键可以不同 |
| 提交面 | hub 监听的 unix socket `~/.nodeferry/hub.sock`，move 通过它提交任务（见[本机提交面契约](contract-submit.md)） |
| 退出码 | 进程退出码，是运维接口（cron / 告警只看得到它） |
| 预登记名单 / 拒绝名单 | 按 `machine-id` 索引的两份名单，落在 hub 配置里（语义见[身份与协议契约](contract-identity-protocol.md) §2.1） |

## 1. 退出码契约（拍板）

| 码 | 含义 | English | 典型来源 |
|---|---|---|---|
| 0 | 全部执行成功 | all nodes succeeded | 全部节点成功；"已经在目标集群、本次只做验收"也记 0 |
| 1 | 真实失败 | real failure | 至少一台执行失败；配置文件/注册表非法或缺失；`config check` 有角色不可用 |
| 2 | 用法错误 | usage error | 参数、标志、子命令写错（`--role hubb`、缺 kubeconfig 位置参数） |
| 3 | 本次**未执行**（跳过） | not run (skipped) | 批次锁争用、整批被中断；被跳过的节点没有被碰过 |
| 4 | 连不上 hub（提交面不可达） | cannot reach hub | `status` / `move` 连不上 `~/.nodeferry/hub.sock`：hub 没启动或没监听 |
| 5 | 连不上节点（SSH 不可达） | cannot reach node | 生命周期命令（`agent …` / `service …`）SSH 连接或认证失败；这台机器**没有被碰过**，重跑即可 |

四条纪律：

1. **只增新码，不改既有码的语义。** 0–3 的含义随 v0.6.x 的输出契约发布过（前身是 `docs/ferry/contract.md` §1，该目录随 U5 删除），改了就是破坏既有的告警规则；新情形**新增**一个码（4 就是这么来的；5 同理——SSH 不可达，2026-11 生命周期管理引入）。
2. **"未执行"与"失败"必须分开。** 跳过不该计入成功率分母，也不该触发上层熔断。
3. **"hub 不可达"与"节点失败"必须分开。** 前者没进入任何破坏性步骤（重跑即可）；后者可能已经动过节点（要去看节点）。两者的告警处置完全不同——这是 4 单列的全部理由。生命周期命令同理：**"连不上节点"（5）与"节点上执行失败"（1）必须分开**，这是 5 单列的理由；5 只在生命周期命令上出现（`move` 永远不直连节点，不会退 5）。
4. **报告字段不动。** 退出码与 `--report` 字段是同一份输出契约的两面；加码不改字段，改字段必须另立契约。报告字段的唯一事实源已迁到 [机器可读报告契约](contract-report.md)（2026-11-17，U5）：旧字段随 SSH 执行链删除，新报告只描述 hub 的视图。

分类不出来时一律 **1**：绝不能让一个没人认识的错误"退 0"。

## 2. 命令面

| 命令 | 作用 | 读哪些配置 | 退出码 |
|---|---|---|---|
| `version` | 二进制版本 + 协议版本 + 已支持形态 | **不读任何配置**（没有 `$HOME` 也要能跑） | 0 / 1 |
| `config init <kubeconfig>...` | 从 kubeconfig 推导集群身份，落盘配置与登记凭据 | 不需要（生成配置这件事发生在配置还不存在时） | 0 / 1 / 2 |
| `config check [--role hub\|agent\|move]` | 按角色读取并整体校验，一次报出所有问题 | 只读角色配置 | 0 / 1 / 2 |
| `nodes [<名字\|IP\|machine-id> ...] [--in <集群>] [--movable] [--why] [--plain] [--discover]` | 资产视图：各节点**现在属于哪套集群**（默认表不显示采集时刻；说明列只在归属不可信时给原因，采集时刻在 `--why` 与 `--report` 里），以及哪些能迁移（经提交面的 `Status` RPC，`with_movable`）；缺省 `--from` 推断出来的源集群里没有这台机器的登记时判为**未知**（与 `move` 的整批拒绝同判：表说能搬而提交被拒，两边都会失去信任）；`--discover`（需 `--in <集群>`）改从**归属集群的 API `Node` 列表**取候选（含还没装 agent 的机器），与在线视图按 IP / node 名对齐；`--plain` **只列未接入的**（直接喂 `agent install --from-file`，汇总走 stderr），归属别的集群的机器单列一类 | 只读 `nodeferry.yaml`（`socket`；`--in` 的名字核对另读 `clusters`，**不要求整份配置可用**）。`--discover` 要完整可用的配置：它读 `kubeconfigDir` 下的登记凭据与 `limits.apiQPS/apiBurst`（构造集群客户端必须与 hub 内部同一份口径） | 0 / 1 / 2 / 4 |
| `status [--batch <id>] [--report <文件\|->]` | 查 hub 的**在线视图**（名字/归属/在线/最后心跳 + 一行汇总；节点按集群各一行摘要，0 台也保留）与**批次运行态**（经提交面的 `Status` RPC；不要求 hub 判可迁移） | 只读 `nodeferry.yaml`（只用 `socket`） | 0 / 4 / 1 |
| `hub serve` | hub 常驻：节点面 mTLS + 本机提交面 unix socket（唯一监听方） | 只读 `nodeferry.yaml` | 0 / 1 |
| `hub token issue --machine-id <id> [--force]` | 为某台机器签入网凭据（落到 hub 侧原件目录） | 只读 `nodeferry.yaml` | 0 / 1 / 2 |
| `hub token list` | 列出已签出凭据的 machine-id（**不打印 token 本身**） | 只读 `nodeferry.yaml` | 0 / 1 |
| `move --to <目标集群> [--from <源集群>] (--node <机器> \| --nodes <文件>) [--concurrency N] [--force-cooling] [--detach] [--report <文件\|->]` | 搬运（提交给 hub，并跟着看进度；不直连节点、不自带调度）。`--from` 可省：缺省时 hub 按每台的**当前归属**推断（CA 指纹命中注册表），同一批必须同属一个集群且都是完整成员，否则整批拒绝（退 3）并逐条说明；显式写下的 `--from` 始终优先 | 只读 `nodeferry.yaml`（提交面） | 0 / 1 / 2 / 3 / 4 |
| `hub dispatch --node <id\|名字\|IP\|node 名> [--node …] [--nodes a,b] [--action <动作>\|--actions a,b,c] [--from <源>] --to <目标> [--concurrency N] [--force-cooling] [--wait]` | 批次下发（排障；就是普通批次，单台单动作只是它的最小形态）。`--from` 与 `move` 同一条规则（可省、缺省按归属推断、推不出来整批拒绝） | 只读 `nodeferry.yaml`（提交面 + hub 侧受理） | 0 / 1 / 2 / 3 / 4 |
| `ca init [--cn ...]` | 由人显式创建 hub 的 CA 与服务端证书（不覆盖） | 只读 `nodeferry.yaml`（允许"还没填完"） | 0 / 1 |
| `hub init --kubeconfig <文件>... [--listen <IP>] [--dry-run] [--report <文件\|->]` | 执行机：登记集群 → 写入 `listen.address`（**首次必须给 `--listen`**：执行机常有多张网卡，不自动推导；重跑沿用配置里的值，给一个不同的值会被拒）→ 建 CA 与服务端证书 → 成文并安装单元 → 起服务 → 自检（**组合命令**，调用 `config init` / `ca init` 的同一份实现） | 读写 `nodeferry.yaml`（可以还不存在） | 0 / 1 / 2 / 4 |
| `agent install (--node <地址\|名字> \| --from-file <清单>) [--dry-run] [--report <文件\|->] [--ssh-user root] [--ssh-port <端口>] [--ssh-key <文件>]` | 逐台：SSH 推二进制（sha256 校验）并探测 machine-id → **一批一次**登记 `identity.enrolled` 并重启 hub（名单不重启不生效）→ 逐台取/签凭据（经 stdin 投放，不落节点磁盘）→ 节点本机装二进制、写 `agent.yaml`、装单元 → `agent run --once` 接入自检 → 起服务；一台失败不停，末尾汇总（端口默认交给 `ssh`，即 22 或 `~/.ssh/config`） | `nodeferry.yaml`（写 `identity.enrolled`） | 0 / 1 / 2 / 4 / 5 |
| `agent doctor (--node <地址\|名字> \| --from-file <清单>) [--dry-run] [--report <文件\|->] [--ssh-user root] [--ssh-port <端口>] [--ssh-key <文件>]` | 只读体检（不推文件、不改配置）：机器身份、目录与权限 0700/0755、关键文件（私钥与入网凭据 0600、证书 0644——证书是要分发的，秘密是私钥）、配置校验、单元与服务状态、接入自检（`agent run --once`；服务在跑时记 skip）；“还没装”也算 FAIL（退 1） | 只读 `nodeferry.yaml` | 0 / 1 / 2 / 5 |
| `agent upgrade (--node … \| --in <集群> \| --from-file <清单>) [--dry-run] [--report <文件\|->] [--ssh-*]` | 换成执行机上正在运行的那一份二进制（sha256 校验、旧版留 `nodeferry.bak`）、重启服务并等它 active；内容一致时不动文件也不重启；没装的机器拒绝（退 1）；不碰 hub | `nodeferry.yaml` | 0 / 1 / 2 / 4 / 5 |
| `agent uninstall (--node … \| --from-file <清单>) [--keep-registry] [--dry-run] [--report <文件\|->] [--ssh-*]` | 停服务、删单元、清 `~/.nodeferry`、复核删干净、撤销登记并重启一次 hub（`--keep-registry` 保留名单条目）；已经干净的机器是成功而不是失败 | `nodeferry.yaml`（改 `identity.enrolled`） | 0 / 1 / 2 / 4 / 5 |
| `service status\|restart\|logs [--node <地址> \| --in <集群>] [--lines N] [--report <文件\|->]` | 服务与日志：不给 `--node` / `--in` = **本机 hub**（直接 `systemctl` / `journalctl`，不经 SSH）；给了 = 节点上的 agent（经 SSH 调节点本机的 `agent service --local`）。`status` 报现状（没在跑也是成功回答），`restart` 轮询到 active 才算成功 | 只读 `nodeferry.yaml`；`--in` 另读提交面（问 hub 要名单） | 0 / 1 / 2 / 4 / 5 |

**生命周期命令族（2026-11，P0 增补；规格见[设计稿](design-lifecycle-ssh.md)）**——`hub init` / `agent …` / `service …` 是本次新增的安装与运维面，四条纪律：

- **只有一条路径**：`hub init` 是组合命令，调用 `config init` / `ca init` 的**同一份实现**（不是第二份落盘代码）；低层命令保留，用于"配置还在、只是要重来一步"的现场。
- **幂等是硬要求**：内容一致时打 "already latest (unchanged)" 并退 0（2026-11-18 起 CLI 文案为英文）；`hub init` 重跑**永不重建 CA**（换 CA 会让所有已签发证书立刻失效）。
- **SSH 只由白名单子命令拼成**（`nodeferry agent …` 的固定形态 + 已校验参数），不接受任意远程命令；走系统 `ssh` / `scp`（`BatchMode=yes` + `StrictHostKeyChecking=accept-new`），沿用运维现有 key，不新建信任体系。
- **5 = 连不上节点**：SSH 不可达时这台机器**没有被碰过**（重跑即可），与“节点上执行失败”（1）的处置不同。
- **节点本机形态只有五条**：`agent install --local`（凭据走 stdin，stdout 出四行现状 kv；真装时
  再加一行 `changed=<bool>`——"这次动没动过东西"只有节点那一端说得准，`--dry-run` 不报它）、
  `agent doctor --local`（stdout 只出 JSON）、`agent service --local --action …`（stdout 就是 systemctl /
  journalctl 的原文）、`agent upgrade --local`（stdout 出六行 kv，含回滚点）、
  `agent uninstall --local`（stdout 出四行 kv，含删完的复核结果）。
  它们由执行机经 SSH 调用，也可以现场手工复现同一条路径。**执行机只把 stdout 当数据**（kv / JSON 都在
  stdout、人读文本在 stderr）：两条流一合并，解析器就会读到人话——真机 2026-11-15 踩过，
  `agent upgrade --from-file` 全部报"节点侧的二进制版本不一致"，而真相是 stderr 混进了 stdout。
- **节点侧写入只由推过去的那份二进制完成**：执行机只做“推文件 + 起一条命令 + 把凭据从 stdin 喂给它”，`agent.yaml`、单元、权限与起服务全部在**节点本机**完成。因此 `agent install --local` 是这条通道的第二个入口（由执行机经 SSH 调用，不是给人用的日常命令）：凭据从 stdin 进来，stdout 输出 `machineId` / `installed` / `enrolled` / `unit` 四行现状 kv（真装一次还多一行 `changed`，
  `--dry-run` 不报）——执行机靠它取 machine-id、现状与本轮改动。

两条与"能不能在故障现场用"有关的规矩：

- **不读配置的命令必须真的不读**：`version` 完全不碰配置；`config check` / `status` / `ca` 只读自己要的那一份，且**不要求整份配置可用**（它们恰恰用在"环境可能有问题"的时候）。`move` / `status` / `hub dispatch` 只取 `socket` 与 `move` 段，hub 那一半残缺也不会把它们挡在门外。
- **`status` 的"在线"不等于"健康"**：心跳（`Heartbeat`）只证明通道活着；节点健不健康要看 `facts` 与集群 API 的结论（[身份与协议契约](contract-identity-protocol.md) §3.2）。输出里必须让这句话字面成立，否则运维会在该去看节点的时候去看 hub。
- **`hub dispatch` 不是第二条通路**：它就是 `Submit`（[本机提交面契约](contract-submit.md)）；参数装配与 `move` 将来用的是同一份代码。它的用途是让[验收 runbook](../acceptance/agent-runbook.md) 能逐动作验证，不能长成"绕过就绪核对"的后门——所以它同样受就绪核对与批次锁约束（未执行退 3）。
  - **两个动作写法二选一**：`--action`（一个动作）与 `--actions`（有序序列，如 `prep,cutover,join,verify`）；**两个都不给 = hub 的默认流水线**，且受理时会把"默认流水线"这句话原样打出来（空白会让人以为自己漏写了动作）。
  - `--concurrency` 只能**收窄** hub 配置里的窗口宽度（0 = 取配置值）；`--force-cooling` 只放宽冷却，不绕过并发与熔断（契约 §3.1）。被按台跳过的节点会在受理后逐条打在 **stderr**（受理了但没跑的那几台，正是事后最容易被误读的地方）。
  - `--wait` 按 `Status` 轮询到批次结束：成功退 0、失败退 1、超过 `--wait-timeout` 退 1。**它复用的是 `status` 看到的那份数据**（排障入口的全部价值就是"打出来的与 `status` 一致"），连续进度显示是 `move` 的事（U4 走 `Watch`）。

**`move` 只做两件事：提交 + 看进度**（2026-11-17，U4 落地）。它不直连节点、不自带调度、也没有"绕过 hub 的单台旁路"：直连意味着进程内的第二个调度者，hub 的并发/熔断/冷却/限速/批次锁在它身上全部失效，而那几个护栏保护的是**不可逆窗口**。单台排障不需要旁路——**一台也是一批**（`--node X`），护栏照常生效。

- 动作序列**不由命令行决定**：一次搬运就是 hub 的默认流水线（`prep → cutover → join → verify`）。逐动作排障是 `hub dispatch` 的事；搬运命令上少一个"动作"旋钮，就少一种"有人用搬运命令跑了半条流水线"的现场。
- **`--from` 可省**（2026-11-15）：批次要记录方向，而冷却判据读的正是源集群里 `Node` 的年龄——这个输入不能没有，但它不该由人手抄。缺省时由 hub 按每台机器的**当前归属**推断（节点上报的 kubelet CA 指纹命中注册表，与 `nodes` 的"身份="同一份判据），推断值落进批次、回执（`from_cluster`）、报告与审计（审计行额外记 `fromInferred`）。推不出来时**整批拒绝**（退 3）并逐条给修法：归属未知/不齐/搬家中/未接入、清单里写的是在线视图不认识的 node 名、或一批分属两套集群。显式写下的 `--from` 永远优先（孤儿机器、窗口内中断、跨集群分批靠它）。`hub dispatch` 同一条规则。
  为什么改：手抄一个存在但不相干的集群名会让冷却判据**空读通过**（该集群里没有这台机器的 Node 登记 → "冷却不适用"，那是为"重跑同一条命令"设计的正常路径），护栏被静默旁路；推断把这个输入换成 hub 自己核对过的答案。
- **推断值多一道核对**（2026-11-15 真机）：如果源集群是推断出来的、而那个集群里**没有这台机器的 Node 登记**，就整批拒绝（退 3），理由里带上"hub 手里的身份摘要是什么时候采的"。因为归属判据读的是节点在**连接/重连时**上报的快照（见 [身份协议契约](contract-identity-protocol.md)）：一台**刚搬完**的机器在 agent 重连之前，hub 里的归属仍是旧集群（`nodes` 那列也会这么显示），此时冷却判据读的旧集群里那条登记已被上一次搬离清掉 → "冷却不适用" → 一条"刚搬来别马上再搬走"的护栏就没了输入。显式 `--from` **不做**这道核对（人写下的方向 + 登记缺失 = 窗口内中断后重跑的现场，见下方）；只读批次（`facts`/`verify`）也不做——排障要看现状时不该被挡。
- 进度走 `Watch`（进行中一行、终态一行带耗时、原因缩进一行），**最终结论与退出码仍以 `Status` 为准**：事件流可能因为断连缺尾巴，而退出码不能靠推测。`--detach` 只提交不跟随。
- 退出码：0 全部成功；1 有节点失败（逐台原因打在 stderr）；3 未执行（整批被就绪核对拒绝，或全部节点被跳过——**没有任何动作被下发**）；4 连不上提交面（什么都没提交，重跑即可）。拿不到最终状态时退 1，但消息写明"结果未知"——"不知道"与"搬坏了"的下一步动作完全不同。
- **旧的 `--plan` / `--lock` / `--force` / `--reset` / `--allow-skew` / `--allow-runtime-drift` 与 `move status` 子命令随 U4 一起摘掉**：预检是只读动作（`status` + `hub dispatch --action facts`），锁与放行开关在 hub 侧（客户端一个开关就能改变窗口宽度，等于没有护栏）。
- **`--report` 回来了，但换了内容**（2026-11-17，U5）：U4 曾把它暂时摘掉（换内容不换名字会让冻结契约静默失效），U5 与 [机器可读报告契约](contract-report.md) 一起重新提供——`status` 与 `move` 都有，`-` 进 stdout（此时人读输出改走 stderr），写失败不改退出码。

- **证书不由命令行签发 agent 的**：agent 的证书只由 hub 在入网时按预登记名单签发（[身份与协议契约](contract-identity-protocol.md) §2.2）。命令行多一条签发路径，等于让"谁被批准成为节点"有两个答案。

**`nodes` 是资产视图：这台现在算谁的、哪些能搬**（2026-11-15）。它回答的正是现场最常问的那句"cn01 此刻在 maas 还是 mlops"。

- **归属由 hub 判定**，命令行**不自己读注册表去推**：`nodes` 与 `status` 都只把 hub 给的字段（`cluster` / `membership` / `migratingFrom` / `migratingTo` / `pointsTo` / `identityAt`）渲染成人话。判定只许有一份（[身份与协议契约](contract-identity-protocol.md) §3.2 的词表）；两个命令各推一遍，就会出现"同一台机器在两条命令里说法不同"——而运维看到不一致时就不再信这张表。
- **"能搬"是三态，不是布尔**：`yes` / `no` / `unknown`。`unknown` 的含义是**判据读不到**（例如归属集群的 API 连不上），它**不算可迁移**——`--movable` 只筛 `yes`。两种"读不到"的落点不同，都要说清：**归属**读不到（老 agent 没上报身份摘要）→ 集群列"未知"、可迁移 `no`（不确定就不许搬），原因写明缺什么与下一步（升 agent）；**冷却**读不到（源集群 API 连不上）→ 可迁移 `unknown`（下一步是去修 API 连通性，与"不能搬"不是一回事）。这与就绪核对的纪律同源：判据读不到时不能当通过。
- **可迁移只看静态条件**：在线且有动作流、在预登记名单内、不在冷却期、是当前集群的完整成员、不在正在跑的批次里。**节点上的负载不在判据里**（`--why` 会明确写出"未核对：节点上的负载"）。它是清单/筛选视图，不是预测：能不能搬仍以提交受理时的就绪核对为准。
- **不做第二个判定**：没有 `--plan`（那会长成与受理并行的一套判断），v1 也不给 `nodes --report`；需要机器可读快照时用 `status --report` / `move --report`。
- **退出码 0 / 1 / 2 / 4，永不退 3**：筛出空是成功（0）；点查的名字/IP/machine-id 在在线视图里找不到是失败（1）——脚本里 `nodes cn99 --plain` 拿到空输出却退 0，会把打错的名字伪装成"这台不在集群里"；`--in` 给了不存在的集群名是用法错误（2，错误里列出可用集群名）。本命令不碰节点、不提交任何批次，因此没有"未执行"这种结果。
- **`--plain` 的 stdout 是清单**：每行一台（可直接重定向成 `move --nodes` 的清单文件），注释与汇总一律走 stderr；名字缺失时退回 machine-id（清单条目必须能解析到这台机器）。
- **筛出空必须解释为什么**（只在这种情况：要求判定且结果为空）：先给「筛出 0 台 / 全体 N 台（分布）」，再逐台列出候选（= 去掉可迁移这一道的筛选结果）与各自的最短原因（最多 8 台）。`nodes --in mlops --movable` 打出「0 台」而上一行写着「mlops 2」，没有这段解释时人只会以为工具坏了——真正要的信息是「为什么一台都不行」（冷却？身份不齐？API 读不到？）。`--plain` 时这段解释走 stderr（stdout 只能是清单条目）。

## 3. 两台机器各自的配置

| 机器 | 文件 | 字段组 | 默认落点 |
|---|---|---|---|
| 执行机 | `nodeferry.yaml` | `log` · `listen` · `pki` · `identity`（两份名单 + `allowedCIDRs`） · `clusters` · `limits` · `minAgentVersion` · `kubeconfigDir` · `socket` · `move`（本机客户端的 `timeout`） | `~/.nodeferry/nodeferry.yaml` |
| 节点 | `agent.yaml` | `log` · `hub` · `trustAnchor` · `tokenFile` · `stateDir` · `toolsDir` · `pki` · `heartbeat` | `~/.nodeferry/agent.yaml` |

规则：

1. **按机器分文件，不按进程分**：执行机上的 hub 与 move/status 是同一台机器的两端——提交面是 unix socket，只有本机同 uid 的调用方能连——因此共读一份。四个角色（hub/agent/move/status）**只有两份文件**，不存在第三份，也不存在"共用一个什么都有的配置"那种串味。
2. **严格解析**（`yaml.Decoder.KnownFields(true)`）：写错的键、别的机器的键**启动即失败**，不是被静默忽略。
3. **默认落点不存在 = 用默认值继续**（那是"还没生成配置"的正常状态）；**显式指定的路径不存在 = 报错**（写错了要立刻知道）。之后由整体校验决定这份默认配置能不能跑：`nodeferry.yaml` 不存在时会失败（默认值凑不出一个能跑的 hub：没有 `listen.address`），`agent.yaml` 不存在时也会失败（默认值里没有 hub 地址——agent 必须知道去连谁）。**例外**是只读客户端那一半的命令（`move` / `status` / `hub dispatch`）：它们只校验 `socket` 与 `move` 段。
4. **环境变量只两个**：`NODEFERRY_LOG_LEVEL`、`NODEFERRY_LOG_FORMAT`。优先级：命令行 > 环境变量 > 文件 > 默认值。
5. **时长**可写 `30s` / `2m` / `1h`；**纯数字按秒**解释（`cooldown: 7200`）。
6. **路径类字段**必须是绝对路径或以 `~/` 开头：相对路径会随进程工作目录变（systemd 单元与交互终端不同）。
7. **日志**：hub / agent / move 共用同一套字段与构造入口（`internal/rolecfg` 的 `Log.Logger`），格式 `text` / `json`，级别 `debug` / `info` / `warn` / `error`。
8. **`socket` 只有一处**：hub 监听、move/status 连接的是**同一个值**，写在执行机那份配置里（默认 `~/.nodeferry/hub.sock`）。这里没有"两端各配一个"，因此也没有"只改了其中一份"这种故障。
9. **`identity.allowedCIDRs` 是可选的门禁**（[身份与协议契约](contract-identity-protocol.md) §2.2 的"对端 IP 在允许网段"）：留空 = 这道门禁**关着**，hub 启动时打一条 `WARN` 说清"任何能到达监听地址且持有正确凭据的对端都能入网"；填了就只在列出的网段内受理 `Enroll` 与 `Renew`。身份仍由 machine-id 承担，这道门禁只防"凭据被搬到了别的网段的机器上"。

## 4. 落点、端口与默认值（拍板）

`~/.nodeferry/` 下的约定：

| 项 | 默认值 | 说明 |
|---|---|---|
| `nodeferry.yaml` / `agent.yaml` | 见 §3 | 两台机器各自的配置 |
| `hub.sock` | 提交面 | hub 监听，move / status 连接（unix socket，协议见[本机提交面契约](contract-submit.md)） |
| `kubeconfig/<集群名>.conf` | hub 按集群名找的登记凭据 | 权限 0600（含客户端证书与私钥）；`config init` 按此约定投放 |
| `state/` | agent 的本地进度目录 | 结果先落盘、后回执（[身份与协议契约](contract-identity-protocol.md) §3.3） |
| `pki/` | hub：`ca.crt` `ca.key` `hub.crt` `hub.key`；agent：`agent.crt` `agent.key` `hub-ca.crt` | 证书 0644、私钥 0600、目录 0700 |
| `enroll.yaml` | 一次性入网凭据 | 同时携带 hub 地址与信任锚（[身份与协议契约](contract-identity-protocol.md) §2.2） |

监听与护栏默认值：

| 项 | 默认 | 合法范围 / 规则 |
|---|---|---|
| `listen.address` | 无默认 | 必须是**节点能连到的具体 IP**（IP 字面量，且非 `0.0.0.0` / `::`）；域名、未指定地址都拒绝 |
| `listen.port` | 27443 | 拒绝：<1024、30000–32767（NodePort）、32768–60999（Linux 临时端口段）、2379/2380/6443/10250/10256/10257/10259（Kubernetes 组件端口） |
| `heartbeat` | 15s | 1s–5m；心跳 × 3 就是"节点死了多久才被发现" |
| `limits.cutoverConcurrency` | 50 | 1–100（不可逆窗口的真实宽度；判据见计划 §1） |
| `limits.prepConcurrency` | 10 | 1–100（写入拍会重启 containerd，默认比窗口窄一档） |
| `limits.cooldown` | 2h | ≥0，0 = 不设冷却（演练用） |
| `limits.apiQPS` | 50 | 1–500（每集群一个客户端，各自计数；client-go 默认的 5 太低，会让批次看起来像卡住） |
| `limits.apiBurst` | 100 | 1–1000，且必须 ≥ `limits.apiQPS`（写反了会让每个请求都排队） |
| `minAgentVersion` | 留空 | 留空 = 跟随 hub 自身版本；填了必须是 `x.y.z` |
| 重连退避 | 1s → ×2 → 30s 封顶，±20% 抖动 | 抖动是必需的：几百台 agent 同时回来会压垮刚起来的 hub |

端口占用的检查是**启动时**的事（hub 启动自检，U2）；本节只冻结"哪些值本身非法"。

## 5. 版本

| 项 | 事实源 | 说明 |
|---|---|---|
| 二进制版本 | 仓库根 `VERSION`（`x.y.z`），构建时注入 `internal/version.Version` | 发布工作流取 `nodeferry version` **第一行**的第二个字段与标签比对，因此第一行是机器可读的（第二行起给人看） |
| 协议版本 | `internal/version.Protocol`（`major.minor`，↔ proto 包名 `nodeferry.v1`） | 协商规则见[身份与协议契约](contract-identity-protocol.md) §3.1：major 不同即拒绝 |
| 最低支持 agent 版本 | hub 配置 `minAgentVersion` | agent 落后 → 拒绝并提示升级；agent 超前 → 拒绝并提示先升 hub（先升 hub 的顺序） |

## 6. Go 落点

| 关注点 | 落点 |
|---|---|
| 三个角色的 schema、默认值、严格解析、名单查询 | `internal/rolecfg` |
| 退出码常量、说明与错误分类 | `internal/exitcode` |
| 带抖动的指数退避（ctx 可打断） | `internal/backoff` |
| 二进制版本、协议版本与协商 | `internal/version` |
| 日志构造 | `internal/logging`（既有实现，`rolecfg.Log.Logger` 是唯一入口） |
| 证书、`machine-id`、入网 token | `internal/identity`（`ca init` 消费它；`Fingerprint` 转调 `internal/nodefacts`，不写第二份） |
| 命令与落盘 | `internal/cli`（`version` / `config init` / `config check` / `status` / `ca init` / `hub init`） |
| 执行机安装与生命周期编排 | `internal/lifecycle`（`hub init`；单元与 argv 在 `internal/systemd`，二进制投放与 sha256 在 `internal/payload`） |

## 7. 冻结后的变更规则

1. **退出码只增不改**：新增码必须写明"它与既有码的处置方式差在哪"；已有码的数值与含义不可变。
2. **报告字段不动**：需要新信息就加字段，不加码、不改码。
3. **配置字段只增不改名**：改名的代价是运维手上的配置一夜失效；字段语义变化要同步本节与派生的示例文档。
4. **路径与默认值改动**要同时改 §4、[身份与协议契约](contract-identity-protocol.md) §4，以及 `internal/rolecfg` 里对应的常量。
5. 改完跑 `make ci`（含 `docs-check`）——文档与代码的一致性靠它守门。
