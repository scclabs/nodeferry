# 全流程验收记录 2026-11-16

- 被测产物：`nodeferry 0.7.7`（commit `5b497b1`，`linux/amd64`，`sha256 8b60d6b4…`）
- 路径：**升级（默认）**——上一发布版 `0.7.6`（`8efc116`，与 tag `v0.7.6` 只差文档）→ 待测版 `0.7.7`
- 证据目录：`/root/nodeferry-accept/20261116T0450-v0.7.7`（真址对照见执行机 `~/.nodeferry/cs/PLACEHOLDERS.md`）
- 环境：执行机 1 台（`mn-192-168-3-21`）、目标节点 **4 台**（`cn-192-168-3-50/52/53/54`）、集群 `maas`/`mlops`
- 结论：**129 步，不过 0，未判定（人工）14，退出码 0**；末态 4 台全部回到 P0 基线的 `maas`
- 说明：被测二进制构建自 `5b497b1`（tag `v0.7.7`）；其后的提交只动验收壳与文档，产品代码未变。
- **定稿轮**：`20261116T0945-v0.7.7`（全流程升级路径）**134 步，0 不过，13 未判定**，末态 4 台逐行对齐基线——环境按集群 node 名注册之后跑的（见下文"复跑"）。

| 阶段 | 结论 | 证据文件 | 备注（原话抄录） |
| --- | --- | --- | --- |
| P0 清零与基线 | 过 | `p0-*.out` / `baseline.tsv` | 执行机 hub+本机 agent 停用删单元、`~/.nodeferry` 挪成 `.bak-<run-id>`；4 台节点服务与目录都清干净；基线 4 台都在 `maas` |
| P1b 装上一发布版 | 过 | `p1-prev-*agent-install-attempt-*.err` | `attempt-1..4` 退 2（`panic: runtime error: invalid memory address or nil pointer dereference`），`attempt-5` 退 0 → `agent-install-converged` |
| P2 升级（默认路径） | 过 | `p2-*.out` | 换二进制留 `.bak`；新 hub 日志有"最低支持版本"门禁；临时压低门禁 → `agent upgrade --in maas` → 4 台都报 `0.7.7` → 收回成 `""` 跟随 hub；`doctor` 每台 FAIL 0 |
| P3 视图与只读 | 过 | `p3-*.out` | `4 台目标机器的 kubelet CA 与各自集群登记一致（归属读得出来）`；归属与 `kubectl get no` 逐台一致；点查不存在的名字退 1 |
| P4 单动作下发 | 过 | `p4-*.out` | `facts` / `prep` 各一次受理→成功；用法错退 2、目标不存在退 3；`verify` 挪到 P5 搬完之后（见发现 4） |
| P5 完整迁移 | 过 | `p5-move-*.json` | 逐台、`--detach`、`--concurrency 2` 三条都成；搬完 `nodes` **立刻**跟到 `mlops`；目标集群 Node 登记齐、`--report` 过结构断言 |
| P9 专项 | 过 | `p9-*.out` | 反方向 `mlops→maas` 成功、不重启 hub 归属就跟到 `maas`；`facts` 刷新后归属仍是 `maas`（不倒流）；冷却判据本轮如实记"没得验"（见发现 5） |
| P6 护栏与失败面 | 过 | `p6-*.out` | `未执行：192.168.3.50 … 在源集群的 Node 年龄 45m59s < 冷却期 2h0m0s`（退 3）；`--force-cooling` 放行；缺 `--from` 的推断路径成立 |
| P7 恢复演练 | 过 | `p7-*.out` | hub 重启、节点上 `restart`、`kill` agent 后视图都靠重连回来；停机窗口内提交退 4；`agent recover --dry-run` 只打印不落地 |
| P8 生命周期子命令 | 过 | `p8-*.out` | `doctor`（含 `--report`）退 0；`uninstall --keep-registry` → 视图少一台 → `install` 装回且一次成功；升级幂等 |
| P10 复位与结论 | 过 | `p10-*.out` | `192.168.3.50/52/53/54：已在 maas，无需搬回`；`nodes`/`status`/`kubectl` 三方复核一致 |

## 本轮发现

### 1. 产品缺陷：本机签发入网凭据时进程崩（已在 0.7.7 修掉）

