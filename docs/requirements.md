# 前提条件

nodeferry 只承诺**一种已声明支持的部署形态**：`kubespray v2.32.0` 部署出来的集群，
且网络为 Cilium、kube-proxy 为 nftables 模式（现网这套）。组件版本与支持区间见
[docs/compatibility.md](compatibility.md)；本文是这套形态下的**执行前提**规范，每条给出可直接复制的判据命令。

**这些前提是 nodeferry 的输入，不是它的输出**：它不安装 kubelet / containerd / runc / CNI 插件，
也不改内核参数与 sysctl。不满足就在门禁被人拦下——**决策拍**在开窗口之前判定（零副作用，逐条列出缺什么），
一台只装了操作系统、配了 IP 的裸机属于"什么都不满足"，节点准备与验收判据见 [acceptance/agent-runbook.md](acceptance/agent-runbook.md)。

等级只有三种，工具的行为由等级决定：

| 等级 | 范围 | 不满足时 |
| --- | --- | --- |
| **硬门禁** | 环境类与节点版本类：缺了工具就无法正确工作 | 拒绝执行，不提供放行开关 |
| **形态偏离** | 偏离了已声明支持形态，但跑得起来 | 只在日志里给一条 note，不阻断 |
| **风险告知** | GPU 栈：后果由目标集群那一侧决定 | 只警告，不阻断 |

分级只回答一个问题："这条不满足时，搬运机制本身还成立吗"：机制上不成立（缺组件、版本不在区间内）
是硬门禁；偏离已声明形态但能跑（证书目录换了位置等）只提示——硬失败会把本来能用的机器挡在门外。
**判据只有一份**：`internal/gate`（纯函数，输入是节点事实 + 源集群 apiserver 主机名），
hub 的决策拍、agent 动手前的本地复核、排障入口三处调的是同一个 `gate.Check`；
要收紧策略就改这一处。

## A 主机与内核（硬门禁）

| 前提 | 判据 | 不满足的后果 |
| --- | --- | --- |
| cgroup v2 | `stat -fc %T /sys/fs/cgroup` → `cgroup2fs` | kubelet `failCgroupV1: true` 硬校验，起不来 |
| 内核 ≥ 5.13 | `uname -r` | kube-proxy 的 nftables 模式不可用 |
| swap 已关闭 | `swapon --show --noheadings` 无输出 | kubelet `failSwapOn: true` 硬校验 |
| `nft` 可用 | `nft --version` | nftables 规则无法下发 |
| sysctl 10 项 | 见下表，`sysctl -n <key>` 逐项比对 | `protectKernelDefaults: true` 会硬校验其中 6 项，不符则 kubelet 起不来 |
| 主机名合法且可解析 | `getent hosts "$(hostname)"` 有输出 | kubeadm preflight 卡顿约 20s，且 node 注册异常 |
| 节点版本在区间内 | `kubelet --version`、`containerd --version` | 见 §G |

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

**读不到一律按不通过处理**（"取不到值 = 失败"）：读不到 swap 状态、读不到内核版本都是硬失败，
把空值当通过正是 bash 版假绿灯的成因。内核模块 `overlay` / `br_netfilter` / `nf_conntrack` / `nft_ct`
**不在只读采集里**（加载模块会改动内核状态），需要时人工确认：`lsmod | grep -qw <mod>`。

## B 容器运行时（硬门禁）

| 前提 | 判据 | 不满足的后果 |
| --- | --- | --- |
| containerd 运行中 | `systemctl is-active containerd` | 节点无法起任何 Pod |
| `SystemdCgroup = true` | `grep -E 'SystemdCgroup\s*=\s*true' /etc/containerd/config.toml` | kubelet 报 cgroup driver 不一致 |
| 镜像加速已配置 | certs.d 根（`config.toml` 的 `config_path`，缺省 `/etc/containerd/certs.d`）下，**被引用的** registry 前缀（pause/sandbox 镜像与代理镜像所在前缀）都有 `hosts.toml` | 无外网时 pause 与代理镜像拉不下来 |
| runc 可执行 | `awk -F'"' '/BinaryName/{print $2}' /etc/containerd/config.toml` 后 `-x` 判断 | 起容器失败 |
| containerd 开机自启 | `systemctl is-enabled containerd` | 属**形态偏离**（note）：重启后节点起不来 |

