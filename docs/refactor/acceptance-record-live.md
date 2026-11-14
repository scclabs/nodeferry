# 真机验收记录（hub + agent，无 SSH）

> **用途**：按 [agent-acceptance-runbook.md](agent-acceptance-runbook.md) 在真机上逐条跑判据，把**原始输出**
> 留成可复核的证据。本文件只记**已经跑过的**段落与结果，没跑的一律标"未跑"——不做推测性记录。
>
> **现场（按项目约定写成占位）**：执行机 `exec-01`（`192.0.2.10`，同时是集群 A 的控制面之一），
> 节点 `cn-a1`…`cn-a5`（`192.0.2.51`…`192.0.2.55`）；集群 A = `maas`（控制面 `192.0.2.10-12`），
> 集群 B = `mlops`（控制面 `192.0.2.20-22`）。真实地址不写进仓库：占位与真实地址的对照表放在
> 执行机的 `/root/.nodeferry/cs/PLACEHOLDERS.md`，原始输出（含真实地址）也都在该目录下，
> 文件名在下面每节标出。
>
> **被测产物**：`nodeferry 0.6.1`，`linux/amd64`。本节记录覆盖从 `commit 3926004`（首次上机）
> 到 `cd39cca`（当时最后一处真机缺陷修复）之间的每一次改动——**每修一处都重新构建、替换执行机与
> 五台节点上的 `cs/nodeferry`，再重跑对应段落**；那一轮全队只读验收的产物是 `commit cd39cca`。
> 此后又追加了两轮真机验收（§13 的发现 1/4/5：清同名 Node 与 CSR、冷却判据区分"没有登记"与"读失败"、
> 目标集群 CA 自愈），产物依次是 `88c177f` / `da981d6` / `9826dd7`——**机器上现在跑的就是 `9826dd7`**；
> 本节新增的段落都按同样的方式重跑并留证（`cs/evidence-14-*`、`cs/evidence-15-*`）。
> 验收用二进制放在 `/root/.nodeferry/cs/nodeferry`，**不覆盖**仓库构建产物目录下的旧文件。

## 0. 环境与前置（2026-11-14）

| 步骤 | 命令 | 结果 | 证据 |
| --- | --- | --- | --- |
| 0.0a | `hub token issue --machine-id <id>` | 退出码 0；凭据落到 `~/.nodeferry/enroll-tokens/<id>.yaml`（0600，含 `hub` / `token` / `caCert`） | 提交面 stdout |
| 0.0b | `hub serve` | 常驻；日志三行：提交面已监听（socket 0600）、入网网段门禁已开启、`listen=192.0.2.10:27443` | `cs/hub.log` |
| 0.1 | `agent run --once`（五台） | 退出码 0；节点日志：`本地没有可用身份，开始首次入网` → `首次入网完成`；hub 日志：`已签发 agent 客户端证书` → `agent 已连接` | 节点 stdout + `cs/hub.log` |
| 0.2 | `agent recover --dry-run` | 退出码 0；输出"没有可收尾的东西…剩余未完成动作：0"，并明说"进度账未被写入" | 节点 stdout |
| 0.3 | `status` | 五台在线、心跳新鲜（≤15s）；提交面可达 | `cs/evidence-status-online.txt` |
| 0.4 | `ls -l ~/.nodeferry/state` | `actions.jsonl` 存在、0600，目录 0700；入网后 `pki/` 里有 `agent.crt`(0644) / `agent.key`(0600) / `hub-ca.crt`（信任锚，取自 token 文件） | 节点 stdout |
| 0.5 | 定时摆渡 | 执行机上旧的 crontab 定时任务在本窗口**全部注释掉**、旧的 `nodeferry` 守护进程停掉：两套机制不同时对同一批机器动手 | `crontab -l` |

**0.2 的顺序有意义**：带外收尾是"hub 不可达"时唯一的自愈路径，趁一切正常时先确认它敲得出来。

**本窗口用到的五台节点**：`cn-a1` / `cn-a2` 全程留在 `maas`（只做只读验收与对照）；
`cn-a3` / `cn-a4` / `cn-a5` 是被搬的机器，从 `mlops` 搬到 `maas` 各跑一遍完整流水线
（其中 `cn-a5` 中途被用来做 §9 的带外演练，演练后重新搬回并复验）。

### 0.1 真机与 [runbook](agent-acceptance-runbook.md) 不一致的地方（跑出来的）

| 位置 | runbook 写的 | 真机上实际是 | 处置 |
| --- | --- | --- | --- |
| §0.4 systemd 示例 | `ExecStart` 只给可执行文件与参数 | agent 要读 `~/.nodeferry/*.yaml`，systemd 默认 `HOME` 不是 root 的家目录，凭据全找不到 | 示例补 `Environment=HOME=/root`（已改 [runbook](../runbook.md) §0.4） |
| §1 前置 | 假设 `kubectl` 的 current context 就是目标集群 | 执行机的 current context 是另一个集群，`config init` 会把错的那个登记进去 | runbook 加"先 `kubectl config use-context`"这一步 |
| §2.4 prep 判据 | 只说"containerd 重新起来" | `prep` 写运行时配置时 containerd 会被停一下再起；用 `systemctl is-active` 单次采样会抓到 `activating` | runbook 改成"等 containerd 回到 active 再判" |
| §2.4 `timedatectl` | 期望 `Applied` | `timedatectl set-ntp true` 幂等重放时也回 `Applied`（无法区分"改过"与"本来就对"） | runbook 注明这条判据只能看"最终是 true"，不能当"改了什么" |
| §3.4 cutover 裁剪 | 期望窗口动作原样下发 | 节点已是目标集群成员时决策拍会裁掉 `cutover`（只留 `join` 收尾） | runbook 补"裁剪是正常行为，逐台看 `决策拍` 那行" |
| §6 reset 之后 | 未提 | `reset` 不动**目标集群**里的 Node 对象：同名 `Ready` 对象还在时，`kubeadm join` 会以 `a Node with name … already exists` 失败 | runbook 补"reset 后按需 `kubectl delete node`"，并见 §0.1 与 §13 |

## 1. `facts`（只读）

下发方式：`hub dispatch --node cn-a1 --action facts --from maas --to mlops --wait`。
结果：批次受理 1 台、动作 `facts=成功`，退出码 0（证据 `cs/evidence-facts-cn-a1.json`、`cs/evidence-status-online.txt`）。
原始结果从节点进度账（`state/actions.jsonl` 的 `result`，protobuf）解出 protojson 存成
`cs/evidence-facts-cn-a1.json`。

判据逐条对照（左侧 = 下发结果，右侧 = 节点现场命令的原始输出）：