- **现象**：`agent install --from-file` 的清单里含执行机自己时，走进程内 hub 签发凭据，签发成功那一刻 SIGSEGV，退出码 2（`panic: runtime error: invalid memory address or nil pointer dereference`）。
- **判据**：装机命令在同机上重复执行会**收敛**（每跑一次至少往前推一台）；0.7.7 上一条命令就得装完，且 `err` 里不许出现 `panic:`。
- **处置**：`hub.New` 里把带类型的 nil `*slog.Logger` 归一到 discard 日志器（`internal/hub/server.go` 的 `normalizeLog`），`lifecycle.LocalHub` 的 `Log` 缺省也补上默认日志器；回归用例 `TestNormalizeLogTreatsTypedNilAsDiscard` / `TestLocalHubEnsureTokenWithNilLog`（把两层修复都回退，用例即 panic）。
- **复验产物**：`p1-prev/agent-install-attempt-1..4` 退 2 → `attempt-5` 退 0（0.7.6 作为升级起点时的收敛证据）；同一天 0.7.7 的 `p8/reinstall` 一次退 0。

### 2. F-1（环境侧修法已验；产品侧可选改进）：注册名与集群里的 Node 名不一致时，"清同名 Node 对象"静默跳过

- **现象**：本轮注册名是 IP（`nodes --discover --plain` 给的就是 IP），集群里的 Node 叫 `cn-192-168-3-5x`。搬走之后源集群的同名墓碑没被删；把机器搬回去时 `kubeadm join` 以
  `error: error execution phase kubelet-start: a Node with name "cn-192-168-3-54" and status "Ready" already exists in the cluster.` 失败（退 1），机器停在"搬家中/身份不齐"。
- **判据**：产品的同名清理（`internal/hub/nodeprune.go`）按**视图名**去找对象（`pruneNodeName` = `d.Node.Name`），找不到就静默 return；而已知"这条对象是不是这台机器的旧登记"的判据（`status.nodeInfo.machineID`）本来就在手上——**能判就得做**。
- **反向证据**：run 0450 整轮的搬运动作在 hub 日志里**一条清理记录都没有**（四条静默跳过），`mlops` 里因此留下 3 条 `NotReady` 墓碑。
- **处置**：环境侧修法——装机清单写上**集群里的 node 名**（执行机 `/etc/hosts` 或 DNS 能解析 `cn-…`），注册名与集群对象就对上了。验收壳已经把这件事固化：`candidates-as-node-names`（把 `--discover --plain` 给的 IP 换成集群 node 名）+ `candidates-resolvable`（执行机解析不了就早停）；`p5` / `p9` 尾部新增自动判据 `source-registration-pruned`（源集群里查不到那台机器才算过）。产品侧仍建议补一条"找不到对象"的日志或按 machineID 兜底——静默跳过让这条因果链只能靠人翻日志。
- **复验产物（同日 09:11，环境改成按 `cn-…` 注册之后）**：同一条路径当场生效——hub 日志两条原话
  `cluster=maas node=cn-192-168-3-54 msg=删掉源集群里的旧登记（这台机器已经跨过不可逆点，那条对象从此只是墓碑）`、
  `cluster=mlops node=cn-192-168-3-54 msg=删掉目标集群里的同名旧登记（这台机器自己的，身份已被 cutover 抹掉）`；
  `p9/source-registration-pruned` **退 0 通过**；`p3/enroll-name-vs-node-name` 的差异消失（注册名 = `cn-…`）。
  同日全流程复跑（`20261116T0920`）里，每条搬运动作都有这两条清理记录（09:19–09:22 共 8 条），而 run 0450 里是 0 条。

### 3. F-2 演练设计：搬走后 ~40 秒内那条同名墓碑仍是 `Ready`

- **现象**：`--force-cooling` 的反方向搬运紧跟 P5 时，目标集群里的旧登记还没退 `Ready`（node-monitor grace period 内），kubeadm 直接拒 join。
- **判据**：反方向演练的前提是"目标集群里没有同名且 `Ready` 的登记"；正常搬运有 2h 冷却期挡着，只有演练会撞上。
- **处置**：验收壳加前置 `p9/target-registration-settled`（轮询到那条登记不再是 `Ready` 才搬），**不改产品行为**。
- **复验产物**：本轮 `p9/target-registration-settled` → `p9/move-and-check` 退 0。

