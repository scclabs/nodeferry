# 前提条件

nodeferry 只承诺**一种已声明支持的部署形态**：`kubespray v2.32.0` 部署出来的集群，
且网络为 Cilium、kube-proxy 为 nftables 模式（现网这套）。组件版本与支持区间见
`docs/compatibility.md`；本文是这套形态下的**执行前提**规范，每条给出可直接复制的判据命令。

等级只有三种，工具的行为由等级决定：

| 等级 | 范围 | 不满足时 |
|---|---|---|
| **硬门禁** | 环境类：缺了工具就无法正确工作 | 拒绝执行，不提供放行开关 |
| **需确认** | 版本与 GPU 栈类：取决于现场取舍 | 默认阻断，显式放行并记台账 |
| **边界** | 偏离了已声明支持形态 | 只警告并记台账，不阻断 |

边界的判据为什么只警告：它们不影响机制成立（例如证书目录换了位置、containerd 没设开机自启），
硬失败会把"本来能用的机器"挡在门外。是否收紧是策略问题，改一处 `internal/move/preconditions.go` 即可。

判据不是在这里拍的：**硬门禁与边界的分级与节点侧脚本 `check` 的 `bad`/`warn` 严格对齐**，
它是现场验证过的那一份。

## A 主机与内核（硬门禁）

| 前提 | 判据 | 不满足的后果 |
|---|---|---|
| cgroup v2 | `stat -fc %T /sys/fs/cgroup` → `cgroup2fs` | kubelet `failCgroupV1: true` 硬校验，起不来 |
| 内核 ≥ 5.13 | `uname -r` | kube-proxy 的 nftables 模式不可用 |
| swap 已关闭 | `swapon --show --noheadings` 无输出 | kubelet `failSwapOn: true` 硬校验 |
| `nft` 可用 | `nft --version` | nftables 规则无法下发 |
| sysctl 10 项 | 见下表，`sysctl -n <key>` 逐项比对 | `protectKernelDefaults: true` 会硬校验其中 6 项，不符则 kubelet 起不来 |
| 主机名合法且可解析 | `getent hosts "$(hostname)"` 有输出 | kubeadm preflight 卡顿约 20s，且 node 注册异常 |

sysctl 期望值（与 kubespray preinstall 对齐）：

```
net.ipv4.ip_forward                    1
net.bridge.bridge-nf-call-iptables     1
net.bridge.bridge-nf-call-arptables    1
net.bridge.bridge-nf-call-ip6tables    1
kernel.keys.root_maxbytes              25000000
kernel.keys.root_maxkeys               1000000
kernel.panic                           10
kernel.panic_on_oops                   1
vm.overcommit_memory                   1
vm.panic_on_oom                        0
```

内核模块 `overlay` / `br_netfilter` / `nf_conntrack`（判据：`lsmod | grep -qw <mod>` 或
`modinfo <mod>`）由节点侧脚本 `check` 校验——它会 `modprobe`（会改动内核状态），
所以没有放进只读的事实采集里。

## B 容器运行时（硬门禁）

| 前提 | 判据 | 不满足的后果 |
|---|---|---|
| containerd 运行中 | `systemctl is-active containerd` | 节点无法起任何 Pod |
| `SystemdCgroup = true` | `grep -E 'SystemdCgroup\s*=\s*true' /etc/containerd/config.toml` | kubelet 报 cgroup driver 不一致 |
| 镜像加速已配置 | `ls /etc/containerd/certs.d/registry.k8s.io/hosts.toml` | 无外网时 pause 与代理镜像拉不下来 |
| runc 可执行 | `awk -F'"' '/BinaryName/{print $2}' /etc/containerd/config.toml` 后 `-x` 判断 | 起容器失败 |
| pause 镜像在本地 | `crictl images \| grep <sandbox>` | 属**提示**：join 后 kubelet 首次会自己拉 |
| containerd 开机自启 | `systemctl is-enabled containerd` | 属**提示**：重启后节点起不来 |

## C CNI 与节点本地 API 代理（硬门禁）

