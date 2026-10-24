# 兼容性

本文回答"nodeferry 支持什么"。前提条件的判据命令见 `docs/requirements.md`，证据与逐条 URL 见 `docs/research/`。

## 唯一的支持形态

`kubespray v2.32.0` 部署出来的集群，且网络方案为 **Cilium**、kube-proxy 为 **nftables 模式**（即现网这套）。
其它部署方式、其它组合一律属于**未验证形态**（见文末）。

注意：kubespray 自己的默认值是 **Calico + ipvs**，不是我们的基线。我们锁定的是现网实际形态，
不是 kubespray 的默认值。

## 基线组件版本

| 组件 | 版本 | 说明 |
|---|---|---|
| Kubernetes | **1.34.0 – 1.36.4**（默认 1.36.4） | kubespray v2.32.0 断言的支持区间，对外声明支持 1.34 / 1.35 / 1.36 |
| containerd | **2.3.5** | 实际要求 ≥ 2.0.0：1.34 起 `KubeletCgroupDriverFromCRI` 转正，需要 CRI 的 `RuntimeConfig` RPC |
| runc | 1.4.3 | |
| crictl | 1.36.0 | |
| CNI plugins | 1.9.1 | nodeferry 自己也向节点下发 `cilium-cni/portmap/host-local/loopback/bridge` |
| etcd | 3.6.14（1.35/1.36）；3.5.33（1.34） | |
| Cilium | 1.20.2 | kubespray 里的可选项，需显式开启 |
| 内核 | ≥ 5.13 | nftables 模式 kube-proxy 的下限（kubespray preinstall 有断言） |

kubeadm 配置 API：kubespray v2.32.0 写的是 `kubeadm.k8s.io/v1beta4`，nodeferry 与之一致。
v1beta3 已在 1.37 移除，v1beta2 在 1.27 移除——所以 1.34–1.36 区间内 v1beta4 是唯一正确选择。

## 支持矩阵

| k8s minor | 状态 |
|---|---|
| **1.34 / 1.35 / 1.36** | 声明支持（与 kubespray v2.32.0 对齐） |
| ≤ 1.33、≥ 1.37 | 拒绝：超出该 kubespray 版本的断言区间 |

1.37 不是因为 API 不行（v1beta4 仍在），而是它不在 `kubespray v2.32.0` 的支持范围内。

## 版本门禁规则

上游规则（`kubernetes.io/releases/version-skew-policy`）：

| 对象 | 规则 |
|---|---|
| kubelet ↔ apiserver | kubelet **不得比 apiserver 新**，最多落后 3 个 minor |
| kube-proxy ↔ apiserver | 同 kubelet |
| kubectl ↔ apiserver | ±1 minor |
| 节点上的 kubeadm ↔ 目标集群 | **不得比目标集群旧**（kubeadm 的 `KubernetesVersionCheck` 会直接报错） |
| kubeadm 能管理的组件 | 同版本或旧一个 minor；kubelet 可旧三个 minor |

**现状与差距**：preflight 目前把节点的 `kubelet+containerd+runc` 与目标控制面节点的同名三元组
做**字符串全等**比较，同 minor 不同 patch 会被误判为失败（`internal/move/steps.go:checkTargetReady`）。
应当改为"落在上面的支持区间 + 满足 skew 规则"。详见 `docs/requirements.md` §G 与 §I。

## GPU 计算节点

**基线集群默认不含任何 GPU 栈**：kubespray v2.32.0 的 NVIDIA role 默认关闭
（`nvidia_accelerator_enabled: false`，且内容是只支持 ubuntu-16/18 的 390.87 老栈），
node-feature-discovery 也默认关闭（`node_feature_discovery_enabled: false`）。
所以 GPU 组件是集群后续自行安装的，nodeferry 面对的是"目标集群装了什么"。

目标集群装了 NVIDIA GPU Operator 时的兼容天花板：

| GPU Operator | min k8s | max k8s | 验证过的 containerd |
|---|---|---|---|
| 26.7.x | 1.33 | 1.37 | 2.0 – 2.3 |
| 26.3.x | 1.32 | **1.36** | 1.7 – 2.3 |
| 25.10.x | 1.30 | 1.35 | 1.7 – 2.2 |
| 25.3.x | 1.29 | 1.33 | 1.6 – 2.1 |
| 24.9.x | 1.24 | 1.31 | 1.4 – 1.7 |
| 24.6.x | 1.23 | 1.30 | 1.4 – 1.7 |

⇒ 基线 k8s 1.36 下，**只有 26.3.x 与 26.7.x 落在官方验证范围内**。

驱动会不会被重装，取决于目标集群 operator 的驱动探测：

| 情形 | 行为 |
|---|---|
| `chroot /host nvidia-smi` 成功 | 打 `nvidia.com/gpu.deploy.driver=pre-installed` 后自毁，**完全不碰宿主驱动** |
| 探测失败 | cordon/drain → 驱逐 GPU Pod → `rmmod nvidia*` → 重装驱动 |
| digest 与 `/run/nvidia/nvidia-driver.state` 相同 | 只重装用户态，不重载内核模块 |
| 驱动当初由容器安装（宿主 `/usr/bin` 没有 `nvidia-smi`） | 探测失败 → 走上面的 rmmod 重装路径 |

平移后**会自动恢复**的：`/var/lib/kubelet/device-plugins/` 下的旧 socket 由新 kubelet 清掉，
插件重新注册，`nvidia.com/gpu` 资源量自动回来。

平移后**要在新集群重做**的（期望状态存在集群侧，随源集群一起消失）：

- MIG：`nvidia.com/mig.config` 标签与 `<节点名>-mig-config` ConfigMap；配置不一致会触发一次重配，期间 MIG Manager 会终止节点上的 GPU Pod
- time-slicing / MPS：ConfigMap + ClusterPolicy + `nvidia.com/device-plugin.config`；不重配则资源量从 N×副本数跌回 N
- GFD / DCGM 的节点标签由新集群重新覆盖

必须两侧一致：运行时类型（containerd↔containerd）、宿主驱动版本（决定是否重装）。
允许不同：operator 与各子组件版本、两侧 Node 标签全集——没有任何官方文档要求两侧 k8s 版本一致。

## 未验证形态（能跑但不承诺）

| 形态 | 说明 |
|---|---|
| kubespray 默认的 Calico + ipvs | 不在基线内；CNI 插件判据按 Cilium 形态写 |
| 外部 LB 而非节点本地 nginx-proxy | join 时 nodeferry 会把 `kubelet.conf` 的 server 写回 `localhost:6443`，跟随外部 LB 需要改这一处 |
| k8s 1.34 | 可以跑，但 kubespray v2.32.0 的默认 minor 是 1.36，且 `failCgroupV1` 从 1.35 才落盘 |
| nftables 模式的 kube-proxy | kubespray v2.32.0 里没有任何 nftables 用例（无 CI 覆盖） |
| 非 containerd 运行时 | CRI-O 等在 kubespray 里是 experimental，nodeferry 未验证 |
