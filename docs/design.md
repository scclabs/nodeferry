# 设计说明

## 1. 问题与约束

同一批物理 GPU 节点需要在多套**相互独立**的 Kubernetes 集群之间重新归属（各自独立 CA、独立 Pod CIDR）。
约束：

- 节点上的组件（kubelet/containerd/runc/CNI 二进制、镜像、systemd 单元）必须保留，不能重装；
- 两套集群的 Pod CIDR 与 Service CIDR 相同，节点带着旧 IPAM 分配加入新集群会导致 IP 分配错乱；
- 平移必须在**人工成本极低 + 误操作概率极低**的前提下可重复执行；
- 生产上任何"取不到值就放行"的行为都是事故来源。

## 2. 关键洞察：节点上的"集群身份"只有几处

| 位置 | 作用 |
| --- | --- |
| `/etc/kubernetes/kubelet.conf` | kubelet 用哪个集群的 apiserver 与凭据 |
| `/etc/kubernetes/ssl/ca.crt` | kubelet 信任哪个集群的 CA（权威身份标志） |
| `/var/lib/kubelet/pki/kubelet-client-*.pem` | 节点客户端证书（由目标集群签发） |
| `/etc/nginx/nginx.conf` + `manifests/nginx-proxy.yml` | kubelet 实际连的 apiserver 上游（本地 127.0.0.1:6443） |
| `/etc/cni/net.d/*`、`/var/lib/cni/*`、cilium 固定对象 | CNI 残留（新集群的 agent 会重写） |

因此平移 = **按顺序**替换这几处 + 重新 `kubeadm join`。反过来，顺序错了就会串集群
（例：kubelet 还活着就把代理指到新集群 ⇒ kubelet 连到新 apiserver 而身份还是旧的）。

### 谁决定节点的地址块（真机核对结论）

| 字段 | 谁写 | Cilium 是否读 |
| --- | --- | --- |
| `Node.spec.podCIDR` | kube-controller-manager（`--cluster-cidr` 顺序切分） | **不读** |
| `CiliumNode.spec.ipam.podCIDRs` | cilium-agent（`ipam=cluster-pool`，自己分配） | 读，这才是生效值 |

两套集群都是 `cluster-cidr=cluster-pool=172.24.0.0/13`、每节点掩码 24，现网绝大多数健康节点
这两个值**并不相等**（maas 7 台全部不等，例：`mn-192-168-3-21` 是 `172.24.0.0/24` vs `172.24.3.0/24`）。
因此验收判据必须是"Cilium 分配的块属于目标集群的 IPAM 池（掩码一致 + 落在池内）+ cilium-agent 就绪"，
**不能**拿这两个字段做相等比较（早期实现正是如此，会把所有健康节点误判为故障）。

## 3. 分层

```
cli/        cobra 命令、参数覆盖、日志、退出码（唯一决定退出码的地方）
audit/      Collect(I/O) → Check(纯函数) → Render
move/       状态机 + 台账 + 锁 + 内嵌节点脚本
cluster/    client-go（typed + dynamic）——唯一与 kube-apiserver 交互的地方
nodefacts/  节点事实采集（一次 SSH 往返，证书在 Go 内解析）
sshx/       SSH 传输层（严格主机密钥、参数安全引用、超时、stdin 管道）
config/     分层配置 + 一次性收集全部错误
registry/   集群注册表（集群身份的唯一来源）
```

两条硬规则：

1. **判据与取数分离**：`audit.Check` 是只读 `State` 的纯函数，可以完全离线单测；
   取数失败被显式记录在 `State` 的 `*Err` 字段里，再由判据转成 FAIL/WARN，绝不静默。
2. **业务包不打印、不决定退出码**：便于测试与复用；输出统一在 `cli` 与 `audit.Render`。

## 4. 为什么不再 shell 调用 kubectl

bash 版的三个真实故障：

| 故障 | 根因 | 现在 |
| --- | --- | --- |
| jsonpath 查询返回空、版本比较假 WARN | `kc()` 用 `$*` 拼参，远程 shell 二次解析吃掉引号 | `sshx` 逐参 `ShellQuote`；集群操作走 client-go，根本不拼 jsonpath |
| 假 FAIL（CA 指纹比较） | `MASTER='$(c_master …)\'` 多了一个反斜杠 | 类型化字符串 + 单测 |
| 假绿灯 | 取不到值时变量为空，空 == 空 通过 | 所有比较要求非空 + 格式校验（指纹必须 64 位十六进制） |

## 4.1 两条编排命令共用一套步骤实现