| 字段 | facts 的取值 | 节点现场 | 结论 |
| --- | --- | --- | --- |
| `host` / `hostname` | `cn-a1` | `hostname` → `cn-a1` | 一致 |
| `kubeletState` | `active` | `systemctl is-active kubelet` → `active` | 一致 |
| `containerdActive` | `true` | `systemctl is-active containerd` → `active` | 一致 |
| `kubeletVersion` | `v1.36.4` | `kubelet --version` → `Kubernetes v1.36.4` | 一致（且在支持区间内） |
| `containerdVersion` | `v2.3.5` | `containerd --version` → `…/v2 v2.3.5 …` | 一致（≥ 2.0.0） |
| `runcVersion` | `1.4.3` | `runc --version` → `runc version 1.4.3` | 一致 |
| `diskFreeMb` | `252893` | `df -Pm /` 的 avail 列 → `252893` | 一致（逐字相同） |
| `stagingMb` | `-1` | `ls -d <toolsDir>/staging` → 不存在 | 一致：**量不到是 -1，不是 0** |
| `registryMirror` | `true` | `grep config_path /etc/containerd/config.toml` → `/etc/containerd/certs.d`；该目录下每个被引用的前缀（含 sandbox 镜像所在的镜像站）都有 `hosts.toml` | 一致 |
| `caFingerprint` | `cfb35f3c…` | 注册表里集群 A 的 `caFingerprint` | 一致（身份判据成立） |
| `proxyUpstreams` | 集群 A 的三台控制面 | 现场 nginx 配置 | 一致（说明它现在确实在集群 A 里） |
| `kubeletServer` | `https://localhost:6443` | kubespray worker 惯例 | 一致 |
| `clientCertCn` / `certDaysLeft` | `system:node:cn-a1` / `362` | 节点证书 | 一致 |
| `env.cgroupVersion` / `nftOk` / `hostResolvable` | `cgroup2fs` / `true` / `true` | `stat -fc %T /sys/fs/cgroup`、`nft --version`、`getent hosts` | 一致 |
| `env.sysctl`（10 项） | 与期望值全等 | `sysctl -n <key>` 逐项 | 一致 |
| CNI 插件 | `cilium-cni`/`portmap`/`host-local`/`loopback`/`bridge` 齐 | `/opt/cni/bin` 逐个 `test -x` | 一致 |
| `joinSpecPresent` | `false`（干净节点）/ `true`（窗口内） | `<toolsDir>/join-spec.json` 在不在 | 一致（新增事实，见 §2 第 1 条） |

## 2. 由真机跑发现的缺陷（全部已修，每条都有守卫）

这是本轮真机验收**最有价值的产出**：本地 `make ci` 全绿、单测覆盖了行为，但下面这些
判据在本地要么不存在、要么是假的（假节点把只有真机才有的时序/残留/集群状态都抹掉了）。

| # | 症状（真机原话） | 根因 | 修 |
| --- | --- | --- | --- |
| 1 | 节点已 join、kubelet active，节点上却还留着明文 bootstrap token 文件 | 决策拍把 `join` 裁掉（`PathVerifyOnly`），而删凭据只有 `join` 会做：**没有任何一步会去删它** | 新增事实 `joinSpecPresent`：verify-only 且本地还有凭据 → `NextAction=join` 只做收尾（`5e440ff`） |
| 2 | `verify` 报 `kubelet-server` 不通过，现场却完全正常 | 期望值 `localhost:6443` 与实测 `https://localhost:6443` 逐字比较 | 两侧都过 `joinEndpoint` 归一（`80242ec`） |
| 3 | 8 项检查里 `kubelet-server` = false，批次仍报"全部成功"、退出码 0 | hub 不看 `VerifyResult`，节点说"验收未通过"没人听 | `DispatchTask` 判验收结论：false → 该台失败 + 原因（`80242ec`） |
| 4 | `join` 报"没收到过 cutover 下发的凭据…无法 join"，而节点代理明明指向目标 | `Locate` 由"代理指向目标"推出窗口开过，而凭据其实已被删；`joinArgs` 又只看**批次级**有没有 cutover | `Locate` 无凭据时给 `cutover`；`joinArgs` 改成**逐台**按决策拍补发凭据（`2c197b6`） |
| 5 | 报告 JSON 里成功动作的 `reason` 是 proto 原始字节、`updatedAt` 是 `0001-01-01T08:05:43+08:05` | `DispatchTask` 的返回值没命名，`defer res.Finished = …` 是死代码（零值 `time.Time` 的 Unix 秒被当有效时间格式化） | 命名返回值 + `unixRFC3339(sec<=0)` 空串 + 只在失败时带原因（`2c197b6`） |
| 6 | 同一秒里 `join` 完就 `verify`，`api-healthz` 报 curl exit 7（一分钟后再测就 ok） | 刚起 kubelet 时 6443 还没 listen，检查只有一次机会 | healthz 变成有界等待（30s / 2s），并把这个预算报进证据（`1a213f4`） |
| 7 | 一次 `kubeadm join` 失败后，重试连 preflight 都过不去：`FileAvailable--etc-kubernetes-bootstrap-kubelet.conf already exists` | kubeadm **只在成功时**删自己写的 `/etc/kubernetes/bootstrap-kubelet.conf`；失败留下它——既是又一份明文 token，又挡住重试 | `join` 跑 kubeadm 前与收尾时各清一次，删不掉就报出来（`c55353f`） |
| 8 | `kubelet.conf` 在、客户端证书不在；kubelet `NRestarts=75`，重跑 `move` 也修不好 | 幂等判据只看 `kubelet.conf` 有没有内容 → 下一次 `join` **跳过 kubeadm**，半程永远补不上，还把这种节点报成成功 | 幂等判据改成"身份**齐了**"（`kubelet.conf` **且** `kubelet-client-current.pem`）；半程一律重跑 kubeadm（`705d6e7`） |
| 9 | 对已经搬走的节点再跑 `move`：提交面报 `提交面不可达: error reading from server: EOF` | 集群读接口用 `(nil, nil)` 表示"没这个节点"，`checkCooling` 只看 `err` → 对 nil 取年龄 → **hub SIGSEGV**，在跑的批次一起丢 | 不变式建在 `sourceNode`：读不到就返回错误 → 这一台按"冷却判据读不到"跳过；`lookupEntry` 同一处漏判一并补（`cd39cca`） |
| 10 | `nodeferry move --help` 把 `--detach` 的类型位置渲染成一句话 | pflag 把帮助文本里第一对反引号当占位符 | 帮助文本去反引号 + 遍历命令树的守卫测试（`561902a`） |
| 11 | `bd12f81` 里混进了一个临时调试程序 | `git add -A` | 删掉（`d201eef`） |

**教训（值得写进流程）**：假节点会把真机独有的三种东西抹掉——(a) **时序**（刚起 kubelet 时端口没 listen）、
(b) **残留**（上一次失败留下的文件）、(c) **集群侧状态**（同名 Node 对象、源集群里已经查不到的节点）。
第 6/7/8/9 条都是这三类里的一种，本地全绿时一条都看不见。

