# 全流程真机验收手册

> **用途**：每轮改动/发版后，在测试环境把 nodeferry 的完整流程跑一遍——部署、配置、主要子命令、
> 迁移、护栏、恢复、生命周期——逐阶段给判据、逐阶段留证据，跑完写一份记录。
>
> **长期复用**：本文件是**方案**（阶段、判据、约定），每轮新增一份**记录**（只记跑过的，模板见 §7）。
> 阶段与判据改动都改在本文件里，记录只追加、不回改。
>
> **真机地址不回源**：本文件一律写角色占位（执行机 `exec-01`、节点 `cn-a1`…）。真实地址与占位的
> 对照表放在执行机 `<证据目录>/PLACEHOLDERS.md`，原始输出（含真实地址）也只留在执行机的证据目录里。

相关文档：[运行手册](runbook.md)（一次性准备与现场处置）·
[agent 动作真机验收手册](refactor/agent-acceptance-runbook.md)（六个动作的逐项判据）·
[身份与协议契约](refactor/contract-identity-protocol.md) ·
[CLI 与退出码契约](refactor/contract-cli-errors.md) ·
[机器可读报告契约](refactor/contract-report.md) ·
[SSH 化安装与生命周期设计](refactor/design-lifecycle-ssh.md) ·
[兼容范围](compatibility.md)。

## 1. 环境与角色

| 角色 | 占位 | 本轮（测试环境） | 说明 |
| --- | --- | --- | --- |
| 执行机 | `exec-01` | `mn-192-168-3-21`（`maas-mc01`，root） | hub + 提交面；`~/.kube/{maas,mlops}.yaml` |
| 节点 | `cn-a1`…`cn-a5` | `cn-192-168-3-50`…`-54`（**本轮用 50/52/53/54 四台**） | 执行机经 root SSH 逐台推二进制；`--nodes` 写 SSH 能连到的地址（IP） |
| 集群 A | `maas` | `~/.kube/maas.yaml` | 归属与 Node 登记以 `kubectl get no` 为准 |
| 集群 B | `mlops` | `~/.kube/mlops.yaml` | 搬运的目标/源，两个方向都要跑 |
| 被测产物 | — | `make build-linux-amd64` | 记录 `VERSION` + commit；带 `.sha256` |
| 上一发布版 | — | 上一 tag 的同一构建方式 | 升级路径需要它做起点 |

前置：执行机能免密 root SSH 到目标节点；两份 kubeconfig 可用；执行机与节点上**没有**第二个
动同一批机器的机制（旧的 crontab / 守护进程必须先停——两套机制同时动手，出的问题无法归因）。

**注册名要用集群里的 node 名**：hub 找集群侧 Node 对象用的是**注册名**（`nodes` 里的名字）。
`nodes --discover --plain` 给的是 IP，直接拿去 `agent install` 就会按 IP 注册——集群里的对象叫
`cn-…`，两边对不上，同名清理查不到对象就**静默跳过**（真机 2026-11-16 撞过，见[验收记录](refactor/acceptance-record-2026-11-16.md) F-1）。
所以装机清单统一换成集群里的 node 名（`run.sh` 的 `candidates-as-node-names` 做这件事），并且
**执行机要能解析这些名字**（`getent hosts cn-…`，hosts 或 DNS），否则 SSH 都进不去。

**目标机器还得"归属读得出来"**：kubelet 用的那份集群 CA，指纹必须等于它所在集群登记的那一枚
（P3 的 `attribution-readable` 会逐台核）。对不上或读不到（kubelet 没跑、CA 文件被删掉）时，
hub 只能把它记成**未接入**：`agent upgrade --in <集群>` 会**跳过**它、`move` 会说"这台不在源集群里"，
而它在线视图里看着还是绿点。真机 2026-11-16：51 号机在验收途中被外面的人重置（kubelet 停、
`/etc/kubernetes/ssl` 清空），于是升级漏掉它、门禁收回后它被拒在门外——那台机器这一轮就不该进
`--nodes`。

## 2. 两条入口路径

