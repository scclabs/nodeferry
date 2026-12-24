# 全流程实测验收手册

> **用途**：每轮改动/发版后，在测试环境把 nodeferry 的完整流程跑一遍——部署、配置、主要子命令、
> 迁移、护栏、恢复、生命周期——逐阶段给判据、逐阶段留证据，跑完写一份记录。
>
> **长期复用**：本文件是**方案**（阶段、判据、约定），每轮新增一份**记录**（只记跑过的，模板见 §7）。
> 阶段与判据改动都改在本文件里，记录只追加、不回改。
>
> **角色命名**：本文件的阶段与判据用角色占位（执行机 `exec-01`、节点 `cn-a1`…）。测试环境记录保留真实地址，
> 不做脱敏（见 [records/README.md](../archive/records/README.md)）。

相关文档：[运行手册](../runbook.md)（一次性准备与现场处置）·
[agent 动作实测验收手册](agent-runbook.md)（六个动作的逐项判据）·
[身份与协议契约](../contracts/contract-identity-protocol.md) ·
[CLI 与退出码契约](../contracts/contract-cli-errors.md) ·
[机器可读报告契约](../contracts/contract-report.md) ·
[SSH 化安装与生命周期设计](../archive/plans/README.md) ·
[兼容范围](../compatibility.md)。

## 1. 环境与角色

| 角色 | 占位 | 本轮（测试环境） | 说明 |
| --- | --- | --- | --- |
| 执行机 | `exec-01` | **`192.168.3.21`，主机名 `mn-192-168-3-21`**（别名 `maas-mc01`） | hub + 提交面；`/root/.kube/{maas,mlops}.yaml`。**每次执行前必须校验 IP 与主机名**（见下），不符即停 |
| 节点 | `cn-a1`…`cn-a5` | `cn-192-168-3-50`…`-54`（节点清单以 `run.sh` 的 `--nodes` 为准，默认 5 台） | 执行机经 root SSH 逐台推二进制；`--nodes` 写 SSH 能连到的地址（IP） |
| 集群 A | `maas` | `~/.kube/maas.yaml` | 归属与 Node 登记以 `kubectl get no` 为准 |
| 集群 B | `mlops` | `~/.kube/mlops.yaml` | 搬运的目标/源，两个方向都要跑 |
| 被测产物 | — | `make build-linux-amd64` | 记录 `VERSION` + commit；带 `.sha256` |
| 上一发布版 | — | 上一 tag 的同一构建方式 | 升级路径需要它做起点 |

前置：执行机能免密 root SSH 到目标节点；两份 kubeconfig 可用；执行机与节点上**没有**第二个
动同一批机器的机制（旧的 crontab / 守护进程必须先停——两套机制同时动手，出的问题无法归因）。

**前置检查（每轮开始前逐台跑一遍，只读）**：

```sh
# 执行机（经 SSH 到 192.168.3.21）与每台节点（经 SSH 到节点 IP）各跑一次；输出为空即"没有"
crontab -l 2>/dev/null
systemctl list-timers --all --no-pager | grep -i nodeferry
pgrep -af 'nodeferry (hub|agent)'
ls /etc/systemd/system | grep -i nodeferry    # 期望：hub 单元 nodeferry-hub.service；节点 nodeferry-agent.service
```

**执行方式（强制）**：验收的所有命令都必须经 SSH 在执行机上执行，**不得在发起方（操作者的电脑/任何其他机器）上直接判断或执行**。
发起方只负责 `ssh root@192.168.3.21 '<命令>'`，hostname / IP 等判断一律在远端完成，不在本地替执行机做判断。
执行机地址以手册给定的 `192.168.3.21` 为准，不以发起方自己的网卡信息为准。

**执行机身份校验（每次执行任何阶段前必做，不通过即停止，不得继续）**：

```sh
# 第一步：经 SSH 到执行机，在远端校验（判断必须在远端执行，不是在本机）
ssh root@192.168.3.21 '[ "$(hostname)" = "mn-192-168-3-21" ] && ip -4 -o addr show | grep -q "inet 192\.168\.3\.21/" && echo IDENTITY_OK || { echo "执行机身份不符，停止"; exit 1; }'
# 输出必须是 IDENTITY_OK 才可继续；否则整轮停止，不得换一台机器继续
```