## 3. `prep`（§2）

下发：`hub dispatch --node cn-a3 --actions facts,prep --from mlops --to maas --wait`（证据 `cs/evidence-02-prep-results.json`、`cs/evidence-02-prep-drift.txt`、`cs/evidence-02-prep-no-containerd.txt`）。

| 判据 | 结果 |
| --- | --- |
| 退出码 | 0 |
| 动作 | `facts=成功` `prep=成功` |
| 运行时配置 | `/etc/containerd/config.toml` 写入前后内容一致（幂等重放）；`containerd` 停在 `active` |
| 时钟 | `timedatectl set-ntp true` → `Applied`（见 §0.1：这条区分不了"改过"与"本来就对"） |
| 资源 | `stagingMb` 仍为 `-1`（不下发镜像资产） |

## 4. `cutover`（§3）

下发：`hub dispatch --node cn-a4 --actions facts,prep,cutover --from mlops --to maas --wait`（证据 `cs/evidence-03-before-cutover.txt`、`cs/evidence-03-cutover-1.txt`、`cs/evidence-03-cutover-2.txt`、`cs/evidence-03-window-state.txt`）。

| 判据 | 结果 |
| --- | --- |
| 退出码 | 0；`cutover=成功` |
| 旧身份 | `/etc/kubernetes/kubelet.conf`、`pki/`、`ssl/ca.crt`、`/var/lib/kubelet/pki/kubelet-client-*.pem`、`/etc/cni/net.d/*` 全清 |
| kubelet | 停（`inactive`） |
| 代理 | nginx upstream 由源集群三台控制面改写成目标集群三台（现场 diff 一致） |
| 凭据 | `~/.nodeferry/tools/join-spec.json` 落盘（0600，含明文 token） |
| 备份 | 被改写的文件备份到 `<toolsDir>/backup/`，时间戳目录唯一 |
| 幂等 | 节点已在窗口内时重跑，决策拍裁掉 `cutover`（见 §0.1 与 §2 第 4 条） |

## 5. `join`（§4）

下发：`hub dispatch --node cn-a4 --actions facts,prep,cutover,join --from mlops --to maas --wait`。

| 判据 | 结果 |
| --- | --- |
| 退出码 | 0；`join=成功`（`cs/evidence-04-join-53.txt`、`cs/evidence-04-after-join*.txt`） |
| `kubelet.conf` | `server: https://localhost:6443`（收尾把控制面地址改写成节点本地代理入口） |
| 客户端证书 | `/var/lib/kubelet/pki/kubelet-client-current.pem` 出现，CN = `system:node:cn-a4` |
| kubelet | `active`（`systemctl is-active`） |
| 凭据 | `join-spec.json` 已删除；`/etc/kubernetes/bootstrap-kubelet.conf` 不存在 |
| 节点注册 | 目标集群里同名 Node 对象出现，随后 `Ready` |
| 遗留凭据补收尾 | 造出"已 join + 本地仍留凭据"的现场，单发 `join`：决策拍 `path=verify-only nextAction=join`，kubeadm 不跑、身份不动，只改 server + 重启 kubelet + 删凭据（`cs/evidence-04-join-4.txt`） |
| 半程身份补完 | 造出"`kubelet.conf` 在 + 客户端证书不在 + kubelet 崩溃循环"的现场，单发 `join`：agent 重跑 kubeadm，客户端证书出现、kubelet `active`、server 改写、凭据删除、节点 `Ready`（`cs/evidence-08-half-identity-54.txt`） |

## 6. `verify`（§5）

下发：`hub dispatch --node cn-a4 --action verify --from mlops --to maas --wait`（证据 `cs/evidence-05-verify-52.txt`、`…-52b.txt`）。

| 判据 | 结果 |
| --- | --- |
| 退出码 | 0 |
| 8 项检查 | `kubelet-active` / `kubelet-conf` / `ca-fingerprint` / `kubelet-server` / `client-cert-cn` / `kubelet-port` / `containerd-active` / `api-healthz` **全部 true** |
| `kubelet-server` | 期望 `localhost:6443`，实测 `https://localhost:6443`，归一后一致 |
| `api-healthz` | 首次真机撞上"刚起 kubelet 时 6443 未 listen"（curl exit 7）；改成有界等待后一次通过 |
| 反例 | 人工把某台节点的 `kubelet.conf` 指向坏地址后单跑 `verify`：该项翻 false、批次失败、原因里点名该项（恢复原文件后复验全绿） |
| 全队 | 五台一起跑只读 `verify`：全部 `verify=成功`（证据 `cs/evidence-05-verify-fleet.txt`） |

## 7. `reset`（§6）

下发：`hub dispatch --node cn-a5 --action reset --from maas --to maas --wait`（证据 `cs/evidence-06-reset-54.txt`）。

| 判据 | 结果 |
| --- | --- |
| 退出码 | 0；`reset=成功` |
| 身份 | `kubelet.conf`、`bootstrap-kubelet.conf`、`ssl/ca.crt`、`/var/lib/kubelet/config.yaml`、`kubeadm-flags.env`、`pki` 目录内容、CNI 配置全清 |
| 凭据 | `join-spec.json` 删除（它自己也是"明文 token 的落点"） |
| kubelet | 停（`inactive`） |
| 集群侧 | `reset` **不动**目标集群的 Node 对象（它不与集群绑定，见 §13 发现 1）；`move` 会按 machine-id 清掉本机自己的旧登记 |
| 幂等 | 再跑一次 `reset`：退出码 0，`Remaining` 各目标均为空 |

## 8. 端到端 `move`（§7）

`move` 是提交面的薄客户端：`move --node cn-a5 --from mlops --to maas --report -`（证据
`cs/evidence-07-move-54*-{report.json,progress.txt}`）。

真机时间线（同一次批次）：

| 时刻 | 动作 | 结果 |
| --- | --- | --- |
| 12:19:25 | `facts` | 成功（节点还在 `mlops`，代理指向 `mlops`） |
| 12:19:28 | `prep` | 成功（运行时配置幂等重放） |
| 12:19:28 | `cutover` | 成功（摘旧身份、停 kubelet、代理改指 `maas`、落窗口凭据） |
| 12:19:29 | `join` | 成功（kubeadm join、改写 server、重启 kubelet、删凭据） |
| 12:19:33 | `verify` | 成功（8/8） |
| 12:20:0x | 集群侧 | Node 对象 `Ready`（约 25s 后） |

