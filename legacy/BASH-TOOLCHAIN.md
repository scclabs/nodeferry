# mc01 集群：手工接入计算节点（不使用 kubespray）

本目录脚本用于在 **kubespray 2.32.0 部署的 mc01 集群**里，用**纯 kubeadm join** 接入/平移计算节点（不跑 ansible / scale.yml）。

| 脚本 / 文件 | 运行位置 | 作用 |
|------|----------|------|
| `mc01-node-join.sh` | 计算节点 | `check` / `prepare` / `purge` / `join` / `verify` / `reset` / `snapshot` / `detach` / `rollback` / `hygiene` |
| `mc01-join-admin.sh` | 控制面 | `status` / `token` / `precheck` / `push-config` / `render-proxy` / `watch` / `verify` / `cleanup` |
| `mc01-node-move.sh` | **目标集群控制面** | 跨集群平移一条命令（§七）：`plan` / `move` / `resume` / `rollback` / `status` / `clusters` |
| `mc01-node-audit.sh` | 任一控制面 | **只读**巡检（§八），可挂 systemd timer |
| `mc01-clusters.conf` | 所有控制面 | 集群注册表（tag ↔ 控制面 / CA 指纹），平移与巡检共用 |
| `mc01-node-switch.sh` | 计算节点 | A″ 双身份切换（§六，**备选/当前未启用**） |
| `systemd/` | 控制面 | 巡检 timer 单元文件 |

两台节点的 `/root/tools/` 下各放了一份（互为备份，也便于用控制面把节点脚本分发给后续新节点）。

---

## 一、为什么不能直接 `kubeadm join`

2026-10-23 10:07 在 192.168.3.54 上直接执行

```
kubeadm join 192.168.3.101:6443 --token 704pml... \
  --discovery-token-ca-cert-hash sha256:9b36ca80... \
  --cri-socket unix:///run/containerd/containerd.sock \
  --ignore-preflight-errors=DirAvailable--etc-kubernetes-manifests --v=5
```

失败于三条 fatal preflight：

| preflight 报错 | 真实原因 |
|----------------|----------|
| `FileAvailable--etc-kubernetes-kubelet.conf` | 节点上留着 **另一个集群** 的身份 `/etc/kubernetes/kubelet.conf-maas`（MAAS/ansible 流程留下的 `-maas` 与 `~` 备份） |
| `FileAvailable--etc-kubernetes-pki-ca.crt` | `/etc/kubernetes/ssl/ca.crt-maas` 是旧集群 CA：公钥指纹 `cfb35f3c…36675`，而本集群 CA 是 `9b36ca80…9eb9` |
| `Port-10250` | 旧 kubelet 仍在跑，且日志刷 `node "cn-192-168-3-54" not found` + `x509: certificate signed by unknown authority` |

结论：这不是"命令写错"，而是节点带着**外来集群的旧身份**。必须先把旧身份挪走再 join。
kubespray 平时能成功，是因为它在 preflight 忽略列表里默认带上了这些项，而我们手工 join 必须自己带上（脚本已内置）。

另外两个本集群特性必须照顾到：

1. `kube_cert_dir = /etc/kubernetes/ssl`，且 `/etc/kubernetes/pki → ssl` 是**符号链接**；
   kubelet 的 `clientCAFile: /etc/kubernetes/ssl/ca.crt` 必须存在 —— `kubeadm join` 会把集群 CA 写到
   `/etc/kubernetes/pki/ca.crt`，因符号链接即等同写到 `ssl/ca.crt`，所以用命令行 join 即可满足，无需 `--config`。
2. Cilium `values.yml` 里 `k8sServiceHost: "127.0.0.1"`，而 **nginx-proxy 本地代理只部署在 worker 上**
   （kubespray 里控制面节点没有这个静态 Pod）。所以新节点必须先有
   `/etc/kubernetes/manifests/nginx-proxy.yml` + `/etc/nginx/nginx.conf`（upstream = 各控制面 `:6443`），
   否则节点永远 `NotReady`。这两个文件**不能从控制面节点拷贝**（控制面上没有），
   用 `mc01-join-admin.sh render-proxy <节点IP>` 按当前控制面清单现场渲染下发。

