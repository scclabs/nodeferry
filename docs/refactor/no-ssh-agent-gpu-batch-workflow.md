# 工作原理与运行示例：去 SSH 后的节点搬迁

> 配套文档：[no-ssh-agent-gpu-batch.md](no-ssh-agent-gpu-batch.md)（重构方案）。
> 本文只讲**重构后系统怎么运转**，用一个具体测试环境走完全程；不含方案论证与研究数据。

## 1. 示例环境

| 角色 | 对象 | 说明 |
|---|---|---|
| 执行机 | `exec-01`（`192.0.2.10`） | 跑**同一个二进制** `nodeferry`（`hub` 子命令常驻）；同时是 maas 的控制面节点 |
| 源集群 | **mlops** | 控制面 `cp-b1/2/3`；GPU 节点 `gpu-b1`、`gpu-b2` |
| 目标集群 | **maas** | 控制面 `exec-01/cp-a2/cp-a3`；GPU 节点 `gpu-a1`、`gpu-a2` |
| 迁移对象 | `gpu-b2`（`192.0.2.32`） | 8 张 GPU，当前属于 mlops |

> **地址与主机名一律写占位**（`192.0.2.0/24` 与角色名 `exec-01` / `cp-a*` / `cp-b*` / `gpu-a*` / `gpu-b*`）：具体地址属于环境，不属于项目（约定同 [scheduled-ferry-test.md](../scheduled-ferry-test.md)）。

搬迁方向：**mlops → maas**（`gpu-b2` 从 mlops 搬到 maas）。

```
maas 集群   : exec-01/cp-a2/cp-a3(控制面) + gpu-a1, gpu-a2            ← gpu-b2 要搬到这里
mlops 集群  : cp-b1/2/3(控制面) + gpu-b1, gpu-b2        ← gpu-b2 现在在这里
执行机      : exec-01
```

## 2. 三个角色

```
                       执行机 exec-01
        ┌──────────────────────────────────────────────┐
        │  nodeferry（单二进制）                       │
        │    ├── hub 子命令：监听 27443，收 mTLS 长连接│
        │    ├── 注册表 + maas/mlops 两套 kubeconfig   │
        │    └── 调度器：3 阶段 4 动作、并发、熔断、冷却    │
        └───────┬──────────────────────────┬───────────┘
                │ ① 节点主动连（mTLS 长连接）│ ② Kubernetes API
                │   ——取代原来的 SSH         │
     ┌──────────┴──────────┐        ┌──────┴───────┐   ┌──────────────┐
     │  GPU 节点            │        │  mlops       │   │  maas        │
     │  nodeferry agent     │        │  apiserver   │   │  apiserver   │
     │  systemd，独立于      │        └──────────────┘   └──────────────┘
     │  kubelet 的 unit     │
     └──────────────────────┘
```

- **执行机**：唯一的指挥中心。不再连进节点，而是等节点连进来。
- **节点 agent**：常驻小进程，只执行白名单动作。`kubeadm join`、停 kubelet、删旧身份只能在节点本地以 root 执行，这是"去 SSH"必须付出的代价。
- **两个集群**：只通过 **Kubernetes API** 访问，不再 ssh 进控制面。

**一个二进制、多个子命令**：执行机侧与节点侧是**同一个二进制** `nodeferry`，用子命令区分角色 —— `hub`（执行机常驻监听）、`move`（批量入口）、`agent`（节点常驻）、`config` / `version`（一次执行）。同一份代码、同一个版本号发布，**但部署出去后各节点版本仍可能落后**，接受度按"最低支持版本"判定（见方案 §3.2）；因此升级顺序固定为 **hub 先行、agent 随后**——更新的 agent 会被旧 hub 拒绝。

**节点不开任何入站端口**，只需能出站访问 `exec-01:27443`（默认端口，可配；选型理由见 §9）。

## 3. 重构前：exec-01 挨个"敲门"

在 exec-01 上执行 `nodeferry move --node 192.0.2.32 --to maas`，内部每一步都是 exec-01 用 ssh 连出去：

