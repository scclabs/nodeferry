# 运行手册

面向熟悉 Kubernetes 的运维：照着做，能在任一步判断成败。

- **执行机**：运行 `hub`（唯一监听方、唯一调度者）；运维在这里敲 `move` / `status`。二者读同一份 `nodeferry.yaml`。
- **节点**：运行 `agent`（只出站拨号），读 `agent.yaml`。节点上没有需要人工登录的步骤。
- 设计与护栏见 [design.md](design.md)；前提判据见 [requirements.md](requirements.md)；命令与退出码契约见 [contract-cli-errors.md](contracts/contract-cli-errors.md)。

## 目录

- [0 术语与约定](#0-术语与约定)
- [1 首次部署（执行机）](#1-首次部署执行机)
- [2 节点入网](#2-节点入网)
- [3 手动搬运](#3-手动搬运)
- [4 定时调度](#4-定时调度)
- [5 故障处理](#5-故障处理)
- [6 日常运维](#6-日常运维)
- [附录](#附录)

---

## 0 术语与约定

| 术语 | 含义 |
| --- | --- |
| 搬运 | 把一台 GPU 节点的集群身份从源集群换到目标集群（`move`） |
| 批次 | 一次提交的一组节点，有独立的 `batchId` |
| 窗口 | 处于不可逆阶段（`cutover` 至 `join` 成功）的机器；并发上限由 `cutoverConcurrency` 决定 |
| 动作 | 流水线的一步：`facts` / `prep` / `cutover` / `join` / `verify`，另有 `reset` |
| 归属 | 节点当前属于哪个集群，由 CA 指纹判定 |
| 无源形态 | 节点上已无可用身份（孤儿），搬运时不需要源集群 |

**约定**

- 占位符：`<执行机>` `<节点IP>` `<源集群>` `<目标集群>` `<批次id>`。
- 示例使用文档地址段 `192.0.2.0/24`，集群名 `cluster-a` / `cluster-b`。
- 文件路径默认在 `/root/.nodeferry/` 下（二进制、两份配置、PKI、状态、日志）。该目录**不在 `PATH` 上**，命令使用绝对路径。
- 退出码全表见[5.3 退出码](#53-退出码)。

> [!WARNING]
> 以下操作有风险，执行前先读对应章节：
> - `move`：会停 kubelet、删除源集群的 Node 对象、销毁旧身份。`join` 成功前节点处于半迁移状态。见 [3](#3-手动搬运)。
> - `reset`：清理节点全部身份，**不可撤销**，只能显式点名执行。
> - `agent uninstall`：卸载节点 agent 并撤销预登记。

---

## 1 首次部署（执行机）

一次性操作。全部完成后 hub 处于运行状态，`nodeferry status` 可用。

**前提**：执行机能访问所有相关集群的 apiserver，并有一个节点能连到的**具体 IP**（不能是 `0.0.0.0`、回环地址或域名）。

### 1.1 安装二进制

开发机构建，送到执行机（执行机没有 Go 工具链）：

```bash
make build-linux
scp bin/nodeferry-linux-amd64 root@<执行机>:/root/.nodeferry/bin/nodeferry
ssh root@<执行机> 'chmod +x /root/.nodeferry/bin/nodeferry && /root/.nodeferry/bin/nodeferry version'
```

此后升级执行机时重跑 `hub init`（见 [6.3](#63-升级)），不再手工 `scp`。

### 1.2 登记集群并启动 hub

推荐路径：一条命令完成登记、证书、配置、systemd 单元与自检。

```bash
/root/.nodeferry/bin/nodeferry hub init \
  --kubeconfig ~/.kube/cluster-a.conf \
  --kubeconfig ~/.kube/cluster-b.conf \
  --listen <执行机>
```

- `--listen` 只在首次初始化时需要，写入后沿用配置。它是节点连接 hub 的地址，选哪个 IP 见[附录 B](#b-listen-怎么选)。
- 成功标志：命令退出 0，`nodeferry service status` 显示 active，`nodeferry status` 能返回视图。
- `hub init` 幂等。重跑只报告"已是最新"，不重建 CA、不重启运行中的 hub。

登记的 kubeconfig 含凭据，会写入 `~/.nodeferry/kubeconfig/<集群名>.conf`（0600）。已存在且内容不同时不覆盖；要换凭据先删掉该文件。

完成后检查配置：

```bash
nodeferry config check          # 两台机器的配置一次全查
```

> 低层路径（`config init` → `ca init` → 手写配置 → `hub serve`）见[附录 A](#a-低层命令)，仅在 `hub init` 不适用时使用。

### 1.3 确认控制面列表

`hub init` 从 kubeconfig 推导集群名、CA 指纹与控制面列表，写入 `nodeferry.yaml` 的 `clusters`。**逐个核对控制面列表**：少写一台等于少一个 apiserver 入口，节点本地代理的 upstream 会据此渲染。

```bash
grep -A6 'clusters:' /root/.nodeferry/nodeferry.yaml
```

---

## 2 节点入网

每台节点执行一次。重跑安全。

```bash
nodeferry agent install --node <节点IP>                # 一台
nodeferry agent install --from-file gpu-nodes.txt      # 一批；清单可由 `nodes --discover --in <源集群> --plain` 生成
nodeferry agent doctor  --node <节点IP>                # 只读体检
```

`agent install` 由执行机经 SSH 完成：探测节点并登记 machine-id、签发凭据（经 stdin 投放，不落 `/tmp`）、推送二进制（带 sha256 校验）、写配置、成文 systemd 单元，并跑一次接入自检。

- **控制面隔离**：`nodes --discover` 自动识别控制面节点——人读表标为 `control-plane`，`--plain` 清单自动排除控制面节点；`agent install` 检测到节点存在 `kube-apiserver` 静态 Pod 清单时拒绝安装。
- **真实节点名预登记**：`agent install` 探测节点时自动采集本机真实的 Kubernetes 节点名（依次取 `kubelet.conf` 客户端证书 CN、`kubelet.env` 的 `--hostname-override`、主机名）写入 `nodeferry.yaml` 的预登记名单，传入的 IP 仅作 SSH 连接目标。

**成功标志**：`agent doctor` 全部通过，`nodeferry nodes --in <集群> --plain` 能看到该节点。

**前置条件**：节点已满足[前提判据](requirements.md)（裸机需要具备的条件见其 §A–§H）。nodeferry 不安装集群组件（kubelet、containerd、CNI、代理清单都要先就位）。

> 手工入网（`hub token issue` + 手写 `agent.yaml`）是低层路径，仅在无法 SSH 时使用，见[附录 A](#a-低层命令)。

---

## 3 手动搬运

### 3.1 搬运前检查

```bash
nodeferry status                                   # hub 在听、节点在线
nodeferry nodes --in <源集群> --movable --plain    # 静态条件通过的候选
nodeferry nodes --in <源集群> --why               # 每台归属的依据
```

`--movable` 只检查静态条件：在线、已预登记、不在冷却期、是完整成员、不在运行中的批次。业务负载由搬运流程在决策拍里判（见下表与 `move` 的 `--allow-workloads`）。

| 检查项 | 怎么确认 | 不满足时 |
| --- | --- | --- |
| 业务负载可中断 | 搬运时由 hub 判：源集群里调度到该节点的 Pod，排除 DaemonSet 管理的、静态 Pod（镜像 Pod，如 `nginx-proxy-<节点>`）与已结束的 Pod；仍有负载则**跳过**该台并列出 Pod（不是失败） | 与业务确认，或先驱逐（工具不 drain）；确认可以中断后才加 `--allow-workloads` |
| 无其他批次在跑 | `nodeferry status` 无进行中的批次 | 等待；批次锁会拒绝对撞，但不替你判断 |
| 节点刚搬来过 | `nodes --why` 看源集群里 Node 年龄 | 本批**跳过**（不是失败）。确认要立即搬回才加 `--force-cooling` |
| 目标集群无同名残留 | 目标集群 `kubectl get node <节点名>` | 同名对象的 machineId 与本机相等（这台机器的旧登记）：自动清理。对象仍 Ready 且属于别的机器：**拒绝执行**，改名或换机。死掉的别人的登记：不碰，只记日志 |

> 首次使用先在测试集群完整跑通一台。

### 3.2 执行

```bash
nodeferry move --from <源集群> --to <目标集群> --node <节点IP>     # 一台
nodeferry move --from <源集群> --to <目标集群> --nodes nodes.txt   # 一批，默认等待结束
nodeferry move --from <源集群> --to <目标集群> --nodes nodes.txt --detach   # 只提交，立即返回
nodeferry move --to <目标集群> --node <节点IP>                     # 省略 --from，按当前归属推断
```

- **`--from`**：可省。省略时 hub 按节点上报的 CA 指纹查它现在属于哪个集群。显式写出时优先。推断不出时整批拒绝（退出码 3），并逐条说明原因。
- **幂等**：中断后重跑同一条命令即续跑。hub 每次按节点现状重新定位与裁剪动作。
- **中断后**：直接重跑同一条命令。hub 按节点现状续做，已完成的机器不会重复动作。
- **`--detach`**：只给出已提交的批次 id，之后用 `nodeferry status --batch <批次id>` 看进度。
- **`--concurrency`**：只能收窄窗口宽度。放宽在 `nodeferry.yaml` 的 `limits.cutoverConcurrency` 里改。
- **`--keep-source-node`**：保留源集群的 Node 对象（见 [3.4](#34-源集群的副作用)）。
- **`--report <文件>`**：输出机器可读的结果（schema `nodeferry.report/v1`，字段见 [contract-report.md](contracts/contract-report.md)）。

**耗时**：约 40 秒/台（0.4.0 实测 38.4–43.2 秒，非 GPU 环境，数据来源见[归档记录](archive/verification.md)）。这一数字不含集群侧 Ready 等待。

**护栏**全部在 hub 一侧：窗口宽度（默认 50）、写入拍宽度（默认 10）、源集群冷却（默认 2 小时）、连续 2 台失败熔断、apiserver 限速、批次锁。完整定义见 [design.md](design.md#护栏都在-hub-一侧)。

### 3.3 搬运后验证

每台机器的动作状态与原因：

```bash
nodeferry status --batch <批次id>
```

**工具判断的**：

1. **节点本地八项**（`verify` 动作，全部通过才算节点侧通过）：

| 检查名 | 含义 |
| --- | --- |
| `kubelet-active` | kubelet 在运行 |
| `kubelet-conf` | `kubelet.conf` 存在 |
| `ca-fingerprint` | 节点 CA 属于目标集群 |
| `kubelet-server` | `kubelet.conf` 的 server 指向目标入口 |
| `client-cert-cn` | 客户端证书 CN 等于主机名 |
| `kubelet-port` | 10250 在监听 |
| `containerd-active` | containerd 在运行 |
| `api-healthz` | 本机 API 入口 `/healthz` 通过（轮询上限 30 秒） |

2. **hub 侧 Cilium IPAM 验收**（节点本地八项通过后自动执行）：hub 读取目标集群的 `CiliumNode` 与 `kube-system/cilium-config` IPAM 池，逐块校验掩码一致且落在目标池内。若 `CiliumNode` 尚未被 cilium-agent 注册，hub 每 2 秒重读一次，最多等待 90 秒；超时未注册、块不在池内、掩码不一致或读取出错均判验收失败。

**工具不判断的，需要人工核对**：

```bash
# 目标集群：节点是否 Ready
kubectl --kubeconfig <目标集群 conf> get node <节点名>

# cilium-agent 就绪（刚 join 后十几秒内 Running 但未就绪属正常收敛）
kubectl --kubeconfig <目标集群 conf> -n kube-system get pod -o wide --field-selector spec.nodeName=<节点名> | grep cilium

# 节点本地代理 upstream 与目标控制面一致
ssh root@<节点IP> 'cat /etc/nginx/nginx.conf'
```

> `Node.spec.podCIDR` 与 `CiliumNode` 的 IPAM 不一致是**正常现象**。要看的是 Cilium 的块是否落在集群池内，原因见 [design.md](design.md#谁决定节点的地址块)。

### 3.4 源集群的副作用

`cutover` 跨过不可逆点后，hub 会清理**源集群里这台机器留下的记录**：Node 对象，以及同名的 `CiliumNode` 和 CSR。

清理的判据是 **machineId 相等**：只删属于本机的旧登记。同名对象的 machineId 不同，说明是别的机器，不碰，只记 Warn。

不清理的后果：Node 永远 `NotReady`，绑定在它名下的镜像 Pod 残留，`CiliumNode` 仍占着 IPAM；将来搬回时 `kubeadm join` 会报 `a Node with name … already exists`。

- **保留记录**（审计，或马上搬回）：加 `--keep-source-node`。搬回前需手工 `kubectl delete node <节点名>`，否则 join 会冲突。
- **清理失败**（API 不可达、删除报错）：只在 hub 日志留下 Warn，**不把已跨过不可逆点的机器判为失败**。按日志中的 `batchId` / `machineId` / `node` 查找，手工清理。

### 3.5 撤销一次搬运

**撤销 = 反向再搬一次**，没有单独的 `rollback`。

```bash
nodeferry move --from <目标集群> --to <源集群> --node <节点IP>
```

前提与行为：

- 节点仍持有旧身份：正常摘除后接入源集群。
- 旧身份已被摘除（孤儿）：走无源形态，不需要先判断卡在哪一步。
- 搬回是重新接入：新客户端证书、新 Node 对象。被删掉的源集群 Node 对象**不会恢复**，podCIDR 会重新分配。

> [!IMPORTANT]
> **若在 `cutover` 停掉 kubelet 后、旧身份尚未销毁前中断**：
> - **继续搬往目标集群**：直接重跑原 `move --from <源集群> --to <目标集群>` 即可，`cutover` 会从销毁旧身份与改代理继续往下走并完成 `join`。
> - **放弃搬运、让节点回到源集群**：由于旧身份未损坏，反向 `move --to <源集群>` 会被裁剪成只做 `verify`，而 `verify` 的 `kubelet-active` 会因 kubelet 已停而失败。请先拉起 kubelet 让节点回到源集群，再按需重跑：
>
> ```bash
> ssh root@<节点IP> systemctl start kubelet      # 身份未损坏，起来后回到原集群
> ```
>
> 实测：两台被中断的机器执行 `systemctl start kubelet` 后约 30 秒回到原集群；随后整份 5 台清单重跑，5/5 成功。

---

## 4 定时调度

hub 可以按时段自动收敛节点归属：工作时段内节点应在 `workCluster`，其余时段在 `offCluster`。**默认关闭。**

配置样例见 `examples/nodeferry.yaml` 末尾的 `schedule` 段。字段校验在 `internal/rolecfg/schedule.go`；行为契约见[时间窗调度契约](contracts/contract-schedule.md)。

### 4.1 准备

启用前需要两份文件，并在 `nodeferry.yaml` 中配置两个集群名。缺项时 `enabled: true` 会拒绝启动。

**节假日日历**（`calendar`）：首行必须声明覆盖范围，之后每行一条例外。

```text
# 覆盖至 2026-12-31
2026-01-01 holiday 元旦
2026-02-07 workday 春节补班
```

- 只写与星期不一致的日子。未列出的日期按周一至周五工作、周六日休息。
- 日期补零（`2026-1-1` 会被拒绝）；标记只认 `workday` / `holiday`；同一天不能重复。
- 查询日期超出"覆盖至"时**拒绝评估**（`guard_failed`），不会猜测。当距离"覆盖至"不足 30 天时，hub 每天在运行日志输出一条 `WARN`（`schedule: calendar expires soon`）提前提醒，请在过期前更新日历。

**节点清单**（`nodes`）：每行一个 Kubernetes 节点名，`#` 开头为注释，清单为空即拒绝启动。调度范围由清单决定，不由当前归属推导。

**热加载**：修改日历文件（`calendar`）或受控节点清单（`nodes`）后无需重启 hub；hub 按文件修改时间与大小在下一个评估周期自动热加载。若新文件格式有误或日历过期，评估会进入 `guard_failed` 告警，修复文件后在下一个周期自动恢复。

**集群**：`workCluster` 与 `offCluster` 必须是 `clusters` 中两个不同的集群。

### 4.2 模式

| `mode` | 行为 |
| --- | --- |
| `observe`（默认） | 每个 `evaluateInterval` 评估一次并写决策日志，**不搬动**。 |
| `act` | 同样评估；每个边界（07:00、20:00）之后 `deadlineWait` 之内，若有漂移节点则提交一批搬动。 |

`act` 的约束：

- 每个边界**至多发起一次**，已发起的边界记在 `<decisionLog>.fired`，重启后仍生效。
- 07:00 边界只搬往 `workCluster`，20:00 边界只搬往 `offCluster`。
- 超过 `deadlineWait` 不补跑。
- 批次被拒（批次锁冲突、就绪核对不过）时，该边界视为已消耗，交给人工。
- **边界保护期**：每个边界前后（前 `protectLead`、后 `deadlineWait`）人工 `move` 整批拒绝
  （`skipped` 原因写明"boundary protection"与重试时刻），批次锁留给定时任务。观察
  `status` 里上一批是否还在收敛后再动手。定时器自身的提交不受此限。
- 搬运与人工 `move` 走同一套校验，审计中以 `scheduler` 身份记录。

### 4.3 上线步骤

1. 配好日历与节点清单，设 `mode: observe`、`enabled: true`，重启 `nodeferry-hub.service`。
2. 观察几个完整的昼夜周期。读取决策日志，确认 `desired` 与预期一致、漂移名单正确：
   决策日志路径取 `nodeferry.yaml` 里的 `schedule.decisionLog`（必填配置项，无默认路径，示例 `~/.nodeferry/schedule/decisions.jsonl`，见 [examples/nodeferry.yaml](../examples/nodeferry.yaml)）：
   ```bash
   tail -n 5 <配置项 schedule.decisionLog 的值>
   ```
3. 确认无误后改 `mode: act` 并重启。首个边界前执行 `nodeferry status`，确认没有人工批次占用。

### 4.4 冻结与停用

- **临时冻结**：`touch <holdFile>`。存在时每次评估返回 `held`，不搬动。删除即恢复。适合维护窗口。
- **停用**：`enabled: false` 后重启 hub。

### 4.5 读决策日志

每次评估一行 JSON。常用字段：`time`（RFC3339）、`desired`（`work` / `off`）、`verdict`、`rows`（逐节点判定）、`act`（仅 `act` 模式，说明发起或未发起的原因）。

`rows[].verdict`：

| 值 | 含义 |
| --- | --- |
| `drift` | 不在期望集群，会被搬动 |
| `in_place` | 已在期望集群 |
| `skipped` | 归属不是 `assigned`，不可搬，由人处理 |
| `offline` | 在 hub 视图中但处于离线，隔离在本次搬动名单外 |
| `unknown` | 不在 hub 视图中，视图不完整 |

`verdict`（整次评估的结论）：

| 值 | 含义 | 需要处理？ |
| --- | --- | --- |
| `converged` | 全部节点已在期望集群 | 否 |
| `act` | 需要发起搬动（随后记为 `moved` 或 `move_failed`） | 看结果 |
| `waiting` | 有漂移但 hub 忙，未超截止 | 否 |
| `deadline_miss` | 有漂移且忙，超过截止，本次放弃 | **是**：查为何长期占用 |
| `disabled` / `held` | 未启用 / 被冻结 | 否（`held` 表示有人冻结了它） |
| `guard_failed` | 守卫不过：日历过期、时区或清单错误 | **是**：调度不会动作，需修复 |

视图不完整时输出 `waiting`，不会谎报 `converged`。

### 4.6 告警

配置 `notifyCmd`（绝对路径的可执行文件）后，需要人处理的事件会告给这条命令：
`guard_failed`（日历过期、配置错——调度停摆）、`deadline_miss`（本次收敛放弃）、
`moved` / `move_failed`（act 发起的结果）。正常运行（`converged` / `waiting`）不告。

命令收到的是一行 JSON（stdin），字段 `time` / `verdict` / `reason`：

```json
{"time":"2026-11-20T07:02:00+08:00","verdict":"guard_failed","reason":"guards failed: calendar does not cover this date"}
```

同一结论连续出现只告一次（verdict 翻转后才再告）；hub 重启会重新告一次。
命令失败或超时（5 秒）只记 hub 日志，不影响调度。细节见[调度契约](contracts/contract-schedule.md) §6。

### 4.7 限制

- `window` 不支持跨午夜。
- 调度只决定节点在哪个集群。节点上有业务负载时，定时搬动会**跳过**该台（不加 `--allow-workloads`，调度不能放行）。
- 日历与节点清单需人工维护，日历过期即 `guard_failed`；修改文件后 hub 在下一个评估周期自动热加载，无需重启服务（格式有误时告警 `guard_failed`，修复后自动恢复）。
- 告警是尽力而为：命令挂了只记日志，不会有第二次投递。

---

## 5 故障处理

### 5.1 症状索引

| 症状 | 去哪里 |
| --- | --- |
| `move` 退出码 3 | [5.3](#53-退出码) 与 [5.4](#54-批次被拒绝或跳过) |
| `move` 退出码 4 | [5.4](#54-批次被拒绝或跳过) |
| 某动作失败（`facts` / `prep` / `cutover` / `join` / `verify`） | [5.2](#52-按动作处理) |
| 节点显示 `offline` | [5.5](#55-hub-重启与-agent-掉线) |
| 节点在线但异常 | `agent doctor` 与集群 API，见 [5.5](#55-hub-重启与-agent-掉线) |
| hub 起不来 | [6.1](#61-查看日志) 的 journal 兜底 |
| 批次卡住 | `status --batch` 显示每台节点的状态与各动作状态，运行中的动作会显示已耗时（如 `prep=running (2m)`）；也可对照 hub 日志中的 `dispatching action` 与节点日志定位原因 |

### 5.2 按动作处理

先看停在哪一步、原因是什么：

```bash
nodeferry status --batch <批次id>
```

| 失败动作 | 节点状态 | 处理 |
| --- | --- | --- |
| `facts` / `prep` | 未动（`prep` 可能重启过 containerd） | 修问题，重跑 |
| `cutover` | 可能处于"半摘除"（kubelet 已停，身份未销毁） | 重跑即可，会按现状接着做完。决定不搬了就掉头：`move --from <目标> --to <源>` |
| `join` | 错误信息含 `kubeadm join` 原文与日志路径（`~/.nodeferry/logs/kubeadm-join-<unix秒>.log`） | 常见原因：节点时间不同步、代理未生效、目标集群准入被拒。修好后重跑 |
| `verify` | 八项判据中有不通过 | 看报告中具体哪几项；多数需要人工判断，见 [3.3](#33-搬运后验证) |

**kubelet 已停**的特殊情形见 [3.5](#35-撤销一次搬运) 的醒目提示：先 `systemctl start kubelet` 再重跑。

若 `join` 在 `kubelet-start` 阶段失败，节点上可能留有 `/etc/kubernetes/bootstrap-kubelet.conf`。工具会在 join 前后各清理一次，删不掉会报出来。明文凭据的完整说明见[契约](contracts/contract-actions.md)。

### 5.3 退出码

| 码 | 含义 | 处理 |
| --- | --- | --- |
| 0 | 成功（包括"已在目标集群、只做验收"） | — |
| 1 | 真实失败：有节点执行失败，或配置非法、门禁未过 | 看 `--report` 中 `nodes[].actions[].reason` |
| 2 | 用法错误，什么都没做 | 检查参数 |
| 3 | 本次未执行：批次锁争用、整批被就绪核对拒绝、或全部被跳过 | 节点未被触碰，修正后重跑 |
| 4 | 连不上 hub 提交面 | 没有提交任何东西。检查 hub 状态，修好后重跑 |
| 5 | 连不上节点（SSH 不可达，仅生命周期命令） | 检查 SSH 连通性与凭据，节点未被改动 |

3 与 1 刻意分开："没执行"不计入失败率。完整契约见 [contract-cli-errors.md](contracts/contract-cli-errors.md)。

### 5.4 批次被拒绝或跳过

| 现象 | 原因与处理 |
| --- | --- |
| 整批拒绝（退出码 3），原因是推断出的源集群里没有这台机器的 Node 记录 | 多见于刚搬完的机器：hub 的身份摘要是 agent 上次连接时采集的，可能仍指向旧集群。用 `nodes --why <节点>` 核实真实归属，再显式写 `--from <真实源集群>` |
| 整批拒绝，提示无法推断来源 | 批次跨了两套集群、有节点归属未知，或清单里有 hub 视图不认识的名字。分批，或显式写 `--from` |
| 某台被跳过，原因"冷却" | 节点刚搬来，源集群内年龄不足。确认要立即搬回才加 `--force-cooling`（只放宽冷却，不绕过其它护栏） |
| 某台被跳过，原因"归属不明" | 节点身份既不属于源也不属于目标。先人工确认它在哪套集群。确实要复用节点上的外来身份，才用 `hub dispatch --action reset` 显式清理（不可逆） |
| 退出码 4 | hub 未运行，或 socket 配置两端不一致。什么都没提交，修好后重跑 |

### 5.5 hub 重启与 agent 掉线

| 现场 | 语义 | 处理 |
| --- | --- | --- |
| hub 重启 | 批次运行态不落盘，**不恢复** | agent 重连后自动补报，视图恢复；要继续搬，重新提交同一批（幂等） |
| agent 掉线 | 该机在视图中为 `offline`；已下发的动作在节点上继续写进度账，重连后补报 | 恢复不了就上节点看 `stateDir`（进度账）与日志 |
| 动作卡住 | `status --batch` 会实时标出正在运行的动作及已耗时（如 `prep=running (2m)`）；也可核对 hub 日志中 `dispatching action` 之后是否尚无 `action completed` / `action did not succeed` | 节点日志见 [6.1](#61-查看日志) |
| 需要单动作排查 | `nodeferry hub dispatch --node <节点IP> --action facts --from <源> --to <目标> --wait` | 与 `move` 走同一提交面、同一批护栏，不是旁路 |

### 5.6 hub 不可达时的节点带外收尾（`agent recover`）

若执行机或网络故障导致 hub 长时间不可达，而节点正好卡在不可逆窗口内（已过 `cutover`、尚未完成 `join`），可通过 BMC/SOL 或带外控制台登录节点本地运行：

```bash
/root/.nodeferry/bin/nodeferry agent recover --dry-run   # 先只读查看本地进度与待办动作
/root/.nodeferry/bin/nodeferry agent recover             # 执行收尾
```

- 该命令不连 hub，直接读取本机 `agent.yaml` 的 `stateDir`（进度账）与 `toolsDir`（窗口凭据）。
- **只执行一件会改动节点的事**：当本地仍持有 `join-spec.json` 凭据时，复用与常驻 agent 相同的动作实现完成 `join` 并清理明文凭据。
- 需要由 hub 决定方向的操作（如改指代理或清理身份）只报告不执行，避免脱离 hub 凭空选路。

---

## 6 日常运维

### 6.1 查看日志

日志统一在执行机与节点的 `~/.nodeferry/logs/` 下，按天切分，保留 14 天：

```bash
nodeferry service logs --lines 200                    # 执行机：当天 hub 日志尾部（文件缺失时退回 journal）
tail -f /root/.nodeferry/logs/hub-$(date +%F).log      # 执行机：实时跟随
tail -f /root/.nodeferry/logs/agent-$(date +%F).log    # 节点：实时跟随
journalctl -u nodeferry-hub.service -n 100             # 启动失败等兜底出口
```

完整的文件表、切分与清理实现见 [design.md](design.md#日志运维约定)。

### 6.2 清理

| 文件 | 处理 |
| --- | --- |
| `agent-*.log` / `hub-*.log` | 自动清理，保留 14 天 |
| `kubeadm-join-*.log` | **不自动删除**。排障结束后人工清理 |
| `logs/archive/` | 升级时迁来的旧 join 日志，**不自动删除** |
| `toolsDir/join-spec.json` | 明文 bootstrap token。join 成功后删除，失败时保留；`reset` 也会删除 |
| `stateDir` 进度账 | 事实记录，保留（很小） |

### 6.3 升级

- **执行机**：重跑 `nodeferry hub init`。幂等，旧二进制备份为 `nodeferry.bak`。
- **节点**：`nodeferry agent upgrade --in <集群>`（或 `--node` / `--from-file`）。

两者都不需要手工 `scp`。

**先升执行机、节点还是旧版时的顺序**：新 hub 的最低 agent 版本默认跟随自身版本，旧 agent 会在连接时被拒绝，于是无法经 hub 升级。先在 `nodeferry.yaml` 把 `minAgentVersion` 临时设为节点当前版本（如 `"0.7.14"`，hub 约 2 秒内热加载生效，无需重启），再执行 `agent upgrade`，确认节点都回到线上、版本已是新版后，把 `minAgentVersion` 改回 `""` 即可自动热加载生效。

### 6.4 hub 与 agent 服务

```bash
nodeferry service status                              # 执行机 hub
nodeferry service status --in <集群>                  # 某集群所有节点 agent
systemctl cat nodeferry-hub.service                   # 查看单元内容
```

hub 单元关键配置（由 `hub init` 写入，不要手改）：

- `Environment=HOME=/root`：必须显式设置。两份配置与凭据默认从 `~/.nodeferry/` 查找，systemd 交给进程的 `HOME` 未必是运行用户的家目录，不写则配置一个都找不到。换用户运行时，`HOME` 与 `ExecStart` 路径一并替换。
- `Restart=always`、`RestartSec=5`：慢重启可避免 socket 被占用时的启动风暴。
- `TimeoutStopSec=30`：留出收尾与删除 socket 的时间。
- `LimitNOFILE=65536`：需同时持有数百个 mTLS 连接。

hub 不需要以 root 运行。配置校验会拒绝特权端口（< 1024）与保留端口段，并说明理由。默认目录约定按 root 写，那是路径约定，不是权限要求。

### 6.5 服务端证书续期

hub 的服务端证书（`pki.serverCert`，默认 `$HOME/.nodeferry/pki/hub.crt`）有效期 1 年。hub 启动时与之后每 24 小时检查一次：剩余不足 30 天写 `WARN`（`certificate expires soon`），已过期写 `ERROR`（`certificate has expired`）。查看预警：

```bash
grep -hE 'certificate (expires soon|has expired)' /root/.nodeferry/logs/hub-*.log | tail -n 5
```

收到预警后，在执行机上续期（hub 运行中即可，不需要停）：

```bash
nodeferry hub cert renew                              # 监听地址变过时：--add-san <新地址>（可重复）
```

- 同一 CA 签发新的服务端证书与私钥，SAN 沿用现有证书，`--add-san` 只追加、不删除旧名字。
- 输出的 `not after` 应晚于原到期时间约一年，`serial` 与 `SAN` 与预期相符。
- 运行中的 hub 在约 5 秒内、下一次握手时加载新证书，无需重启。验证：`grep 'server certificate reloaded' /root/.nodeferry/logs/hub-$(date +%F).log`。没有新连接时这条日志不出现，属正常。
- 已入网节点无需任何操作：它们信任的是 CA 指纹，不是服务端证书。

失败处置：

- **读取或签发失败**（CA、证书或私钥不可读）：磁盘不变。报错里给出了路径，检查文件与权限后重跑。
- **两次替换之间中断**：证书与私钥可能暂时不配对。运行中的 hub 保留上一份可用证书并记 `WARN`；hub 重启时会因配对失败而起不来。重跑 `nodeferry hub cert renew` 即可修复。

SAN 只解决证书校验。节点拨号的地址仍由各节点 `agent.yaml` 的 `hub` 决定，改地址见[附录 B](#b-listen-怎么选)。CA 本身到期（默认 10 年，剩余不足 180 天同样预警）不能用本节的方法：换 CA 要为所有节点重新入网，属人工决策，见[附录 A](#a-低层命令)。

### 6.6 执行机灾备与备份清单

hub 不持久化批次运行态，但持有集群身份注册表、CA 私钥与节点准入凭据。执行机整机故障时，若丢失以下资产将导致所有节点需要重新入网：

| 路径 | 重要性 | 说明 |
| --- | --- | --- |
| `/root/.nodeferry/pki/ca.crt`、`ca.key` | **必须备份**（0600，加密存放） | 所有已入网节点信任锚与签发根；丢失意味着所有节点需重装入网 |
| `/root/.nodeferry/nodeferry.yaml` | **必须备份** | 监听地址、集群注册表、预登记/吊销名单、护栏与调度配置 |
| `/root/.nodeferry/kubeconfig/*.conf` | **必须备份**（0600） | 各集群 API 凭据 |
| `/root/.nodeferry/enroll-tokens/` | **必须备份**（0600） | 节点长期入网凭据原件（支持节点重装自愈） |
| `/root/.nodeferry/schedule/` | 建议备份 | 日历、受控节点清单、`.fired` 已发起账本与决策日志 |

恢复步骤：在新执行机绑定原 `listen.address`（或先为新 IP 签发含新 SAN 的服务端证书并更新节点 `agent.yaml`）→ 还原上述文件并核对权限（目录 `0700`、私钥与凭据 `0600`）→ 运行 `nodeferry config check` 与 `nodeferry hub init` 启动服务 → 用 `nodeferry status` 确认各节点自动重连。

### 6.7 kubeconfig 最小 RBAC 权限清单

若不希望给执行机分配 `cluster-admin`，可按 hub 实际调用的 Kubernetes API 授予最小权限（基于 `internal/cluster/` 实现）：

| API 组 | 资源 | 范围 | 动词 | 用途 |
| --- | --- | --- | --- | --- |
| `""` (core) | `nodes` | 集群级 | `get`, `list`, `delete` | 读节点冷却年龄/IP/控制面列表；清理源与目标同名旧登记 |
| `""` (core) | `pods` | 全命名空间 | `list` | 决策拍检查源节点业务负载（按 `spec.nodeName` 过滤） |
| `""` (core) | `pods`, `pods/log` | `default` 命名空间 | `create`, `get`, `delete` | `prep` 在目标控制面创建临时只读 Pod 读取 `/etc/containerd/`（见下方说明） |
| `""` (core) | `secrets` | `kube-system` | `create`, `delete` | 签发与回收 `bootstrap-token-*` 引导凭据 |
| `""` (core) | `configmaps`（`cilium-config`） | `kube-system` | `get` | 读取目标集群 Cilium IPAM 池 |
| `apps` | `daemonsets` | 全命名空间 | `list` | 探测目标集群 GPU 供给方（风险告知） |
| `certificates.k8s.io` | `certificatesigningrequests` | 集群级 | `list`, `delete` | 清理节点旧客户端 CSR |
| `cilium.io` | `ciliumnodes` | 集群级 | `get`, `delete` | `verify` 校验 IPAM 池；清理源与目标同名旧登记 |
| 非资源 URL | `/version` | 集群级 | `get` | 读取目标 apiserver 版本用于版本门禁 |

> **安全前提**：`prep` 现取目标集群控制面的运行时配置时，会在目标集群 `default` 命名空间创建一个挂载 `hostPath: /`（只读）的临时 Pod。若集群启用了 PodSecurity Admission（`baseline` / `restricted`），需确保 `default` 命名空间放行该操作，或提前评估准入策略。

### 6.8 监控指标（Prometheus `/metrics`）

在 `nodeferry.yaml` 中设置 `metricsListen`（推荐仅绑定回环地址，例如 `127.0.0.1:27444`；默认留空关闭）并重启 hub，即可暴露只读 Prometheus 文本格式端点 `GET /metrics`（零外部依赖）：

- `nodeferry_hub_uptime_seconds`：hub 进程运行时长
- `nodeferry_nodes_total{state="online|offline"}`：在线/离线节点数
- `nodeferry_nodes_membership{cluster,membership}`：各集群与归属态分布
- `nodeferry_batch_running`、`nodeferry_batches_total{state}`：运行中标志与内存保留批次计数
- `nodeferry_cert_expiry_remaining_seconds{role="ca|server"}`：CA 与服务端证书剩余有效期（秒）
- `nodeferry_schedule_calendar_remaining_days`：启用定时调度时，日历剩余覆盖天数
- `nodeferry_notify_pending{channel}`、`nodeferry_notify_failed{channel}`：配置了通知时，待发与已放弃的条数

### 6.9 批次结束通知（企业微信 / 飞书）

完整搬运批次结束后，hub 向群机器人发一条汇总。在群里添加机器人，拿到 webhook 地址后在执行机上：

```bash
umask 077
read -rs URL && printf '%s' "$URL" > /root/.nodeferry/notify-wecom.url   # 粘贴地址后回车，不进命令历史
```

在 `nodeferry.yaml` 中加入 `notify` 段（见 [examples/nodeferry.yaml](../examples/nodeferry.yaml)），然后发测试消息并重启 hub：

```bash
/root/.nodeferry/nodeferry notify test       # 每个通道一行结果
/root/.nodeferry/nodeferry service restart
```

收不到时先看 `notify test` 的报错和 hub 日志中的 `notify:` 行。积压在 `/root/.nodeferry/notify/`。
字段、触发规则与限制见[通知契约](contracts/contract-notify.md)。

---

## 附录

### A 低层命令

`hub init` 不适用时（例如要分步排障、或在无执行机环境下手工接入），可以拆开执行：

```bash
nodeferry config init ~/.kube/a.conf ~/.kube/b.conf   # 生成 clusters 段与 kubeconfig 登记
nodeferry ca init                                      # 生成 ca.crt/ca.key 与 hub.crt/hub.key（已存在则拒绝）
nodeferry hub serve                                    # 前台运行；生产环境用 systemd
nodeferry hub token issue --machine-id <machine-id>    # 手工签发入网凭据（节点 cat /etc/machine-id）
```

手写 `agent.yaml` 的最小字段（其余取默认值）：

```yaml
hub: <执行机>:27443
trustAnchor:
  caCert: /root/.nodeferry/pki/hub-ca.crt   # 首次入网时从 token 文件写入
tokenFile: /root/.nodeferry/enroll.yaml     # 入网凭据（长期，可重复用于入网）
stateDir: /root/.nodeferry/state            # 进度账（0600，追加写）
toolsDir: /root/.nodeferry/tools            # 窗口内的明文 join 凭据目录
```

低层命令的参数以 `--help` 为准。`ca init` 不覆盖已有 CA：换 CA 要为所有节点重新入网，属人工决策。

### B listen 怎么选

`--listen` 必须是节点能连到的**具体 IP**。执行机常有多张网卡，不能靠推导：

```bash
ip route get <任一控制面IP>     # 看输出中的 src
```

写错会导致所有节点连不上。`hub init` 只在首次写入 `listen.address`，重跑沿用配置；若需要改它，先查清证书与节点入网的影响，再人工操作。

### C 配置与路径速查

| 路径 | 内容 |
| --- | --- |
| `/root/.nodeferry/nodeferry.yaml` | 执行机配置（hub / move / status 共用） |
| `/root/.nodeferry/pki/` | CA 与 hub 证书；`ca.key` 只留在执行机 |
| `/root/.nodeferry/kubeconfig/<集群名>.conf` | 登记的集群凭据（0600） |
| `/root/.nodeferry/hub.sock` | 提交面 unix socket（move / status 连接） |
| `/root/.nodeferry/logs/` | 运行日志与 join 原文 |

节点侧配置为 `agent.yaml`，见[附录 A](#a-低层命令)与 [examples/agent.yaml](../examples/agent.yaml)。

### D 相关文档

- [design.md](design.md)：分层、决策拍、状态机、护栏、日志约定
- [requirements.md](requirements.md)：前提判据 A–G（门禁硬失败项）与 H（风险告知）
- [contracts/](contracts/)：动作、身份协议、提交面、CLI 与退出码、报告、调度、通知
- [acceptance/](acceptance/)：实测验收手册与全流程验收
