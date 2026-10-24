# k8s 节点移除 / 加入 速查总结（mlops ↔ maas）

## 一、两个集群

| | mlops | maas |
|---|---|---|
| 管理节点 | 192.168.3.31 | 192.168.3.21 |
| 控制面 | .31 / .32 / .33 | .21 / .22 / .23 |
| 计算节点 | 目前无 | .50 / .51 / .52 / .53 / **.54** |
| CA 公钥指纹（= join 的 CA hash） | `9b36ca80…9eb9` | `cfb35f3c…6675` |
| 版本与组件 | k8s v1.36.4、containerd 2.3.5、runc 1.4.3、Cilium（vxlan + cluster-pool）、kube-proxy nftables、nodelocaldns 169.254.25.10 | 同左 |

节点级配置两边**逐字节一致**：`/etc/kubernetes/kubelet-config.yaml`、`kubelet.env`、
`/etc/containerd/config.toml`（仅差本机 IP / 主机名）→ 跨集群平移**不改 kubelet 配置**。

## 二、四条原则

1. **不卸载组件**：只换“集群身份”，保留 kubelet/kubeadm/containerd/runc/crictl、CNI 二进制、镜像、systemd 单元。
2. **身份就四样东西**：`kubelet.conf`、`/etc/kubernetes/ssl/ca.crt`、`nginx.conf` + `manifests/nginx-proxy.yml`、
   `/var/lib/kubelet/pki/kubelet-client-current.pem`（外加 `bootstrap-kubelet.conf`）。
3. **先换 nginx 代理，再启 kubelet**（见坑 1）。
4. **摘除前必打快照**，随时可回滚。

## 三、标准流程（A′：一条命令；生产路径）

在**目标集群的任一控制面**上执行；编排器自带体检、硬门禁、台账、续跑与回滚：

| 命令 | 作用 |
|---|---|
| `mc01-node-move.sh plan --from <源> --to <目标> --node <IP\|名>` | 只读体检 + 打印每一步命令，**不改动任何东西** |
| `mc01-node-move.sh move --from <源> --to <目标> --node <IP> --yes` | 全流程自动执行，**30~40s** |
| `mc01-node-move.sh resume --job <id> --yes` | 中途失败后从**首个未成功步骤**续跑 |
| `mc01-node-move.sh rollback --job <id> --yes` | 按台账里的快照回滚到源集群 |
| `mc01-node-move.sh status` / `clusters` | 看作业台账 / 集群注册表 |

编排器内部按“顺序即安全”执行 7 步，每步都有**可判定的硬门禁**：

| # | 位置 | 动作 | 硬门禁 |
|---|---|---|---|
| 0 | 本机 | preflight（只读） | 本机=目标集群、节点=源集群、无租户负载、版本可互换、磁盘≥2G、kubectl 就绪、目标侧无残骸 |
| 1 | 节点 | `snapshot pre-move` | 快照目录必须可解析 |
| 2 | 本机 | `push-config` + `token` | token 的 CA hash 必须属于目标集群（防取错集群） |
| 3 | 源控制面 | `cleanup <node> --yes` | 源集群 Node 对象必须消失 |
| 4 | 节点 | `detach` | kubelet 已停 + `kubelet.conf` 已归档 + 容器已清空 |
| 5 | 本机 | `render-proxy` | kubelet 已停且旧身份已归档；节点代理 upstream == 目标控制面列表 |
| 6 | 节点 | `join`（`MASTER` + `SERVER_OVERRIDE=localhost:6443`） | join 成功 + 节点 CA 指纹 == 目标集群 |
| 7 | 本机 | `watch` + 两侧 `verify` | 目标集群 Ready + 节点自检 PASS=10 FAIL=0 |

**为什么是这个顺序**：`render-proxy` 会改写节点 `/etc/nginx/nginx.conf` 与 `/etc/kubernetes/manifests/nginx-proxy.yml`，
**并 `systemctl restart kubelet`**，所以它必须在“kubelet 已停 + 旧身份已归档”之后；`token` 则必须提前到破坏性步骤之前，
否则一旦 cleanup 之后取 token 失败，节点就悬空了。

**回滚**：`mc01-node-move.sh rollback --job <id>`（底层是 `/root/tools/backup/rollback-<tag>-<时间戳>/restore.sh`）。
旧客户端证书仍在有效期时**无需新 token**，kubelet 会自动重新注册 Node。

## 四、方案 A″：双身份预置切换（**备选 / 当前未启用**）

> 生产路径取 A′（§三）。节点上身份库 `/etc/kubernetes-identities/` **已删除**（消除双集群凭据常驻）；
> 脚本保留，`mc01-node-switch.sh stage <tag> --live` 可一条命令重建后重新启用。

把两套集群的“节点身份”各存一份在节点上（`/etc/kubernetes-identities/{maas,mlops}/`，0700/0600）；
切换 = 校验身份 → 清运行时残留 → `cp` 目标身份 → 启 kubelet。**不走 kubeadm join、不重启 containerd、不动节点级配置。**