**执行机可能已经在跑 hub**（现场曾遇到：`maas-mc01` 上 `nodeferry-hub` active，
二进制 0.7.7）。这不是错误，但 P0 会**停掉并删除它**——开始前要确认这台执行机确实可以被清零，
不是别人在用的生产 hub。

**注册名要用集群里的 node 名**：hub 找集群侧 Node 对象用的是**注册名**（`nodes` 里的名字）。
`nodes --discover --plain` 给的是 IP，直接拿去 `agent install` 就会按 IP 注册——集群里的对象叫
`cn-…`，两边对不上，同名清理查不到对象就**静默跳过**（见[验收记录](../archive/records/2026-11-16-0.7.7.md) F-1）。
所以装机清单统一换成集群里的 node 名（`run.sh` 的 `candidates-as-node-names` 做这件事），并且
**执行机要能解析这些名字**（`getent hosts cn-…`，hosts 或 DNS），否则 SSH 都进不去。

**目标机器还得"归属读得出来"**：kubelet 用的那份集群 CA，指纹必须等于它所在集群登记的那一枚
（P3 的 `attribution-readable` 会逐台核）。对不上或读不到（kubelet 没跑、CA 文件被删掉）时，
hub 只能把它记成**未接入**：`agent upgrade --in <集群>` 会**跳过**它、`move` 会说"这台不在源集群里"，
而它在线视图里看着还是绿点。现场曾出现：51 号机在验收途中被外部重置（kubelet 停、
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
  （阶段、步骤、期望码、实际码、结论）、`REPORT.md`（简报：每项一行，失败项附一句原因）。
  `baseline.tsv`（P0 现状）固定在 `<证据根>/state/`，不随单次 run-id 变化；缺失时读取方直接失败。
- **判据只认两样**：退出码，以及输出里必须出现/不得出现的关键串，加上前后对比（如 `identityAt` 不倒流）。
  **全流程全自动，没有人工判定项**：每一项都是机械判据；判不出来的记 **FAIL**，不留给人。
  "界面是否说得清楚"这类主观项不进自动化，它不属于本流程的验收范围。
- **报告一律落 JSON**：`--report <文件>`，用 `python3 -c` 做结构断言（字段在不在、台数对不对；
  执行机上不一定有 `jq`，所以脚本用 `python3`）。人读的表只做展示，不作为判据。
- **一台失败不停**：脚本继续跑完本阶段、末尾汇总；记录里逐条写"过/不过/未跑"，**不写推测**。
- **搬运步骤按 `baseline.tsv` 挑机器**，不按固定序号：现场从来不保证"所有节点都在同一套集群里"
  （某轮即为 4 台在 `maas`、1 台在 `mlops`）；源集群里没有的机器不硬搬。
- **升级的门禁那一步由脚本执行、并留痕**：按 §6 压低/收回 `minAgentVersion` 是手册规定的动作
  （配置留空 = 跟随 hub，新 hub 一起来就会把旧 agent 全挡在门外），脚本只改这一个顶层字段。
- **等心跳再判"全在线"**：hub 重启后视图会先空一会儿（agent 按 15s 心跳回来），所以这一步轮询等待，
  不是读一次就判——读一次会把"刚重启完还没回来"记成失败，后面整串跟着红。
- **喂 hub 认的那个名字**：搬运/下发用视图里的名字（脚本现场解析），`--nodes` 给的 SSH 地址只用来连；
  kubectl 侧另按集群里的 node 名核。两边叫法不同是常态（用 IP 装就叫 IP，用 node 名装就叫 node 名）。
- **"全在线"= 目标机器一台不缺**，不是"在线台数够"：比台数会让"掉了一台、另有别的 agent 在线"的
  现场静默通过，下游按集群升级就漏掉那台（即上文 51 号机的情形）。
- **反方向/推断路径的搬运带 `--force-cooling`**：它们要验的是归属刷新与"缺 `--from` 也能推出来"，
  而被搬的机器刚进目标集群、必然在冷却期里；冷却判据由它自己的两条（P6/P9）单独验。
- **等批次跑完再发下一条**：`move --detach` 把批次留在后台跑，hub 一次只允许一个批次；
  不等就发下一条会被"已有批次在运行"整批拒绝（实测踩到：P5 之后整串 move 全红，看着像搬运坏了）。
- **装机收敛重跑**：装机命令反复执行到退 0。上一发布版若带"新签一枚入网凭据就崩"的缺陷
  （0.7.6 现场：进程内 hub 没有日志口，签完那行日志 SIGSEGV），每跑一次至少多装一台——凭据已经落盘，
  重跑就沿用——所以按台数收敛；每次退出码都留证据，收敛不了才算失败。