**清零基线是固定的**：执行机与 5 台节点上的 nodeferry 产物全部清掉（P0），每轮都从这里出发。
在基线之上有两条入口，**默认走升级路径**；只有明确说"从零开始"时才走从零路径。

| | **升级路径（默认）** | **从零路径（明确要求时）** |
| --- | --- | --- |
| 起点 | 清零基线 | 清零基线 |
| 入口阶段 | P1b：装**上一发布版**并接入 5 台 → P2：换成待测版走升级 | P1a：直接用待测版部署并接入 5 台 |
| 多回答的问题 | "从上一版升上来会不会坏"（真实发版现场） | "从零装得上、配得对"（首次落地/兜底） |
| 汇入 | P3–P9（同一套功能判据） | P3–P9（同一套功能判据） |
| 收尾 | P10 复位 | P10 复位 |

**为什么默认升级**：发版现场永远是"已经装过、要往上走"。从零路径只验证第一次落地，跑一百遍也
回答不了"升级会不会把在线视图/凭据/名单弄坏"——而那正是这个项目历史上出过事的地方。

## 3. 证据与判据约定

- **一次运行一个目录**：`<证据根>/<run-id>/`（执行机上，`run-id` 形如 `20261116T0145-v0.7.6`）。
  目录内：每个步骤一份 `<阶段>-<序号>-<名字>.out` / `.err`（外加合并视图 `.all`），另有 `summary.tsv`
  （阶段、步骤、期望码、实际码、结论）、`baseline.tsv`（P0 现状）、`PLACEHOLDERS.md`。
- **判据只认两样**：退出码，以及输出里必须出现/不得出现的关键串。脚本能机械判的一律机械判；
  判不了（界面是否说得清楚、理由是否可照做）由人判，并把原话抄进记录。
- **报告一律落 JSON**：`--report <文件>`，用 `python3 -c` 做结构断言（字段在不在、台数对不对；
  执行机上不一定有 `jq`，所以脚本用 `python3`）。人读的表只做展示，不作为判据。
- **一台失败不停**：脚本继续跑完本阶段、末尾汇总；记录里逐条写"过/不过/未跑"，**不写推测**。
- **搬运步骤按 `baseline.tsv` 挑机器**，不按固定序号：现场从来不保证"所有节点都在同一套集群里"
  （2026-11-16 这轮就是 4 台在 `maas`、1 台在 `mlops`）；源集群里没有的机器不硬搬。
- **升级的门禁那一步由脚本执行、并留痕**：按 §6 压低/收回 `minAgentVersion` 是手册规定的动作
  （配置留空 = 跟随 hub，新 hub 一起来就会把旧 agent 全挡在门外），脚本只改这一个顶层字段。
- **等心跳再判"全在线"**：hub 重启后视图会先空一会儿（agent 按 15s 心跳回来），所以这一步轮询等待，
  不是读一次就判——读一次会把"刚重启完还没回来"记成失败，后面整串跟着红。
- **喂 hub 认的那个名字**：搬运/下发用视图里的名字（脚本现场解析），`--nodes` 给的 SSH 地址只用来连；
  kubectl 侧另按集群里的 node 名核。两边叫法不同是常态（用 IP 装就叫 IP，用 node 名装就叫 node 名）。
- **"全在线"= 目标机器一台不缺**，不是"在线台数够"：比台数会让"掉了一台、另有别的 agent 在线"的
  现场静默通过，下游按集群升级就漏掉那台（真机 2026-11-16 的 51 号机）。
- **反方向/推断路径的搬运带 `--force-cooling`**：它们要验的是归属刷新与"缺 `--from` 也能推出来"，
  而被搬的机器刚进目标集群、必然在冷却期里；冷却判据由它自己的两条（P6/P9）单独验。
- **等批次跑完再发下一条**：`move --detach` 把批次留在后台跑，hub 一次只允许一个批次；
  不等就发下一条会被"已有批次在运行"整批拒绝（真机踩到：P5 之后整串 move 全红，看着像搬运坏了）。