| # | 动作 | 通道 |
|---|---|---|
| 1 | 读 mlops `admin.conf` 建客户端 | ssh → `192.0.2.21` |
| 2 | 读 maas `admin.conf` 建客户端 | ssh → `192.0.2.10`（就是自己，仍走一次 ssh） |
| 3 | `kubeadm token create` 签 token | ssh → maas 控制面 |
| 4 | 读 maas CA 算 hash | ssh → maas 控制面 |
| 5 | `tar` maas 的 `/etc/containerd/config.toml` | ssh → maas 控制面 |
| 6 | 下发 978 行脚本到节点执行（预检 / 停 kubelet / 删身份 / join / verify） | ssh → `192.0.2.32` |
| 7 | 节点反向 ssh 回 maas 控制面做冗余 CA 校验 | ssh → `192.0.2.10` |

**瓶颈**：第 1–5、7 步全部落在控制面的 sshd 上。500 台批量时每个节点都要过这条通道，sshd 先撑不住（`MaxStartups` / `MaxSessions`），实测并发只敢到约 10。

**注意方向**：现在节点**开了入站端口**（22），且执行机必须知道每个节点的 IP。

## 4. 重构后：exec-01 不动，等节点连过来

对外命令不变，变的是内部通道。搬迁被组织成 **3 个阶段、4 个动作**：A 段（`facts` **只读拍** + `prep` **写入拍**）、B 段 Cut + Join、C 段 Verify；**B 段的信号量是唯一的"窗口宽度"旋钮**（A 段写入拍另有自己的准入上限，与窗口无关）。白名单另有 `reset`（不在批次流水线内），口径见动作契约 §2。

### 4.1 部署形态（一次性）与 A 段（只读拍 + 写入拍）

```
exec-01：nodeferry hub（常驻，监听 27443）+ 两套 kubeconfig
节点：nodeferry agent（与 hub 同一二进制，systemd 常驻，启动即主动连 exec-01:27443）
```

### 4.2 A 段：只读拍（采集与预渲染）+ 写入拍（`prep`，**会改节点、不停 kubelet**）

| 谁 | 做什么 | 通道 |
|---|---|---|
| hub → agent | 下发 `facts`：采集事实（kubelet 状态、磁盘、GPU、旧身份文件清单）——**只读，可随时重复** | mTLS 长连接 |
| hub → agent | 下发 `prep`：写运行时与 containerd 配置、**重启 containerd**（不停 kubelet、不动身份，但节点确实被改动） | mTLS 长连接 |
| hub → maas | 创建 bootstrap token Secret（TTL 覆盖整批） | **maas API** |
| hub | 取目标集群 CA 指纹 | **离线值**，不碰集群 |
| hub | 渲染 gpu-b2 的代理配置 | 本地 |
| hub → agent | 下发目标集群的 containerd 配置——**现取的原始文件**（每次 prep 从目标集群控制面现读，不建副本、不留指纹） | mTLS（**不新增集群侧分发设施**） |

token 由"调 `kubeadm`"改为"直接创建 Secret"；CA hash 不再向控制面索取。

### 4.3 B 段 Cut + Join（破坏性，不可逆窗口）

| 谁 | 做什么 | 通道 |
|---|---|---|
| hub → agent | 下发 `cutover`：停 kubelet、删旧证书与 `kubelet.conf`、宿主侧清理 | mTLS，**在 gpu-b2 本地执行** |
| hub → mlops | 删掉 mlops 中 gpu-b2 的 Node 与 CiliumNode 记录——**可补做**：hub 崩在窗口内时 agent 照常走完 `cutover`，hub 重连后补删，不阻塞 join | **mlops API** |
| hub → agent | 下发 `join`：用新 token 跑 `kubeadm join` 接入 maas | mTLS |
| — | **窗口关闭：gpu-b2 已属于 maas** | — |

这一段是唯一"危险"的时间（约 20 秒量级）；信号量控制同时处于该段的台数（默认 50）。

### 4.4 C 段 Verify（只读，允许异步）