## 4. 阶段与判据

| 阶段 | 做什么（命令） | 通过判据 |
| --- | --- | --- |
| **P0 清零与基线** | ①（生成基线，**先于**清零）`kubectl get no` 记两个集群的 Node 现状，逐台写进 `baseline.tsv`（`run.sh` 的 P0 自动做）；②停执行机 hub：`systemctl stop/disable nodeferry-hub`，`rm -f /etc/systemd/system/nodeferry-hub.service`，`systemctl daemon-reload`；③执行机 agent：`systemctl stop/disable nodeferry-agent`，`rm -f /etc/systemd/system/nodeferry-agent.service`；④`rm -rf /root/.nodeferry`（不备份）；⑤逐台节点：`systemctl stop/disable nodeferry-agent`、删 `/etc/systemd/system/nodeferry-agent.service`、`rm -rf /root/.nodeferry`（测试环境不做备份） | 执行机与节点上 `pgrep -af nodeferry` 无输出、`/root/.nodeferry` 不存在、单元文件不存在；`baseline.tsv` 记下 5 台各自的**起始归属**与 Node 登记（基线先于清零生成，清零后无法再读）；前置检查的 crontab/timer 为空 |
| **P1a 从零部署** | 将二进制落到 `/root/.nodeferry/bin/nodeferry`（`cp` + `chmod +x`）→ `hub init --kubeconfig ~/.kube/maas.yaml --kubeconfig ~/.kube/mlops.yaml --listen <节点可达 IP>`（首次必须给 `--listen`；`run.sh` 会自动推一个并打印）→ `nodes --discover --in <集群> --plain`（两台集群各发现一次、合并去重）→ `agent install --from-file f` | 退 0；`listen.address` 是节点可达的真实 IP；5 台四个键值行齐全（`machineId/installed/enrolled/unit`）；**5 台心跳在线**（“全在线”的定义见 §3，轮询等待，不是读一次）；名单一次性登记、hub 只重启一次 |
| **P1b 装上一发布版** | 上一版二进制落到 `/root/.nodeferry/bin/nodeferry` → `hub init --kubeconfig ~/.kube/maas.yaml --kubeconfig ~/.kube/mlops.yaml --listen <节点可达 IP>` → 装机候选同上（两台集群各发现一次）→ `agent install --from-file f` | 同上；另记 `version`（确认起点确实是上一版）；注：0.7.11 及更早的 `hub init` 不传 `--listen` 会报 `apiserver address "" has no hostname`（推导路径的缺陷，已随该路径整体删除），那时必须显式给 `--listen` |
| **P2 升级（默认路径）** | 待测版落到 `/root/.nodeferry/bin/nodeferry`（旧版留 `.bak`）→ `hub init --kubeconfig ~/.kube/maas.yaml --kubeconfig ~/.kube/mlops.yaml`（升级不必再给 `--listen`：配置里已有就沿用；换二进制 + 重启 hub）→ 观察"最低支持版本"门禁 → `agent upgrade --in maas` / `--in mlops`（该集群里没机器就按"无机器"记，不算失败）→ `status` 全绿 → 收回 `minAgentVersion: ""` 再重启 hub | 升级期间不丢在线视图、不重发凭据、不重写 `agent.yaml`；节点二进制换新且内容一致时不动；旧版留 `.bak`；升级完 `status` 里 5 台都报新版本；`agent doctor` 每台 FAIL 0；门禁行为与[运行手册 §0.1](../runbook.md) 写的一致 |
| **P3 视图与只读** | `status`、`nodes`、`nodes --why`、`nodes --in maas`、`--movable`、`--plain`、`--discover`、`--report`；逐台核**归属可读**（kubelet CA 指纹 == 集群登记的那一枚，命令见下） | 目标机器一台不缺、心跳新鲜；归属与 `kubectl get no` 逐台一致；`--report` JSON 过结构断言；点查不存在的名字退 1（不是 0） |
| **P4 单动作下发** | `hub dispatch --node <一台> --action facts\|prep`；重复下发同一批次；`--action` 与 `--actions` 混用等用法错（`verify` 是"住进目标集群了吗"的验收动作，放在 P5 搬完之后跑） | 受理→成功；幂等回放不重复动手；用法错退 2；`facts` 回执里的身份能把归属刷成节点现状 |
| **P5 完整迁移** | `move --to mlops --node <一台>`（跟进度）→ 逐台；再 `--detach` 一次（**等它跑完再发下一条**：hub 一次只允许一个批次）、`--concurrency 2` 一次；搬完补一次 `hub dispatch --action verify`；两个方向各跑；带业务负载的节点先用默认路径判跳过，再加 `--allow-workloads` 判放行 | 六动作顺序正确；搬完 `nodes`/`status` **立刻**跟到新集群（带业务负载而被门禁跳过的节点，留在源集群、状态里有"workload pod"跳过原因，判过）；`--allow-workloads` 放行后该台搬到目标集群（判过）；目标集群 Node Ready、代理指向正确；源集群旧登记被清（`source-registration-pruned` 自动判） |
| **P6 护栏与失败面** | 冷却期内再搬（期望退 3 + 逐台理由）；缺 `--from` 的推断路径；源集群无登记的"归属存疑"；`--force-cooling`；清单里写不存在的名字；同机并发冲突 | 退出码与理由逐条对上[契约](../contracts/contract-cli-errors.md)；`nodes` 说"能搬"而 `move` 拒绝的组合**不得出现**（两边同判） |
| **P7 恢复演练** | `service restart`（hub）；`service restart --node <一台>`；节点上 `kill` agent 进程；节点重启一次；`agent recover`（带外收尾，含 `--dry-run`）；hub 停机窗口内提交一次批次；**窗口内中断 cutover（人工项，见下）** | 视图靠重连恢复、批次可重提交；`ReportState` 补报进度；`recover` 只向前、不替 hub 决定；**正常搬运**后源集群旧登记被删（`kubectl` 里看不到它、hub 日志有「删掉源集群里的旧登记」）；重连退避有上界。**窗口内断连的补删**：F-4 已实现（agent 重连补报 `cutover` 成功时 hub 补删源集群旧登记）；本轮不造窗口内断连现场，仍记为"仅记录"，不作为判据 |
| **P8 生命周期子命令** | `agent doctor --from-file f`；`service status\|logs --node`、`--in maas`；`agent upgrade --in maas`（已是最新）；`agent uninstall --node <一台>`（含 `--keep-registry`）；重新 `agent install` | doctor 只读且"没装"退 1；`restart` 轮询到 active 才算成功；升级/重装幂等；uninstall 清干净并（默认）撤预登记；重装后回到在线 |
| **P9 版本专项** | 见 §5（按版本列出的回归判据），每轮把当轮修复的判据补进来 | 逐条见 §5 |
| **P10 复位与结论** | **不再搬回起始归属**（决定：验收结束时节点停在最后一次搬运之后的集群，不做复位搬运）；`nodes`/`status`/`kubectl` 三方复核当前归属一致；脚本生成 `REPORT.md` 简报 | 三方（hub 视图、kubectl、`nodes --why` 的归属）逐台一致；简报每项一行，失败项附一句原因；`baseline.tsv` 仅作留痕，不作为验收判据 |