- **装机收敛重跑**：装机命令反复执行到退 0。上一发布版若带"新签一枚入网凭据就崩"的缺陷
  （0.7.6 现场：进程内 hub 没有日志口，签完那行日志 SIGSEGV），每跑一次至少多装一台——凭据已经落盘，
  重跑就沿用——所以按台数收敛；每次退出码都留证据，收敛不了才算失败。

## 4. 阶段与判据

| 阶段 | 做什么（命令） | 通过判据 |
| --- | --- | --- |
| **P0 清零与基线** | 停 hub、卸 hub 单元；移走执行机 `~/.nodeferry`（`--purge` 才真删）；逐台停 agent 单元、删 `/etc/systemd/system/nodeferry-agent.service`、移走节点 `~/.nodeferry`；`kubectl get no` 记两个集群的 Node 现状 | 两台机器上不再有 nodeferry 进程/单元/目录；`baseline.tsv` 记下 5 台各自的**起始归属**与 Node 登记；旧机制确认已停 |
| **P1a 从零部署** | `sh install.sh install` → `hub init --kubeconfig ~/.kube/maas.yaml --kubeconfig ~/.kube/mlops.yaml` → `nodes --discover --in <集群> --plain`（两台集群各发现一次、合并去重）→ `agent install --from-file f` | 退 0；`listen.address` 是节点可达的真实 IP；5 台四个键值行齐全（`machineId/installed/enrolled/unit`）；名单一次性登记、hub 只重启一次 |
| **P1b 装上一发布版** | 上一版二进制 + `install.sh install` → `hub init` → 装机候选同上（两台集群各发现一次）→ `agent install --from-file f` | 同上；另记 `version`（确认起点确实是上一版） |
| **P2 升级（默认路径）** | 待测版 + `install.sh update` → `hub init`（换二进制 + 重启 hub）→ 观察"最低支持版本"门禁 → `agent upgrade --in maas` / `--in mlops`（该集群里没机器就按"无机器"记，不算失败）→ `status` 全绿 → 收回 `minAgentVersion: ""` 再重启 hub | 升级期间不丢在线视图、不重发凭据、不重写 `agent.yaml`；节点二进制换新且内容一致时不动；旧版留 `.bak`；升级完 `status` 里 5 台都报新版本；`agent doctor` 每台 FAIL 0；门禁行为与[运行手册 §0.1](runbook.md) 写的一致 |
| **P3 视图与只读** | `status`、`nodes`、`nodes --why`、`nodes --in maas`、`--movable`、`--plain`、`--discover`、`--report`；逐台核**归属可读**（kubelet CA 指纹 == 集群登记的那一枚） | 目标机器一台不缺、心跳新鲜；归属与 `kubectl get no` 逐台一致；`--report` JSON 过结构断言；点查不存在的名字退 1（不是 0） |
| **P4 单动作下发** | `hub dispatch --node <一台> --action facts\|prep`；重复下发同一批次；`--action` 与 `--actions` 混用等用法错（`verify` 是"住进目标集群了吗"的验收动作，放在 P5 搬完之后跑） | 受理→成功；幂等回放不重复动手；用法错退 2；`facts` 回执里的身份能把归属刷成节点现状 |
| **P5 完整迁移** | `move --to mlops --node <一台>`（跟进度）→ 逐台；再 `--detach` 一次（**等它跑完再发下一条**：hub 一次只允许一个批次）、`--concurrency 2` 一次；搬完补一次 `hub dispatch --action verify`；两个方向各跑 | 六动作顺序正确；搬完 `nodes`/`status` **立刻**跟到新集群；目标集群 Node Ready、代理指向正确；源集群旧登记被清（`source-registration-pruned` 自动判） |
| **P6 护栏与失败面** | 冷却期内再搬（期望退 3 + 逐台理由）；缺 `--from` 的推断路径；源集群无登记的"归属存疑"；`--force-cooling`；清单里写不存在的名字；同机并发冲突 | 退出码与理由逐条对上[契约](refactor/contract-cli-errors.md)；`nodes` 说"能搬"而 `move` 拒绝的组合**不得出现**（两边同判） |
| **P7 恢复演练** | `service restart`（hub）；`service restart --node <一台>`；节点上 `kill` agent 进程；节点重启一次；`agent recover`（带外收尾，含 `--dry-run`）；hub 停机窗口内提交一次批次 | 视图靠重连恢复、批次可重提交；`ReportState` 补报进度；`recover` 只向前、不替 hub 决定；**正常搬运**后源集群旧登记被删（`kubectl` 里看不到它、hub 日志有「删掉源集群里的旧登记」）；**窗口内崩溃**后的补删按契约应发生、但产品未实现（见验收记录 F-4，本轮人工清）；重连退避有上界 |
| **P8 生命周期子命令** | `agent doctor --from-file f`；`service status\|logs --node`、`--in maas`；`agent upgrade --in maas`（已是最新）；`agent uninstall --node <一台>`（含 `--keep-registry`）；重新 `agent install` | doctor 只读且"没装"退 1；`restart` 轮询到 active 才算成功；升级/重装幂等；uninstall 清干净并（默认）撤预登记；重装后回到在线 |
| **P9 本轮专项** | 见 §5（0.7.6 的身份刷新与同判），每轮把当轮修复的判据补进来 | 逐条见 §5 |
| **P10 复位与结论** | 把与 `baseline.tsv` 不一致的机器 `move --force-cooling` 搬回起始归属；`nodes`/`status`/`kubectl` 三方复核；写记录 | 5 台归属与 P0 基线逐行对齐；记录只写跑过的段落 |