| 判据 | 结果 |
| --- | --- |
| 退出码 | 0；报告 JSON 五条动作全部 `succeeded`，`updatedAt` 单调、无零值 |
| 幂等重跑 | 同一命令再跑一次：决策拍裁到只剩 `facts` + `verify`，退出码 0（已经搬完的机器只做验收） |
| 报告字段 | 成功动作不带 `reason`；失败动作的 `reason` 是给人看的一句话（见 §2 第 5 条修前/修后） |
| 五台 | `cn-a3` / `cn-a4` / `cn-a5` 各跑通一次完整流水线；`cn-a1` / `cn-a2` 全程只读复验 |

## 9. 带外 `recover` 演练（§8）

演练目的：**hub 不可达时**，节点能不能靠本地窗口凭据把未完成的 join 做完。

演练构造（按 runbook §8 的口径，分两次做）：

| 步骤 | 做法 | 观察 |
| --- | --- | --- |
| 1 | 目标集群里留着同名 `Ready` Node 对象，hub 侧下发 `cutover,join` 后**强杀 hub**（窗口悬在 join 上，批次没跑完 → 引导 token 没被回收） | 节点上 `join-spec.json` 在、`kubelet.conf` 不在、kubelet 停着——**窗口状态由产品自己造出来**，不是手工摆的 |
| 2 | `agent recover --dry-run`（hub 仍然不可达） | 退出码 0；输出"剩余未完成动作：1"、"把窗口内的入网做完（凭据来自节点本地 join-spec.json，目标 <目标控制面>:6443）"，并明说进度账未被写入 |
| 3 | `agent recover`（hub 仍然不可达） | 退出码 1；**凭据被接受**：kubeadm 走完了 TLS 自举与 CA 下载，停在 `kubelet-start`：`error: error execution phase kubelet-start: a Node with name "…" and status "Ready" already exists in the cluster`——正是步骤 1 特意留下的那个对象 |
| 4 | 删掉目标集群的同名 Node 对象后再 `recover` | 退出码 1；这次停在 `kubelet-wait-bootstrap`（kubelet 没起来）。现场：`kubelet.conf` 在、客户端证书不在、`NRestarts` 一路涨——这就是 §2 第 7/8 条的来源 |

结论（如实记录）：

- **能证明的**：hub 不可达时，窗口凭据仍然有效，`agent recover` 会用它把 join 一路推到
  kubeadm 的最后一个相；进度账、dry-run 与"日志尾部附进错误"三条承诺在真机上都成立
  （kubeadm 的结论写在 stderr 上，`RunCapture` 的改动正是为了让它可见）。
- **没证明的**：本演练**没有**在真机上拿到一次"recover 从窗口走到全绿"的完整成功——
  两次都停在 kubeadm 自己的阶段上，原因分别是目标集群里同名 Node 对象还在（步骤 3）与
  演练过程中手工清过节点文件、`kubelet.conf` 与自举凭据已经不自洽（步骤 4）。
  **这两条在第二轮（GPU 环境）都补上了**：一次完整的"recover 从窗口走到全绿"，现场与判据见 §14.3。
- **演练本身修出来的两处产品缺陷**（§2 第 7 条与第 8 条）都已经在真机上复验：
  半程身份的现场单发 `join` → 重跑 kubeadm → 客户端证书出现、kubelet `active`、
  server 改写、凭据删除、节点 `Ready`（`cs/evidence-08-half-identity-54.txt`）。

## 10. 未跑 / 未覆盖

| 段落 | 状态 | 原因 |
| --- | --- | --- |
| §1.3 `registryMirror` 反例（临时改名 `hosts.toml`） | 未跑 | 要动生产节点的 `/etc/containerd/certs.d`；本窗口只做了 `verify`/`join` 那几处反例 |
| §2.3 GPU 检查 | **已补跑**（§14） | 第一轮的五台节点都没有 GPU（`nvidia-smi` 不存在），当时按 "N/A" 记；第二轮在两台 8×RTX 4090 上按 §2.3 逐项跑过 |
| 目标集群**没有** GPU 供给方的往返 | 未跑 | 本轮目标集群装了 gpu-operator、容量会回来；"没有供给方就静默降级成无 GPU 节点"那一格没有造（理由见 §14.1） |
| §3.2 备份回滚演练 | 未跑 | 需要"搬一半失败再回滚"的现场；`cutover` 的备份目录已在真机上核对过内容 |
| 多控制面部分不可用 | 未跑 | 要摘掉一台控制面，超出本窗口范围 |

## 11. 收尾不变量检查（2026-11-14）

搬完之后逐台核对"窗口有没有关干净"，这一条比任何单动作判据都硬（证据 `cs/evidence-09-final-invariants.txt`）：

| 检查 | 五台的结果 |
| --- | --- |
| 目标集群里 `Ready` | `cn-a1`…`cn-a5` 全部 `Ready`（`v1.36.4`） |
| `join-spec.json` / `bootstrap-kubelet.conf` | 全部**不存在**（明文 token 不驻留） |
| 客户端证书 | 五台都有 `/var/lib/kubelet/pki/kubelet-client-current.pem` |
| kubelet | 五台 `active` |
| `kubelet.conf` 的 server | 五台都是 `https://localhost:6443`（本地代理入口，不是控制面直连） |

## 12. 结论

- `facts` / `prep` / `cutover` / `join` / `verify` / `reset` 六个动作、`move` / `dispatch` /
  `status` / `agent recover` 四条命令都在真机上跑过；`cd39cca` 那一轮五台全绿，此后又追加两轮
  （清同名 Node 与 CSR、冷却判据、CA 自愈）在 `9826dd7` 上重跑，**机器上现在跑的就是 `9826dd7`**。
- 真机跑出来的 11 处缺陷全部修掉并各带一条守卫测试；其中 4 处（#6 #7 #8 #9）是**只有真机
  才能暴露**的时序/残留/集群状态问题，另 1 处（#9）是会让 hub 整个崩掉的高危缺陷。
- 本记录范围内没有"待补"的产品行为：runbook 里没跑的段落都是**需要额外窗口**的破坏性反例，
  不是能力缺口。
- 但"工程整体完成度"要连另两处清单一起看：本文件 §10 的未跑段落，以及 `docs/requirements.md` §I
  的四处已知缺口（其中两处是功能缺口）。汇总口径在[开发计划](dev-plan-by-boundary.md) §11：
  **U0–U5 全部收口，S1–S3 完成，S4 部分（20/50/100 档压测与 systemd 托管未做），S5（500 台）未做**。
  §14 把 S3 出口条件里"GPU 节点真机往返一致（按实际资源 2 台）"那条证据补齐了。

## 13. 值得单独立项的发现（不在本轮范围）