| 前提 | 判据 | 不满足的后果 |
|---|---|---|
| CNI 插件齐全 | `ls /opt/cni/bin/{cilium-cni,portmap,host-local,loopback,bridge}` | Pod 网络不可用（这些插件由 nodeferry 的 staging 下发，不是集群自带） |
| `/etc/cni/net.d` 存在 | `ls -d /etc/cni/net.d` | cilium-agent 无处下发 conf（不要手写） |
| nginx-proxy 静态 Pod 已预置 | `ls /etc/kubernetes/manifests/nginx-proxy.yml` | Cilium 用 `k8sServiceHost=localhost`，缺它该节点永远 NotReady |
| upstream 非空 | `grep -E 'server [0-9.]+:6443' /etc/nginx/nginx.conf` | 节点没有可用的本地 apiserver 入口 |
| 本地代理真的通 | `curl -sk https://127.0.0.1:6443/healthz` | 属**提示**：kubelet 停止时不通正常；join 后的 verify 会判定 |
| upstream 覆盖当前控制面 | 比对注册表里的 apiserver 主机 | 属**提示**：外部 LB 形态下本就不该出现；代理指向别的集群会被 verify 抓住 |
| 目标 apiserver 可达 | `curl -sk https://<目标控制面>:6443/healthz` | join 必然失败 |

## D 组件与文件布局（边界）

这些是 kubespray 约定，用来识别"是不是同一套形态"。

| 前提 | 判据 |
|---|---|
| 证书目录 `/etc/kubernetes/ssl`，且 `/etc/kubernetes/pki` 是它的软链 | `readlink -f /etc/kubernetes/pki` |
| kubelet 读 kubespray 渲染的 `/etc/kubernetes/kubelet-config.yaml`（**不是** `/var/lib/kubelet/config.yaml`） | 该文件可读，且含 `clientCAFile` 与 `cgroupDriver: systemd` |
| 节点名与 node-ip 来自 `/etc/kubernetes/kubelet.env` | `systemctl cat kubelet \| grep kubelet.env` |
| kubelet 在 `/usr/local/bin/kubelet` | `systemctl cat kubelet \| grep /usr/local/bin/kubelet` |
| `protectKernelDefaults: true` | `grep 'protectKernelDefaults: true' /etc/kubernetes/kubelet-config.yaml` |
| `serverTLSBootstrap: false` | 为 `true` 时 join 后须在控制面批准 kube-serving CSR，否则日志/指标接口不可用 |
| kube-proxy 为 nftables 模式 DaemonSet | `kubectl -n kube-system get ds kube-proxy -o jsonpath='{.spec.template.spec.containers[0].command}'` |
| Cilium 的 `k8sServiceHost=localhost` | `kubectl -n kube-system get cm cilium-config -o jsonpath='{.data.k8sServiceHost}'` |
| worker 的 `kubelet.conf` server 为 `https://localhost:6443` | `awk '/server:/{print $2}' /etc/kubernetes/kubelet.conf` |

其中 `kubelet-config.yaml` 可读、含 `clientCAFile`、`cgroupDriver: systemd` 属**硬门禁**；
其余是边界（只警告）。

`clientCAFile` 有一个例外：detach 之后到 join 之前它本来就会缺（join 会补上），所以缺失只提示。

## E 身份与残留

| 前提 | 判据 | 等级 |
|---|---|---|
| 节点当前属于源集群 | 比 CA 指纹（`openssl x509 -pubkey \| pkey -pubin -outform der \| sha256sum`） | 硬门禁（位置不明直接拒绝，resume 时允许 limbo） |
| 根分区余量 ≥ 2048MB | `df -Pm /` | 硬门禁（快照与归档写不下） |
| `/etc/kubernetes-identities` 为空 | `ls /etc/kubernetes-identities` | 提示：历史双身份库，两套集群凭据常驻 |
| `/var/lib/kubelet/pki` 无旧客户端证书 | `ls /var/lib/kubelet/pki` | 由工具自身保证：detach 会归档并清理 |

## F 访问与凭据（硬门禁）