---

## 二、标准流程

```bash
# ── 控制面 192.168.3.31 ────────────────────────────────────────────
cd /root/tools
./mc01-join-admin.sh status                 # 集群/节点/CA 指纹/DS 总览
./mc01-join-admin.sh precheck 192.168.3.54  # 同名 node / IP 占用 / 残留 CSR / token
./mc01-join-admin.sh token --ttl 24h        # 产出 join 命令 + /root/tools/join-env-YYYYMMDD.sh
./mc01-join-admin.sh push-config 192.168.3.54   # 推 containerd 配置/certs.d/runc/CNI 到节点暂存区
./mc01-join-admin.sh render-proxy 192.168.3.54  # 需要时才用：重渲染本地 API 代理

# ── 新节点 192.168.3.54 ───────────────────────────────────────────
cd /root/tools
./mc01-node-join.sh check                   # 只读体检，预测会命中哪些 preflight
./mc01-node-join.sh prepare                 # 幂等补齐 sysctl/模块/hosts/运行时/CNI/镜像
./mc01-node-join.sh purge                   # 归档旧身份（停 kubelet）
set -a; . /root/tools/join-env-$(date +%Y%m%d).sh; set +a
./mc01-node-join.sh join
./mc01-node-join.sh verify

# ── 回到控制面 ────────────────────────────────────────────────────
./mc01-join-admin.sh watch  cn-192-168-3-54
./mc01-join-admin.sh verify cn-192-168-3-54
```

要点：

* `purge` **只挪不删**，全部归档到 `/root/tools/backup/<主机名>-<时间戳>/`；
  保留 kubespray 侧的 `/etc/kubernetes/kubelet.env`、`kubelet-config.yaml`、
  `/etc/kubernetes/manifests/nginx-proxy.yml`、`/etc/nginx/nginx.conf`。
* `join` 默认忽略列表（与 kubespray 手工 join 对齐）：
  `DirAvailable--etc-kubernetes-manifests,FileAvailable--etc-kubernetes-kubelet.conf,FileAvailable--etc-kubernetes-pki-ca.crt,Port-10250`。
* `join` 前置会校验 CA 指纹：`JOIN_TOKEN_CACERT_HASH` vs 本机 `ca.crt` vs 控制面 `ca.crt`，
  三者不一致直接拒绝（防 token 来自别的集群）。
* `join` 成功后脚本会 `systemctl daemon-reload && restart kubelet`，
  因为本镜像是 kubespray 的 systemd 单元（`EnvironmentFile=/etc/kubernetes/kubelet.env`），
  kubeadm 自己的 `kubelet-start` 阶段对此单元可能是 no-op。

---

## 三、2026-10-23 实际执行记录（成功）

| 时间 | 位置 | 动作 | 结果 |
|------|------|------|------|
| 10:23:41 | .31 | `token --ttl 24h` | token `mntir6.…5022ph`，CA hash 校验一致，写入 `/root/tools/join-env-20261023.sh` |
| 10:23:42 | .54 | `purge` | 归档 9 项（`kubelet.conf-maas`、`kubeadm-client.conf*`、`ssl/ca.crt-maas`、`/var/lib/kubelet/pki/*`、`config.yaml`、`kubeadm-flags.env`）→ `/root/tools/backup/cn-192-168-3-54-20261023-102342/` |
| 10:23:48 | .54 | `join` | 成功；`kubelet.conf` 生成，kubelet active |
| 10:24:09 | .54 | TLS 引导 | 客户端证书 `CN=system:node:cn-192-168-3-54`（kubelet 证书轮转为 `client-certificate: /var/lib/kubelet/pki/kubelet-client-current.pem`） |
| 10:24:3x | .54 | hosts 修正 | 补 `127.0.1.1 cn-192-168-3-54`，主机名解析从 20s 降到 2ms |
| ~10:24:30 | 集群 | 节点 Ready | `cn-192-168-3-54` Ready，21s 内 5 个系统 Pod 全部 Running（cilium / cilium-envoy / kube-proxy / nginx-proxy / nodelocaldns） |
| 10:26 | 集群 | 功能实测 | Pod IP `172.24.3.167`（CiliumNode podCIDR `172.24.3.0/24`）；DNS 解析 `kubernetes.default → 172.23.0.1` 正常；HTTPS ClusterIP 返回 `ok`；跨节点 Pod 网络 ping 控制面 Pod `172.24.0.190` 0% 丢包 |