| 命令 | 步骤表 | 说明 |
| --- | --- | --- |
| `move` | preflight, snapshot, target-prep, source-cleanup⚠, detach⚠, render-proxy⚠, join⚠, verify | 有源集群 |
| `join` | preflight, target-prep, node-reset⚠(仅 `--reset`), render-proxy⚠, join⚠, verify | 无源集群 |

`target-prep` / `render-proxy` / `join` / `verify` 四个步骤是**同一份代码**，因此两条命令的
token 处理、代理渲染、join 命令与验收判据不会漂移；差异只在"有没有源集群"。
作业台账带 `kind` 字段，`resume` 以台账为准重建步骤表——否则接入作业会被当成平移而漏跑或多跑步骤。

## 5. 状态机与不变量

不变量（违反即事故）：

- **I1 顺序**：非破坏性步骤（preflight/snapshot/target-prep）永远在破坏性步骤之前；
- **I2 可回滚**：进入破坏性阶段前必须已有快照，且台账已落盘；
- **I3 身份唯一**：任一步之后，节点 CA 只能等于源 CA、目标 CA 之一，出现第三种即停止；
- **I4 门禁非空**：门禁读取的每个值都必须存在且合法，否则失败；
- **I5 幂等**：`snapshot`/`target-prep` 可重复执行；已 `ok` 的步骤在 `resume` 时跳过。

失败模式与恢复：

| 失败步 | 节点状态 | 恢复 |
| --- | --- | --- |
| preflight / snapshot / target-prep | 完全未动 | 修问题后重跑 |
| source-cleanup | 源集群对象已删，节点身份未动 | `resume` 继续（节点仍能自己拉回来） |
| detach / render-proxy | limbo（无身份，代理已指向目标） | `resume`；或 `rollback` 回源集群 |
| join / verify | 多半已加入目标 | `resume` 重跑 verify；必要时 `rollback` |

## 6. 台账格式

`jobs/<id>/job.json`（原子写：临时文件 + rename），`jobs/latest` 软链指向最近作业：

```json
{
  "id": "20261024-004512-mlops2maas",
  "from": "mlops", "to": "maas", "nodeName": "cn-192-168-3-54", "nodeIP": "192.168.3.54",
  "snapshot": "/root/tools/backup/rollback-pre-move-20261024-004512",
  "caHash": "sha256:…",
  "steps": [{"id": "preflight", "status": "ok", "elapsedMs": 1700}]
}
```

`jobs/.lock-<node>` 是节点级排它锁，防止两个作业同时动一台机器。

## 7. 阶段计划

### 与 bash 版（`legacy/`）的一致性锚点

`internal/move/scripts/mc01-node-join.sh` 与 `legacy/mc01-node-join.sh` 只差两处安全收紧：

1. 节点 → 控制面的第二跳由 `StrictHostKeyChecking=no` 改为 `accept-new` + 显式 known_hosts；
2. `ssh_master` 在建立控制连接前先 `mkdir -p -m 700 /root/.ssh`（strict 模式下 known_hosts 的
   父目录必须存在，否则控制连接直接失败）。

除这两处外逐字节相同（`legacy` 的 sha256 为 `96321dbd…`，内嵌版为 `7ecfc048…`，可用
`diff legacy/mc01-node-join.sh internal/move/scripts/mc01-node-join.sh` 复核），
因此 V0.1 的节点侧行为与 bash 版一致，差异集中在编排层（Go）。
`legacy/README.md` 提供逐项对照表与 diff 校验方法；legacy 里的脚本已冻结，不再修改。

**V0.1（当前）**——先把"生产可运维"做到位：类型化编排、硬门禁、台账、严格主机密钥、单测。
节点侧仍需 `kubeadm` 与少量文件操作，这部分复用**已验证**的实现：脚本内嵌进二进制，
运行时按 sha256 下发校验（节点上不再散落脚本，也不会版本漂移）。

**V0.2**——去掉 shell 依赖：

1. Go 原生实现节点侧动作：身份归档/恢复、运行时残留清理、`kubeadm join` 编排与失败诊断；
2. 代理渲染已在 Go 内完成（`renderNginxConf` / `renderNginxPod`，与线上逐字节一致），
   节点侧脚本随之缩减；
3. bootstrap token 的纯 API 实现（直接写 `bootstrap.kubernetes.io/token` Secret +
   本地计算 `--discovery-token-ca-cert-hash`），保留 `kubeadm` 作为对照路径以便平价验证；
4. 审计规则插件化、`--json` 事件流。

**V0.3**——多节点批量（分批 + 并发上限 + 逐台门禁）、维护窗口、Prometheus 指标。