1. **`reset` / `cutover` 不清集群侧的任何 Node 对象**（**已修，见下**）：节点被重置后若目标集群里
   同名 Node 对象还在，`kubeadm join` 会以 `a Node with name … already exists` 失败（§9 步骤 3）；
   反过来，搬走之后源集群里会留下一条 `Unknown`/`NotReady` 的"墓碑"（发现 2）。
   hub 侧当时**没有**这条能力：`cluster.Client` 的 `DeleteNode`/`DeleteCiliumNode`/`DeleteCSR`
   都有实现（幂等），但全仓库**没有任何调用点**（死代码）。顺带纠正本条原先的一处口径：删掉的
   是 Node 对象本身与 owner 为 Node 的镜像 Pod（`nginx-proxy-*`）；DaemonSet 的 Pod 归 DaemonSet
   所有，删 Node 对象**不会**删它们——它们只是钉在一台死掉的机器上不再起作用（真机 2026-11-14
   实测：删掉 mlops 里的 `.53` 墓碑后，同名新对象的 UID 变了、镜像 Pod 的 UID 变了，
   cilium/kube-proxy/nodelocaldns 这几个 Pod 的 UID 一模一样地留着）。

   **已修**（用户点出"要人跑 `kubectl delete node` 就是违背设计初衷、是增加负担"之后核对了契约）：
   这一步**契约本来就要求**——[contract-actions.md](contract-actions.md) §2.3 写着"hub 在确认 kubelet
   已停之后删源集群的 `Node` / `CiliumNode` / CSR"。所以这是一处**实现缺口**，不是新需求。现在落在
   `internal/hub/nodeprune.go`：

   - **源侧**（`cutover` 成功后立刻做）：读源集群里这个名字的 `Node` 对象，只有
     `status.nodeInfo.machineID` == 本机 machine-id 才删它，然后跟着删 `CiliumNode` 与
     `system:node:<名字>` 用户名下的 CSR；同名但不是本机的，一个都不碰（只记 Warn）。
   - **目标侧**（`join` 参数装配阶段，派发之前）：同名对象是**本机自己的旧登记** → 删（否则
     kubeadm 在 `kubelet-start` 相直接拒绝）；是**别人且还在跑** → **拒绝并说清**（这是唯一真正
     要人的情形：两台机器不能共用一个节点名，人只能改名或换机）；是**别人且已不在跑** → 不碰。
   - **尽力而为**：判据读不到、清理失败都只记 Warn，**不改变这一台的结论**——不可逆点已经过了，
     为"顺带做的清理"去拦住一次必须做完的 join，代价比留一条旧对象大得多。唯一的硬拦是"自己的旧
     登记仍是 `Ready` 却删不掉"（那种情况 kubeadm 一定拒绝，与其放它进去撞一次不如在派发前说清）。
   - 出口：`--keep-source-node`（默认关 = 默认清）；`reset` 单独跑时仍然一个集群侧对象都不动
     ——它不与任何集群绑定，没有 `--from/--to` 可依据。

   清理它的理由不是"把 Pod 删掉"（DaemonSet 的 Pod 删不掉也不该删），而是：一条永远 `NotReady`
   的节点会一直在源集群里（容量账、告警、`kubectl get nodes` 的噪声），它的 Pod 永远钉在一台
   死掉的机器上，`CiliumNode` 还占着那台机器的 IPAM 声明，而且**它会在机器搬回来时挡住 join**
   （`a Node with name … already exists`，真机 2026-11-14 撞过）。

   **本轮真机验收**（2026-11-14 13:2x–13:4x，两套集群 maas/mlops，证据在 `cs/evidence-14-*`）：

   | 场景 | 结果 |
   |---|---|
   | `.52` maas→mlops（人手跑） | 源侧删 Node+CiliumNode ✓；目标侧删自己的旧登记 ✓；join/verify 成功 ✓ |
   | `.54` maas→mlops | 三处删除都落地 ✓（但 join 因**节点 CA 布局**被上一次人工 drill 弄坏而失败，见发现 4） |
   | `.53` maas→mlops **带 `--keep-source-node`** | 源侧按开关**留着** ✓；目标侧仍删掉自己的旧登记 ✓；join/verify 成功 ✓ |
   | `.53` mlops→maas（默认） | 源侧删 Node+CiliumNode ✓；**目标侧把上一步特意留下的那条旧登记删掉** ✓（自我修复）；join/verify 成功 ✓ |
   | CSR 清理 | 两个集群里都**没有** `system:node:<名字>` 用户名的 CSR（实测 username 是 `system:bootstrap:<tokenID>`，请求体还是 PEM）——判据已改成读请求体 CN（PEM/DER 都收），单测钉住。改完后真机复验：`.53` 搬离 maas 时报 `count=2`（它当时正好有 2 条）、同一时段人手搬 `.52` 离开 mlops 也报 `count=2`；搬回后清单里**旧的都没了、新的（本次 join 自己签的那条）都在**——`maas` 只剩 `.54` 旧的 5 条 + `.52` 2 条 + `.53` 新签 1 条，`mlops` 只剩 `.54` 新签 1 条 |
   | `.54` 修回来（两次修复合起来验收） | CA 布局修好后重跑同一条 `move`：批次 `b-20261114T054758-0001` 判 `path=no-source nextAction=join`、`effectiveActions="prep → join → verify"`、`droppedCutover`（代理已指向目标，窗口还开着），issuing 了一份新凭据（`tokenId=t8qleb`）→ join 成功 → verify 成功；`mlops` 里 `.54` Ready、UID 换成 `38c93db4-…`，`maas` 里 NotFound，本机 `kubelet` active、`kubelet-client-current.pem` 在位、`/etc/kubernetes/pki` 又是软链 |
2. **搬走之后，源集群里会留一个 `NotReady` 的 Node 对象**：真机上 `mlops` 保留 `cn-a3`…`cn-a5`
   的对象十多个小时（`kube-controller-manager` 的 `pod-eviction-timeout` 量级）。它不影响
   目标集群，但会让"按源集群 Node 年龄判冷却"的护栏在**刚搬走的机器**上读到旧对象——
   与 §2 第 9 条的崩溃同源，修完之后的行为是"读不到就跳过"，值得在 U4 的文档里写清。

3. **`move --from <源> --to <目标>` 的批量语义**：对已经不在源集群里的节点，冷却判据读不到
   → 整批里这些台按跳过处理。想复核它们应当用只读批次（`--action verify`，只读不判冷却）。
   真机验证：五台一起 `--action verify` 全部成功；五台一起 `move` 则是"在源集群里的照搬、
   已经搬走的跳过"，不再崩（`cd39cca`）。

   **2026-11-14 修正（本轮）**："已经不在源集群里"要再分两种，处置不同：
   **读失败**（集群不可达、kubeconfig 不可用）→ 仍按跳过（判据读不到 ≠ 通过）。这正是计划
   §5 原本写的口径（"无年龄事实即放行"），实现一度写成"读不到就跳过"；
   **读成功但没有这条登记** → 冷却**不适用**，继续按节点现状走（决策拍会判它是完整成员还是
   半途身份）。原因是本轮的收尾清理把源集群那条登记删掉了，它是"读成功但没有"的正常来源；
   若仍跳过，窗口内中断的机器就再也重跑不了（真机上 `.54` 的 join 失败后重跑 `move` 被整批
   拒绝，只剩 `hub dispatch` 这条第二入口可用——而计划明确说正常搬运不该有第二入口）。