## C CNI 与节点本地 API 代理（硬门禁）

| 前提 | 判据 | 不满足的后果 |
| --- | --- | --- |
| CNI 插件齐全 | `ls /opt/cni/bin/{cilium-cni,portmap,host-local,loopback,bridge}` | Pod 网络不可用。插件由 kubespray（`cni_bin_dir`）或节点镜像预置，**本工具不安装也不下发**（见 [acceptance/agent-runbook.md](acceptance/agent-runbook.md)） |
| `/etc/cni/net.d` 存在 | `ls -d /etc/cni/net.d` | cilium-agent 无处下发 conf（不要手写） |
| nginx-proxy 静态 Pod 已预置 | `ls /etc/kubernetes/manifests/nginx-proxy.yml` | Cilium 用 `k8sServiceHost=localhost`，缺它该节点永远 NotReady |
| upstream 非空 | `grep -E 'server [0-9.]+:6443' /etc/nginx/nginx.conf` | 节点没有可用的本地 apiserver 入口 |
| 代理镜像可读 | `awk '/image:/{print $2; exit}' /etc/kubernetes/manifests/nginx-proxy.yml` | 工具**不提供镜像**：凭空挑一个会变成 join 那一刻联网拉取，离线环境必然卡死（见 [design.md](design.md)） |
| 代理镜像已在本地 | `crictl inspecti <镜像>`（判不了记 `unknown`） | 属**形态偏离**（note）：本地没有时 kubelet 会在 join 时拉取，离线环境请先导入或修好镜像加速 |

## D kubelet 配置（硬门禁两条 + 形态偏离）

| 前提 | 判据 | 等级 |
| --- | --- | --- |
| 读得到 `/etc/kubernetes/kubelet-config.yaml` | 该文件可读（不是 `/var/lib/kubelet/config.yaml`） | 硬门禁（读不到即"这不是 kubespray 形态的节点"） |
| `cgroupDriver: systemd` | `grep 'cgroupDriver: systemd' /etc/kubernetes/kubelet-config.yaml` | 硬门禁（与 containerd 不一致） |
| 证书目录 `/etc/kubernetes/ssl`，且 `/etc/kubernetes/pki` 是它的软链 | `readlink -f /etc/kubernetes/pki` | 形态偏离（note） |
| 节点名与 node-ip 来自 `/etc/kubernetes/kubelet.env` | `systemctl cat kubelet \| grep kubelet.env` | 形态偏离（note） |
| kubelet 在 `/usr/local/bin/kubelet` | `systemctl cat kubelet \| grep /usr/local/bin/kubelet` | 形态偏离（note） |
| `protectKernelDefaults: true` | `grep 'protectKernelDefaults: true' /etc/kubernetes/kubelet-config.yaml` | 形态偏离（note）：内核参数不再由 kubelet 校验 |
| `serverTLSBootstrap: false` | 为 `true` 时 join 后须在控制面批准 kube-serving CSR，否则日志/指标接口不可用 | 形态偏离（note） |
| upstream 覆盖注册表里的控制面 | 比对源集群的 apiserver 主机 | 形态偏离（note）：外部 LB 形态下本就不该出现；"代理指向别的集群"会被 verify 抓住 |

`clientCAFile` 有一个例外：摘除身份之后到 join 之前它本来就会缺（join 会补上），所以缺失只提示。

## E 身份归属（`internal/contract.Locate`）

| 前提 | 判据 | 等级 |
| --- | --- | --- |
| 节点身份能定位到某套注册集群 | 比 CA 指纹（`openssl x509 -pubkey \| pkey -pubin -outform der \| sha256sum`）+ `kubelet.conf` 是否存在 | 判不了就**整台跳过**（不猜、也不碰它） |
| 半成品身份（只有 CA 没有 `kubelet.conf`） | 不满足完整成员判据（见 `internal/contract/locate.go`） | 判为半成品：`prep → join → verify` 接着做完 |
| 根分区余量 ≥ 2048MB | `df -Pm /`（`nodefacts` 采集，`gate.Check` 判） | 读不到或不足即**阻断**（决策拍与 agent 动手前复核都判） |
| `/etc/kubernetes-identities` 为空 | `ls /etc/kubernetes-identities`（`nodefacts` 采集，`gate.Check` 判；目录不存在视为空） | 非空即**阻断** |
| `/var/lib/kubelet/pki` 无旧客户端证书 | `ls /var/lib/kubelet/pki` | 由工具自身保证：`cutover` 摘除旧身份时直接删除 |