| 项 | 实测值 |
|---|---|
| 身份内容（自包含） | `kubelet.conf`（指向本目录证书）、`kubelet-client.pem`（证书+私钥）、`ca.crt`、`nginx.conf`、`nginx-proxy.yml`、`certs.d/`、`identity.env` |
| 脚本单程耗时 | maas→mlops **11s**；mlops→maas **5s** |
| 控制面看到 Ready | **24~25s**（随后各 DaemonSet 30s 内全部 1/1） |
| 对比 A′（kubeadm join 流程） | 省掉 token 分发、配置推送、TLS 引导：**1.5~2 min → 5~11s** |

节点上执行：

| 命令 | 作用 |
|---|---|
| `mc01-node-switch.sh stage <tag> --live` | 用当前生效身份固化一套身份 |
| `mc01-node-switch.sh stage <tag> --snapshot <目录\|tar.gz>` | 从快照/归档固化一套身份 |
| `mc01-node-switch.sh list` / `show <tag>` | 查看两套身份与当前生效者 |
| `mc01-node-switch.sh switch <tag> [--dry-run] [--force]` | 切换 |
| `mc01-node-switch.sh verify` | 校验身份一致性 + 代理链路 |

**切换必须同时做的 4 件事**（少一件就 401 或连错集群）：
1. 落盘 `kubelet.conf` + `ssl/ca.crt` + `nginx.conf` + `nginx-proxy.yml`；
2. **同步 `/var/lib/kubelet/pki/kubelet-client-current.pem`**（见坑 4）；
3. 清运行时残留（复用 `mc01-node-join.sh hygiene`）；
4. 启 kubelet 后用**它实际加载的那份证书**请求目标集群 API，直到返回 200（= 注册成功）才算成功。

## 五、六个坑

1. **nginx-proxy（最致命）**：两侧 worker 的 `kubelet.conf` 都是 `server: https://localhost:6443`，cilium-agent 也是
   `KUBERNETES_SERVICE_HOST=127.0.0.1`。代理 upstream 不换，kubelet/cilium 会**连回旧集群**。
   → 顺序必须是“先换代理、后启 kubelet”，且 join 结尾用
   `openssl s_client -CAfile /etc/kubernetes/ssl/ca.crt -verify_return_error` 验明代理后面是本集群。
2. **运行时残留**：容器与沙箱、`/etc/cni/net.d`、`/var/lib/cni`、`/var/run/cilium`、
   `/sys/fs/bpf` 下 cilium 固定对象、`cilium_*`/`lxc*` 网卡、kube-proxy 与 cilium 的 nft 表 → 由 `detach` 统一清理。
3. **certs.d 差异**：maas 多内网仓库前缀（`192.168.3.111:5000`、`cr.mc01.example.com`）→ 由 `push-config` 同步。
4. **kubelet 的客户端证书“真身”不在 kubeconfig 里**：开启 `rotateCertificates` 时，kubelet 从
   `--cert-dir`（默认 `/var/lib/kubelet/pki`）的 `kubelet-client-current.pem` 读取客户端证书，
   `kubelet.conf` 里的 `client-certificate` 路径**不生效**。只换 kubeconfig 会拿旧集群证书去认证，
   表现为 `Unable to register node with API server err="Unauthorized"`（本次演练实测踩中）。
   → 两处必须同源，`switch` 已内置同步 + 一致性校验。
5. **目标侧的历史残骸会被“就地沿用”**：A′ 只在**源侧**做删除（Node/CiliumNode/CSR）。若目标集群还留着该节点的旧对象
   （上一次 A″ 双身份、上次迁移中断、手工 reset 不彻底），kubeadm join 会直接接上旧对象：旧 podCIDR/标签/污点被保留，
   且 `CiliumNode.spec.ipam`（Cilium 实际分 IP 的块）可能与 `Node.spec.podCIDR` **不一致**
   （本次实测：IPAM `172.24.4.0/24` vs podCIDR `172.24.6.0/24`）。
   → 编排器已加门禁：默认拒绝，`--clean-target` 先删干净再加入（干净加入后两者一致，实测均为 `172.24.10.0/24`）。
6. **节点上的自检不能用硬编码控制面当判据**：`mc01-node-join.sh` 的 `MASTER` 默认值是 `192.168.3.31`（mlops），
   节点在 maas 时自检会把**正确的** CA 判成 `FAIL`（假红灯，本次实测）：PASS=8 WARN=1 FAIL=1。
   → 已改为以“与节点自身 `/etc/kubernetes/ssl/ca.crt` 比对”为硬判据，MASTER 交叉校验仅在显式传入时做；修复后 PASS=10 FAIL=0。

## 六、2026-10-23 实测（54：mlops → maas）

* 摘除 mlops：node / CiliumNode / Lease / CSR 全清，mlops 回到 3 控制面 0 worker。
* `detach`：清 11 个容器 + 5 个沙箱；kubelet/containerd/runc/镜像全部保留。
* 加入 maas：**22 秒 Ready**，新 podCIDR `172.24.8.0/24`，8 个 Pod 落位；
  DNS、ClusterIP 正常；54 ↔ `.50` 双向 ping **0% 丢包**。