| 检查项 | 谁做 | 通道 |
|---|---|---|
| Node Ready | hub | maas API |
| CiliumNode 地址块落在 maas 的 IPAM 池内 | hub | maas API |
| 节点本地 CA 指纹 == maas 指纹 | hub → agent | mTLS（**取代原来的反向 ssh 校验**） |
| 代理 upstream 指向 maas 控制面 | hub → agent | mTLS |
| `nvidia.com/gpu` 恢复到 8 | 后台轮询 | maas API，**不阻塞批次** |

join 成功即记 `joined`；收敛项（GPU 资源、nft 规则等）由后台轮询收敛。批次结束时输出一份**待收敛清单**（日志 / 独立文件）。**待收敛清单本身不改动报告与退出码契约**；`ok` 的语义变化（"已 Ready"→"已 join"）只改判定口径、不新增报告字段，退出码的新增只在计划 §6 划定的范围内（口径同方案 §1）。

## 5. 重构前后对照

| | 重构前 | 重构后 |
|---|---|---|
| 谁主动 | exec-01 ssh 连 gpu-b2 与两个控制面 | gpu-b2 主动连 exec-01（长连接） |
| 节点动作由谁执行 | exec-01 推 shell 脚本 | gpu-b2 上的 agent 本地执行 |
| 控制面操作 | ssh 进去读文件、签 token、打 tar | 调 Kubernetes API；containerd 配置由 hub 经既有通道直接下发 |
| CA 信任 | 向控制面读 CA + 反向 ssh 校验 | 注册表离线指纹 |
| 并发瓶颈 | 控制面 sshd 扇出（实际约 10） | hub 收长连接，节点各自连出（可到 100） |
| 失败诊断 | 翻 ssh 输出 | hub 日志 + agent 本地日志 |

**一句话**：执行机从"拿钥匙挨个敲门、还得进控制面翻抽屉"，变成"等节点来报到、只发有限几种指令"；控制面从"被 ssh 进去操作"变成"只被调 API"。

## 6. 故障与边界场景

**场景 1：`cutover` 刚执行完，hub 崩了。**
gpu-b2 处于"cutover 已完成、join 尚未开始"的状态：kubelet 已停、旧身份已删、代理已指向 maas 控制面，但 mlops 里还有一条 NotReady 记录。

- 重构前：两条自动重跑路径都不通（往 maas 走被预检拦、往 mlops 走会一直等 Ready 到超时），**必须人工 ssh 上去 `systemctl start kubelet`**。
- 重构后：agent 托管在**独立于 kubelet 的 systemd unit** 上，kubelet 被停不影响它。它读本地事实就能判断走到哪一步，**在节点本地把动作跑到收尾**——已越过不可逆点就向前做完 join，不回退（回退需要重建已删除的身份）。不依赖 hub 存活，也不需要人上去。

**场景 2：反向搬迁（gpu-a1 从 maas 搬回 mlops）。**
agent 身份绑**机器 ID**，不绑集群 CA，因此**不换身份、不重新签发**，走同样的三段流程。
**场景 3：gpu-b2 刚搬到 maas，5 分钟后又要搬回 mlops。**
**冷却规则**拦下：节点在当前集群中的 `Node` 年龄 < 2 小时即拒绝搬走。**该判据不记方向**——2 小时内任何再次搬运都拦，不只是反向。按"跳过"处理并给出原因，不混进失败，避免污染熔断计数；提示里直接给出可照抄的 `--force-cooling` 命令。

## 7. 实施前的待办项

测量项以计划文档 §1 的基线为准，**不再有独立的 S0 测量阶段**（W 已测得 19.0 / 19.9s）。阶段划分见本文 §6；开发单元与依赖关系见计划文档 §4–§5（计划用 `U0–U5` 分块，本文用 `S0–S5` 分阶段，两套编号并行，勿混用）。