## F 集群侧前提与访问（硬门禁）

| 前提 | 判据 | 说明 |
| --- | --- | --- |
| 源与目标集群的控制面都可用 | 源集群读 `Node`（冷却年龄、node 名 → IP）；目标集群写引导 token Secret、读/删同名 `Node`/`CiliumNode`/CSR | hub **不**主动探 `/readyz`：判据就是这些 API 调用成不成功（见下面"判据的边界"） |
| 源节点上没有业务负载 | 源集群里调度到该节点的 Pod，排除 DaemonSet、静态 Pod 与已结束的（hub 决策拍，`PodsOnNode`） | 有负载则**跳过**该台并列出 Pod；`move --allow-workloads` 可放行，定时调度不可放行；读不到即失败（不猜） |
| 执行机能读集群 | 用 kubeconfig 列出 `Node`、取控制面角色节点（`control-plane`／`master` 标签）的 `InternalIP` | `config init` 登记时的一次性动作，落 `~/.nodeferry/kubeconfig/<集群名>.conf`（0600） |
| hub 能经 API 签发引导 token | 写 `bootstrap.kubernetes.io/token` Secret（`prep` 动作） | 不再需要"SSH 上控制面跑 `kubeadm token create`" |
| 目标 apiserver 从节点可达 | 没有独立探测：靠 `join` 自己失败并留日志（`verify` 只探节点本机的 `127.0.0.1:6443/healthz`） | join 必然失败 |
| 节点能连到 hub | 节点到 `nodeferry.yaml` 的 `listen.address:port`（默认 27443）通 | agent 只出站；连不上就没有任何动作 |
| hub 与 move 同机 | 提交面是本机 unix socket：`move`/`status` 与 hub 读同一份 `nodeferry.yaml`，地址只有一处 | 不做 TCP 转发，因此不存在"客户端在别的机器上"这种部署形态 |

**判据的边界**：hub 不主动探集群健康（源节点的业务负载是例外，见上表）——`/readyz` 没有调用点（`internal/cluster.ReadyZ` 已实现但未接线，
见 §I）。每次搬运真正被判的是"这次要用到的那几个 API 调用成不成功"（源集群读 `Node`、目标集群写 token
Secret 与清理同名对象）；节点能不能连到 hub 由 agent 是否在线体现（不在线按跳过或整批拒绝处理）；提交面
能不能连上由 `move` 自己退 4；目标 apiserver 从节点可达没有独立探测，靠 `join` 自己失败留日志。

**业务搬运面不再需要 SSH**：v0.6.x 的形态要求"执行机能免密登录每个控制面与计算节点"来驱动迁移，该业务通路已删除。现在节点侧搬运的唯一通道是 agent 主动拨到 hub 的 mTLS 连接，执行机侧提交的唯一通道是本机 unix socket。仅生命周期管理命令（`agent install/doctor/upgrade/uninstall`、`service --node/--in`）仍经执行机到节点的 SSH 执行（见 [runbook.md](runbook.md) §2）。

## G 版本（硬门禁）

判据：节点 kubelet 的 minor 落在支持区间 **1.34–1.36**，且 containerd ≥ **2.0.0**
（1.34+ 需要 CRI 的 `RuntimeConfig`）。实现是 [internal/gate/versions.go](../internal/gate/versions.go)
的 `checkVersions`（纯函数，便于单测），与 `nodeferry version` 打出的支持区间同源。

| 判定 | 结果 |
| --- | --- |
| 节点 kubelet 版本读不到 | 阻断（判据取不到值即失败） |
| 节点 kubelet 不在支持区间 1.34–1.36 | 阻断 |
| containerd 版本读不到 | 只提示（版本串在部分发行版里格式不稳定，判不了就不判死） |
| containerd < 2.0.0 | 阻断 |
| 同 minor、patch 不同 | 提示（正常差异） |
| 目标 apiserver 版本读不到 | 阻断（hub 失败关闭） |
| 目标 apiserver 不在支持区间 1.34–1.36 | 阻断 |
| 节点 kubelet 比目标 apiserver 新 | 阻断 |
| 节点 kubelet 落后目标超过 3 个 minor | 阻断 |
| 节点 kubeadm 旧于目标集群 | 阻断 |
| 节点 kubeadm 版本读不到 | 阻断（join 需要它，判不了即失败） |

