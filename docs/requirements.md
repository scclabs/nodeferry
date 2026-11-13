# 前提条件

nodeferry 只承诺**一种已声明支持的部署形态**：`kubespray v2.32.0` 部署出来的集群，
且网络为 Cilium、kube-proxy 为 nftables 模式（现网这套）。组件版本与支持区间见
`docs/compatibility.md`；本文是这套形态下的**执行前提**规范，每条给出可直接复制的判据命令。

**这些前提是 nodeferry 的输入，不是它的输出**：它不安装 kubelet / containerd / runc / CNI 插件，
也不改内核参数与 sysctl。不满足就在 `preflight` 被拒（零副作用，逐条列出缺什么）。
一台只装了操作系统、配了 IP 的裸机属于“什么都不满足”——准备清单见 `docs/runbook.md` §3.6。

等级只有三种，工具的行为由等级决定：

| 等级 | 范围 | 不满足时 |
|---|---|---|
| **硬门禁** | 环境类：缺了工具就无法正确工作 | 拒绝执行，不提供放行开关 |
| **需确认** | 版本类：取决于现场取舍 | 默认阻断，`--allow-skew` 显式放行并写进日志 |
| **风险告知** | GPU 栈：后果由目标集群那一侧决定 | 只警告，不阻断 |
| **边界** | 偏离了已声明支持形态 | 只警告，不阻断 |

分级只回答一个问题："这条不满足时，搬运机制本身还成立吗"：机制上不成立（缺组件、身份对不上）
是硬门禁；取决于现场取舍（版本）是需确认；后果发生在目标集群那一侧（GPU 栈）是风险告知；
偏离已声明形态但是能跑（证书目录换了位置等）是边界，只警告——硬失败会把本来能用的机器挡在门外。
是否收紧是策略问题，改一处 `internal/move/preconditions.go` 即可。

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

内核模块 `overlay` / `br_netfilter` / `nf_conntrack` / `nft_ct`（判据：`lsmod | grep -qw <mod>` 或
`modinfo <mod>`）由节点侧脚本 `check` 校验——它会 `modprobe`（会改动内核状态），
所以没有放进只读的事实采集里。

## B 容器运行时（硬门禁）

| 前提 | 判据 | 不满足的后果 |
|---|---|---|
| containerd 运行中 | `systemctl is-active containerd` | 节点无法起任何 Pod |
| `SystemdCgroup = true` | `grep -E 'SystemdCgroup\s*=\s*true' /etc/containerd/config.toml` | kubelet 报 cgroup driver 不一致 |
| 镜像加速已配置 | certs.d 根（`config.toml` 的 `config_path`，缺省 `/etc/containerd/certs.d`）下，**被引用的** registry 前缀（pause/sandbox 镜像与代理镜像所在前缀）都有 `hosts.toml` | 无外网时 pause 与代理镜像拉不下来 |
| runc 可执行 | `awk -F'"' '/BinaryName/{print $2}' /etc/containerd/config.toml` 后 `-x` 判断 | 起容器失败 |
| pause 镜像在本地 | `crictl images \| grep <sandbox>` | 属**提示**：join 后 kubelet 首次会自己拉 |
| containerd 开机自启 | `systemctl is-enabled containerd` | 属**提示**：重启后节点起不来 |

## C CNI 与节点本地 API 代理（硬门禁）

| 前提 | 判据 | 不满足的后果 |
|---|---|---|
| CNI 插件齐全 | `ls /opt/cni/bin/{cilium-cni,portmap,host-local,loopback,bridge}` | Pod 网络不可用。插件由 kubespray（`cni_bin_dir`）或节点镜像预置，**本工具不安装也不下发**（见 `docs/runbook.md` §3.6） |
| `/etc/cni/net.d` 存在 | `ls -d /etc/cni/net.d` | cilium-agent 无处下发 conf（不要手写） |
| nginx-proxy 静态 Pod 已预置 | `ls /etc/kubernetes/manifests/nginx-proxy.yml` | Cilium 用 `k8sServiceHost=localhost`，缺它该节点永远 NotReady |
| upstream 非空 | `grep -E 'server [0-9.]+:6443' /etc/nginx/nginx.conf` | 节点没有可用的本地 apiserver 入口 |
| 代理镜像可读 | `awk '/image:/{print $2; exit}' /etc/kubernetes/manifests/nginx-proxy.yml` | 工具**不提供镜像**：凭空挑一个会变成 join 那一刻联网拉取，离线环境必然卡死（见 [design.md](design.md)） |
| 代理镜像已在本地 | `crictl inspecti <镜像>`（判不了记 `unknown`） | 属**提示**：本地没有时 kubelet 会在 join 时拉取，离线环境请先导入或修好镜像加速 |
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

`clientCAFile` 有一个例外：摘除身份之后到 join 之前它本来就会缺（join 会补上），所以缺失只提示。

## E 身份与残留

| 前提 | 判据 | 等级 |
|---|---|---|
| **源集群与目标集群的控制面都健康** | 两侧各查 CA 指纹 + apiserver `/readyz` | 硬门禁（`move` 的前提条件：目标侧有问题先修集群，不冒险搬） |
| 节点当前属于源集群 | 比 CA 指纹（`openssl x509 -pubkey \| pkey -pubin -outform der \| sha256sum`） | 硬门禁（位置不明直接拒绝；有源路径额外要求"CA + `kubelet.conf`"齐全，半摘除状态允许继续） |
| 根分区余量 ≥ 2048MB | `df -Pm /` | 硬门禁（日志与 staging 写不下） |
| `/etc/kubernetes-identities` 为空 | `ls /etc/kubernetes-identities` | 提示：历史双身份库，两套集群凭据常驻 |
| `/var/lib/kubelet/pki` 无旧客户端证书 | `ls /var/lib/kubelet/pki` | 由工具自身保证：摘除旧身份时直接删除 |

