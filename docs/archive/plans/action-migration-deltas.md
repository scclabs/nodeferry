# 动作迁移：新旧差异清单（U3）

> **用途**：U3 的六个动作是**按[动作契约](../../contracts/contract-actions.md)实现**，不是把旧 SSH + bash 路径翻译一遍。
> 本文把两者不一致的地方逐条记下来并附旧实现证据（`文件:行号`），作为 U5 删除旧路径时的核对清单、
> 以及真机验收（见 §3）的关注点。
>
> **证据来源**：对 `internal/move` 与节点脚本 `internal/move/scripts/nodeferry-node-join.sh`（978 行）的
> 只读提取。引用的行号是提取当时的快照；U5 之前旧路径不再改动，因此行号保持可用。
> 别名：`M`=`internal/move/steps.go`、`MV`=`internal/move/move.go`、`L`=`locate.go`、`G`=`gates.go`、
> `R`=`residue.go`、`RC`=`runtimeconfig.go`、`NR`=`node_reset.go`、`TK`=`token.go`、`E`=`embed.go`、
> `S`=`scripts/nodeferry-node-join.sh`、`N`=`internal/nodefacts/facts.go|collect.go`、
> `CT`=`internal/contract/types.go`、`C`=`docs/contracts/contract-actions.md`。

## 0. 骨架差异（决定了后面每一条）

- 旧流程是**hub 侧步骤表**：`preflight → target-prep → cutover → join → verify`（`MV:129-137`），
  无源路径把 cutover 换成 node-prep（`MV:147-155`），已是目标成员只跑 verify（`MV:164-168`）。
  每步 = `Do` + `Ver`，`Ver` 是 hub 侧出口门禁（`MV:78-86`、`MV:347-359`）→ **旧收尾权在 hub**。
- 新契约把收尾权放在**动作自己**身上：agent 是"节点上唯一改节点的人"，hub 不在窗口里也成立。
- 旧节点脚本子命令 `check/prepare/purge/join/verify/reset/detach/hygiene`（`S:963-977`）里，
  Go **只调** `hygiene`、`purge`、`detach`、`join`、`verify`（`M:437`、`M:447`、`NR:50`、`M:809-812`、`M:917`）；
  `prepare`/`reset`/`check` **从不被调用**（`docs/requirements.md` 自述）。
- 旧的保护是"hub 侧按节点名文件锁 + 路径选择器"（`MV:283-292`、`L:55`），**没有动作级幂等键**：
  `ActionID` 在旧实现里不存在（`CT:11-12` 之前全仓无命中），同一动作重复下发会**真的再执行一次**。

## 1. 逐动作差异

### 1.1 prep：旧流程里根本没有这个动作

| 项 | 旧实现 | 新契约 |
|---|---|---|
| 存在性 | `cmd_prepare`（`S:518-616`）从不被调用；模块/sysctl/swap 属于**环境前提**，不满足就 `gate.Check` 硬失败（`G:76-`） | prep 的**输出**就是这些环境项（`C` §2.2） |
| containerd 配置 | Go 只把差异文件推 `<tools>/staging`，**明确不覆盖**现网文件（`M:316-337`、`M:1169-1180`），preflight 反而要求现网已一致（`checkRuntimeDrift` `M:1115-1167`） | agent **负责改成一致**：先比对再写、按需重启 |
| nvidia 注入 | 脚本用 `install -m 0644` 整文件覆盖（`S:576`），会抹掉 GPU 节点的 nvidia 运行时段与 `conf.d` imports；"忽略注入"只存在于读侧漂移判定（`RC:46`、`RC:158`） | **必须保留**节点已有的 nvidia 注入（`C:GGT`） |
| 幂等表达 | 只有备份判断用 `cmp -s`（`S:572-575`）；文件写入与 `systemctl restart containerd`（`S:594`）无条件 → `ContainerdRestarted` 恒真、`Skipped` 恒空 | `Applied`/`Skipped`/`ContainerdRestarted` 必须是真实观察 |
| 失败可见性 | `set -uo pipefail`（无 `-e`），逐条累加计数继续（`S:87-90`），但 `cmd_prepare` 结尾**不检查 `FAIL_N`**（对比 `cmd_check` `S:485-495`）→ 失败也返回 0 | 失败必须是错误，且要说清哪一项没做到 |
| CNI 二进制 / runc | 脚本从控制面 `tar` 过来（`S:554-569`） | 契约 `PrepArgs` 里**没有**它们，且 `gate` 已把 `Env.CNIBins`/`Env.RuncOK` 当硬前提 → 新实现不搬 |
| 拉镜像 | 脚本在 prepare 里 `crictl pull`（sandbox 失败=硬失败，`S:598-601`） | 放到 `verify.PullImages`（默认 false，`CT:124`、`C:EoA`） |

**为什么 prep 不跑本地门禁**：prep 要修的正是门禁检查的那几项（swap、sysctl、containerd 配置）。
先门禁等于"坏机器永远修不好"。旧实现靠"preflight 只读检查 + 人工修好再重试"，新实现直接把修好这一步做成动作。