**窗口内中断 cutover（已知不自动化，仅记录）**：在 cutover 中途打断 hub 需要人在跟前盯着制造半途状态，本流程不做，简报里标 `仅记录`。这是已知边界，不是缺陷；对应的 F-4（孤儿补删）已实现，但仍不造现场，只记录。

**归属可读的人工核对命令**（与 `run.sh` 的 `ca_fingerprint_want` / 归属核对同一口径）：

```sh
# 节点侧：kubelet 用的集群 CA 公钥指纹（clientCAFile 缺省时回落 ca.crt）
p=$(grep -m1 clientCAFile /etc/kubernetes/kubelet-config.yaml | sed 's/.*clientCAFile:[[:space:]]*//' | tr -d '"')
[ -n "$p" ] || p=/etc/kubernetes/ssl/ca.crt
openssl x509 -in "$p" -noout -pubkey | openssl pkey -pubin -outform der | sha256sum | cut -d' ' -f1
# 执行机侧：hub 配置里这套集群登记的 caFingerprint（同一口径）
grep -n caFingerprint /root/.nodeferry/nodeferry.yaml
```

两个数必须一致。两边对不上或节点读不到 CA 文件，该台记为"归属不可读"——它不得计入"全在线/可搬"。

## 5. 版本专项（按版本累加，长期重跑）

### 5.1 归属快照不再停在搬之前（0.7.6）