### 4. 演练侧的四个坑（都在壳里修掉，产品无关）

- `move --detach` 之后必须**等批次跑完**再发下一条（hub 一次只允许一个批次；不等会被"已有批次在运行"整批拒绝）。
- 重启 hub 之前必须等批次跑完（批次运行态不落盘，重启即丢，半途的机器会被留在"搬家中"）。
- `hub dispatch --action verify` 是"这台住进目标集群了吗"的验收动作，机器还在源集群时必然不过 → 挪到 P5 搬完之后。
- P9 的搬运方向要按**当前**归属定，不按 P0 基线（P5 把源集群搬空后，按基线挑出来的机器其实已经在对面了）。

### 5. 冷却判据要有证据才判

冷却读的是**源集群里那条登记的创建时间**：反方向演练刚把机器搬回去时，那条旧登记的创建时间是老的（产品没删它，见 F-1），于是"冷却"这条判据在本轮**不存在**。壳按 `nodes --why` 里有没有"冷却期"决定验不验，没有就如实记"没得验"（冷却判据由 P6 用刚搬进新集群的机器验，本轮 P6 退 3 通过）。

**F-1 修好之后这条也自动变得可验**：同日 09:11 复跑 P9，源集群里那条刚建出来的登记成了冷却判据的证据，`p9/cooldown-blocks-move` **退 3 通过**（"192.168.3.54 在源集群的 Node 年龄 1m2s < 冷却期 2h0m0s"）。这条"按有没有证据走"的写法仍然保留：判据存在就判，不存在就如实说没得验。

### 6. F-4 产品缺口（**未实现**）：断连对账不会补删源集群的孤儿登记

- **现象**：hub 重启两次、agent 补报之后，源集群 `mlops` 里仍留着 `cn-192-168-3-50/52/54` 三条 `NotReady` 孤儿（那几台早已搬回 `maas`）。
- **判据**：契约写的是"hub 崩在窗口内时，agent 照常走完 `cutover`，hub 重连后按 agent 上报的进度**补删**"（[动作契约](contract-actions.md) §2.3、[身份契约](contract-identity-protocol.md) §184）。代码里 `pruneSourceNodeAfterCutover` 只有**一个**调用点——常驻批次流水线里 `cutover` 成功之后（`internal/hub/run.go:234`）；断连对账 `internal/hub/reconcile.go` 只对账批次进度，没有删集群侧记录的路径，而 `internal/hub/session.go:36` 自己写着"按它对账（**补删孤儿记录等**）属于**切片2**"。
- **处置**：本轮如实记（`p7/disconnect-reconcile` 标未判定，并按证据写明"不达成"）；产品侧要么补这条路径，要么把两处契约改成"人工清 + `nodeferry nodes --why` 判'已死且确属本机'"。
- **复验产物**：`kubectl --kubeconfig ~/.kube/mlops.yaml get no`（3 条 `NotReady` 孤儿）；代码引用 `internal/hub/run.go:234`、`internal/hub/session.go:36`。

## 复跑（同日，环境按集群 node 名注册之后）

**壳改了四处**（都是判据/前置的写法，产品代码没动）：

| 改动 | 为什么 |
| --- | --- |
| 装机清单统一换成集群里的 node 名（`candidates-as-node-names`）+ 执行机解析检查（`candidates-resolvable`） | 注册名就是 hub 找集群侧对象的钥匙；`--discover --plain` 给的 IP 直接装机，注册名就会与集群里的 `cn-…` 对不上（F-1） |
| P5/P9 尾部新增 `source-registration-pruned`（自动判） | 把"源集群旧登记有没有被清"从人工核对变成常规判据 |
| P5 的判定只看**真搬过去了**的机器（"现在在目标集群里的"） | 冷却/就绪核对会把个别机器留在源集群；拿"打算搬的清单"去核会误报（本轮 54 就被整台跳过） |
| P5 的搬运一律带 `--force-cooling` | 验收要能连着跑：上一轮刚把机器搬回源集群，下一轮必然落在 2h 冷却期内。冷却"该拦就拦"由 P6 用刚搬进新集群的机器验 |

**两轮结果**：

