# 设计说明

## 1. 问题与约束

同一批物理 GPU 节点需要在多套**相互独立**的 Kubernetes 集群之间重新归属（各自独立 CA、独立 Pod CIDR）。

- 节点上的组件（kubelet/containerd/runc/CNI 二进制、镜像、systemd 单元）必须保留，不能重装；
- 两套集群的 Pod CIDR 与 Service CIDR 相同，节点带着旧 IPAM 分配加入新集群会导致 IP 分配错乱；
- 平移必须在**人工成本极低 + 误操作概率极低**的前提下可重复执行；
- 生产上任何"取不到值就放行"的行为都是事故来源。

由此得到三条贯穿全局的实现纪律：

1. 远程命令逐参 shell 引用，绝不拼字符串；集群操作走 client-go，不拼 jsonpath；
2. 所有比较都要求值存在且格式合法（CA 指纹必须 64 位十六进制），取不到值即失败；
3. 节点上不保存任何状态，判定只看节点现状。

## 2. 关键洞察：节点上的"集群身份"只有几处

| 位置 | 作用 |
| --- | --- |
| `/etc/kubernetes/kubelet.conf` | kubelet 用哪个集群的 apiserver 与凭据 |
| `/etc/kubernetes/ssl/ca.crt` | kubelet 信任哪个集群的 CA（权威身份标志） |
| `/var/lib/kubelet/pki/kubelet-client-*.pem` | 节点客户端证书（由目标集群签发） |
| `/etc/nginx/nginx.conf` + `manifests/nginx-proxy.yml` | kubelet 实际连的 apiserver 上游（本地 127.0.0.1:6443） |
| `/etc/cni/net.d/*`、`/var/lib/cni/*`、cilium 固定对象 | CNI 残留（新集群的 agent 会重写） |

因此平移 = **按顺序**替换这几处 + 重新 `kubeadm join`。顺序错了就会串集群
（例：kubelet 还活着就把代理指到新集群 ⇒ kubelet 连到新 apiserver 而身份还是旧的）。

### 谁决定节点的地址块

| 字段 | 谁写 | Cilium 是否读 |
| --- | --- | --- |
| `Node.spec.podCIDR` | kube-controller-manager（`--cluster-cidr` 顺序切分） | **不读** |
| `CiliumNode.spec.ipam.podCIDRs` | cilium-agent（`ipam=cluster-pool`，自己分配） | 读，这才是生效值 |

两套集群都是 `cluster-cidr=cluster-pool=172.24.0.0/13`、每节点掩码 24，现网绝大多数健康节点
这两个值**并不相等**（maas 7 台全部不等，例：`mn-192-168-3-21` 是 `172.24.0.0/24` vs `172.24.3.0/24`）。
因此验收判据必须是"Cilium 分配的块属于目标集群的 IPAM 池（掩码一致 + 落在池内）+ cilium-agent 就绪"，
**不能**拿这两个字段做相等比较（会导致健康节点被判故障）。

## 3. 分层

```
cli/        cobra 命令、参数覆盖、日志、退出码（唯一决定退出码的地方）
audit/      Collect(I/O) → Check(纯函数) → Render
move/       步骤编排 + 幂等判定 + 锁 + 内嵌节点脚本（不落任何状态）
cluster/    client-go（typed + dynamic）——唯一与 kube-apiserver 交互的地方
nodefacts/  节点事实采集（一次 SSH 往返，证书在 Go 内解析）
sshx/       SSH 传输层（调用系统 ssh：参数安全引用、超时、stdin 管道）
config/     分层配置 + 一次性收集全部错误
registry/   集群注册表（集群身份的唯一来源）
```

两条硬规则：

1. **判据与取数分离**：`audit.Check` 是只读 `State` 的纯函数，可以完全离线单测；
   取数失败被显式记录在 `State` 的 `*Err` 字段里，再由判据转成 FAIL/WARN，绝不静默。