最终状态：

```
NAME              STATUS   ROLES           AGE   VERSION   INTERNAL-IP    CONTAINER-RUNTIME
mn-192-168-3-31   Ready    control-plane   ...   v1.36.4   192.168.3.31   containerd://2.3.5
mn-192-168-3-32   Ready    control-plane   ...   v1.36.4   192.168.3.32   containerd://2.3.5
mn-192-168-3-33   Ready    control-plane   ...   v1.36.4   192.168.3.33   containerd://2.3.5
cn-192-168-3-54   Ready    <none>          ...   v1.36.4   192.168.3.54   containerd://2.3.5
```

DaemonSet 覆盖均 `4/4`：cilium、cilium-envoy、kube-proxy、nodelocaldns。

### 已知无害告警（集群共性，不必处理）

* `Failed to start node shutdown manager … InhibitDelayMaxSec … current value is 30s`：
  kubelet 配置 `shutdownGracePeriod: 60s` 与 logind 的 30s 不匹配，控制面节点同样出现；
  只影响"优雅关机"特性，不影响调度/驱逐。
* `invalid capacity 0 on image filesystem`：启动期一次性告警，控制面同样出现，之后不再复现。

---

## 四、给后续新节点的提示

* 新节点若要复用 54 上的运行时资产，可直接把 `/root/tools/staging`（123M：containerd 配置 +
  certs.d 镜像加速 + `/opt/cni/bin` + runc）拷过去，再跑 `mc01-node-join.sh prepare`。
* 新节点必备三样，缺一不可：`nginx-proxy.yml`+`nginx.conf`（本地 API 代理）、
  certs.d 镜像加速、`/opt/cni/bin`（含 `cilium-cni`）。
* 千万不要在新节点上跑 `kubeadm reset` 后不清 `-maas`/`~` 备份：那正是本次故障的成因。
  统一用 `mc01-node-join.sh purge` 或 `reset`。
* join 失败要重试时：控制面 `mc01-join-admin.sh cleanup <name>` 摘掉 node 对象与残留 CSR，
  节点侧 `purge` 后再 join。

---

## 五、跨集群平移：把节点从 mlops 挪到 maas（2026-10-23 实测记录）

### 为什么"直接 join"会出事

mlops（CP `.31/.32/.33`）与 maas（CP `.21/.22/.23`）**同版本同构**：k8s v1.36.4、
containerd 2.3.5、Cilium（`ipam=cluster-pool` + `routing-mode=tunnel/vxlan` +
`kube-proxy-replacement=false`）、kube-proxy `nftables`、Service `172.23.0.0/16`、
Pod `172.24.0.0/13`、nodelocaldns `169.254.25.10`。

两边**节点级配置逐字节一致**：`/etc/kubernetes/kubelet-config.yaml`、`kubelet.env`、
`/etc/containerd/config.toml` 只差本机 IP/主机名 —— 所以平移**不需要改写 kubelet 配置**。

但有三个必须处理的点：

1. **nginx-proxy 是最大的坑**。两边 worker 都靠本地代理接 API：
   `kubelet.conf` 的 `server: https://localhost:6443`，cilium-agent 的
   `KUBERNETES_SERVICE_HOST=127.0.0.1`。54 原来的 `/etc/nginx/nginx.conf` upstream 指向
   mlops（`.31/.32/.33`）；**只改 kubelet.conf 不换代理，kubelet/cilium 会连回上一个集群**。
   顺序必须是"**先换代理，再启 kubelet**"，且 join 后要用证书链校验代理后面到底是谁。