## 5. 版本专项（按版本累加，长期重跑）

### 5.1 归属快照不再停在搬之前（0.7.6）

真机 2026-11-15：`move` 成功后 `status`/`nodes` 仍显示旧集群、且"可迁移=是"。下列判据每轮都要重跑，
作为"归属视图会不会再次过期"的回归点：

| # | 动作 | 判据 |
| --- | --- | --- |
| 1 | 搬完一台，**不重启 hub、不让 agent 重连** | `status`/`nodes` 立即显示新集群，`归属采集` 列是刚才那一刻 |
| 2 | 紧接着 `nodes --movable` 与 `move` | 两边都说"不行"且理由一致（Node 年龄 < 冷却期） |
| 3 | 把一台的 `cutover` 卡在半路（窗口内中断） | 归属显示 `搬家中`/未知，**不是**旧集群；身份仍被重新声明 |
| 4 | `hub dispatch --action facts` 手动刷新 | 归属变成节点现状；再灌一份更旧的摘要不会把它拉回去 |
| 5 | `agent upgrade` 之后看 `归属采集` 列 | 升级本身不改写归属，时刻不倒流 |

### 5.2 `agent install` 清单含执行机自己（0.7.7）

真机 2026-11-16：`agent install --from-file` 的清单里含执行机自己时，走进程内 hub 签发入网凭据，
而那条 CLI 路径没有建日志器——带类型的 nil（`*slog.Logger`）穿过 `hub.New` 的判空，签发成功那一刻
直接 SIGSEGV（退出码 2 + 满屏栈）。判据：

| # | 动作 | 判据 |
| --- | --- | --- |
| 1 | 装完之后 `status` | 至少在线一台，进程**没崩**（退出码不是 2、`err` 里没有 `panic:`） |
| 2 | 把本机（执行机）也放进清单重跑一次 | 仍然不崩；本机能入网（它本来就是 hub 所在机器） |
| 3 | `agent doctor --node <本机>` | 逐项 ok 或给出可照做的原因，而不是 panic |
| 4 | 单元回归（判据在仓库里） | `go test ./internal/lifecycle/ -run TestLocalHubEnsureToken` 通过；回退修复即 SIGSEGV |
### 5.3 同名 Node 对象的清理（0.7.7 起每轮都要看）

产品的同名清理按**注册名**去目标/源集群找对象。注册名与集群里的 Node 名不一致时它查不到对象、
**静默跳过**（源集群留墓碑，把机器搬回去时 `kubeadm join` 以 `a Node with name … already exists` 失败）。
反向证据（2026-11-16 真机）：注册名 = IP 时整轮搬运动作在 hub 日志里**一条清理记录都没有**；
把环境改成按 `cn-…` 注册之后，同一条路径当场删掉两侧的旧登记（日志原话"删掉源集群里的旧登记"）。判据：