| 前提 | 判据 |
|---|---|
| 节点 root SSH 通 | `ssh -o BatchMode=yes root@<节点> true` |
| 源、目标控制面 root SSH 通 | 同上（用于取 CA、签发 token） |
| SSH 主机密钥按 TOFU 固定 | 工具行为：首次 `accept-new`，之后密钥不匹配即拒连 |
| 执行机能读集群 | `kubectl --kubeconfig <cfg> get --raw /readyz` |
| 目标集群能签发 token | 目标控制面执行 `kubeadm token create --print-join-command --ttl 15m` |

## G 版本（需确认）

判据：节点与目标集群的 K8s 版本落在 `docs/compatibility.md` 的支持区间，且满足上游 skew 规则
（kubelet 不比 apiserver 新、最多落后 3 个 minor；节点上的 kubeadm 不比目标集群旧）。

**现状**：preflight 用的是"节点 `kubelet+containerd+runc` 与目标控制面节点的同名三元组字符串全等"，
同 minor 不同 patch 会被误拒。待改为区间 + skew 判定，见 §I。

## H GPU 计算节点（需确认）

基线集群**默认不含任何 GPU 栈**（kubespray v2.32.0 的 NVIDIA role 默认关闭），
所以真正要问的是"目标集群装了什么、会不会动宿主机驱动"。兼容矩阵与驱动生命周期见
`docs/compatibility.md`；需要确认的是三件事：

1. 目标集群的 GPU 栈形态：NVIDIA GPU Operator、裸 device plugin DaemonSet，或都没有；
2. 宿主驱动能否被目标集群探测到（`chroot /host nvidia-smi` 成功 → 走 `pre-installed`，**不碰宿主驱动**；
   失败且 GPU 存在 → 会 `rmmod` 并重装驱动）；
3. 平移后 `nvidia.com/gpu` 会随插件重新注册自动恢复，但 **MIG 与 time-slicing 的期望状态在集群侧**，
   必须在目标集群重做，否则资源量会掉回 1×。

当前实现对此**没有任何探测或提示**。要补的判据（都是只读探测）：

| 探测 | 命令 | 用途 |
|---|---|---|
| 有没有 GPU | `lspci -nn \| grep -i nvidia` | 区分"GPU 节点"与普通节点 |
| 宿主驱动版本 | `nvidia-smi --query-gpu=driver_version --format=csv,noheader` | 模拟 operator 的 `chroot /host` 探测，**它是会不会重装驱动的分水岭** |
| 旧 device plugin socket | `ls /var/lib/kubelet/device-plugins/` | 预期由新 kubelet 清掉 |
| 驱动状态文件 | `ls /run/nvidia/nvidia-driver.state`、`cat /sys/module/nvidia/refcnt` | snapshot 记下、verify 比对，判断是否发生了重装 |
| 目标集群有无 GPU 供给方 | `kubectl -n kube-system get ds \| grep -Ei 'nvidia\|gpu'` | 没有则 `nvidia.com/gpu` 永远不回来（静默降级） |

## I 与当前实现的差距

前提条件原本只活在节点侧那份内嵌 bash 的 `check`/`prepare` 里（7 节体检），而 Go 流程只调用
它的 `snapshot`/`detach`/`join`/`verify`/`hygiene`，**`check` 与 `prepare` 从未被调用**。
A/B/C/D 的环境类判据现已接入 Go preflight（`internal/move/preconditions.go`，
由 `stepPreflight` 与 `stepJoinPreflight` 共用），但仍有三处待修：

1. **版本门禁语义**（§G）：字符串全等 → 支持区间 + skew 规则；
2. **GPU 探测**（§H）：目前零处理；
3. `--ignore-preflight-errors` 硬编码了 4 个 preflight 错误名
   （`DirAvailable--etc-kubernetes-manifests`、`FileAvailable--etc-kubernetes-kubelet.conf`、
   `FileAvailable--etc-kubernetes-pki-ca.crt`、`Port-10250`）。这些名字是运行时由路径拼出来的，
   **不属于版本化 API**（上游无兼容承诺），应抽成常量并加回归测试，或直接用 `all`。

已修：内核明文按 5.13 比较（节点侧脚本那一处仍是 `uname -r | cut -d. -f1 >= 5`，
会把 5.4 误判通过，文案却写 5.13——Go 侧已按 5.13 判定，脚本待同步）。