2. **旧集群运行时残留**：容器/沙箱、`/etc/cni/net.d`、`/var/lib/cni`、`/var/run/cilium`、
   `/sys/fs/bpf` 下 cilium 固定对象、`cilium_*`/`lxc*` 网卡、kube-proxy/cilium 的 nft 表，
   不清干净会让新集群的 agent 打架。
3. **certs.d 差异**：maas 比 mlops 多内网仓库前缀（`192.168.3.111:5000`、
   `cr.mc01.example.com`），需要从目标集群同步。

> 顺带一个事实：54 原本就是 maas 的节点 —— 归档的 `ca.crt-maas` 指纹
> `cfb35f3c…36675` 与 maas CA 完全一致，maas 的 `/root/.kube/config` 时间也是 `10-11 17:39`。

### 新增子命令（`mc01-node-join.sh`）

| 子命令 | 作用 |
|---|---|
| `snapshot [tag]` | 把当前集群身份+配置打包到 `/root/tools/backup/rollback-<tag>-<ts>/`，并生成 `restore.sh` |
| `detach` | 打快照 → 停 kubelet → 清容器/沙箱 → 清 CNI/BPF/nft 残留 → 归档身份文件。**组件与镜像一律保留** |
| `rollback [dir]` | 清当前集群残留 → 解包快照 → 重启 containerd/kubelet。旧客户端证书仍在有效期，**不需要新 token** |

`join` 新增：

* `SERVER_OVERRIDE=localhost:6443` —— join 成功后把 `kubelet.conf` 的 server 改写成该值
  （对齐 kubespray worker 约定），并重启 kubelet。
* join 结尾**强制做代理链路校验**：`curl -k https://127.0.0.1:6443/healthz`
  \+ `openssl s_client -CAfile /etc/kubernetes/ssl/ca.crt -verify_return_error`。
  只有证书链校验通过，才能证明 `127.0.0.1:6443` 后面是**本集群**而不是上一个集群。

`mc01-join-admin.sh` 的 `render-proxy` 现在与 kubespray 模板**逐字节一致**
（含 `nginx-cfg-checksum` 注解，值为 `nginx.conf` 的 sha1，用于触发静态 Pod 重建）——
已通过与 maas 现有 worker `.50` 的文件比对（`sha1=87464a42…`，md5 相同）。

### 本次执行记录

| 时间 | 位置 | 动作 | 结果 |
|---|---|---|---|
| 10:42:34 | .54 | `snapshot mlops` | `/root/tools/backup/rollback-mlops-20261023-104234`（CA `9b36ca80…`） |
| 10:42:3x | .31 / .21 | 两边各取 token | mlops 回滚 token `d75n62.…`；maas token `882x0j.…`（CA hash `cfb35f3c…`） |
| 10:42:4x | .21 → .54 | `push-config` | maas 的 containerd 配置与 certs.d（含内网仓库前缀） |
| 10:42:5x | .31 | `cleanup cn-192-168-3-54 --yes` | node / CiliumNode / Lease / CSR 全清；**mlops 回到 3 CP + 0 worker** |
| 10:42:52 | .54 | `detach` | 清 11 容器 + 5 沙箱、清 CNI/BPF/nft、归档身份 → `detach-cn-192-168-3-54-20261023-104252` |
| 10:43:13 | .21 → .54 | `render-proxy` | upstream 换成 `.21/.22/.23`，与 maas worker 母本逐字节一致 |
| 10:45:50 | .54 | `join` + `SERVER_OVERRIDE` | 成功；CA 校验 `cfb35f3c…`；无主机名停顿（hosts 已修） |
| 10:46:12 | maas | 节点 Ready | **22 秒** Ready；新 podCIDR `172.24.8.0/24`；8 个 Pod 落位（含 nfd / csi-nfs / spegel） |
| 10:46:5x | maas | 功能实测 | Pod IP `172.24.8.239`；DNS、ClusterIP 正常；54 ↔ `.50` 双向 ping **0% 丢包** |