## F 访问与凭据（硬门禁）

| 前提 | 判据 |
|---|---|
| 节点 root SSH 通 | `ssh -o BatchMode=yes root@<节点> true` |
| 源、目标控制面 root SSH 通 | 同上（用于取 CA、签发 token） |
| SSH 互信现成可用 | 执行机已有免密凭据、主机密钥已在 `known_hosts`；工具只调用系统 `ssh`，不管理也不放宽信任 |
| 执行机能读集群 | `kubectl --kubeconfig <cfg> get --raw /readyz` |
| 目标集群能签发 token | 目标控制面执行 `kubeadm token create --print-join-command --ttl 15m` |

## G 版本（需确认）

判据：节点 kubelet 与目标集群 apiserver 的 minor 落在支持区间（`1.34–1.36`），且满足上游 skew 规则。
实现是 `internal/move/version.go` 里的 `versionFacts.evaluate()`（纯函数，便于单测）。

| 判定 | 结果 |
|---|---|
| 节点 kubelet 高于 apiserver | 阻断（上游 skew 策略不允许） |
| 节点 kubelet 落后 apiserver 超过 3 个 minor | 阻断 |
| 节点或目标不在支持区间 | 阻断 |
| 节点 kubeadm 旧于目标集群 kubeadm | 阻断（kubeadm 的 `KubernetesVersionCheck` 会直接拒 join） |
| 节点 containerd < 2.0.0 | 阻断（1.34+ 需要 CRI 的 `RuntimeConfig`） |
| 同 minor、patch 不同 | 提示 |
| containerd / runc 的 minor 与控制面不同 | 提示 |

同 minor 不同 patch、控制面与 worker 的正常差异都不该被判成失败
（`TestVersionGateAllowsSameMinorDifferentPatch` 锁住）。
“支持区间”只有一处定义，CLI 的 `nodeferry version` 直接复用它，
`TestSupportedRangeMatchesDoc` 还会拿本文与 `docs/compatibility.md` 对账。

## H GPU 计算节点（风险告知，不阻断）

基线集群**默认不含任何 GPU 栈**（kubespray v2.32.0 的 NVIDIA role 默认关闭），
所以真正要问的是“目标集群装了什么、会不会动宿主机驱动”。兼容矩阵与驱动生命周期见
`docs/compatibility.md`。实测到的判据（`internal/move/gpu.go`）：

| 判据 | 结论 |
|---|---|
| `lspci` 有 NVIDIA 设备（10de），但没有任何 `/dev/nvidia*` | 驱动没装；目标集群的 operator 会走安装流程 |
| 有 `/dev/nvidia*`、`nvidia-smi` 可用 | 警告不触发：operator 会判 `pre-installed`，**不碰宿主驱动** |
| 有 GPU 但宿主上没有 `nvidia-smi` | **风险**：operator 的驱动探测会失败，可能 `rmmod` 并重装驱动 |
| 存在 `/run/nvidia/nvidia-driver.state` | **风险**：驱动由容器安装，`/run` 是 tmpfs，重启后会丢 |
| 目标集群没有 GPU 供给方 | **风险**：平移后 `nvidia.com/gpu` 不会回来，节点静默降级为无 GPU |
| GPU 上还有 MIG 实例 | **风险**：MIG 与 time-slicing 的期望状态在集群侧，必须在新集群重做 |
| 旧 device plugin socket / 运行时残留 | 说明：新 kubelet 会清掉 socket 并重新注册 |

为什么这一类不阻断：后果取决于目标集群那一侧的配置（是否重装驱动、有没有 device plugin），
拦住平移并不能解决那些问题，只会把可用路径堵死。**风险必须人工看过并确认**。

这些探测全部在 `nodefacts` 的只读采集脚本里一次拿完（`gpu_*` / `device_plugins` / `cdi_dirs`），
目标集群那一侧的供给方由 `cluster.GPUProviderDaemonSets()`（**全部命名空间**，GPU Operator 默认在
`gpu-operator`、裸 device plugin 常在 `kube-system`）与 `cluster.GPUCapacityNodes()`（有没有节点在
`allocatable` 里真在卖 `nvidia.com/gpu`）两条证据一起判：任一命中就算有供给方。

## I 已知缺口（不影响机制成立）

A/B/C/D 的环境类判据在 Go preflight 里（`internal/move/preconditions.go`，由 `stepPreflight`
统一承担，三条路径共用），§G 的版本门禁与 §H 的 GPU 探测同样在 Go 内。节点侧脚本只用于
`hygiene`/`purge`/`detach`/`join`/`verify`。
剩下的是两类“知道了但还没动”的事：

1. **节点侧脚本自己的 `check` 从不被 Go 流程调用**：它比 Go 侧多两件事——`modprobe` 内核模块、
   拉一次镜像（`PULL_IMAGES=1`）。前者改动内核状态，后者要联网，都不适合放进只读采集，
   因此这两条判据只在脚本里可用；需要时人工在节点上执行该脚本的 `check`。
2. **内核判据未回写脚本**：Go 侧已按 5.13 判定，但脚本那一处仍是 `uname -r | cut -d. -f1 >= 5`，
   会把 5.4 误判通过，与自己的提示文案不符。改它不影响机制，但需要重跑一遍真机验证。

`--ignore-preflight-errors` 的四个错误名仍在脚本里硬编码（它们是运行时由路径拼出来的，
**不属于版本化 API**）：现在由 `TestIgnorePreflightErrorsAreLocked` 锁住，
名单一变就会有人被拦下来重新审视，而不是默默失效。