4. **节点的 CA 布局被弄坏时，`join` 会以一句看不懂的话等 4 分钟**（**已修**，见下）：`kubespray` 的约定是
   `/etc/kubernetes/pki` 是 `/etc/kubernetes/ssl` 的**软链**（`requirements.md` §形态），
   于是 `kubeadm` 写 `/etc/kubernetes/pki/ca.crt` 就等于写 kubelet 实际读的
   `/etc/kubernetes/ssl/ca.crt`。一旦这个软链被替换成真目录（本轮的 `.54` 就是这样：
   上一轮人工 drill 留下的形状，`pki` 是真目录、`FileAvailable--etc-kubernetes-pki-ca.crt
   already exists`），`cutover` 删掉 `ssl/ca.crt` 之后就再也没人把它补回来：kubelet 的
   `authentication.x509.clientCAFile` 读不到文件，进程直接退出（真机日志：
   `failed to run Kubelet: open /etc/kubernetes/ssl/ca.crt: no such file or directory`），
   而 `kubeadm join` 只报 `error execution phase kubelet-wait-bootstrap` + 4 分钟超时。
   本轮先用"把 `pki` 恢复成软链 + 用目标集群 kubeconfig 里的 CA 写 `ssl/ca.crt`"把它修回去，
   修完重跑同一条 `move` 一次通过（13:48，见上表）。
   **已定并已实现**：走"`JoinSpec` 带上目标 CA（PEM），由 `join` 在判据成立时落到 kubelet 读的
   路径上"这条路（自愈优于拦人）。判据是"`ssl/ca.crt` 不在 **且** `ssl` 与 `pki` 解析到不同实体
   **且** 这份 CA 与本次 `CACertHash` 一致"，所以正常节点一个字节都不动（那份文件仍由 kubeadm
   下载并做 token 哈希校验），只有偏离形态才补。hub 侧另有一条把门的判据：下放的 CA 必须与注册表
   指纹一致，对不上就拒绝整批（窗口还没开，此时停下最便宜）；没有 CA（旧 hub）只留痕。
   落盘会写进 kubeadm 日志（`# nodeferry: …`），排障时在错误携带的日志尾部里能直接看到。
   六种情形（软链布局不写 / 偏离布局落盘 / 已在位不覆盖 / hub 没给不动手 / 指纹不一致报错且不写 /
   判据读不到不动手）在 `internal/agent/actions/joinca_test.go` 里逐个钉住；hub 侧的下放与自检在
   `internal/hub/args_test.go` 里钉住。门禁那条 note 保持原样：它描述的是形态，不是失败。

   **真机复验（2026-11-14 14:17，两半都验）**：在 `.53` 上把 `/etc/kubernetes/pki` 从软链换成
   真目录（与 `.54` 当初的形状一致，只多留了一份 CA 所以造完节点还是好的），然后照常搬：

   - 有偏离那一半（`.53` maas→mlops，`cs/evidence-15-ca-selfheal-report.json`）：`cutover` 删掉
     `ssl/ca.crt` 之后，agent 把它补了回来——文件 1107 字节，与 hub 日志里的 `caCertPem=1107`
     逐字节一致，时间戳落在 cutover 与 join 之间；kubeadm 日志第一行就是留痕
     `# nodeferry: 目标集群的 CA 已落到 /etc/kubernetes/ssl/ca.crt（本机 /etc/kubernetes/pki
     解析到 /etc/kubernetes/pki，不是 /etc/kubernetes/ssl，kubeadm 只会写前者、kubelet 读后者）`，
     紧跟着才是 `[preflight] Running pre-flight checks`。join 与 verify 都成功。
   - 正常那一半（把软链恢复后 `.53` mlops→maas，`cs/evidence-15-ca-back-report.json`）：agent
     **一个字节都没动**（那份 kubeadm 日志里 `nodeferry:` 出现 **0** 次），`ssl/ca.crt` 由 kubeadm
     自己下载并做 token 哈希校验，join 与 verify 同样成功。

   也就是说：这条自愈只在"kubelet 读的路径与 kubeadm 写的路径不是同一个文件"时生效，其余情况
   完全是原来的路径——`.54` 那次"人手把 CA 补回去"的动作，以后由工具自己做。

5. **`Locate` 的"完整成员"判据漏了客户端证书（本轮已修）**：`.54` 的 join 失败后节点是
   "有 `kubelet.conf`、没有客户端证书、kubelet 一直重启"，而 `Locate` 只看
   `KubeletConf && CA 指纹`，于是重跑同一条命令会把 `join` 裁掉、只做验收——**没有任何动作
   能修回这台机器**。判据已改为 `ClientCertCN != "" || KubeletState == "active"`
   （理由与代价不对称见 `contract-actions.md` §5）。这个缺口与被修掉的那一版
   `join` 幂等判据（`705d6e7`）是同一类：**同一件事的两个判据必须落在同一个量上**。

   真机复验：修好后重跑，hub 日志明写 `path=no-source nextAction=join
   effectiveActions="prep → join → verify" droppedCutover`，join 成功、节点重新成为
   `mlops` 的 Ready 成员（上表最后一行）。**顺带撞出第三个缺口**：源登记已经被清理删掉，
   而冷却判据把它当成"判据读不到"→ 整批拒绝，重跑压根进不来（见发现 3 的 2026-11-14
  修正）——三处判据是同一件事的三面：*我不再知道它曾经在哪* ≠ *它不该继续往前*。

## 14. GPU 环境复验：两台 8×RTX 4090 节点往返（2026-11-14 晚）

第一轮（§0–§13）的五台节点都没有 GPU，S3 出口条件里“**GPU 节点真机往返一致（按实际资源 2 台）**”
没有证据，§2.3 的 GPU 检查只能记 “N/A”。这一轮把那一半补上：**两台各带 8×RTX 4090 的节点**在
`maas` / `mlops` 之间做了完整往返（含两跳），并补做了一次**走通全程**的带外 `recover` 演练。

> **现场（占位；真实地址对照表不放进仓库）**：执行机 `exec-02`（`198.51.100.10`，`maas` 的控制面之一）。
> 这**不是** §0 的 `exec-01` 那套环境：集群短名同为 `maas` / `mlops`，实体不同（`maas` 侧另有
> `gpu-a3` / `gpu-a4` 两台 GPU 节点未参与本轮）。被测节点 `gpu-a1` / `gpu-a2`
> （`198.51.100.51` / `.52`），每台 8×RTX 4090、宿主驱动 `595.104.02`。
> 证据文件在 `exec-02` 的 `~/.nodeferry/acceptance-14/`，下文按 `acceptance-14/…` 引用；
> 被测产物 `f6f5bc0`（`exec-02` 与两台节点上装的就是这一版）。