平移后 54 上的组件状态（**未卸载任何东西**）：kubelet v1.36.4、kubeadm v1.36.4、
containerd 2.3.5、runc 1.4.3，服务均 active + enabled，16 个镜像保留；
`kubelet.conf server = https://localhost:6443`，CA = `cfb35f3c…`。

### 回滚方法（一条命令）

```bash
/root/tools/backup/rollback-mlops-20261023-104234/restore.sh
```

它会清掉 maas 残留、恢复 mlops 身份与 mlops 版 nginx 代理、重启组件。
旧客户端证书有效期到 2027-10-23，kubelet 会自动重新注册 Node；
若证书已过期，再用 `JOIN_URL=192.168.3.31:6443 JOIN_TOKEN=… mc01-node-join.sh join` 即可。

### 两集群共存的两个固有隐患（非本次引入）

1. **CIDR 完全重叠**：Pod `172.24.0.0/13`、Service `172.23.0.0/16` 两边相同，且
   mlops `.31/.32/.33` 的 `172.24.0/1/2.0/24` 与 maas `.22/.50/.51` 重复分配。
   两集群都是 vxlan tunnel、各走本集群 FDB，**集群内互访正常**（本次实测 0% 丢包），
   但**跨集群不要用 pod IP 直连**（会命中错误节点）。要彻底消除需改其中一个集群的 CIDR，
   属于大动作。
2. **两个 inventory 都曾声明 54**：已把 mlops（`.31`）inventory 里的 54 注释掉
   （备份 `inventory.ini.bak-20261023-104809`），避免将来误跑 `scale.yml` 把它拉回 mlops；
   maas（`.21`）inventory 本来就含 54，与现状一致。

### 已知无害告警

* kubelet 启动期 `Failed to start node shutdown manager …`、`invalid capacity 0 on image filesystem`：
  两集群控制面同样出现，属共性。
* 删除测试 Pod 后的 `DeleteContainer returned error … not found`、
  `failed to read memory cgroup config for the pod`：清理瞬间的竞态噪声。
* 节点刚注册时 `object <ns>/kube-root-ca.crt not registered`：root-ca 发布控制器尚未同步到该
  kubelet 缓存，几秒后自愈。

## 六、双身份预置切换（方案 A″，**备选 / 当前未启用**）

> **现状**：生产路径已定为 A′（第七章）。节点上的双身份库 `/etc/kubernetes-identities/` **已删除**，
> 从而消除「两套集群凭据常驻同一台节点」的越权面。脚本保留：需要时 `mc01-node-switch.sh stage <tag> --live`
> 一条命令即可重建身份库重新启用（适合演练/高频回切/控制面不可达时）。

上面第五章每平移一次要 1.5~2 min（取 token → 推配置 → 渲染代理 → `kubeadm join`）。
若两套控制面基本不变、只是按工作日波峰/波谷在同一批 GPU 节点间来回划拨，
可把**两套身份各存一份在节点本地**，切换只换文件：**单程 5~11s，控制面看到 Ready 24~25s**。

### 身份库布局（每套自包含）

```
/etc/kubernetes-identities/<tag>/       0700
  kubelet.conf        已改写：client-certificate/key 指向本目录的 kubelet-client.pem
  kubelet-client.pem   客户端证书 + 私钥（合并 PEM）
  ca.crt              该集群 CA（指纹写入 identity.env）
  nginx.conf           本地代理（upstream = 该集群控制面）
  nginx-proxy.yml     静态 Pod，带与 nginx.conf 匹配的 nginx-cfg-checksum
  certs.d/             containerd 仓库前缀（切换时取并集，只增不删）
  identity.env         tag / server / CA 指纹 / 控制面 IP / 证书到期 / 各文件 sha256
```

### 命令（节点上执行）