### 1.2 cutover：方向性幂等 + 落点顺序

- 旧 `stepCutover` 无条件按 ①hygiene ②删源集群记录 ③purge ④代理改指 全跑（`M:427-455`）。
  **没有方向性幂等**：不会因为"无旧身份、代理仍指旧集群"就只补做代理改指。
- 旧 `verifyCutover` 把"kubelet 还在跑"当**硬失败**（`M:492-494`）；契约要求"旧身份不存在不是错误"（`C:LiJ`）。
- 旧 `DeleteNode` 失败 = 硬失败并**中止整个 cutover**（`M:441-446`、`M:457-461`），顺序刻意把删记录
  放在 purge 之前以留退路（`M:431-435`）；契约 §2.3 要求"hub 删源记录不阻塞 agent 后续步骤"。
  → 新实现里这段是 hub 的事，agent 只管节点本地。
- 旧 `CutoverResult{OldIdentityRemoved, ProxyRepointed}` 无来源（`CT:89-93`）：旧实现无返回值，
  对应事实只能重新探测（`M:487-503`、`M:603-618`）。新实现的语义固定在注释里：
  **报收尾时的实际状态**（幂等语义，重试得到同样结论），不是"本次我做了没做"。
- 旧"容器还在"只给 WARN（`M:495-498`，且 `crictl` 不可用时 `rm/rmp` 的失败被 `>/dev/null 2>&1` 吞掉，
  `S:894-899` 附近的 `nft` 缺失静默跳过是同一种毛病）→ 新实现里被跳过的清理必须可见。

### 1.3 join：幂等判据从 hub 挪进动作

- 旧脚本遇 `kubelet.conf` 直接 `die`（`S:694-701`，仅 `FORCE=1` 放行）；"已经搬完就跳过"的判断在
  hub 的路径选择器 `detectSource`（`L:55-135`、`MV:164-168`）里**提前绕开整条流水线**。
  → 契约要求 join 自己幂等（"绝不能把旧身份不存在当错误"），移植时必须把这段搬进动作。
- `JoinResult` 两项在旧实现被拆到两处：`KubeletConfGenerated` 只是脚本里的一条 warn 加 60s 等待
  （`S:761-765`，**不算失败**）；`NodeRegistered` 完全归 hub 的 `waitNodeReady`（`M:1395-1422`，verify 步）。
  → 契约要求 join 自己给结论；`NodeRegistered` 用节点本地**代理判据**（kubelet active + 客户端证书 CN +
  本地 healthz），真正的注册状态仍由 hub 在 verify 步确认。
- 旧 join 的隐藏前提（`S:690-714`）：`kubeadm`、`openssl/awk/sed/curl/tee/timeout/ss` 必须在 PATH；
  `$JOIN_URL:6443/healthz` 必须可通（`curl -sk`，不校验证书）。新实现里"工具不在"必须报出来。

### 1.4 verify：从"自洽性比对"变成"比对 hub 给的期望"

- 旧脚本 verify 只比 **kubelet.conf 的 CA vs 节点 `ca.crt`**（自洽性，`S:809-815`）；与集群的比对靠
  可选的第二跳 `MASTER`（`S:147-165`，取不到只 warn）与 hub 侧 `verifyJoin`（`M:884-895`）。
  → 契约 `VerifyExpect{CAFingerprint, APIServer}` 由 hub 给期望、agent 只比对（`C:RAQ`）。
- 旧结果是 stdout 的 `[ OK ]/[WARN]/[FAIL]` + `PASS=/WARN=/FAIL=`（`S:87-89`、`S:853`），
  Go 用正则抠 `[FAIL]` 拼错误（`M:757-789`），首次失败即返回、无"部分成功"（`M:919-1015）。
  → 契约要求结构化 `Checks []CheckResult{Name,OK,Detail}`（`CT:112-130`）：**OK=false 是数据不是异常**。
- 旧 verify 内含 5min（Node Ready）与 2min（cilium-agent）两段**集群侧**轮询（`M:898-905`、`M:1017-1047`），
  并要求 hub 的集群 API 与 SSH 都在线（`M:398`、`M:919）。新实现把"集群侧就绪"留给 hub，
  agent 只报节点本地结论——这是职责边界，不是功能缺失。
- 旧 `PullImages` 默认关且 Go 从不传 `PULL_IMAGES`（`S:72`、`M:915-917`）→ 与契约默认一致，保留。
- 旧 verify 的日志窗口由 `/proc/uptime` + `ActiveEnterTimestampMonotonic` 推算（`S:800-815`），
  **宿主时钟跳变会让窗口算错**；控制面节点没有 nginx-proxy，脚本的 `127.0.0.1:6443` 检查会对控制面报 WARN
  （Go 只用 `usesLocalProxy` 跳过 hub 侧核对，`M:965-978`，不跳脚本的）。新实现里这两条要么按代理判据做，
  要么明确不做——不要留一条"看时钟脸色"的检查。

### 1.5 reset：旧实现有两份互不一致的版本