### 14.1 往返与 GPU 容量

两条 `move`（日志 `acceptance-14/s7-hop1.txt` / `s7-hop2-g0008.txt`，报告 `s7-hop1.json` / `s7-hop2-g0008.json`）：

| 批次 | 方向 | 逐动作耗时 | 结果 |
| --- | --- | --- | --- |
| `b-20261114T070511-0004` | `maas` → `mlops`（两台） | facts 2s → prep 2s → cutover 10s → join 2s → verify 5s | 全部成功（**20 秒**） |
| `b-20261114T070750-0005` | `mlops` → `maas`（`gpu-a2`，带 `--force-cooling`） | facts 3s → prep 6s → cutover 9s → join 2s → verify 4s | 全部成功（**18 秒**） |

容量与现场（`baseline-pre.txt` / `s7-hop1-check.txt` / `after-all.txt`）：

| 阶段 | 这两台在 `maas` 的 `nvidia.com/gpu` | 在 `mlops` | 节点侧卡数 | 宿主驱动 | `config.toml` sha256 |
| --- | --- | --- | --- | --- | --- |
| 搬之前（基线） | 8 / 8 | 不在 | 8 | `595.104.02` | `08a248656be72d13…` |
| `prep` 跑过两遍之后 | — | — | 8 | — | `427108f5866d881e…`（换成目标集群那份） |
| hop1 落地 `mlops` 后 | 两台都不在 | 8 / 8（约 1 分钟内回来） | 8 | `595.104.02` | `427108f5866d881e…` |
| hop2 之后 | `gpu-a2`=8 | 不在 | 8 | — | — |
| 带外演练之后 | **8 / 8** | 不在（墓碑已清） | 8 | `595.104.02` | **`08a248656be72d13…`（与基线逐字节相同）** |

三点值得写下来：

1. **容量不会自己跨集群跟着走**：节点进 `mlops` 的**头一分钟**里 `nvidia.com/gpu` 是 `0`
   （算子 DaemonSet `0/1`，正在起），起齐之后回到 `8`。也就是说 §H 那条“目标集群没有 GPU 供给方
   就会静默降级成无 GPU 节点”的风险是**条件性**的：有供给方（本例：目标集群也装了 gpu-operator）
   就会回来，没有就真的不会回来——后者本轮**没有造**（见 §10 新增的一行）。
2. **宿主驱动全程没被动过**：驱动版本、`/dev/nvidia0..7`、`lspci` 的 NVIDIA 行数、
   `/etc/kubernetes/pki` 软链、`clientCAFile` 指向，搬之前之后逐项相同；全程没有出现
   `/run/nvidia/nvidia-driver.state`（算子没走“往宿主装驱动”那条路）。
3. **`config.toml` 最后回到与基线逐字节相同**：末了一遍 `prep` 的“目标”是 `maas`，落地后 sha256
   回到 `08a248656be72d13…`。这比“字段对得上”硬——它同时说明 `prep` 写下去的是目标控制面那份，
   而不是自己攒的一份。

### 14.2 `prep` 不抹 GPU 注入（§2.3 的判据第一次在真机上成立）

旧脚本的典型事故是整份覆盖 `containerd` 配置，把 GPU 节点上的 nvidia 运行时抹掉。本轮按 §2.3
逐项核对（`acceptance-14/s2-prep-full.txt`，两台一致）：

| 判据 | prep 前 | prep 两遍后 |
| --- | --- | --- |
| `/etc/containerd/conf.d/99-nvidia.toml` | 在位，sha `d909db97896b85c0…` | **在位，sha 不变** |
| `imports = ["/etc/containerd/conf.d/*.toml"]` | 第 1 行 | **仍在**（落到第 9 行，内容不变） |
| `nvidia-smi -L` 行数 | 8 | 8 |
| `config.toml.bak-*` 份数 | 0 | **1**（第二遍没有再堆） |

第二遍 `prep` 只用了 **29 毫秒**（`action=prep` 两条日志的时间差）：幂等 = 第二次没得改。

### 14.3 带外 `recover`：这一次拿到了“从窗口走到全绿”

§9 记的是**没跑成**：两次演练都停在 kubeadm 自己的阶段上。本轮按 [runbook](agent-acceptance-runbook.md)
§8.4 的口径重做，拿到了完整成功（`acceptance-14/s8-drill6.txt`）：

| 步骤 | 现场 |
| --- | --- |
| 造现场 | 下发 `cutover,join`（`mlops` → `maas`），**在 cutover 跑的中途** `kill -9` hub（批次 `b-20261114T072346-0001`） |
| 窗口凭据 | 节点本地 `join-spec.json`，1323 字节、`0600`；签发时刻在 cutover **之前**（`tokenId=uabfyb`，`caCertHash=sha256:963d10e7…` = 目标集群 `maas` 的 CA） |
| 半途现场 | `kubelet` **inactive**、`/etc/kubernetes/kubelet.conf` **不存在**，且 hub 全程死亡 |
| `recover --dry-run` | 只打印计划：`把窗口内的入网做完（凭据来自节点本地 join-spec.json，目标 198.51.100.10:6443）` + `结果写回本地进度账`，末行明说**进度账未被写入** |
| `recover` | `带外收尾完成。` → `[成功] join（local-recover/gpu-a1/join）kubelet.conf 生成=true，节点注册（本地判据）=false` |
| 之后节点侧 | `kubelet` active、`join-spec.json` **已消失**、`kubelet.conf` 的 server 是 `https://localhost:6443` |
| 之后集群侧 | `maas` 里出现 `gpu-a1` 且 `Ready`，CSR `csr-j7nsh` 由 `system:bootstrap:uabfyb` **已批准、已签发** |
| 再跑一次 | `没有可收尾的东西：节点本地没有窗口内的 join 凭据…`（干净幂等） |

`节点注册（本地判据）=false` 是**当场**的判据、不是失败：几秒后集群侧就看到了这台 Ready 节点。
这与 [runbook](agent-acceptance-runbook.md) §4.2 的口径一致——注册与否由 hub / 集群侧确认。

同一个演练还顺带把 §8.3 的**反向**判据钉住了（`acceptance-14/s8-drill4.txt`）：join 已经在飞的时候
`kill -9`，节点会**本地把在飞的那个动作跑到收尾**（它进了目标集群），随后在“本地没有凭据”的状态下
跑 `recover`，它只报告 `没有可收尾的东西`，**没有**去清身份、也没有改代理指向。

### 14.4 两条门禁各自拦下了一次误发（正面证据）