"支持区间"只有一处定义（`internal/gate`），`nodeferry version` 直接复用它，
`TestSupportedRangeMatchesDoc` 还会拿本文与 [compatibility.md](compatibility.md) 对账。

**目标集群版本判据（已实现）**：hub 从目标集群 API 读 apiserver 版本，再传进门禁；
判 kubelet 不得比 apiserver 新、最多落后 3 个 minor，节点 kubeadm 不得旧于目标集群，
目标 apiserver 自身也必须落在支持区间内。读不到目标版本即失败关闭（不猜）。
agent 侧本地复核拿不到目标版本（它没有集群 API），只记一条提示，不阻断。

## H GPU 计算节点（风险告知，不阻断）

基线集群**默认不含任何 GPU 栈**（kubespray v2.32.0 的 NVIDIA role 默认关闭），
所以真正要问的是"目标集群装了什么、会不会动宿主机驱动"。兼容矩阵与驱动生命周期见
[compatibility.md](compatibility.md)。节点侧事实在 `internal/nodefacts` 里一次采完（`gpu_*` /
`device_plugins` / `cdi_dirs`）。

**已接线**：决策拍（`internal/hub/decide.go`）读节点 GPU 事实，并向目标集群查 GPU 供给方
DaemonSet（`GPUProviderDaemonSets()`，**全部命名空间**——GPU Operator 默认在 `gpu-operator`、
裸 device plugin 常在 `kube-system`），合成风险清单写进 `move --report` 的逐台 `warnings`
（见 [contract-report.md](contracts/contract-report.md) §2）。读不到目标集群的供给方时，警告里写明
原因，不阻断搬运。下表每一行都是这条路径**会真的判**的结论，不是人工核对清单；工具给的是警告文本，
是否继续由读报告的人决定。

`GPUCapacityNodes()`（有没有节点在 `allocatable` 里真在卖 `nvidia.com/gpu`）仍只有实现、没有调用点，
属 §I 的已知缺口。

| 判据 | 结论 |
| --- | --- |
| `lspci` 有 NVIDIA 设备（10de），但没有任何 `/dev/nvidia*` | 驱动没装；目标集群的 operator 会走安装流程 |
| 有 `/dev/nvidia*`、`nvidia-smi` 可用 | 警告不触发：operator 会判 `pre-installed`，**不碰宿主驱动** |
| 有 GPU 但宿主上没有 `nvidia-smi` | **风险**：operator 的驱动探测会失败，可能 `rmmod` 并重装驱动 |
| 存在 `/run/nvidia/nvidia-driver.state` | **风险**：驱动由容器安装，`/run` 是 tmpfs，重启后会丢 |
| 目标集群没有 GPU 供给方 | **风险**：平移后 `nvidia.com/gpu` 不会回来，节点静默降级为无 GPU |
| GPU 上还有 MIG 实例 | **风险**：MIG 与 time-slicing 的期望状态在集群侧，必须在新集群重做 |
| 旧 device plugin socket / 运行时残留 | 说明：新 kubelet 会清掉 socket 并重新注册 |

为什么这一类不阻断：后果取决于目标集群那一侧的配置（是否重装驱动、有没有 device plugin），
拦住平移并不能解决那些问题，只会把可用路径堵死。**风险必须人工看过并确认**——它们只出现在
`move --report` 的 `warnings` 里，不改变退出码，也不阻断批次。

## I 已知缺口（不影响机制成立）

1. **内核模块判据**只在人工核对清单里（加载模块会改内核状态，不进只读采集）。
2. **协调器层（`ferryctl`）尚未实现**：现在"什么时候搬、搬哪几台"由人决定，
   批次清单（每行一个 IP/node 名，`#` 注释）是唯一入口格式，由 `move --nodes` 读取。
3. **集群侧判据部分未接线**：节点上的非 DaemonSet 负载（`PodsOnNode`）已接入决策拍（有负载默认跳过，`--allow-workloads` 放行）；
   `CiliumNode` 地址块是否落在目标 IPAM 池内（`CiliumPool`/`PoolContains`）已接入 `verify` 之后的 hub 侧验收；
   `/readyz`（`internal/cluster.ReadyZ`）仍只有实现、没有调用点（§F 已按实际行为改写）。