现场现象：`move` 成功后 `status`/`nodes` 仍显示旧集群、且"可迁移=是"。下列判据每轮都要重跑，作为"归属视图会不会再次过期"的回归点：

| # | 动作 | 判据 |
| --- | --- | --- |
| 1 | 搬完一台，**不重启 hub、不让 agent 重连** | `status`/`nodes` 立即显示新集群；`nodes <名字> --why` 的"摘要采集于"是刚才那一刻 |
| 2 | 紧接着 `nodes --movable` 与 `move` | 两边都说"不行"且理由一致（Node 年龄 < 冷却期） |
| 3 | 把一台的 `cutover` 卡在半路（窗口内中断） | 归属显示 `搬家中`/未知，**不是**旧集群；身份仍被重新声明 |
| 4 | `hub dispatch --action facts` 手动刷新 | 归属变成节点现状；再灌一份更旧的摘要不会把它拉回去 |
| 5 | `agent upgrade` 之后看 `nodes <名字> --why` 的"摘要采集于" | 升级本身不改写归属，时刻不倒流（默认表不展示采集时刻，需 `--why` 核对） |

### 5.2 `agent install` 清单含执行机自己（0.7.7）

现场现象：`agent install --from-file` 的清单里含执行机自己时，走进程内 hub 签发入网凭据，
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
反向证据：注册名 = IP 时整轮搬运动作在 hub 日志里**一条清理记录都没有**；
把环境改成按 `cn-…` 注册之后，同一条路径当场删掉两侧的旧登记（日志原话"删掉源集群里的旧登记"）。判据：

| # | 动作 | 判据 |
| --- | --- | --- |
| 1 | 装机清单（`candidates-as-node-names` 之后） | 条目就是集群里的 node 名，且执行机解析得了（`candidates-resolvable`）；否则注册名会退回成地址 |
| 2 | 搬运之后（P5/P9 尾部的 `source-registration-pruned`，自动判） | 集群 API 里查不到那台机器在**源**集群里的 Node 对象；有残留即红（把 F-1 的现场表现变成可见判据，不再靠人） |
| 3 | 反方向演练（`--force-cooling` 搬回来） | 目标集群里同名登记先退 `Ready`（搬走后 ~40 秒内它还是 `Ready`）；否则 join 必被 kubeadm 拒 |

### 5.4 GPU 风险告知（0.8.x）

`move --report` 的逐台报告新增 `warnings` 字段。判据：

| # | 动作 | 判据 |
| --- | --- | --- |
| 1 | 在 GPU 节点上搬一台并读 `move --report` | 若现场有风险（宿主无 `nvidia-smi`、`/run/nvidia/nvidia-driver.state` 存在、有 MIG、目标集群无 GPU 供给方），`nodes[].warnings` 必须出现对应条目 |
| 2 | 非 GPU 节点 | `warnings` 为空（普通节点属正常） |
| 3 | 目标集群无 GPU 供给方 | `warnings` 必须含 "no GPU provider DaemonSet" |

本轮环境没有 GPU 节点时，`p5/gpu-warnings` 记"仅记录"，不计入通过；GPU 环境验收单独一轮，按本条逐项判。

## 6. 升级路径的两条纪律

- **hub 先行、agent 随后**：新 hub 的"最低支持版本"默认是它自己。所以先落新 hub、必要时临时把
  `minAgentVersion` 压到旧 agent 版本（否则节点一上线就被拒，视图里会"全空"），升完再收回成
  "跟随 hub"——收回是**人的决定**，不是升级的副作用（[运行手册 §0.1](../runbook.md)）。
- **回滚靠 `.bak`，不靠重装**：升级时旧二进制会留在 `.bak`（产品行为，`hub init` / `agent upgrade` 同一约定）；回滚 = 换回旧二进制 + 重启对应
  服务，凭据与名单不动。注意：P0 清零会删掉整个 `.nodeferry`，所以回滚只能在同一轮 P2 之内做。回滚 hub 时必须**同时**把已升级的 agent 降回旧版，否则旧 hub 会按"agent 高于 hub"拒绝全部连接（hub 日志原文：`先升 hub 再升 agent`）。手册目前没有 agent 降级命令，因此回滚暂不作为可执行判据。

## 附：脚本

采集壳 `tools/acceptance/run.sh` 的用法、目录布局与常用命令见 [tools/acceptance/README.md](../../tools/acceptance/README.md)。