本轮有两次下发压根没出去，理由都正当——这种“必须拒绝而不是盲发”的判据平时不容易拿到证据：

- `acceptance-14/s8-drill3-dispatch.txt`：`在源集群的 Node 年龄 1m47s < 冷却期 2h0m0s` →
  `未执行`（退出码 3，逐条打印原因）。这是 §13 发现 3 那个冷却修正之后，第一次在**真实往返**里
  被它挡在门外。
- `acceptance-14/s8-drill5-dispatch.txt`：hub 刚重启 4 秒、agent 还没来得及回连，
  `IP … 上没有在线的 agent` → 整批拒绝。就绪核对按“hub 看到的对端地址”判，不猜。

### 14.5 本轮新发现与观察

1. **按 `--wait` 只发 `cutover` 造不出 recover 现场**（`acceptance-14/s8-drill.txt`）：批次一结束
   hub 就回收了引导 token，随后 `recover` 的 kubeadm 以
   `could not find a JWS signature in the cluster-info ConfigMap for token ID "29bexn"` 结束。
   这条与 [runbook](agent-acceptance-runbook.md) §8.4 第一条**一字不差**，属于文档已经写明的坑、
   不是新缺陷；写在这里是因为它很容易第一次就踩中（本轮第一钻就踩了，而且踩得很像产品缺陷）。
2. **`recover` 在“凭据还在、join 持续失败”时不是挂死，而是 kubeadm 在静默重试**（已复现、已修）：
   第一钻失败后紧接着再跑一次 `recover`，90 秒没有返回——当时记成“挂住、未判定为缺陷”。本轮带着进程树
   采样重做了一遍（`acceptance-14/r-hang-full.txt`、`r-hang-v5b.txt`）：

   - 卡住的不是 `recover` 的逻辑：它只是在**等自己的子进程**（`futex_wait_queue_me`，子进程为
     `kubeadm join …`），本仓库没有任何跨进程锁或重试循环；
   - `kubeadm join --v=5` 显示它停在发现阶段，每 5 秒打一行
     `[discovery] Retrying due to error: could not find a JWS signature in the cluster-info ConfigMap for token ID "…"`：
     token 已被 hub 回收，那个 JWS 签名永远不会出现，而 kubeadm 会一直重试到它自己的
     `--discovery-timeout`（默认 **5 分钟**）才认输；
   - 这 5 分钟里节点上**一个字都没有**，带外 `recover` 与 hub 路径都一样——所以真正的缺陷是“安静”，
     不是“死锁”。

   已修（`internal/agent/actions/join.go`）：① 动手之前先用动作层新增的可选 `Deps.Logf` 打一行
   `开始 kubeadm join（目标 …）：这一步可能安静几分钟（kubeadm 在发现阶段自己重试…）`，带外
   `recover` 与 agent 都把它写到 stderr；② 失败时若日志里出现上面那句 JWS 措辞，错误里补一句
   “这通常意味着引导 token 已不可用”。

   **“限时”那一半被真机否掉了**：本轮先给 kubeadm 加了 `--discovery-timeout=90s`，结果目标集群这台
   kubeadm 直接 `unknown flag` 退出——于是**每一次 join 都失败**，连“把节点还原回原集群”那一趟也失败。
   发现阶段的上限只能由 kubeadm 自己决定，nodeferry 不设自己的限时；也不在 Go 侧给 kubeadm 加总超时：
   它各相本来就有界（`kubelet-start` 那段是 4 分钟），在它正常推进时把它杀掉，只会把一次能成的 join
   变成一次要人重试的失败。

   **同一天的真机复验**（`acceptance-14/r-fix2-full.txt`、`r-fix2-recover.log`、`r-fix-recover.log`）：
   - 进度提示两条路径都落到了 stderr：带外 `recover` 与 hub 路径的 `join`（节点 `agent.log` 第 45 行）；
   - “凭据还在 + token 已回收”的现场里，`recover` **自己在 300 秒整返回**（退出码 1）——这是 kubeadm
     内部发现阶段上限的实测值（不是我们的限时）；
   - 失败信息里确实补上了那句提示（`提示：这条报错通常意味着引导 token 已经不可用…`）。
3. **`kubelet.conf.bak-*` 会随真实换集群累积**：本轮 `gpu-a1` 上留下 6 份，对应 6 次**真实**的
   换集群 join（每次 `kubelet.conf` 的 CA 与客户端证书都要换，留备份是应当的）；
   [runbook](agent-acceptance-runbook.md) §4.4 那条“不得堆出第二份”说的是**幂等重跑**不许再堆，
   两者不是一回事。
4. **门禁有过一次瞬时误判（待观察）**：第一次造现场时，cutover 批次 `b-20261114T082812-0006` 被拒：
   `失败 facts=成功 cutover=失败 门禁不合格（形态偏离，需人工处理后重跑）：节点上 containerd 不是 active：起不了任何 Pod`；
   约 3 分钟后原样重试即通过，`systemctl is-active containerd` 前后都是 `active`，那一刻的 journal
   显示 GPU operator 正在创建 `nvidia-operator-validator` 容器。没复现出稳定原因（是门禁读到了瞬时值、
   还是 containerd 真重启过一次，两种都未证实），只记一条待观察：这种“形态偏离”拒绝在一次重试后
   消失时，先看 `systemctl is-active` 与 journal，再决定动不动节点。痕迹见 `acceptance-14/hub.log`：
   那个批次以 `state=failed` 结束（facts 成功、未下发 cutover）；拒绝理由只出现在 `hub dispatch` 的
   stdout 上，那份 `tee` 文件已被随后的重试覆盖。

### 14.6 本轮覆盖面与收尾

- 本轮重跑的是 **GPU 相关判据 + 端到端两跳 + 带外 `recover`**（§1 / §2 / §7 / §8 的 GPU 版本）。
  §3–§6 的各条破坏性反例（含 `reset` 本身、§1.3 的 `registryMirror` 反例、备份回滚、多控制面
  部分不可用）沿用第一轮 §1–§7 的结论，**没有**在 GPU 环境重做。
- 收尾状态：两台节点都已回到 `maas`（`Ready`、角色标签 `node-role.kubernetes.io/gpu=true`、
  `nvidia.com/gpu=8`、`config.toml` 与基线逐字节相同）；`mlops` 回到原来的三台控制面；
  演练里被 `kill -9` 留下的 `mlops` 墓碑由人工按文档口径清掉（正常路径下 hub 自己会在
  `cutover` 成功后清它，本轮是 hub 先死了）。
- 遗留物：两台节点上各留一份 `~/.nodeferry/`（配置、mTLS 身份、进度账、`tools/` 下的备份与
  kubeadm 日志），**没有 systemd 单元**（不会随重启自启）；验收结束时 `exec-02` 上的 hub 与两台
  节点上的 agent 进程都已停掉。