1. **`nvidia.com/gpu` 从 join 到恢复为 8 的耗时**——异步验收能否收敛的唯一依据，至今未测。挂到 **S3**（本来就有真机往返）。
2. ~~**端口可达性**~~ ✅ **已闭合**（2026-11-13）：`27443` 未被占用、不在非法区间，且已从 `gpu-b2` 实测 `nc -vz exec-01 27443` 出站可达（见计划 §8 第 1 项）。hub 启动时的端口自检仍要做，归 U0/U2。
3. **目标集群 500 并发 join 下的容量**（apiserver 429 / etcd 延迟 / IPAM）——是目标集群属性，与源节点有无 GPU 无关。挂到 **S4**，与并发逐档压测合并，不单独测一次。
4. **GPU 栈 `pre-installed` 判定一致性**：**已由 2026-11-13 真机日志解决**（两台都判 `pre-installed`、宿主驱动 595.104.02 不动），无需重测。

## 8. 两点澄清

### 8.1 token 与 CA hash 为什么不再依赖控制面

`kubeadm token create --print-join-command` 实际做了两件**互相独立**的事：写 bootstrap token Secret；读本机 `ca.crt` 算 `--discovery-token-ca-cert-hash`。拆开后各有更轻的做法：

- **token**：bootstrap token Secret 是 Kubernetes 公开契约（`kube-system` 下 `bootstrap-token-<id>`，`type: bootstrap.kubernetes.io/token`，含 `token-id` / `token-secret` / `expiry` / `auth-extra-groups`）。执行机自己生成随机串、直接创建即可——kubelet 通过 API 的 bootstrap 接口消费它，**只认 Secret，不关心谁写的**。`auth-extra-groups`（`system:bootstrappers:kubeadm:default-node-token`）不能省，否则节点拿不到创建 CSR 的权限。
- **CA hash**：算法固定——CA 证书**公钥部分（DER）的 sha256**；执行机登记的 kubeconfig 里**本来就带着目标集群的 CA**（`certificate-authority-data`），**完全离线**即可算出，注册表里也已有同算法的值。

净效果：目标集群侧收敛为**一次 API 调用**（创建 Secret），其余全部离线准备；凭据的删除本就走 API，创建与删除回到同一条路径。

### 8.2 hub 端口没监听会怎样

| 时刻 | 后果 |
|---|---|
| 平时（无批次） | agent 连接被拒 → 退避重连并记本地日志。**agent 不是 kubelet 的依赖，节点业务完全不受影响** |
| hub 进程未启动 / 端口未监听 | `move` 提交任务时**快速失败**，不进入任何破坏性步骤 |
| hub 在跑，但节点连不到该端口 | 节点停在该批之前，整批"未执行"（跳过，退出码 3）。**结果是"没跑"，而不是"搬坏一半"** |
| 窗口内（动作已下发） | agent 必须把已到手的动作**跑到收尾**并把过程与结果落盘，重连后补报。已越过不可逆点就**向前做完 join，不回退**（回退需要重建已删除的身份） |

配套三道保险：**节点侧幂等状态机**（判据取自本地事实）、**下发—结果对账**（超时后台账记"未知"，靠重连收口，不盲目重发）、**动作 ID 幂等**（重发无副作用）。

最坏情况因此是"这一批没搬完、个别节点需要重跑"，而不是"节点变成没人管的孤儿"。

### 8.3 机器 ID 是什么，从哪里来

"机器 ID"不是单一概念，而是一组候选值，区别在**来源**与**重装 / 克隆后的行为**：

| 取值 | 来源 | 生成方式 | 重装系统后 | 主要坑 |
|---|---|---|---|---|
| `/etc/machine-id` | systemd 首次启动 | 32 位十六进制随机串 | **变** | 镜像克隆的虚拟机**可能整批共用同一个值**（cloud-init 一般会重置，但不保证） |
| DMI `product_uuid` | 主板 / hypervisor 固件 | 硬件或平台分配 | **不变** | 虚拟机克隆时 UUID 常被复制 |
| MaaS `system_id` | MAAS 平台在 enlist / commission 时 | 平台侧分配 | **不变** | 唯一性由平台保证，最可靠 |