| # | 动作 | 判据 |
| --- | --- | --- |
| 1 | 装机清单（`candidates-as-node-names` 之后） | 条目就是集群里的 node 名，且执行机解析得了（`candidates-resolvable`）；否则注册名会退回成地址 |
| 2 | 搬运之后（P5/P9 尾部的 `source-registration-pruned`，自动判） | 集群 API 里查不到那台机器在**源**集群里的 Node 对象；有残留即红（把 F-1 的现场表现变成可见判据，不再靠人） |
| 3 | 反方向演练（`--force-cooling` 搬回来） | 目标集群里同名登记先退 `Ready`（搬走后 ~40 秒内它还是 `Ready`）；否则 join 必被 kubeadm 拒 |

## 6. 升级路径的两条纪律

- **hub 先行、agent 随后**：新 hub 的"最低支持版本"默认是它自己。所以先落新 hub、必要时临时把
  `minAgentVersion` 压到旧 agent 版本（否则节点一上线就被拒，视图里会"全空"），升完再收回成
  "跟随 hub"——收回是**人的决定**，不是升级的副作用（[运行手册 §0.1](runbook.md)）。
- **回滚靠 `.bak`，不靠重装**：执行机与节点的旧二进制都留着 `.bak`；回滚 = 换回旧二进制 + 重启对应
  服务，凭据与名单不动。回滚演练每轮至少做一次（P2 末尾或 P8 里），因为"升不回去"比"升不上去"更贵。

## 7. 记录模板（每轮复制成 `docs/refactor/acceptance-record-<日期>.md`）

```markdown
# 全流程验收记录 <日期>

- 被测产物：`nodeferry <版本>`（commit `<sha>`，`linux/amd64`）
- 路径：升级（上一版 `<上一版版本>`）/ 从零
- 证据目录：`<执行机路径>`（真址对照见其中的 PLACEHOLDERS.md）
- 环境：执行机 1 台、节点 5 台、集群 `maas`/`mlops`

| 阶段 | 结论 | 证据文件 | 备注（原话抄录） |
| --- | --- | --- | --- |
| P0 … | 过/不过/未跑 | `P0-*.out` | |

**本轮发现**（每条：现象 → 判据 → 处置 → 复验产物）
```

## 附：脚本

`tools/acceptance/run.sh` 是上面阶段的采集壳：**在执行机上运行**，按阶段跑命令、留证据、机械判
退出码与关键串、末尾汇总。它不代替人判，也不猜——不确定的一律标 `未判定`。

执行机上先把 `install.sh`、待测产物（与 `.sha256`）放到 `/root`（或用 `--install-sh` / `--new-binary`
指定），上一发布版二进制单独放一处（`--prev-binary`）；脚本自己开 root SSH 到节点。

```sh
# 到执行机先跑自检：判定逻辑本身还对不对（只用 true/false/echo，不碰 nodeferry、不碰节点）
sh tools/acceptance/run.sh selftest
# 默认：升级路径全流程（P0 → P2 → P3…P9 → P10）
sh tools/acceptance/run.sh all --path upgrade --prev-binary /root/nf-prev/nodeferry \
  --run-id 20261116T0145-v0.7.6

# 从零路径
sh tools/acceptance/run.sh all --path zero --run-id 20261116T0145-zero

# 单跑一个阶段（可续跑）；动节点的阶段要显式 --confirm
sh tools/acceptance/run.sh p3-views --run-id 20261116T0145-v0.7.6
sh tools/acceptance/run.sh p0 --run-id 20261116T0145-v0.7.6 --confirm

# 先空跑看一眼要执行什么（`--dry-run` 不动任何机器，动节点的阶段仍要显式 --confirm）
sh tools/acceptance/run.sh all --path upgrade --prev-binary /root/nf-prev/nodeferry --dry-run --confirm
```