| 命令 | 作用 |
|---|---|
| `mc01-node-switch.sh list` / `show <tag>` | 查看两套身份、当前生效者、证书剩余天数 |
| `mc01-node-switch.sh stage <tag> --live` | 以当前生效身份为源固化一套身份 |
| `mc01-node-switch.sh stage <tag> --snapshot <目录\|tar.gz>` | 从 rollback 快照 / detach 归档固化（可加 `--nginx/--manifest` 补齐） |
| `mc01-node-switch.sh switch <tag> [--dry-run] [--force]` | 切换（`--dry-run` 只校验并打步骤） |
| `mc01-node-switch.sh verify` | 校验身份一致性 + 代理链路 + kubelet 实际加载的证书 |

切换内部顺序：①校验身份（文件齐全 / CA 自洽 / 证书 CN = `system:node:<host>` / 剩余 ≥30 天）
→ ②备份当前身份 → ③`mc01-node-join.sh hygiene` 清运行时残留 → ④落盘身份 + 同步证书
→ ⑤启 kubelet，等「用 kubelet 实际加载的证书请求目标集群 API」返 **200**。

### 坑 4（本次演练实测踩中，A″ 必知）

kubelet 开启 `rotateCertificates` 时，客户端证书**实际从 `--cert-dir`（默认 `/var/lib/kubelet/pki`）
的 `kubelet-client-current.pem` 读取**，`kubelet.conf` 里的 `client-certificate` 路径**不生效**。
只换 kubeconfig 会拿**旧集群的证书**去认证，表现为：

```
"Unable to register node with API server" err="Unauthorized"
```

（本次首先就是这个：代理已指向 mlops、证书本身也合法，但 kubelet 仍加载 pki 里的 maas 证书。）
→ `switch` 已内置：同步 pki 下那份 + `verify` 比对两者是否同源。

### 2026-10-23 往返实测（54）

| 程 | 方向 | 脚本单程 | 注册 | 控制面 Ready |
|---|---|---|---|---|
| 1 | maas → mlops（首跑） | 11s | ❌ 401 | — |
| 2 | maas → mlops（修复后） | 7s | ✅ | — |
| 3 | mlops → maas | 4s | ✅ | — |
| 4 | maas → mlops（最终脚本） | 11s | ✅ | 25s |
| 5 | mlops → maas（最终脚本） | 5s | ✅ | 24s |

* 全程**不用 token、不做 kubeadm join**，只做文件替换；DS 在 Ready 后 ~30s 内全部 1/1。
* 收尾停在 **maas**，podCIDR 复用 `172.24.8.0/24`。
* 环境无 GPU 卡，**GPU 栈（device-plugin / 容量上报）拉起时延仍未测**。

---

## 七、一条命令完成平移（`mc01-node-move.sh`，A′ 编排，生产路径）

**决策背景**：从生产可靠性/稳定性看，**A′（每次现场签发身份 + 源侧删干净）优于 A″**——不引入证书冻结、
配置漂移、双集群凭据同驻等长期依赖。A′ 的唯一短板是那 7 步人工编排（跨 3 台机器、顺序错了就会串集群），
所以把它收敛成**一条命令**：既省人工，也把"人可能搞错的顺序"固化成代码。

### 前置：集群注册表

`/root/tools/mc01-clusters.conf` 是**唯一的集群身份真相来源**（`tag|控制面主IP|控制面IP列表|CA公钥sha256`），
平移与巡检共用；格式错、tag 打错、CA 指纹过期都会**拒绝执行**并指名道姓。改集群先改它。

### 用法（在**目标集群的任一控制面**上执行）

```bash
# 只读体检 + 打印将执行的每一步（不改动任何东西）
/root/tools/mc01-node-move.sh plan --from maas --to mlops --node 192.168.3.54

# 真执行（30~40s，全程无人工介入）
/root/tools/mc01-node-move.sh move --from maas --to mlops --node 192.168.3.54 --yes

/root/tools/mc01-node-move.sh resume   --job <id> --yes   # 失败后从首个未成功步骤续跑
/root/tools/mc01-node-move.sh rollback --job <id> --yes   # 按台账快照回滚到源集群
/root/tools/mc01-node-move.sh status   --job <id>         # 台账（每步 rc 与耗时）
/root/tools/mc01-node-move.sh clusters                    # tag → 控制面 / CA 指纹
```