读取方式（节点上）：

```bash
cat /etc/machine-id                 # systemd 机器标识
cat /sys/class/dmi/id/product_uuid  # 需要 root
# MaaS system_id：平台 API 查询，或部署 agent 时写入配置
```

**方案只用一个标识**：证书 SAN 里写本机 `machine-id`（文件缺失时回退 DMI `product_uuid`）：

```
URI:nodeferry://node/<machine-id>
```

agent 启动时读本机值并与证书比对，不一致即**拒绝启动**——证书拷到别的机器即失效；重装后 `machine-id` 变化，旧证书自然作废，无需额外吊销机制。MaaS `system_id` 不进证书，只在运维定位时从平台侧查询。

> 部署注意：从镜像克隆的虚拟机可能整批共用同一个 `machine-id`（cloud-init 默认会重置）；批量部署前抽查一次即可。

## 9. 端口选型与通信协议

### 9.1 默认端口 27443（弃用 8443）

| 约束 | 理由 | 27443 |
|---|---|---|
| 非特权 | 免去绑定特权端口的限制 | ✅ ≥ 1024 |
| 避开 NodePort 段 | Kubernetes 默认 NodePort 范围 **30000–32767**，会与 Service 抢端口 | ✅ 低于 30000 |
| 避开临时端口段 | Linux 默认 `ip_local_port_range` **32768–60999**；监听落在该段会与出站连接的源端口撞车 | ✅ 低于 32768 |
| 避开 Kubernetes 固定端口 | 6443（apiserver）、2379–2380（etcd）、10250（kubelet）、10256（kube-proxy）、10257 / 10259（控制面组件） | ✅ 全部避开 |
| 未被 IANA 分配 | 已注册端口原则上不应占用；8443 本身也已注册 | ✅ **27443–27503 整段 Unassigned** |

**为什么弃用 8443**：它已被 IANA 注册（`pcsync-https`），且是各类 Web 控制台与 admission webhook 的事实默认端口，冲突概率高；同类邻近端口同样已注册（7443 `oracleas-https`、9443 `tungsten-https`）。

**仍需配套**：hub 绑定**节点可达的具体 IP**（非 `0.0.0.0`），防火墙只放行节点网段；启动自检端口合法性与占用，冲突则**快速失败并提示占用进程**；端口可配。

### 9.2 agent ↔ hub 通信协议

**传输与身份**：TCP + TLS 1.3，**双向 mTLS**。hub 出示服务端证书；agent 出示携带本机 `machine-id` 的客户端证书，双方互验（由 hub CA 签发）。**节点侧没有任何入站监听。**

| 方向 | 消息 | 内容与作用 |
|---|---|---|
| agent → hub | `hello` | 协议版本 + 二进制版本 + 节点标识；版本低于 hub 的**最低支持版本**即拒绝并提示升级，**高于 hub 版本同样拒绝**（所以升级顺序是 hub 先行） |
| 双向 | `heartbeat` | 周期心跳；连续丢失即判定断连，agent 按退避重连 |
| hub → agent | `command` | `{actionId, action, args}`；`action` 取自白名单，`args` 为固定结构体 |
| agent → hub | `result` | `{actionId, result}`；结果先落盘，重连后补报 |

**首次入网**：部署时随 agent 放一枚**一次性 enrollment token**，agent 首次启动用它向 hub 换正式证书，之后自动续期（与 kubelet 的 bootstrap token 换证同构）。重装后从 token 池取另一枚重新入网即可。

**可靠性就四条**：`actionId` 幂等（重发只返回上次结果）；**单节点同时只允许一个破坏性动作**；动作受理后必须跑到收尾，断连不影响执行；超时只记"未知"，靠重连对账收口，不盲目重发。

**实现**：**gRPC over mTLS + protobuf**——TLS、长连接、双向流、超时、保活、消息结构都由成熟库承担；自研帧格式的长期自维护成本更高。

**它不是**：不是远程 shell、不是交互式终端、不是端口转发。hub 只能让节点做白名单内的六个动作。