* 代理链校验：`Verify return code: 0 (ok)`。

### A′ 编排器实测（同日，54 往返 4 次，`--yes` 全程无人工介入）

| # | 方向 | 总耗时 | join | verify | 控制面 Ready | 节点自检 | 备注 |
|---|---|---|---|---|---|---|---|
| 1 | maas→mlops（首跑） | 14s ❌ | 失败 | — | — | — | 编排 bug：`join-env` 生成在控制面、却在节点上 source → 已修 |
| 2 | maas→mlops（resume 续跑） | 30s | 9s | 21s | 20s | — | **从断点续跑成功**；join 沿用目标侧旧 CiliumNode（见坑 5） |
| 3 | maas→mlops（`--clean-target`） | 31s | 8s | 12s | 20s | PASS=9 FAIL=1 | FAIL 是自检拿硬编码 MASTER 当判据（见坑 6），已修 |
| 4 | mlops→maas（最终） | 35s | 8s | 22s | 20s | **PASS=10 FAIL=0** | 结束停在 maas；podCIDR 与 CiliumNode IPAM 一致（均 `172.24.10.0/24`） |

* 单步耗时（第 4 次）：snapshot 0s → target-prep 1s → source-cleanup 1s → detach 1s → render-proxy 2s → join 8s → verify 22s。
* 与 A″ 对比：**A″ 5~11s / Ready 24~25s** vs **A′ 编排后 30~40s（含全部校验）**——差距约 10~15s，此时可靠性成为主导因素。

### A″ 双身份切换实测（同日，54 往返多次）

| 程 | 方向 | 脚本耗时 | 注册成功 | 控制面 Ready | 备注 |
|---|---|---|---|---|---|
| 1 | maas→mlops（首跑） | 11s | ❌ 401 | — | 只换 kubeconfig，kubelet 仍从 pki 加载 maas 证书（坑 4） |
| 2 | maas→mlops（修复后） | 7s | ✅ | — | 节点 Ready；4 个 mlops DaemonSet Running；podCIDR `172.24.6.0/24` |
| 3 | mlops→maas | 4s | ✅ | — | 8 个 DaemonSet 全部 1/1 |
| 4 | maas→mlops（最终脚本） | 11s | ✅ | 25s | — |
| 5 | mlops→maas（最终脚本） | 5s | ✅ | 24s | 收尾停在 maas；podCIDR 复用 `172.24.8.0/24` |

* 全程**不用 token、不做 kubeadm join**；客户端证书未变，仅做文件替换。
* 节点本身无 GPU（`nvidia.com/gpu` 为空、无 GPU 硬件），**GPU 栈拉起时延仍未测**。
## 七、遗留隐患

1. **两集群 CIDR 完全重叠**（Pod `172.24.0.0/13`、Service `172.23.0.0/16`，多个 `/24` 重复分配）。
   集群内互访正常，**跨集群不要用 pod IP 直连**；彻底解决需改其中一个集群的 CIDR。
2. **两边 inventory 都曾声明 54**：mlops 侧已注释（备份 `inventory.ini.bak-20261023-104809`）；
   maas 侧本来就含 54，与现状一致。
3. 反复平移会累积快照与备份，均在 `/root/tools/backup/`，建议定期清理。
4. **A″ 特有**：①两套集群的凭据常驻同一台节点，节点上跑租户容器时需评估越权面（故身份目录 0700/0600）；
  ②客户端证书 1 年有效、且**只在“激活期间”轮转**，长期停用的那套会过期 → 切换前脚本有门禁（剩余 <30 天拒绝），兜底用 `mc01-node-join.sh join` 重发证。
5. **A′ 特有**：①每次平移都会删源侧 Node 对象（标签/年龄/告警历史断了，但 NFD 的 NodeFeatureRule 会自动重贴 `scclabs.dev/node-pool=share`，实测已验证）；
   ②依赖源控制面可达 + token（24h TTL）；③编排器需要一份集群注册表（tag → 控制面 IP + CA 指纹）。

## 八、只读巡检与注册表

| 项 | 说明 |
|---|---|
| 注册表 | `/root/tools/mc01-clusters.conf`：`tag\|控制面主IP\|控制面IP列表\|CA公钥sha256`；平移与巡检共用，格式/tag/指纹错一律拒绝执行 |
| 巡检 | `/root/tools/mc01-node-audit.sh [--quiet] [--node <ip>]` —— 只读；查注册表漂移、CA 轮换、版本分叉、证书剩余天数、代理 upstream 是否指错集群、节点双归属、磁盘/备份堆积 |
| 退出码 | `0` = 无 FAIL；`1` = 有 FAIL（可挂告警） |
| 定时 | 两台控制面已装 `mc01-node-audit.timer`（每天 06:10 + 随机 10min，日志 `logs/audit-YYYYMM.log`，留 60 天） |
| 实测 | 两台控制面 `PASS=35 WARN=0 FAIL=0`；把注册表 CA 指纹改错 → 立即 FAIL + 退出码 1 |