| 轮次 | 范围 | 结果 | 说明 |
| --- | --- | --- | --- |
| `20261116T0920-v0.7.7` | 全流程（升级路径） | 134 步，**1 不过**，13 未判定 | 唯一的不过 `p5/source-registration-pruned` 是**壳自己的误报**（把冷却跳过的 54 也算进了"该清干净"的清单），已修 |
| `20261116T0935-v0.7.7` | 专项 P3+P5+P9+P10 | 40 步，**0 不过**，4 未判定 | 修好之后：`p3/enroll-name-vs-node-name` 报"逐台一致"、P5/P9 的 `source-registration-pruned` 都过、`p9/cooldown-blocks-move` 退 3 过、P10 把 50/52/53 从 `mlops` 搬回 `maas` |
| `20261116T0945-v0.7.7` | **全流程（升级路径，定稿轮）** | **134 步，0 不过，13 未判定** | 从零清零 → 装 0.7.6 → 升 0.7.7 → 视图/单动作/完整迁移/身份/护栏/恢复/生命周期 → 复位；`p1-prev/candidates-as-node-names` 与 `candidates-resolvable` 过、P5 与 P9 的 `source-registration-pruned` 都过、`cooldown-blocks-move` 退 3 过、P10 把 53 从 `mlops` 搬回 `maas`、末态 4 台逐行对齐基线 |

**现象对照（同一套环境、同一个二进制，只差注册名）**：

| | run 0450（注册名 = IP） | run 0920（注册名 = `cn-…`） |
| --- | --- | --- |
| `nodes` 第一列 | `192.168.3.50` | `cn-192-168-3-50` |
| 搬运动作里的清理日志 | **0 条**（四条全静默跳过） | 每条搬运动作两条（源 + 目标），09:19–09:22 共 8 条 |
| `mlops` 里的残留 | 3 条 `NotReady` 墓碑越积越多 | 清空（只剩 `mn-*`） |
| 反方向搬运 | 会被 kubeadm 的 `already exists` 拒 | 干净通过 |

结论：**F-1 的机制确认**——hub 用的是注册名；注册名与集群 Node 名一致时，两侧旧登记都被当场清掉。
累积的 3 条墓碑（`cn-192-168-3-50/52/54`）在名字对上之后被清掉了，`kubectl --kubeconfig ~/.kube/mlops.yaml get no` 现在只剩 `mn-*`。

## 现场条件（不进 `--nodes` 的那台）

`cn-192-168-3-51` 在验收途中被**外部**重置：kubelet 于 18:01:34 UTC 被停、`/etc/kubernetes/ssl/` 被清空、CA 文件没了（指纹算出 `e3b0c442…` = 空输入），集群里那条 Node 变成 `Ready=Unknown`。hub 的行为是对的——它把这台记成**未接入**（归属读不出来）。验收壳因此加了 `p3/attribution-readable`（kubelet 的 CA 指纹必须等于它所在集群登记的那一枚）并把"全在线"判据从"在线台数 ≥ 目标台数"改成"**目标机器一台不缺**"，这台机器本轮不进 `--nodes`。

## 未判定清单（要人看，共 14 条）

`p0/old-mechanisms`、`p2/agent-upgrade-b`（`mlops` 里本轮没有机器）、`p2/raise-is-a-decision`、`p2/rollback-drill`、`p3/enroll-name-vs-node-name`（见 F-1）、`p9/cooldown-blocks-move`（见发现 5）、`p9/cutover-interrupted`、`p9/upgrade-keeps-identity`、`p6/exit-codes-vs-contract`、`p6/nodes-vs-move-same-judgment`、`p7/recover-forward-only`、`p7/disconnect-reconcile`、`p8/uninstall-removes-registry`、`p10/record`（本文就是它）。

## 复验与后续

- 本轮壳的改动：`tools/acceptance/run.sh`（全在线判据、归属可读、等批次、verify 移位、P9 方向与前置、P10 带外收尾兜底）。
- 真址与逐条输出都在执行机证据目录里；本记录只抄原话，不改判据。
- 待办：F-1 的**环境侧**已办（装机清单写集群 node 名，执行机能解析）并固化进壳；产品侧仍建议给"找不到对象"补一条日志，或按 machineID 兜底（静默跳过让因果链只能靠人翻日志）。
- 运行手册已补"注册名要用集群里的 node 名"这条前置（见[方案 §1](../acceptance-full-flow.md)）。
