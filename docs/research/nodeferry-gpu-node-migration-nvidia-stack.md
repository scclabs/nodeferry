# nodeferry 跨集群平移 GPU 节点：NVIDIA / Kubernetes 栈兼容性与风险研究报告

调研时间：2026-10-24（UTC）。所有版本号均来自实际抓取的页面；**未查到的一律标注「未查到」，不做插值**。
标注约定：**【事实】**= 有 URL 支撑的原文/源码；**【推断】**= 我基于事实的推理，未经官方表述确认。

---

## 0. 结论速览（TL;DR）

| # | 结论 | 依据 |
|---|---|---|
| 1 | **kubespray v2.32.0 自带一个 NVIDIA GPU role，但默认关闭**（`nvidia_accelerator_enabled: false`），且该 role 内容陈旧（默认驱动 390.87、只有 ubuntu-16/18 的 vars）。NFD 也是默认关闭。→ 基线集群**默认不含任何 GPU 栈**。 | [defaults/main.yml](https://github.com/kubernetes-sigs/kubespray/blob/v2.32.0/roles/kubernetes-apps/container_engine_accelerator/nvidia_gpu/defaults/main.yml)、[meta/main.yml#L97](https://github.com/kubernetes-sigs/kubespray/blob/v2.32.0/roles/kubernetes-apps/meta/main.yml) |
| 2 | kubespray v2.32.0 默认 **Kubernetes 1.36.4 / containerd 2.3.5 / runc 1.4.3**。→ 目标集群的 GPU Operator 只能是 **26.3.x 或 26.7.x**（其余版本不支持 k8s 1.36）。 | [release notes](https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0)、[checksums.yml](https://github.com/kubernetes-sigs/kubespray/blob/v2.32.0/roles/kubespray_defaults/vars/main/checksums.yml) |
| 3 | **GPU Operator 不会「覆盖」宿主已装的驱动**：driver pod 的 init container 用 `chroot /host nvidia-smi` 探测，成功就打 `nvidia.com/gpu.deploy.driver=pre-installed` 并退出。维护者原话："The operator cannot 'overwrite' the driver." | [getting-started.html](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html)、[issue #2150](https://github.com/NVIDIA/gpu-operator/issues/2150)、[k8s-driver-manager main.go](https://github.com/NVIDIA/k8s-driver-manager/blob/v0.12.1/cmd/driver-manager/main.go) |
| 4 | **但「宿主有没有 nvidia-smi」是分水岭**。若驱动是**由 driver 容器**装的（容器 rootfs `/run/nvidia/driver`，宿主 `/usr/bin` 无 nvidia-smi），探测会失败 → 走「卸载并重装驱动」路径：驱逐 GPU operand → `rmmod nvidia/nvidia_uvm/nvidia_modeset` → 重装。**【推断】** | [ubuntu24.04/nvidia-driver](https://github.com/NVIDIA/gpu-driver-container/blob/main/ubuntu24.04/nvidia-driver)、[k8s-driver-manager](https://github.com/NVIDIA/k8s-driver-manager/blob/v0.12.1/cmd/driver-manager/main.go) |
| 5 | 重装路径有一条**快速旁路**：`/sys/module/nvidia/refcnt` 存在 **且** `/run/nvidia/nvidia-driver.state` 存在 **且** `DRIVER_CONFIG_DIGEST` 环境变量与文件中存的 digest 相等 → 只重装 userspace、不重载内核模块。digest 由两个集群各自的 ClusterPolicy 计算，**跨集群不一致的概率很高**。 | [ubuntu24.04/nvidia-driver#L677](https://github.com/NVIDIA/gpu-driver-container/blob/main/ubuntu24.04/nvidia-driver) |
| 6 | **没有任何官方或维护者材料讨论过「GPU 节点在集群之间迁移/重建」**。最接近的是 NFD v0.19.0 的「节点重建后立即重新打标」特性。 | [NFD v0.19.0 release](https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.19.0) |
| 7 | 目标集群若**两者都没有**（无 Operator、无裸 device plugin）→ 平移后节点 GPU **完全不可调度**，且没有任何组件会创建 `nvidia.com/gpu`。nodeferry 必须显式警告。 | k8s 设备插件模型，见 §4 |

---

## 1. 基线钉定：kubespray v2.32.0 的 GPU 事实

### 1.1 是否自带 NVIDIA/GPU 组件？——自带，但默认关闭

**【事实】** kubespray v2.32.0 仓库内与 NVIDIA/GPU 相关的文件仅 13 个，全部集中在一个 role：

```
roles/kubernetes-apps/container_engine_accelerator/nvidia_gpu/{defaults,tasks,templates,vars}/
  templates/k8s-device-plugin-nvidia-daemonset.yml.j2
  templates/nvidia-driver-install-daemonset.yml.j2
  vars/ubuntu-16.yml   vars/ubuntu-18.yml
```
来源：GitHub Trees API `repos/kubernetes-sigs/kubespray/git/trees/v2.32.0?recursive=1`（1830 个条目）。

**【事实】** 该 role 的默认值（[defaults/main.yml](https://github.com/kubernetes-sigs/kubespray/blob/v2.32.0/roles/kubernetes-apps/container_engine_accelerator/nvidia_gpu/defaults/main.yml)）：

```yaml
nvidia_accelerator_enabled: false        # ← 默认关闭
nvidia_driver_version: "390.87"          # ← 陈旧
nvidia_driver_install_container: false
nvidia_driver_install_supported: false
nvidia_gpu_nodes: []
```

**【事实】** 该 role 仅在 `nvidia_accelerator_enabled` 为真时才被 include：

```yaml
# roles/kubernetes-apps/meta/main.yml:97-100
  - role: kubernetes-apps/container_engine_accelerator
    when: nvidia_accelerator_enabled
    tags:
      - container_engine_accelerator
```

**【事实】** 即使 `nvidia_accelerator_enabled=true`，真正下发 manifest 还要求 `nvidia_driver_install_container` 为真；而该变量只在 `vars/ubuntu-16.yml` / `vars/ubuntu-18.yml` 里被赋值（`nvidia_driver_install_supported: true` 也只在 ubuntu-18 出现）。

**【事实】** `inventory/sample/group_vars/k8s_cluster/addons.yml` 中**没有** `nvidia_accelerator_enabled` 这一项；与 NVIDIA 相关的唯一内容是注释掉的 NFD 示例 `#   extraLabelNs: ["nvidia.com"]`。

**【事实】** NFD 在 kubespray 中默认关闭：`node_feature_discovery_enabled: false`（同一 addons.yml），v2.32.0 默认 NFD 版本为 0.19.0（[release notes](https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0)：*"Node Feature Discovery (action required): The default version is now 0.19.0."*）。

**【事实】** v2.32.0 的 release notes 正文中**完全没有**出现 nvidia / GPU / device plugin 字样。

> **【推断】** 基线结论：**kubespray v2.32.0 默认既不装 NVIDIA 驱动、不装 container-toolkit、不装 device plugin、也不装 NFD（因此没有 `feature.node.kubernetes.io/pci-10de.present` 标签）。** GPU 栈在这套基线里属于「集群后续自行安装」，不属于「集群自带」。若运维手动打开 `nvidia_accelerator_enabled`，得到的是一套 2018 年风格的 legacy stack（390.87 驱动 + `registry.k8s.io/nvidia-gpu-device-plugin`，且只支持 ubuntu-16/18），与 GPU Operator 是两条互斥路线，nodeferry 必须按「宿主驱动由谁管理」区分处理。

### 1.2 基线版本钉定

| 项 | v2.32.0 的取值 | 证据 |
|---|---|---|
| Kubernetes minor | **1.36**（release notes: *"Kubernetes 1.36 is the default minor version"*） | [release notes](https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0) |
| Kubernetes patch（amd64 默认） | **1.36.4**（`kube_version` 取 `kubelet_checksums['amd64']` 的首个 key；amd64 的 key 集合是 1.36.0–1.36.4 / 1.35.0–1.35.8 / 1.34.0–1.34.11，排序后**首个即 1.36.4**） | [checksums.yml](https://github.com/kubernetes-sigs/kubespray/blob/v2.32.0/roles/kubespray_defaults/vars/main/checksums.yml)、[download.yml#L78](https://github.com/kubernetes-sigs/kubespray/blob/v2.32.0/roles/kubespray_defaults/defaults/main/download.yml) |
| containerd | **2.3.5**（`containerd_archive_checksums` amd64 首个 key） | 同上 |
| runc | **1.4.3** | 同上 |
| CRI-O | 1.36.5（可选运行时） | 同上 |
| NFD | 0.19.0（默认关闭） | [release notes](https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0) |
| 默认 container_manager | containerd（`containerd_default_runtime: runc`） | [containerd/defaults/main.yml](https://github.com/kubernetes-sigs/kubespray/blob/v2.32.0/roles/container-engine/containerd/defaults/main.yml) |

> **注意**：`containerd 2.3.5` 落在 GPU Operator 26.7.x 的验证区间（2.0–2.3）内，但 25.10.x 及更早**明确不支持 containerd 2.x 的这一档**（见 §2）。

---

## 2. 版本兼容矩阵

### 2.1 NVIDIA GPU Operator × Kubernetes（官方 Platform Support 表，逐行核对）

| GPU Operator | min k8s | max k8s | 验证过的 containerd | 来源 |
|---|---|---|---|---|
| 24.6.x | 1.23 | 1.30 | 1.4 – 1.7 | [24.6.2/platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/24.6.2/platform-support.html) |
| 24.9.x | 1.24 | 1.31 | 1.4 – 1.7 | [24.9.2/platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/24.9.2/platform-support.html) |
| 25.3.x | 1.29 | 1.33 | 1.6 – 2.1 | [25.3.2/platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/25.3.2/platform-support.html) |
| 25.10.x | 1.30 | 1.35 | 1.7 – 2.2 | [25.10/platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/25.10/platform-support.html) |
| 26.3.x | 1.32 | **1.36** | 1.7 – 2.3 | [26.3/platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.3/platform-support.html) |
| 26.7.x（当前 v26.7.2） | **1.33** | 1.37 | 2.0 – 2.3 | [latest/platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html) |

补充事实：
- 生命周期：`26.7.x = Supported`、`26.3.x = Deprecated`、`25.10.x 及更低 = End of Support`（[platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html)）。
- 26.7.0 的 post-release 文档更新："The minimum supported containerd version changed from 1.8 to 2.0."（[release-notes](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html)）
- 平台支持页**没有**独立的 "minimum supported Kubernetes" 句子；唯一显式声明是 25.3.0 的 *"the minimum supported Kubernetes versions has been updated to v1.29"*。
- 文档 URL 规则：25.10 起用短版本号路径（`/25.10/`、`/26.3/`）；24.x 用带 patch 的路径（`/24.9.2/`）。`/25.10.0/` 与 `/26.3.3/` 均 404。

> **【推断 · 对本项目最关键的一条】** 目标集群是 kubespray v2.32.0（k8s 1.36）时，GPU Operator 落在可支持范围的**只有 26.3.x 和 26.7.x**。若目标集群装的是 25.10.x 或更早，k8s 1.36 **超出官方验证范围**，nodeferry 应在 preflight 里判 FAIL 或至少 WARN。

### 2.2 各子组件 × Kubernetes

| 组件 | 官方兼容性表述 | 来源 |
|---|---|---|
| **k8s-device-plugin** | README **没有任何兼容性表格**。只有：Prerequisites "Kubernetes version >= 1.10"；Versioning 段 *"the device plugin API for Kubernetes >= v1.10 is `v1beta1`. If you have a version of Kubernetes >= 1.10 you can deploy any device plugin version > `v0.0.0`."* | [README](https://github.com/NVIDIA/k8s-device-plugin) |
| k8s 官方 device plugin API 矩阵 | 只覆盖到 **Kubernetes 1.26**（v1beta1 对 1.21–1.26 全部 ✓）；1.27+ 无官方矩阵。Kubernetes 明确声明 *"the device plugin API is not stable"* | [device-plugin-api-versions](https://kubernetes.io/docs/reference/node/device-plugin-api-versions/)、[device-plugins](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/) |
| **GPU Feature Discovery (GFD)** | 与 device plugin **同版本号、同仓库**（自 device plugin v0.15.0 起并入）。GPU Operator 26.7.x 打包 GFD 0.20.1 | [platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html) |
| **node-feature-discovery (NFD)** | README：*"NFD is compatible with Kubernetes v1.24 and later. The two most recent NFD minor releases are supported."* | [NFD README](https://github.com/kubernetes-sigs/node-feature-discovery) |
| **DCGM Exporter** | **未查到任何 Kubernetes 版本要求**（README 与 DCGM 安装文档均无）。只要求与 DCGM 版本配对：*"Run DCGM Exporter with the DCGM version paired with that exporter release."* | [dcgm-exporter](https://github.com/NVIDIA/dcgm-exporter) |

各组件最新版本（本次抓取）：

| 组件 | 最新版 | 日期 | 来源 |
|---|---|---|---|
| k8s-device-plugin / GFD | v0.20.1 | 2026-09-22 | [releases API](https://api.github.com/repos/NVIDIA/k8s-device-plugin/releases) |
| node-feature-discovery | v0.20.1 | 2026-10-23 | [releases](https://github.com/kubernetes-sigs/node-feature-discovery/releases) |
| DCGM Exporter | 4.8.4（DCGM 4.6.1） | 2026-09-18 | [releases](https://github.com/NVIDIA/dcgm-exporter/releases) |
| nvidia-container-toolkit | v1.20.1 | 2026-09-19 | [releases](https://github.com/NVIDIA/nvidia-container-toolkit/releases) |
| k8s-driver-manager | v0.12.1 | — | [tags](https://github.com/NVIDIA/k8s-driver-manager/tags) |
| GPU Operator | v26.7.2 | — | [getting-started](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) |

### 2.3 GPU Operator 26.7.x 的组件版本（用于判断「两边版本是否一致」）

| 组件 | 26.7.0 | 26.7.1 / 26.7.2 |
|---|---|---|
| NVIDIA GPU Driver | 595.91.07 | 615.71.09 / 610.57.04 / 595.91.07（**R**,**D**）/ 580.173.02 |
| Driver Manager | v0.12.0 | v0.12.1 |
| Container Toolkit | 1.20.0 | 1.20.1 |
| Device Plugin | 0.20.0 | 0.20.1 |
| GFD | 0.20.0 | 0.20.1 |
| NFD | v0.19.0 | v0.19.0 |
| DCGM Exporter | v4.6.0-4.8.3 | v4.6.1-4.8.4 |
| MIG Manager | 0.15.0 | 0.15.1 |

来源：[platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html)。注意 **NFD v0.19.0 与 kubespray v2.32.0 的默认 NFD 版本一致**。

---

## 3. 组件全清单：节点常驻 vs 集群调度

| 组件 | 形态 | 装在哪 | 生命周期归属 | 换集群时 |
|---|---|---|---|---|
| **NVIDIA 内核态驱动**（`nvidia.ko` / `nvidia_uvm` / `nvidia_modeset` / `nvidia_peermem` …） | 内核模块，加载进**宿主内核** | 宿主 | **节点资产**（不随集群走） | 保留。模块不会被卸载，除非有 driver 容器主动 `rmmod` |
| **用户态驱动/库**（`nvidia-smi`、libcuda、libnvidia-ml） | 文件系统 | 若由 GPU Operator 装：在容器 rootfs，经 `mount --rbind / /run/nvidia/driver` 暴露；若预装：在宿主 `/usr` | 节点资产 | 保留（见 §5.3 的「只读探测为何会失败」） |
| **nvidia-container-toolkit**（`nvidia-ctk`、`nvidia-container-runtime`） | 宿主二进制 + `/etc/nvidia-container-runtime/config.toml` | 宿主；由 GPU Operator 的 `nvidia-container-toolkit-daemonset` 管理 | **混合**：文件在节点，配置由集群 side 下发 | 文件保留；目标集群 operator 会**重写**它们 |
| **CDI spec** | 文件 | `/etc/cdi/`（静态）、`/var/run/cdi/`（动态） | 节点上的文件，但由集群组件生成 | 文件保留；目标集群组件重新生成（详见 §5） |
| **k8s-device-plugin** | DaemonSet（**集群调度**） | Pod | 集群 side | 旧集群的对象随旧节点删除消失；新集群重新创建 Pod |
| **GPU Feature Discovery (GFD)** | DaemonSet（集群调度） | Pod | 集群 side | 同上 |
| **DCGM Exporter** | DaemonSet（集群调度） | Pod | 集群 side | 同上 |
| **DCGM**（host engine 库） | 随 DCGM Exporter 容器（默认 embedded） | 容器内 | 集群 side | 同上 |
| **node-feature-discovery（GC / master / worker）** | Deployment + DaemonSet（集群调度） | Pod | 集群 side | 同上。**NFD 是 GPU Operator 的硬依赖** |
| **NVIDIA GPU Operator（controller）** | Deployment（集群调度） | Pod | 集群 side | 同上 |
| **NVIDIA Driver Manager** | driver pod 的 **init container** | 容器内、特权 | 集群 side | 同上 |
| **NVIDIA GPU Driver（driver container）** | DaemonSet（集群调度），特权 | Pod，修改宿主 rootfs | 集群 side（**但会改宿主**） | **风险源**：见 §6.1 |
| **MIG Manager** | DaemonSet（集群调度） | Pod | 集群 side | 同上；会 `nvidia-smi mig` 改 GPU 硬件状态 |
| **GPU Operator Validator** | `nvidia-operator-validator` DaemonSet + `nvidia-cuda-validator` Job | Pod | 集群 side | 同上 |
| **time-slicing / MPS 配置** | **ConfigMap（集群对象）** + ClusterPolicy `devicePlugin.config` + 节点 label `nvidia.com/device-plugin.config` | 配置在集群 side | 集群 side | **配置不随节点走**，在新集群完全丢失 |
| **RuntimeClass**（`nvidia` / `nvidia-cdi` / `nvidia-legacy`） | 集群对象 | 无节点侧实体 | 集群 side | 两边各自创建 |
| **`/var/lib/kubelet/device-plugins/*.sock`** | 宿主目录 | 宿主 | 节点资产，但由 kubelet 清理 | 新 kubelet 启动时**删除全部 socket** |

---

## 4. GPU 节点被 k8s 识别的机制，以及「换集群」时如何重建

### 4.1 识别链路（4 段）

```
GPU 硬件
  └─(1) NFD worker 探测 PCI 厂商 ID
        → node label: feature.node.kubernetes.io/pci-10de.present=true
  └─(2) GPU Operator 的 NodeLabelingReconciler 同步公共 GPU 标签
        → node label: nvidia.com/gpu.present=true
  └─(3) 同一个 reconciler 下发各 operand 的开关标签
        → node labels: nvidia.com/gpu.deploy.<component>=true
  └─(4) device-plugin pod 起 gRPC，向 kubelet 注册
        → /var/lib/kubelet/device-plugins/kubelet.sock
        → kubelet 更新 Node.status.allocatable["nvidia.com/gpu"]
```

**【事实】** GPU worker 节点的识别标签是 `feature.node.kubernetes.io/pci-10de.present=true`（0x10de = NVIDIA PCI vendor ID）：*"GPU worker nodes are identified by the presence of the label `feature.node.kubernetes.io/pci-10de.present=true`."*（[getting-started.html](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html)）

**【事实】** `nvidia.com/gpu.present` 由 **GPU Operator 自己**（不是 GFD）写入。源码注释：
- `// reconcileCommonGPULabel keeps nvidia.com/gpu.present in sync with NFD GPU PCI labels.`
- `// The discovery state is stored in nvidia.com/gpu.present`
- 当节点不再有 GPU 时：`labels[commonGPULabelKey] = "false"`（**写 "false"，不是删除**）
- 当节点没有该公共标签时：`removeAllGPUStateLabels(labels)` —— 移除**全部** `nvidia.com/gpu.deploy.*` 状态标签

来源：[controllers/nodelabeling_controller.go](https://github.com/NVIDIA/gpu-operator/blob/main/controllers/nodelabeling_controller.go)、常量 [internal/consts/consts.go](https://github.com/NVIDIA/gpu-operator/blob/main/internal/consts/consts.go)（`GPUPresentLabel = "nvidia.com/gpu.present"`）。

> **重要纠偏**：`nvidia.com/gpu.present` **不在** GFD 生成的 label 表里。GFD 的 label 表是 `nvidia.com/gpu.product` / `.count` / `.memory` / `.family` / `.machine` / `.mode` / `.replicas` / `.compute.major|minor` / `nvidia.com/cuda.driver-version.*` 等；驱动版本标签是 **`nvidia.com/cuda.driver-version.major|minor|revision|full`**，**不存在** `nvidia.com/gpu.driver-version`。

### 4.2 `nvidia.com/gpu.deploy.*` 全清单（源码级，权威）

| Label | 含义 | 依据 |
|---|---|---|
| `nvidia.com/gpu.deploy.operands` | `false` = 阻止**所有** operand 部署到该节点 | [getting-started](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) |
| `nvidia.com/gpu.deploy.driver` | `true` = 允许 driver DaemonSet 调度；`false` = 禁止；**`pre-installed`** = 由 driver manager 写入，表示宿主已有驱动、driver pod 不再调度 | 同上 + 源码 |
| `nvidia.com/gpu.deploy.container-toolkit` | toolkit DaemonSet 开关 | 源码常量 |
| `nvidia.com/gpu.deploy.device-plugin` | device plugin 开关 | 同上 |
| `nvidia.com/gpu.deploy.gpu-feature-discovery` | GFD 开关 | 同上 |
| `nvidia.com/gpu.deploy.dcgm` / `.dcgm-exporter` | DCGM / exporter 开关 | 同上 |
| `nvidia.com/gpu.deploy.mig-manager` | MIG Manager 开关 | 同上 |
| `nvidia.com/gpu.deploy.nvsm` | NVSM 开关 | 同上 |
| `nvidia.com/gpu.deploy.operator-validator` | validator 开关 | 同上 |
| `nvidia.com/gpu.deploy.client` | 让 GPU Operator 管理**第三方** GPU workload DaemonSet（把它加进该 DaemonSet 的 nodeSelector） | [release-notes](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html) |
| `nvidia.com/gpu.deploy.dra-driver` / `.dra-validator` / `.dcgm-dra` / `.dcgm-exporter-dra` | DRA 栈（`GPUCluster` CR 路径） | 源码常量 |
| `nvidia.com/gpu.deploy.sandbox-validator` / `.sandbox-device-plugin` / `.vgpu-device-manager` | 沙箱/vGPU 栈 | 源码常量 |

来源：`const` 块 [k8s-driver-manager v0.12.1 main.go#L55-L73](https://github.com/NVIDIA/k8s-driver-manager/blob/v0.12.1/cmd/driver-manager/main.go)。

**【事实】** reconciler 逻辑（[nodelabeling_controller.go](https://github.com/NVIDIA/gpu-operator/blob/main/controllers/nodelabeling_controller.go)）：
> *"Which label set is applied follows which CR is active (gpuCluster → DRA stack, clusterPolicy → device-plugin stack); deploy labels exclusive to the other stack are swept away, while shared and unrecognized deploy labels are left alone. If the node does not have the common GPU label, all state labels are removed."*
> 并且：deploy 标签**会尊重已有的非空值**，因为 *"the k8s-driver-manager can pause an operand by flipping its label to drain it off a node during a driver reload"*。

> **【推断】** 这条「尊重已有非空值」的设计正是为什么 `nvidia.com/gpu.deploy.driver=pre-installed` 一旦写入就会**长期粘住**（第三方 Cozystack 运营文档记录了这一点：`rescheduleGPUOperatorComponents` 只恢复 validator / toolkit / device-plugin 的标签，不碰 `deploy.driver`）。**但 label 存在集群 A 的 Node 对象里，跨集群不会继承**——新集群的 Node 对象是全新的，label 由新集群 operator 当场重新判定。

### 4.3 device plugin ↔ kubelet 的注册通道

**【事实】**（[Kubernetes Device Plugins](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/)）：
- 插件必须在宿主路径 `/var/lib/kubelet/device-plugins/` 下起 gRPC unix socket。**"this path is hardcoded and is not affected by the kubelet's `--root-dir` or any other configuration"**。
- 注册通过宿主路径 `/var/lib/kubelet/device-plugins/kubelet.sock` 的 `Registration` gRPC 服务；注册时提交 socket 名、Device Plugin API 版本、以及 `ResourceName`（形如 `vendor-domain/resourcetype`，文档举例即 `nvidia.com/gpu`）。
- 注册成功后 kubelet 负责把资源量写进 `Node.status.allocatable`：**"after a device plugin registers ... and reports two healthy devices on a node, the node status is updated to advertise that the node has 2 devices"**。
- **kubelet 重启语义**：*"A new kubelet instance deletes all the existing Unix sockets under `/var/lib/kubelet/device-plugins` ... A device plugin can monitor the deletion of its Unix socket and re-register itself upon such an event."*
- 资源名可以是 CDI 设备名（`ContainerAllocateResponse` 支持 "fully-qualified CDI device names"）；`DevicePluginCDIDevices` 特性门在 k8s **v1.31 GA**。

**【事实】** k8s-device-plugin 静态 DaemonSet 挂载 hostPath `/var/lib/kubelet/device-plugins` → 容器同路径（[nvidia-device-plugin.yml](https://github.com/NVIDIA/k8s-device-plugin/blob/main/deployments/static/nvidia-device-plugin.yml)）。

**【事实】** 资源名（[k8s-device-plugin README](https://github.com/NVIDIA/k8s-device-plugin)）：
- 默认：`nvidia.com/gpu`
- `migStrategy=mixed`：`nvidia.com/mig-<slice>g.<mem>gb`，例如 `nvidia.com/mig-1g.5gb`
- `renameByDefault=true`：资源名加 `.shared` 后缀，如 `nvidia.com/gpu.shared`
- MPS：*"the only supported resource available for MPS are `nvidia.com/gpu` resources and only with full GPUs."*

> **【推断】换集群时这一段的实际行为**：
> 1. nodeferry 停 kubelet → 旧集群里 device plugin pod 随节点删除而消失；`/var/lib/kubelet/device-plugins/*.sock` 在宿主上留下**陈旧 socket 文件**。
> 2. 新集群 kubelet 启动 → **Kubernetes 保证它删除该目录下所有 socket**（上引原文），陈旧文件被清掉。
> 3. 新集群的 device plugin DaemonSet 起 Pod → 重新 `Register` → kubelet 写 `allocatable` → `nvidia.com/gpu` 恢复。
> 4. 因此「资源量恢复」是**自动**的，前提是：目标集群存在一个 device plugin（或 DRA driver），**且它能看到 GPU**。
> 5. 注意资源量来源是**插件上报**而不是节点磁盘状态：如果目标集群的 device plugin 因 MIG 模式与源集群不同、或 CDI 配置不匹配而起不来，`allocatable` 里就**没有** `nvidia.com/gpu`，节点看起来像一台普通 CPU 机器。

### 4.4 NFD 的 label/CRD

| 项 | 值 | 来源 |
|---|---|---|
| 内置 label 命名空间 | `feature.node.kubernetes.io/<feature>=<value>` | [NFD features 文档](https://github.com/kubernetes-sigs/node-feature-discovery/blob/master/docs/usage/features.md) |
| CRD | `NodeFeature`、`NodeFeatureRule`、`NodeFeatureGroup`（均 `nfd.k8s-sigs.io/v1alpha1`；Group 为 alpha，默认关闭）；另有 `NodeResourceTopology`（`topology.node.k8s.io/v1alpha2`） | [custom-resources](https://github.com/kubernetes-sigs/node-feature-discovery/blob/master/docs/usage/custom-resources.md) |
| 组件 | `nfd-worker`(DS)、`nfd-master`(Deploy)、`nfd-gc`(Deploy，"Removes stale NodeFeature and NodeResourceTopology objects when nodes are deleted") | 同上 |
| GFD 写 label 的路径 | **不直写 Node**。GFD 把特征写进 feature 文件（默认 `/etc/kubernetes/node-feature-discovery/features.d/gfd`），由 NFD `local` source 消费；GPU Operator 路径下 GFD 操作 `NodeFeature` CR | [GFD README](https://github.com/NVIDIA/k8s-device-plugin/blob/main/docs/gpu-feature-discovery/README.md)、[release-notes 26.7.1](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html) |
| label 失效语义 | *"If features are not discovered on a consecutive run, the corresponding label will be removed."* | [features 文档](https://github.com/kubernetes-sigs/node-feature-discovery/blob/master/docs/usage/features.md) |
| NFD 与节点重建 | v0.19.0 新增 **"Immediate node re-labeling after a node rebuild"**：nfd-master 通过存活的 NodeFeature 的 owner-reference / pod-UID 注解识别出「节点被重建」，立即重新打标而不再等周期性 reconcile。前置条件：`-owner-refs` 含 `pod`（默认）或 worker 设了 `POD_UID`；否则退化为周期 reconcile | [NFD v0.19.0 release](https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.19.0) |
| 同名节点重建竞态 | v0.20.0 修复：*"nfd-gc no longer deletes the NodeFeatures and NodeResourceTopology of a Node that was deleted and created again with the same name before nfd-gc handled the delete event"* | [NFD v0.20.0 release](https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.20.0) |

> **【推断】** 对 nodeferry 而言，v0.19.0 的「节点重建后立即重新打标」是**好消息**：节点以同名重新加入目标集群（或目标集群里先删后建同名 Node）时，NFD 不会傻等一个 reconcile 周期，GPU PCI 标签会很快恢复，从而尽快触发 GPU Operator 的后续步骤。kubespray v2.32.0 默认 NFD 也是 0.19.0，GPU Operator 26.7.x 打包 NFD 0.19.0 —— 版本一致。

---

## 5. CDI 与运行时

### 5.1 CDI 是什么、目录、开关

| 项 | 事实 | 来源 |
|---|---|---|
| CDI 作用 | 开放规范，抽象「访问设备意味着什么」，跨运行时标准化；用 containerd/cri-o 的 **native CDI** 注入 GPU，替代旧的 `nvidia` runtime-class hook 路径 | [cdi.html](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/cdi.html) |
| **默认开启的版本** | **GPU Operator v25.10.0 起 CDI 默认启用** | [cdi.html](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/cdi.html)；旁证 [platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html)（"CDI enabled (default in v25.10.0 and later)"） |
| spec 目录 | 静态 `/etc/cdi`；动态 `/var/run/cdi`（"The contents of the `/var/run/cdi/` directory are cleared on boot."） | [toolkit cdi-support](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/cdi-support.html) |
| 生成的文件 | toolkit → `/var/run/cdi/nvidia.yaml`；device plugin → `/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json` | [cdi.html](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/cdi.html) |
| 设备名 | `k8s.device-plugin.nvidia.com/gpu=<GPU-UUID>`；管理设备 `management.nvidia.com/gpu=all` | 同上 |
| Helm 开关 | `cdi.enabled` 默认 **`true`**；`cdi.nriPluginEnabled` 默认 `false`（"not yet GA, and not recommended for production use"）；`cdi.default` **自 v25.10.0 起 deprecated 且被忽略** | [getting-started](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) |
| 自动生成时机 | toolkit 安装/升级、**GPU 驱动安装/升级**、系统重启（systemd `nvidia-cdi-refresh.path`/`.service`） | [cdi-support](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/cdi-support.html) |
| 已知局限 | `nvidia-cdi-refresh` **不处理驱动卸载，也不处理 MIG 设备重配置** | 同上 |

### 5.2 运行时版本要求

| 项 | 要求 | 来源 |
|---|---|---|
| GPU Operator 26.7.x 验证过的 containerd | **2.0 – 2.3**（26.7.0 起最低从 1.8 提到 2.0） | [platform-support](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html)、[release-notes](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html) |
| device plugin 的 CDI 运行时门槛 | containerd **1.7+**、CRI-O **1.24+** | [device plugin docs/cdi.md](https://github.com/NVIDIA/k8s-device-plugin/blob/main/docs/cdi.md) |
| NRI Plugin（26.3.0） | containerd **v1.7.30+ / v2.1.x / v2.2.x**；*"Enabling the NRI plugin is not supported with cri-o."* | [release-notes 26.3.0](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html) |
| NRI Plugin（26.3.2 起 / latest） | 追加 containerd **v2.3.x** 与 **CRI-O v1.34+** | [cdi.html](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/cdi.html) |
| CDI spec schema v0.7.0 的运行时门槛（toolkit 1.19.1 known issue） | containerd ≥1.7.16、docker ≥26.1.0、podman ≥5.1.0、crio ≥1.30.0 | [toolkit release-notes](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/release-notes.html) |
| **最低驱动版本** | **当前官方文档未给出任何数字**。历史版本文档（1.9.0 / 1.11.0）写的是 *"NVIDIA Linux drivers >= 418.81.07"*。广为流传的 `450.80.02` 在这些页面里**只是示例 `nvidia-smi` 输出**，不是最低要求 | [1.11.0 install-guide](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/1.11.0/install-guide.html) |

### 5.3 澄清三个常见误解

1. **`--cdi-enabled` / `CDI_ENABLED` 不是 k8s-device-plugin 的现行开关**。device plugin 的 `--cdi-enabled` 在 v0.14.0-rc.1 加入、**v0.14.0-rc.3 移除**，改为由 `deviceListStrategy`（`envvar`|`volume-mounts`|`cdi-annotations`|`cdi-cri`）驱动。（[CHANGELOG](https://github.com/NVIDIA/k8s-device-plugin/blob/main/CHANGELOG.md)）
2. **仅开 CDI 不会移除 `nvidia` RuntimeClass**。只有启用 **NRI Plugin** 才会不创建/删除它（源码 `case "pre-requisites": return !clusterPolicySpec.CDI.IsNRIPluginEnabled()`）。用户工作负载 pod 不再需要写 `runtimeClassName: nvidia`，但**管理容器、validator、DCGM 等仍需要**。
3. **Validator 不比较驱动版本号**。`validateHostDriver()` 先在宿主找 `nvidia-smi`（候选 `/usr/bin`、`/usr/sbin`、`/bin`、`/sbin`、`/opt/bin`、WSL 路径），再 `chroot /host` 执行；全仓库非 vendor 代码的 semver 比较只用于 Kubernetes 版本。（[cmd/nvidia-validator/main.go](https://github.com/NVIDIA/gpu-operator/blob/main/cmd/nvidia-validator/main.go)）→ **【推断】驱动版本过旧不会被 GPU Operator 拦下，只会在 CUDA 初始化/运行期炸。**

### 5.4 换集群时 containerd / CDI 侧会发生什么

**【事实】** GPU Operator 用 `toolkit.env` 下发（[getting-started](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html)）：
```
CONTAINERD_CONFIG       默认 /etc/containerd/config.toml
CONTAINERD_SOCKET       默认 /run/containerd/containerd.sock
RUNTIME_CONFIG_SOURCE   默认 "command,file"
RUNTIME_DROP_IN_CONFIG  默认 /etc/containerd/conf.d/99-nvidia.toml
```
**【事实】** CDI 启用时，Operator 对 toolkit 容器设置 `CDI_ENABLED=true`、`NVIDIA_RUNTIME_SET_AS_DEFAULT=false`、`NVIDIA_CONTAINER_RUNTIME_MODE=cdi`、`NVIDIA_CONTAINER_RUNTIME_MODES_CDI_ANNOTATION_PREFIXES=cdi.k8s.io/`；对 device plugin 容器设置 `CDI_ENABLED=true`、`DEVICE_LIST_STRATEGY=cdi-annotations,cdi-cri`。（[controllers/object_controls.go](https://github.com/NVIDIA/gpu-operator/blob/main/controllers/object_controls.go)）

> **【推断】** 节点平移时，`/etc/containerd/config.toml`、`/etc/containerd/conf.d/99-nvidia.toml`、`/etc/nvidia-container-runtime/config.toml`、`/var/run/cdi/*.json|yaml` 这些**文件留在节点上不会消失**。目标集群的 toolkit DaemonSet 起来后会按**目标集群的配置**重写它们并 SIGHUP containerd。所以：
> - 目标集群有 GPU Operator → 配置会被"纠正"成目标集群的口味，**不需要 nodeferry 干预**；
> - 目标集群**没有** GPU Operator / 没有裸 toolkit → 节点上留着的是源集群口味的配置。若目标集群的 containerd 版本/路径不同，这些残留可能直接导致 containerd 配置错误，**nodeferry 应考虑在 preflight 里检查并在文档里警告**。

---

## 6. 三种目标集群情况下会发生什么（最关键）

### 6.1 情况 A：目标集群装了 NVIDIA GPU Operator

按时间顺序展开（每一步标出处）：

| 步 | 发生什么 | 依据 |
|---|---|---|
| A1 | 节点以同名/新名加入目标集群，Node 对象是**全新的**，**不继承**源集群的任何 `nvidia.com/*` label | k8s 语义（label 存于各集群 API server） |
| A2 | 目标集群 NFD worker 探测到 GPU → 打 `feature.node.kubernetes.io/pci-10de.present=true`（v0.19.0 起若识别为"节点重建"会**立即**重打，不等周期 reconcile） | [NFD v0.19.0](https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.19.0) |
| A3 | GPU Operator 的 NodeLabelingReconciler 同步 → `nvidia.com/gpu.present=true`；随后**下发一组新的 `nvidia.com/gpu.deploy.*=true`**（因为新 Node 上没有这些标签） | [nodelabeling_controller.go](https://github.com/NVIDIA/gpu-operator/blob/main/controllers/nodelabeling_controller.go) |
| A4 | 各 operand DaemonSet（driver / toolkit / device-plugin / GFD / DCGM exporter / MIG manager / validator）的 nodeSelector 现在匹配 → **全部新建 Pod** | [troubleshooting 输出](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/nvidia-driver-configuration.html) 显示 driver DS 的 NODE SELECTOR 含 `nvidia.com/gpu.deploy.driver=true,nvidia.com/gpu.present=true` |
| A5 | driver DaemonSet 的 pod 起 init container（k8s-driver-manager）→ 执行 `chroot /host nvidia-smi --query-gpu=driver_version --format=csv,noheader` | 源码 `isHostDriver()` |
| A6a | **若宿主能跑 nvidia-smi** → 打 `nvidia.com/gpu.deploy.driver=pre-installed`，sleep 60s，`return fmt.Errorf("driver is pre-installed on host")` → pod 终止，且因 nodeSelector 不再匹配而**不会被重新调度** → **完全不碰宿主驱动** | 源码 + [getting-started 原文](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) |
| A6b | **若宿主不能跑 nvidia-smi**（典型：驱动当初是由 driver 容器装的）→ 进入 `uninstall_driver` 全流程：fetch labels → cordon/drain → 驱逐 GPU operand pods → `rmmod nvidia-modset/-uvm/-peermem/nvidia` → `umount -l -R /run/nvidia/driver` → 重装驱动 | 源码 + [gpu-driver-container](https://github.com/NVIDIA/gpu-driver-container/blob/main/ubuntu24.04/nvidia-driver) |
| A6b-i | 但先查**快速旁路**：`/sys/module/nvidia/refcnt` 存在 **且** `/run/nvidia/nvidia-driver.state` 存在 **且** `DRIVER_CONFIG_DIGEST`（operator 注入）与文件中存的 digest 相等 → 只做 userspace 重装，**不重载内核模块** | [nvidia-driver#L677-L688](https://github.com/NVIDIA/gpu-driver-container/blob/main/ubuntu24.04/nvidia-driver) |
| A6b-ii | digest 不等 → `_unload_driver`：先停 nvidia-persistenced / gridd / topologyd / fabricmanager / nvlsm，然后检查 `refcnt`；**若任一模块仍被占用则直接报错退出**："Could not unload NVIDIA driver kernel modules, driver is in use" → pod 失败重试 | [nvidia-driver](https://github.com/NVIDIA/gpu-driver-container/blob/main/ubuntu24.04/nvidia-driver)（`_unload_driver`） |
| A7 | toolkit DaemonSet 起 → 重写 containerd 配置 / CDI spec / RuntimeClass；GFD、DCGM exporter、MIG manager 依次起 | [getting-started](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) |
| A8 | device plugin `Register` → kubelet 写 `allocatable["nvidia.com/gpu"]` | [Kubernetes Device Plugins](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/) |
| A9 | MIG Manager：`nvidia.com/mig.config` 标签在**新集群里不存在** → operator 若 `migManager.config.default == all-disabled` 会把它设成 `all-disabled`。**若 GPU 上仍是启用 MIG 的状态，这会触发一次 MIG 重配置**（MIG Manager 会终止所有 GPU pod 再改几何） | [nodelabeling_controller.go](https://github.com/NVIDIA/gpu-operator/blob/main/controllers/nodelabeling_controller.go) + [gpu-operator-mig](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-operator-mig.html) |

**官方文档关于「节点迁移/重建」的说法：**
> **【事实】没有任何 NVIDIA 官方文档或维护者评论讨论「GPU 节点从集群 A 迁移到集群 B」。** 最接近的两条：
> - 官方：*"If you do not specify the `driver.enabled=false` argument and nodes in the cluster have a pre-installed GPU driver, the init container in the driver pod detects that the driver is preinstalled and labels the node so that the driver pod is terminated and does not get re-scheduled on to the node."*（[getting-started](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html)）
> - 维护者（rajathagasthya, CONTRIBUTOR）：*"Yes, you need to uninstall the driver from the host first. **The operator cannot 'overwrite' the driver.** The k8s-driver-manager checks for pre-installed driver on the host and gets terminated."* → issue 以 *"Closing this as driver installation behavior works as expected."* 关闭（[issue #2150](https://github.com/NVIDIA/gpu-operator/issues/2150)）
> - 维护者（shivamerla）：*"with `v1.11.1` it will auto-disable itself when driver is preinstalled by adding label `nvidia.com/gpu.deploy.driver=pre-installed`."*（[issue #381](https://github.com/NVIDIA/gpu-operator/issues/381#issuecomment-1206073127)）

**能否强制覆盖宿主驱动？**
> **【事实】不能。** `FORCE_REINSTALL` 只绕过 `shouldSkipUninstall()` 的 digest 短路，**在 `isHostDriver()` 返回 true 的分支之后的结构上不可达**（k8s-driver-manager [issue #191](https://github.com/NVIDIA/k8s-driver-manager/issues/191)，仍 OPEN，针对 v0.10.0；本次核对 v0.12.1 源码结构一致）。

### 6.2 情况 B：目标集群只有裸 device plugin DaemonSet

| 项 | 结论 |
|---|---|
| 谁管驱动 | **没人管**。裸 device plugin 不装驱动、不装 toolkit、不改 containerd 配置。宿主驱动必须是**已经可用且正确**的 |
| 会重装宿主驱动吗 | **不会**（没有任何组件会去 `rmmod` / 重装） |
| GPU 资源能恢复吗 | 能，前提是 device plugin 能打开 GPU：它需要宿主上可用的驱动 + 可用的 `/dev/nvidia*`。它会重新 `Register` 到新 kubelet，`nvidia.com/gpu` 随之出现 |
| 残留风险 | **【推断】** 若源集群的驱动是 driver 容器装的：`/run/nvidia/driver` 这个 `mount --rbind /` 是**宿主 mount namespace** 里的挂载。只要不重启，挂载和已加载的内核模块都还在，GPU 仍可用。**但重启后 `/run`（tmpfs）被清空、挂载丢失，而宿主的 `/usr/lib` 里没有驱动**——裸 device plugin 场景下节点会变成"有 GPU 但驱动没了"。**这是 nodeferry 应当告警的一个重要不对称点。** |
| 残留风险 2 | **【推断】** 裸 device plugin 期望的驱动布局（`nvidiaDriverRoot`，默认 `/`）与 GPU Operator 的 `/run/nvidia/driver` 不同。若源集群是容器化驱动、目标集群的裸 device plugin 用了默认 `nvidiaDriverRoot=/`，可能找不到 `nvidia-smi`/库。device plugin 文档明确要求配 `nvidiaDriverRoot=/run/nvidia/driver` 才能配合容器化驱动（[docs/cdi.md](https://github.com/NVIDIA/k8s-device-plugin/blob/main/docs/cdi.md) 提到 `--set nvidiaDriverRoot=/`(或 `/run/nvidia/driver`)） |
| RuntimeClass / CDI | 若目标集群的裸 device plugin 用默认 `deviceListStrategy=envvar`，走的是 `NVIDIA_VISIBLE_DEVICES` 老路径，需要节点上有可用的 `nvidia-container-toolkit` 与 `nvidia` runtime。**这些是节点上的残留文件**（源集群装的），可能仍可用但无人维护 |

### 6.3 情况 C：目标集群两者都没有

| 项 | 结论 |
|---|---|
| GPU 可调度性 | **完全没有**。没有 device plugin → 没有组件调用 `Register` → kubelet 的 `allocatable` 里**不存在** `nvidia.com/gpu` → 任何请求 GPU 的 Pod 都 Pending（`Insufficient nvidia.com/gpu`） |
| 会不会自动恢复 | **不会自动恢复**。必须在目标集群**事后**安装 GPU Operator 或裸 device plugin，GPU 才会重新出现 |
| 宿主驱动 | 原样保留（没有任何组件会动它） |
| nodeferry 应该做什么 | **【推断】必须在 preflight / verify 阶段显式探测并警告或 FAIL**：探测目标集群是否存在 `nvidia.com/gpu` 的 device plugin（例如查 `kube-system`/`gpu-operator` 命名空间是否有 device plugin DaemonSet，或查目标集群任一 GPU 节点的 `allocatable`）。否则用户会得到"平移成功但没有 GPU"的静默降级 |
| 一个更隐蔽的问题 | `verify` 若只检查 kubelet Ready / Node Ready，**不会**发现 GPU 不可调度。建议 verify 增加一条「目标集群里本节点的 `allocatable["nvidia.com/gpu"]` 是否 > 0」的断言（若源节点有 GPU） |

---

## 7. 前提条件清单

### 7.1 必须满足（否则 GPU 不可用或行为不可控）

| # | 条件 | 为什么 | 判定/依据 |
|---|---|---|---|
| 1 | **目标集群的 GPU Operator 版本必须支持目标 k8s minor** | kubespray v2.32.0 = k8s 1.36 → 只有 26.3.x / 26.7.x 支持 | §2.1 矩阵 |
| 2 | **目标集群的 containerd 版本必须落在 GPU Operator 验证区间** | 26.7.x 要求 2.0–2.3；kubespray v2.32.0 是 2.3.5 ✓；但若目标集群 operator 是 25.10.x（1.7–2.2）而 containerd 是 2.3.5 ✗ | §2.1 |
| 3 | **container runtime 类型一致**（containerd ↔ containerd / cri-o ↔ cri-o） | CDI/NRI 语义与配置路径完全不同；cri-o 的 NRI 只从 26.3.2 起支持 | §5.2 |
| 4 | **目标集群有 device plugin（或 DRA driver）** | 否则 `nvidia.com/gpu` 永不出现 | §6.3 |
| 5 | **宿主驱动必须可用**：宿主上能执行 `nvidia-smi`（预装驱动路线），**或** `/run/nvidia/driver` 的容器化驱动布局完好（容器化驱动路线） | GPU Operator 的探测与裸 device plugin 的可用性都依赖它 | §6.1 A5/A6 |
| 6 | **driver 的 `DRIVER_CONFIG_DIGEST` 必须匹配**（若走 GPU Operator 管理驱动的路线） | 不匹配 → `_unload_driver` + 重装内核模块 | §6.1 A6b-i |
| 7 | GPU 上没有正在运行的、持有 `/dev/nvidia*` 的非容器进程 | `_unload_driver` 检查 `refcnt`，被占用直接失败 | [nvidia-driver](https://github.com/NVIDIA/gpu-driver-container/blob/main/ubuntu24.04/nvidia-driver) |
| 8 | MIG 的期望口径一致（见下） | MIG Manager 会终止所有 GPU pod 重配 | §7.3 |

### 7.2 允许不同

| 项 | 为什么可以不同 |
|---|---|
| GPU Operator 版本 | 完全由目标集群决定；节点 label / operand 版本都随目标集群重建 |
| device plugin / GFD / DCGM exporter / NFD 版本 | 同上 |
| 源集群与目标集群的 Node label/annotation 全集 | label 是集群作用域对象，跨集群不继承，全部由目标集群重建 |
| 源集群有 GPU Operator、目标集群没有 | 技术上可行，但 GPU 不可调度（§6.3），且 containerd/CDI 残留无人维护 |
| k8s minor 偏差 | 只要目标集群的 GPU Operator 支持即可；本报告中**没有查到**任何 NVIDIA 文档要求"两侧 k8s 版本一致"。（driver 是宿主资产，与 k8s 版本无耦合） |
| RuntimeClass / time-slicing 配置 | 是集群对象，两边各自定义，互不影响 |

### 7.3 必须显式拒绝或警告的组合

| 组合 | 级别 | 理由 |
|---|---|---|
| 目标集群 GPU Operator 版本不支持目标 k8s minor | **FAIL**（或在文档里禁止） | 超出官方验证范围，行为不可预期 |
| 目标集群 (GPU Operator **或** 裸 device plugin) 均不存在 | **WARN（强）** | 平移后 GPU 不可调度，静默降级 |
| 目标集群 GPU Operator `driver.enabled=true`（默认）且**宿主 `nvidia-smi` 不可用** | **WARN（强）** | 会走 `rmmod` + 重装驱动的路径，**动宿主驱动**，且可能失败重试 |
| 目标集群 GPU Operator 的 `driver.version` 与源集群不同 | **WARN** | digest 不一致 → 触发内核模块卸载/重装（除快速旁路命中） |
| 目标集群 containerd 版本不在其 GPU Operator 的支持区间 | **FAIL** | 官方未验证 |
| 目标集群 runtime = CRI-O 而节点上 CDI/NRI 配置来自 containerd 集群（或反之） | **FAIL** | 配置语义不兼容 |
| 目标集群 MIG Manager 的默认 profile 与节点当前 MIG 状态不同 | **WARN** | MIG Manager 会**主动终止所有 GPU pod** 后重配 GPU 几何 |
| 节点上有非容器的宿主进程正在占用 GPU（`nvidia-smi` 能看到进程） | **WARN** | `_unload_driver` 会失败，driver pod CrashLoop |

---

## 8. 风险清单（含判定条件）

| # | 风险 | 判定条件 | 后果 |
|---|---|---|---|
| R1 | **会动宿主机 driver（卸载 + 重装内核模块）** | 目标集群装了 GPU Operator 且 `driver.enabled=true`（默认）**且** `chroot /host nvidia-smi` 失败（宿主无 nvidia-smi）**且** `DRIVER_CONFIG_DIGEST` ≠ `/run/nvidia/nvidia-driver.state` 中的值 | `rmmod nvidia-modset/-uvm/-peermem/nvidia` → 所有使用 GPU 的进程失去设备；驱动编译 → 数分钟；节点在期间不可用 |
| R2 | **会动宿主机 driver（仅 userspace）** | 同 R1 但 digest 相等 且 `/sys/module/nvidia/refcnt` 与 state 文件都在 | 只重装用户态、重挂 rootfs；**不重载内核模块**，相对温和 |
| R3 | **会重建 GPU 相关 Pod** | 目标集群装了 GPU Operator（情况 A）或裸 device plugin（情况 B） | 新集群里这些 Pod **全部是新建的**——不存在"重启"，旧集群的 Pod 已随节点删除而消失。唯一真正会被终止重启的是**同一集群内**因 label 变化触发的重新调度，例如 MIG Manager 在重配前终止 device-plugin / GFD / DCGM exporter |
| R4 | **会丢 GPU 可调度性（时间窗）** | 从 kubelet 停止 → 目标集群 kubelet 启动 → device plugin 注册 → kubelet 更新 `allocatable` 的整段时间 | 期间 `nvidia.com/gpu` 不存在，调度器不会把 GPU Pod 放到该节点。nodeferry 的 30–40s 窗口内必然发生 |
| R5 | **GPU 可调度性永久丢失** | 目标集群无 device plugin（情况 C），或 device plugin 因驱动/MIG/CDI 不匹配而起不来 | `allocatable` 里永远没有 `nvidia.com/gpu`；需人工介入 |
| R6 | **影响正在运行的 GPU 任务** | （a）kubelet 重启本身会驱逐/终止该节点上的 Pod；（b）MIG Manager 重配会**主动终止所有 GPU pod**；（c）driver `_unload_driver` 会先停 nvidia-persistenced / fabricmanager / nvlsm | 任务中断。**这是设计上不可避免的**——nodeferry 的定位就是"GPU 工作负载会被驱逐/停止" |
| R7 | **`nvidia.com/gpu.deploy.driver=pre-installed` 长期粘住** | 目标集群里 driver manager 判定过 pre-installed | 若该节点日后改成容器化驱动路线，driver DaemonSet 不会调度。手动修复：`kubectl label node <NODE> nvidia.com/gpu.deploy.driver-`（[Cozystack 运营文档](https://cozystack.io/docs/v1.6/operations/troubleshooting/gpu-operator-host-driver/)，**第三方来源**） |
| R8 | **GFD / DCGM label 被目标集群版本覆盖** | 情况 A 必然发生 | label 值（如 `nvidia.com/gpu.product`）会由**目标集群**的 GFD 版本重新写入。若两边 GFD 版本不同，label 的**粒度/集合**可能不同（例如 GFD 0.20.x 新增 label），依赖这些 label 的调度策略会受影响。**DCGM exporter 本身不写 node label**，它只暴露 Prometheus 指标 |
| R9 | **MIG 配置需要重做** | `nvidia.com/mig.config` 是 **node label（集群对象）**，且 MIG Manager 生成的 per-node ConfigMap 是 **`<node-name>-mig-config`，属于集群 A** | 新集群里这些都不存在。要么被设成默认（`all-disabled`）触发一次重配，要么运维必须在新集群重新 `kubectl label nodes <node> nvidia.com/mig.config=<profile>`。**MIG 的硬件几何本身在 GPU 上会保留**（除非被 reboot/重配），但"集群侧的期望状态"必须重建 |
| R10 | **time-slicing / MPS 配置丢失** | 配置是 ConfigMap + ClusterPolicy + node label `nvidia.com/device-plugin.config`，全在集群 side | 新集群必须重新配置，否则 GPU 资源量会从"N×replicas"回落到"N" |
| R11 | **containerd / CDI 残留配置无人维护** | 目标集群无 GPU Operator 且无 toolkit | 节点上残留源集群的 `/etc/containerd/config.toml`、`99-nvidia.toml`、`/var/run/cdi/*`。目标集群若 runtime 路径/版本不同，可能导致 containerd 配置错误 |
| R12 | **重启后容器化驱动消失** | 源集群用 GPU Operator 容器化驱动 + 目标集群为裸 device plugin（或两者都没有）+ 节点重启 | `/run` 是 tmpfs：`/run/nvidia/driver` 的 rbind 挂载与 `nvidia-driver.state` 丢失，宿主的 `/usr/lib` 里没有驱动 → GPU 不可用。**【推断】** |

---

## 9. 不确定清单（**查不到，不猜**）

| # | 项 | 状态 |
|---|---|---|
| U1 | **官方关于「GPU 节点在集群之间迁移/重建」的任何文档或维护者声明** | **完全没有**。GPU Operator TOC 只有 Install/Upgrade/Uninstall/Release Notes/Troubleshooting/GPU Driver Upgrades |
| U2 | 「宿主上是否存在 `nvidia-smi`」作为 `isHostDriver()` 唯一判据在**容器化驱动**场景下的确切行为 | 源码 `chroot /host nvidia-smi` 已核实；但「容器化驱动不会在宿主 `/usr` 留 nvidia-smi」是**我的推断**（依据 driver 容器脚本的 rbind 机制），**没有官方明文** |
| U3 | GPU Operator 是否有任何**受支持**的方式强制覆盖/替换宿主驱动 | 查到的是「没有」（issue #191 称无 env/flag 可绕过，`FORCE_REINSTALL` 不可达）——但该 issue 针对 v0.10.0，且为 issue 正文而非官方文档 |
| U4 | `nvidia.com/gpu.present` 的**删除**时机 | 源码显示无 GPU 时写 `"false"` 而非删除（[nodelabeling_controller.go](https://github.com/NVIDIA/gpu-operator/blob/main/controllers/nodelabeling_controller.go)）；但卸载 Operator 后它会**永久残留**（[issue #1391](https://github.com/NVIDIA/gpu-operator/issues/1391)），官方卸载文档未提任何 label 清理步骤 |
| U5 | 官方卸载文档中「哪些 node label / containerd 配置 / CDI spec 会残留」 | **官方页面完全没提**。唯一明确项是"驱动模块可能仍处于 loaded 状态，需 reboot 或 `rmmod nvidia_modeset nvidia_uvm nvidia`" |
| U6 | 24.6.0 / 24.9.0 / 26.3.0 / 26.7.0 的 "Added support for Kubernetes" 首发行 | 未查到（1.36 由 26.3.2 引入，1.37 由 26.7.0 的 post-release 更新引入） |
| U7 | k8s 1.27–1.37 的 **v1beta1 device plugin API 官方兼容矩阵** | Kubernetes 官方矩阵只到 1.26，且明确声明 device plugin API **不是 stable** |
| U8 | DCGM Exporter 的 Kubernetes 版本要求 | **官方无任何表述** |
| U9 | `nvidia-operator-validator` 四个 init container 的官方完整清单 | 未查到单一权威页面（可确证 `driver-validation`；`toolkit-validation`/`plugin-validation`/`cuda-validation` 来自 issue/论坛） |
| U10 | GPU Operator 的 MPS 专页 | 未找到；只有 device plugin README 的 `sharing.mps` 与 release notes 里的 mps-control-daemon / DRA `MPSSupport` |
| U11 | NFD 文档站 `stable/reference/versions/` | **404**；兼容性表述只能引 README |
| U12 | AI 中常被引用的「driver ≥ 450.80.02」 | **官方查无实据**：该数字只是旧文档里示例 `nvidia-smi` 输出的第一行。历史文档给的数字是 `418.81.07` |

---

## 10. 对 nodeferry 的落地建议（**【推断】**，非官方结论）

按投入产出排序：

1. **preflight 增加「目标集群 GPU Operator 版本 × 目标 k8s minor × containerd 版本」三元组校验。**【**现状：未实现**——`internal/gate/versions.go` 只判 k8s 区间（1.34–1.36）与 containerd ≥2.0.0，没有 operator 版本矩阵。】对 kubespray v2.32.0 基线（k8s 1.36 / containerd 2.3.5），合法组合基本只有 26.3.x 与 26.7.x。硬编码一张最小矩阵（§2.1）即可，来源 URL 写进注释。

2. **preflight 增加「目标集群是否有 GPU 供给方」探测。**【**现状：查询已有、判据未接线**——`internal/cluster` 的 `GPUProviderDaemonSets()` 存在，但没有调用点，没有任何强警告。见 [requirements.md](../requirements.md) §I。】查目标集群是否存在 device plugin DaemonSet（`gpu-operator` 命名空间，或集群内任一节点 `allocatable["nvidia.com/gpu"]` 存在）。没有就强警告，因为这直接决定 §6.3 的静默降级。

3. **preflight 增加「宿主驱动可见性」探测。**【**现状：采集已有、判据未接线**——`internal/nodefacts` 已采集 `nvidia-smi` 的 `DriverVersion`，但没有任何代码按下面三条分支给结论。】在节点上执行 `nvidia-smi --query-gpu=driver_version --format=csv,noheader`（**从宿主直接执行**，模拟 GPU Operator 的 `chroot /host nvidia-smi`）：
   - 成功 + 目标集群有 GPU Operator → 预期走 `pre-installed` 分支，**不动宿主驱动**，风险低；
   - 失败 + 目标集群有 GPU Operator 且 `driver.enabled=true` → **强警告：目标集群会 rmmod 并重装驱动**；
   - 失败 + 目标集群无 GPU Operator → 警告：GPU 大概率不可用。

4. **探测并记录 `/run/nvidia/nvidia-driver.state` 与 `/sys/module/nvidia/refcnt`。**【**现状：部分实现**——两者都已由 `internal/nodefacts` 作为只读事实采集（`DriverState` / `DriverRefcnt`），`DriverState` 已采集但没有判据消费，`DriverRefcnt` 尚未采集；`snapshot` 步骤已在 0.3.x 删除，所以比对只能放在 `verify` 或事后日志分析里。】这两个文件决定目标集群是否会走「快速旁路」，记录下来就能留下"是否发生了驱动重装"的证据。

5. **verify 增加断言：本节点在目标集群的 `allocatable["nvidia.com/gpu"]` 是否恢复。**【**现状：未实现**——`GPUCapacityNodes()` 存在但没有调用点，verify 不读 `allocatable`。】建议带超时（device plugin 注册 + kubelet 上报不是瞬时的）。注意 `nodeferry` 目前 30–40 秒的窗口可能**不够**：NFD 打标 → operator 同步 → DaemonSet 调度 → device plugin 注册是一条多跳链路，v0.19.0 的「节点重建立即重打标」能显著缩短，但 MIG Manager / driver 重装不受此保护。

6. **文档里明确写出「节点平移的宿主侧残留清单」**（§5.4 + §8 R11/R12）。**【**现状：清单已写入、预检未报出**——`docs/requirements.md` §H 有清单，但门禁不按它判据。】**特别是：`/etc/containerd/conf.d/99-nvidia.toml`、`/etc/nvidia-container-runtime/config.toml`、`/var/run/cdi/*`、`/run/nvidia/*`、`/run/kernel/postinst.d/update-nvidia-driver`。这些**不在 nodeferry 现有的「集群身份」清单里**，但确实会影响平移后的行为。

7. **MIG 与 time-slicing 单列一节风险说明。**【**现状：部分落地**——`MIGInstances` 已采集但没有告警，`requirements.md` §H 有说明，但没有单列一节。】这两者的「期望状态」都在集群 side（node label + ConfigMap），跨集群必然丢失，且 MIG Manager 会主动终止 GPU Pod 去重配。用户如果以为「平移只丢 30 秒」会在这个场景被打脸。

---

## 附：本报告引用的主要来源

**GPU Operator 官方文档**
- Platform Support（版本矩阵、运行时）https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html
- Installing（deploy 标签、pre-installed 驱动、toolkit env）https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html
- Release Notes https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html
- CDI and NRI https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/cdi.html
- GPU Operator with MIG https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-operator-mig.html
- Time-Slicing https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-sharing.html
- NVIDIA Driver CRD https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/nvidia-driver-configuration.html
- Uninstall https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/uninstall.html
- 历史版本矩阵：`/24.6.2/`、`/24.9.2/`、`/25.3.2/`、`/25.10/`、`/26.3/platform-support.html`

**源码**
- gpu-operator `controllers/nodelabeling_controller.go`、`internal/consts/consts.go`、`controllers/object_controls.go`、`controllers/state_manager.go`、`cmd/nvidia-validator/*`
- k8s-driver-manager `cmd/driver-manager/main.go`（v0.12.1）
- gpu-driver-container `ubuntu24.04/nvidia-driver`
- k8s-device-plugin `README.md`、`CHANGELOG.md`、`docs/cdi.md`、`docs/gpu-feature-discovery/README.md`、`deployments/static/nvidia-device-plugin.yml`
- NFD `README.md`、`docs/usage/features.md`、`docs/usage/custom-resources.md`

**Kubernetes 上游**
- Device Plugins https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/
- Device Plugin API Versions https://kubernetes.io/docs/reference/node/device-plugin-api-versions/

**kubespray v2.32.0**
- Release https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0
- `roles/kubernetes-apps/container_engine_accelerator/nvidia_gpu/defaults/main.yml`
- `roles/kubernetes-apps/meta/main.yml`
- `inventory/sample/group_vars/k8s_cluster/addons.yml`
- `roles/kubespray_defaults/vars/main/checksums.yml`、`roles/kubespray_defaults/defaults/main/download.yml`

**Issue / 第三方（弱证据，已标注）**
- NVIDIA/gpu-operator #2150、#381、#1391
- NVIDIA/k8s-driver-manager #191
- Cozystack GPU Operator host-driver 运营文档