2. **业务包不打印、不决定退出码**：便于测试与复用；输出统一在 `cli` 与 `audit.Render`。

## 4. 一条命令、三条路径，共用一套步骤实现

步骤表见 [README 的“只有一条编排命令”](../README.md#只有一条编排命令move)。

**走哪条路是判出来的，不是选出来的**：`resolve` 阶段读节点 `/etc/kubernetes/ssl/ca.crt`
的指纹、`/etc/kubernetes/kubelet.conf` 是否存在，与注册表比对（`locate.go`，纯函数 + 穷举单测），
得出三条路径：

| 判定 | 路径 | 步骤 |
| --- | --- | --- |
| 身份 == 目标集群且身份文件完整 | 只做验收 | `verify`（1 步，纯只读） |
| 身份 == 某个注册集群 | 有源 | 7 步 |
| 其余（无身份、未注册、只有半成品） | 无源 | 6 步 |

完整性判据只有两个文件事实：`completeMember(ca)` 要求 CA 相等**且** `kubelet.conf` 存在。
只有 CA 而没有 `kubelet.conf` 是 `kubeadm` 先落 PKI 后写配置的半成品，必须走无源路径清理重做；
把它当“已经搬完”会卡在验收上。

`target-prep` / `render-proxy` / `join` / `verify` 是**同一份代码**，三条路径的 token 处理、
代理渲染、join 命令与验收判据因此不会漂移；差异只在“有没有源集群、要不要先清理”。

用户不需要先选命令、也不需要先声明源集群；`--from` 降级为可选断言，写了就强校验。

## 5. 状态机与不变量

不变量（违反即事故）：

- **I1 顺序**：非破坏性步骤（preflight/target-prep）永远在破坏性步骤之前；
- **I2 可回头 / 可续跑**：进入破坏性阶段前，续跑所需的一切（bootstrap token、目标侧配置）
  必须在**集群与节点**上就绪（token 已签发、代理已渲染），而不是“工具记住了”；
  掉头不依赖任何本地状态，而是“反向再 move 一次”（无身份时自动走无源路径）；
- **I3 身份唯一**：任一步之后，节点 CA 只能等于源 CA、目标 CA 之一，出现第三种即停止；
- **I4 门禁非空**：门禁读取的每个值都必须存在且合法，否则失败；
- **I5 幂等 / 无状态**：每次都按**节点现状**重新选路，已完成的步骤自然重做或变成空操作
  （`source-cleanup` 删已删的对象、`detach` 容忍“没有可摘除的身份”、`render-proxy` 收敛到
  同一份配置、`node-reset` 在干净节点上只探测）。于是**重跑同一条命令 = 续跑**。

具体门禁（违反即串集群或错分配 IP）：

- `detach` 后 kubelet 必须已停止、旧 `kubelet.conf` 必须不存在，否则拒绝下发代理；
- `render-proxy` 后节点 upstream 必须恰好等于目标集群控制面清单；
- `join` 后节点 CA 指纹必须等于目标集群 CA；
- 地址块必须落在目标集群 IPAM 池内（掩码一致 + 池内）且 cilium-agent 就绪——**不**比较
  `Node.spec.podCIDR` 与 `CiliumNode` 的 IPAM（§2：两者不相等是正常现象）。

失败模式与恢复：恢复只有两个动作，都由节点现状决定，不需要用户先判断自己卡在哪一步——
**重跑同一条命令**（幂等续跑）、或**反向再 move 一次**（撤销）。

| 失败步 | 节点状态 | 重跑时会发生什么 |
| --- | --- | --- |
| preflight / target-prep | 完全未动 | 重新选路，从头再来（前两步本身可重复） |
| source-cleanup | 源集群对象已删，节点身份未动 | 删除已是空操作，继续 `detach` |
| detach | 半摘除（身份已删除、kubelet 已停） | 预检识别为“半摘除”并继续，不要求人工参数 |
| render-proxy | limbo（无身份，代理已指向目标） | 代理渲染收敛到同一份配置 |
| join | 只有 CA 没有 `kubelet.conf`（半成品） | 走无源路径，`node-reset` 自动清理后重做 |
| join（已完成） | 已是目标集群的完整成员 | 只做验收（纯只读） |
| verify | 已加入目标，某项未收敛 | 重新验收；仍不过就按报错修环境 |

无源路径（新节点上线 / 孤儿节点）没有 `source-cleanup` 与 `detach`；不搬了就把节点搬到别的
集群，或人工 `kubeadm reset`。工具已经把每条路的“下一步命令”打在失败输出里，照着抄即可。

## 6. 状态与观察

工具不持久化任何状态：身份只有两个关键事实（CA 指纹、`kubelet.conf` 是否存在），一次 SSH
采集就能拿到，判定因此永远基于节点现状。**重跑同一条命令就是续跑**，没有"接着上次跑到哪"
这回事；代价是不再有本地历史流水，历史只在日志里。

两个只读入口，分工互不重叠：

| 命令 | 范围 | 用途 |
| --- | --- | --- |
| `move status --node <ip\|name>` | 一台节点 | 人在现场问“它现在属于谁、落脚是否完好”；异常时退出码 1 |
| `audit` | 整个注册表 + 全部节点 | 规则化巡检，可当定时任务跑；有 FAIL 时退出码 1 |

`move status` 的落脚判据与 `verify` **共用同一份实现**（`verifyFinal`），因此“status 说健康”
与“验收通过”不会各说各话。

### 前提：两个控制面都健康，节点上不留任何副本

`move` 的前提条件是**源与目标两个集群的控制面都可用**：preflight 对两侧各查一次 CA 指纹与
apiserver `/readyz`，目标侧有问题就拒绝执行，而不是靠节点本地回滚兜底；撤销的正道是
**反向再 move 一次**。

因此节点上不需要、也不应该留 `rollback-*`/`detach-*` 这类旧集群凭据副本。实现上就一句话：
`detach`/`purge` **直接删除**旧身份文件（`kubelet.conf`、`ca.crt*`、`/var/lib/kubelet/pki/*`、
`config.yaml`、`kubeadm-flags.env`），不留快照、不留归档、不需要 `BACKUP_ROOT`。join 会重新
签发客户端证书，这样删没有代价；真正不可逆的只有误操作，防护全部前置：`--plan` 零副作用预检、
`--from` 方向断言、节点上已有完整外来身份时必须显式 `--reset`。
`TestNodeScriptKeepsNoArchives` 把这条边界锁成测试。

节点级排它锁也不落“状态”：`flock(2)` 加在**执行机**的
`<user cache>/nodeferry/locks/<node>.lock` 上，进程一死内核就释放——陈旧锁在物理上不可能存在，
这正是“每次都敢重跑”的前提。局限也写清楚：它只能防**同一台执行机**上的并发，
跨执行机并发仍需人工约定（`audit` 的“节点双归属”检查是兜底）。

节点侧动作（`detach`/`join`/`verify`）由内嵌在二进制里的脚本承担，运行时按 sha256 下发校验，
因此节点上不会散落脚本、也不会版本漂移。

## 7. 后续方向

1. 节点侧动作原生移植进 Go（旧身份摘除、运行时残留清理、`kubeadm join` 编排与失败诊断），
   去掉 shell 依赖；代理渲染（`renderNginxConf` / `renderNginxPod`）已在 Go 内；
2. bootstrap token 的纯 API 实现（直接写 `bootstrap.kubernetes.io/token` Secret +
   本地计算 `--discovery-token-ca-cert-hash`），保留 `kubeadm` 作为对照路径以便平价验证；
3. 多节点批量（分批 + 并发上限 + 逐台门禁）、审计规则插件化与 `--json` 事件流。