- 脚本 `cmd_reset`（`S:655-680`，抹 `/var/lib/kubelet/*`、`/etc/cni/net.d/*`、`/etc/kubernetes/*.conf`，
  **不跑** runtime hygiene）vs `detach`（`S:931-961`，跑 hygiene，**不抹** `/var/lib/kubelet`）；
  Go 的 `--reset` 只走 `detach`（`NR:29-59`）。两者出口判据也不同：`verifyNodePrep` 仍要求代理指向目标集群
  （`NR:61-68`），所以 detach 的出口**不等于**契约 reset 的"变干净"。
- 旧的 `cmd_reset` 不看 `FAIL_N` 就返回 0（`S:655-680`）；`systemctl stop kubelet` 失败被 `|| true` 吞（`S:660`）；
  `kubeadm` 不在 PATH 时**静默跳过** `kubeadm reset`（`S:661`）→ 真机表现是"reset 完成"但其实
  `/var/lib/kubelet/plugins_registry`、device-plugins socket、静态 Pod 清单都还在。
  → 新实现必须让"哪些没做到"落在 `Remaining` 里。
- 契约的 `ResetArgs{Targets}`/`ResetResult{Removed,Remaining}`（`C:8dd`、`CT:132-141`）在旧实现**无对应物**
  （"还剩什么"由脚本硬编码的保留清单表达）。

## 2. 跨动作的三条系统差异

1. **token 生命周期**：旧实现把 token 落在**目标控制面**的 `join-env-<node>.sh` 0600（`M:386-401`、`M:341-384`），
   窗口内只有控制面这一份、由节点 SSH 去取；契约要求随 cutover 下发、写**节点本地** 0600、join 成功即删
   （`C:WNV`、`CT:73-87`）。差别在崩溃域：hub 在 cutover 与 join 之间退出时，旧实现的节点无法自决。
   载体与格式的落地见 `internal/agent/actions/joinspec.go`（ToolsDir 下的 `join-spec.json`，0600，原子写）。
2. **状态判定口径**：契约 §5 要求"一份纯函数、两个进程调用"（`C:Sx9`）。旧实现有四份：
   hub `detectSource`（`L:55-135`）、预检 `nodeStateGate`（`G:49-`）、status `classifyIdentity`（`status.go:125`）、
   bash `chk_identity`（`S:400-456`，且它读 kubeconfig 内嵌 CA 而不是 `/etc/kubernetes/ssl/ca.crt`，`S:182-195`）
   ——四份已经不同源。新实现里 hub 与 agent 共用 `internal/gate`（纯函数，无 IO）。
3. **事实的鲜度**：旧 hub 把一次采集缓存进 `Session.facts` 复用于门禁与渲染（`L:137-`、`M:536-551`），
   于是存在"预检读到的镜像/运行时文件在窗口内变化"的窗口（一个具体硬失败点：`M:546-551`）。
   契约要求 agent 动手前用**当下**事实重判（`C:qaK`）→ agent 侧不得缓存事实。

## 3. 新实现里刻意的取舍（便于以后讨论，不要当成缺陷）

| 取舍 | 理由 | 影响面 |
|---|---|---|
| ~~cutover 只有一个 nginx upstream~~ **已解决** | 初版契约的 `TargetRef` 只有单个 `APIServer`，没有控制面列表；实现不自己造字段，于是先在注释里标了这个缺口。用户裁定后已补 `ControlPlanes []string`（见 commit `feat(contract): TargetRef 补 ControlPlanes`），渲染时排序、为空回落到 `APIServer` | 多控制面集群的本地代理不再退化成单点 |
| prep 的 nvidia 合并是**行导向段落搬运**，不是完整 TOML 归并 | 引入 TOML 依赖只为一段注入不划算；标记与旧漂移判定保持一致，两边看法不会分叉 | 极端排版（多行数组跨段）可能搬不全，验收时对 GPU 节点的 `config.toml` 做一次人眼确认 |
| prep 不跑门禁 | prep 修的就是门禁查的项 | 坏机器不会被 prep 自己挡住；hub 侧的门禁仍在 cutover 前 |
| verify 的 `OK=false` 不返回 error | "不通过"是给 hub 的数据 | 调用方必须自己看 `Checks`，不能把 `err == nil` 当通过 |

## 4. 真机验收要盯的点（已展开为[验收 runbook](../../acceptance/agent-runbook.md)）

1. prep 之后 `Env.SwapOn==0`、sysctl 十项达标、`containerd` 只重启一次（没改就不重启）；
2. GPU 节点的 `/etc/containerd/config.toml` 里 nvidia 段与 `conf.d` 注入**仍在**（这是旧脚本会抹掉的地方）；
3. cutover 在"已经 purge 过"的节点上重跑**不报错**，且结果字段仍报 `OldIdentityRemoved=true`；
4. `join-spec.json` 在 cutover 后存在且 0600，join 成功后消失；join 失败后仍在（可重试）；
5. verify 的 `Checks` 里 CA 指纹与 `Expect.CAFingerprint` 逐条可比，且节点上没有任何文件被改动；
6. reset 之后 `Remaining` 为空或能逐条解释（例如没装 `kubeadm`），而不是"静默跳过"。