| 选项 | 说明 |
|---|---|
| `--yes` / `-y` | 非交互确认（`move` / `rollback` 必填） |
| `--dry-run` | 等同 `plan`：只体检 + 打印命令 |
| `--clean-target` | **目标集群有该节点的历史残骸时先删干净再加入**（推荐；见坑 5） |
| `--force` | 允许节点上有非 DaemonSet 负载；并允许沿用目标侧残骸 |
| `--allow-skew` | 允许节点与目标集群 kubelet/containerd/runc 版本不一致（默认拒绝） |
| `--continue` | 多节点：某台失败后继续下一台（默认停止） |
| `--auto-rollback` | 破坏性步骤失败时自动回滚该节点到源集群 |
| `--timeout N` | `watch` 超时（默认 300s） |
| `--node a,b` | 多台节点顺序执行（也可重复给 `--node`） |

### 内部步骤（顺序即安全）

| # | 位置 | 动作 | 硬门禁 |
|---|---|---|---|
| 0 | 本机 | preflight（只读 10 项） | 本机=目标集群（CA 指纹）、节点=源集群、无租户负载、版本可互换、磁盘≥2G、kubectl 就绪、目标侧无残骸 |
| 1 | 节点 | `mc01-node-join.sh snapshot pre-move` | 快照目录可解析（回滚锚点） |
| 2 | 本机 | `mc01-join-admin.sh push-config` + `token` | token 的 CA hash 必须属于目标集群（防取错集群） |
| 3 | 源控制面 | `mc01-join-admin.sh cleanup <node> --yes` | 源集群 Node 对象必须已消失 |
| 4 | 节点 | `mc01-node-join.sh detach` | kubelet 已停 + `kubelet.conf` 已归档 + 容器已清空 |
| 5 | 本机 | `mc01-join-admin.sh render-proxy` | kubelet 已停且旧身份已归档；节点代理 upstream == 目标控制面列表 |
| 6 | 节点 | `mc01-node-join.sh join` | join 成功 + 节点 CA 指纹 == 目标集群 |
| 7 | 本机 | `watch` + 两侧 `verify` | 目标集群 Ready + 节点自检 PASS=10 FAIL=0 |

关键顺序：**`render-proxy` 会 `systemctl restart kubelet`**，必须放在 detach 之后；**`token` 必须在 cleanup 之前**拿到，
否则 cleanup 失败后节点悬空。台账 `jobs/<jobid>/{meta,steps.log}` + 日志 `logs/move-*.log` + `flock` 单实例锁。

### 实测（2026-10-23，54 往返 4 次）

| # | 方向 | 总耗时 | join | verify | 控制面 Ready | 节点自检 |
|---|---|---|---|---|---|---|
| 1 | maas→mlops（首跑） | 14s ❌ | 失败 | — | — | — |
| 2 | maas→mlops（resume 续跑） | 30s | 9s | 21s | 20s | — |
| 3 | maas→mlops（`--clean-target`） | 31s | 8s | 12s | 20s | PASS=9 FAIL=1 |
| 4 | mlops→maas（最终） | 35s | 8s | 22s | 20s | **PASS=10 FAIL=0** |

对比人工 7 步（~1.5~2 min，多处需人判断）与 A″ 切换（5~11s / Ready 24~25s）：
**A′ 编排后 30~40s，差距只剩 10~15s**，可靠性成为主导因素。

### 本次演练暴露并修掉的 4 个坑（都在编排器/自检里）

1. **`join-env` 位置错**：文件生成在**控制面**，而 join 在**节点**上执行并去 source 它 → 改为先以 0600 下发到节点、
   source 完立即删除（token 不进命令行、不落日志）。
2. **`resume` 又建了一个新作业**：`job_new` 覆盖了 `JOB_ID`，导致原台账的 `JOIN_ENV`/`SNAPSHOT` 丢失。
   → resume 现在复用原作业；断点判定改为"**首个非 rc=0 的步骤**"（原来取最后一步，遇到失败的 join 会错误跳到 verify）。
3. **目标侧残骸被就地沿用**（见总结文档坑 5）：A′ 只清源侧；目标集群若留有旧 Node/CiliumNode（A″ 遗留、迁移中断），
   join 会直接接上——实测出现 `CiliumNode.ipam=172.24.4.0/24` 与 `Node.podCIDR=172.24.6.0/24` **口径不一致**。
   → 新增门禁 + `--clean-target`（清干净后两者一致，实测均 `172.24.10.0/24`）。
4. **自检假红灯**：`mc01-node-join.sh` 的 `MASTER` 默认值是 `192.168.3.31`，节点在 maas 时把**正确的** CA 判成 FAIL。
   → 改为以"与节点自身 `/etc/kubernetes/ssl/ca.crt` 比对"为硬判据，MASTER 交叉校验只在显式传入时做。

> 另有一个**只有踩过才知道**的 shell 坑：`exec 9>"$LOCK" 2>/dev/null` 里 `exec` 的重定向是**持久的**，
> 会把脚本 fd 2 永久重定向到 /dev/null —— 表现是"该报错的时候一声不吭"。
> 正确写法：`{ exec 9>"$LOCK"; } 2>/dev/null || true`。

---

## 八、只读巡检 + 每日定时（`mc01-node-audit.sh`）

**只读、无副作用**（出错只报不改），故可无人值守定时跑。它只查"会导致迁移失败或静默错配"的东西：

| 类别 | 检查项 |
|---|---|
| 注册表 | 格式、tag 重复、tag 是否存在 |
| 集群 | 控制面可达、**实际 CA 指纹 == 注册表**、`readyz`、非 Ready 节点、kubelet/运行时版本是否分叉 |
| 节点（worker） | kubelet active、CA 指纹归属、**客户端证书剩余天数**（<30 天 WARN，<7 天 FAIL）、**nginx 代理 upstream 是否指向自己所归属的集群**（半切换残留）、staging 占用 |
| 双归属 | 同一节点名是否同时存在于两套集群（A″ 遗留 / 清理不彻底 ⇒ 迁移前必须 `--clean-target`） |
| 本机 | 磁盘余量、backup/logs/staging 堆积、台账数量 |

```bash
/root/tools/mc01-node-audit.sh                 # 全量巡检（带 INFO）
/root/tools/mc01-node-audit.sh --quiet         # 只出 WARN/FAIL + 汇总（定时器用）
/root/tools/mc01-node-audit.sh --node 192.168.3.54   # 只看指定节点
```
退出码 **0 = 无 FAIL，1 = 有 FAIL**（便于 systemd/cron 告警）。实测两台控制面 `PASS=35 WARN=0 FAIL=0`；
反向验证：把注册表里 mlops 的 CA 指纹改错 → 立即 `FAIL CA 指纹与注册表不一致`，退出码 1。

### 每日定时器（已装在两台控制面）

```bash
install -m 0644 /root/tools/systemd/mc01-node-audit.{service,timer} /etc/systemd/system/
systemctl daemon-reload && systemctl enable --now mc01-node-audit.timer
```
`OnCalendar=06:10` + `RandomizedDelaySec=600`（两台自然错开），`Persistent=true`（关机补跑）；
日志 `/root/tools/logs/audit-YYYYMM.log`（保留 60 天）；`systemctl status mc01-node-audit.service` 可直接看退出码。

### 写这类脚本踩过的 3 个坑（都是"静默错"型）

| 坑 | 症状 | 修法 |
|---|---|---|
| `ssh` 吞掉自己的 stdin | `while read ... done < <(...)` 里**只处理第一个节点**，看起来却"跑完了" | `SSH_OPTS` 加 `-n` |
| `$*` 拼接远程命令 | jsonpath 里的引号被远程 shell 二次解析 → **静默空结果**（版本分叉假 WARN） | 逐参 `printf %q` 后再拼 |
| 比较两侧未归一 | upstream 与注册表顺序/尾逗号不同 → **假 FAIL**（值打印出来一模一样） | 两侧都 `sort -u` + 去尾逗号 |
