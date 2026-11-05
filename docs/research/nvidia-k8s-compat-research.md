# NVIDIA 组件 Kubernetes 版本兼容性调研

调研日期基准：~2026-10。所有版本号与日期均来自本次实际抓取的页面（URL 内联）。

**数据总览（只列抓到的）**

| 组件 | 当前版本 | 发布日期 (published_at, UTC) | 来源 |
|---|---|---|---|
| k8s-device-plugin | v0.20.1 | 2026-09-22T20:00:53Z | https://api.github.com/repos/NVIDIA/k8s-device-plugin/releases |
| GPU Feature Discovery (GFD) | 0.20.1（与 device plugin 同版本号） | 同上 | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html |
| node-feature-discovery (NFD) | v0.20.1 | 2026-10-23T09:55:53Z | https://api.github.com/repos/kubernetes-sigs/node-feature-discovery/releases |
| DCGM Exporter | 4.8.4（内置 DCGM 4.6.1） | 2026-09-18T20:35:04Z | https://api.github.com/repos/NVIDIA/dcgm-exporter/releases |
| NVIDIA GPU Operator（上下文） | v26.7.2 | — | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html |

---

## 1. NVIDIA k8s-device-plugin

### 1.1 文档化的 Kubernetes 兼容策略（**没有**兼容性表格）

README 中**不存在** "Compatibility" 章节，也**没有任何 plugin 版本 ↔ Kubernetes 版本的对照表**。只有 Prerequisites 里一行下界，以及 Versioning 里关于 device plugin API 版本的说法：

| 原文（引用） | 出处 |
|---|---|
| "Kubernetes version >= 1.10" | https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/README.md （Prerequisites） |
| "As of now, the device plugin API for Kubernetes >= v1.10 is `v1beta1`. If you have a version of Kubernetes >= 1.10 you can deploy any device plugin version > `v0.0.0`." | 同上（Versioning） |
| "the major version of the device plugin will only change following a change in the device plugin API itself. For example, version `v1beta1` of the device plugin API corresponds to version `v0.x.x` of the device plugin." | 同上（Versioning） |
| "Starting with Kubernetes version 1.10, you can use `v0.3.0` of the device plugin to perform upgrades, and Kubernetes won't require you to deploy a different version of the device plugin. Once a node comes back online after the upgrade, you will see GPUs re-registering themselves automatically." | 同上（Upgrading Kubernetes with the Device Plugin） |

即：策略是「device plugin API 版本 → plugin major 版本」的映射，而不是「K8s 版本 → plugin 版本」的映射；v1beta1 = v0.x.x。

Kubernetes 官方侧（kubelet Device Manager API Versions）给出的兼容矩阵**只到 Kubernetes 1.26**，且 v1alpha1 列为空：

| API \ K8s | 1.21 | 1.22 | 1.23 | 1.24 | 1.25 | 1.26 |
|---|---|---|---|---|---|---|
| `v1alpha1` | - | - | - | - | - | - |
| `v1beta1` | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |

来源：https://kubernetes.io/docs/reference/node/device-plugin-api-versions/ （页面正文抓取成功；同时核对了 Markdown 源 https://raw.githubusercontent.com/kubernetes/website/main/content/en/docs/reference/node/device-plugin-api-versions.md ）
Kubernetes 明确说明 device plugin API 本身**不是 stable API**："Although the Device Manager component of Kubernetes is a generally available feature, the *device plugin API* is not stable."（https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/ ）

### 1.2 最近发布（版本 + 日期）

来源：`https://api.github.com/repos/NVIDIA/k8s-device-plugin/releases`（tag_name + published_at）

| 版本 | 发布日期 (UTC) |
|---|---|
| v0.20.1 | 2026-09-22 |
| v0.20.0 | 2026-08-19 |
| v0.19.3 | 2026-06-22 |
| v0.19.2 | 2026-05-27 |
| v0.19.1 | 2026-04-23 |
| v0.19.0 | 2026-03-17 |
| v0.18.2 | 2026-01-23 |
| v0.18.1 | 2026-01-07 |
| v0.18.0 | 2025-10-21 |
| v0.17.4 | 2025-09-09 |
| v0.17.3 | 2025-07-24 |
| v0.17.2 | 2025-05-13 |

选摘 v0.20.0 changelog（同 URL 的 release body）：新增 replicated/MIG 资源的 packed/distributed 分配策略；MIG profile 后缀（`-me`、`+me.all`、`+gfx`）暴露为独立资源；支持 Rubin 架构；"Update the Node Feature Discovery chart to v0.19.0 and use OCI artifacts"。

### 1.3 注册的资源名（README 引用）

| 资源名 | 出现条件 | 原文/出处 |
|---|---|---|
| `nvidia.com/gpu` | 默认 | "NVIDIA GPUs can now be requested by a container using the `nvidia.com/gpu` resource type" — README Running GPU Jobs |
| `nvidia.com/mig-<slice_count>g.<memory_size>gb` | `MIG_STRATEGY=mixed` | "With a `MIG_STRATEGY` of mixed, you will have additional resources available to you of the form `nvidia.com/mig-<slice_count>g.<memory_size>gb`" — README Configuration Option Details |
| `nvidia.com/gpu.shared` | `renameByDefault=true`（time-slicing 或 MPS） | "each resource will be advertised under the name `<resource-name>.shared` instead of simply `<resource-name>`" — README Shared Access / Time-Slicing、MPS |

time-slicing 可切的资源集合（README 原文）：T4 仅 `nvidia.com/gpu`；A100 40GB 为 `nvidia.com/gpu` + `nvidia.com/mig-1g.5gb` / `mig-2g.10gb` / `mig-3g.20gb` / `mig-7g.40gb`；A100 80GB 为 `nvidia.com/gpu` + `nvidia.com/mig-1g.10gb` / `mig-2g.20gb` / `mig-3g.40gb` / `mig-7g.80gb`。MPS："the only supported resource available for MPS are `nvidia.com/gpu` resources and only with full GPUs."

device plugin 自身读写的 label（README "Catalog of Labels"）：`nvidia.com/device-plugin.config`、`nvidia.com/gpu.sharing-strategy`（`none`/`mps`/`time-slicing`）、`nvidia.com/mig.capable`、`nvidia.com/mps.capable`、`nvidia.com/vgpu.present`、`nvidia.com/vgpu.host-driver-branch`、`nvidia.com/vgpu.host-driver-version`。

### 1.4 kubelet device plugin socket / 注册目录

| 事实 | 出处 |
|---|---|
| 静态 DaemonSet 把宿主 `hostPath /var/lib/kubelet/device-plugins` 挂到容器 `/var/lib/kubelet/device-plugins` | https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/deployments/static/nvidia-device-plugin.yml |
| README 本地运行示例同样 `-v /var/lib/kubelet/device-plugins:/var/lib/kubelet/device-plugins` | README "Building and Running Locally → With Docker → Run" |
| "The plugin starts a gRPC service, with a Unix socket under the host path `/var/lib/kubelet/device-plugins/` (this path is hardcoded and is not affected by the kubelet's `--root-dir` or any other configuration)" | https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/ |
| "The plugin registers itself with the kubelet through the Unix socket at host path `/var/lib/kubelet/device-plugins/kubelet.sock`." | 同上 |
| "A new kubelet instance deletes all the existing Unix sockets under `/var/lib/kubelet/device-plugins` ... A device plugin can monitor the deletion of its Unix socket and re-register itself upon such an event." | 同上（Handling kubelet restarts） |

### 1.5 Time-slicing 与 MPS 的配置机制

| 机制 | 键 / 值 | 出处 |
|---|---|---|
| 配置文件顶层 | `version: v1` + `sharing:` | README "Shared Access to GPUs" |
| Time-slicing | `sharing.timeSlicing.renameByDefault`、`sharing.timeSlicing.failRequestsGreaterThanOne`、`sharing.timeSlicing.resources[].name` / `.replicas` | 同上 |
| MPS | `sharing.mps.renameByDefault`、`sharing.mps.resources[].name` / `.replicas` | 同上（"With CUDA MPS"） |
| ConfigMap 传递 | helm 值 `config.name`（引用已有 ConfigMap）或 `config.map`（内联命名配置）+ `config.default` | README "Passing configuration to the plugin via a `ConfigMap`" |
| 按节点选择配置 | `kubectl label nodes <node> nvidia.com/device-plugin.config=<config-name>` | 同上 "Updating Per-Node Configuration With a Node Label" |

互斥/限制（README 原文）：
- "Time-slicing and MPS are mutually exclusive."
- "With both time-slicing and MPS, the same sharing method is applied to all GPUs on a node. You cannot configure sharing on a per-GPU basis."
- "As of v0.15.0 of the device plugin, MPS support is considered experimental."
- "Sharing with MPS is currently not supported on devices with MIG enabled."

GPU Operator 侧（额外机制与 label）：通过 ConfigMap + `ClusterPolicy spec.devicePlugin.config.{name,default}` 下发，按节点用 `nvidia.com/device-plugin.config` 选择；time-slicing 生效后新增 `nvidia.com/<resource-name>.replicas = <replicas-count>`，并在 `renameByDefault=false` 时把 `nvidia.com/<resource-name>.product` 改成 `<product-name>-SHARED`；`migStrategy=single` 时形如 `A100-SXM4-40GB-MIG-1g.5gb-SHARED`。来源：https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-sharing.html

---

## 2. NVIDIA GPU Feature Discovery (GFD)

### 2.1 文档位置（重要事实）

- 官方文档目录里已没有 GFD 专页：`https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-feature-discovery.html` **返回 404**（"This page no longer exists. It is a non-supported format."）；GPU Operator 文档目录（https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/index.html ）的 TOC 里**已经没有任何 GFD 专页**。
- GFD 自 device plugin v0.15.0 起移入 k8s-device-plugin 仓库："As of v0.15.0 this repository also holds the implementation for GPU Feature Discovery labels"（README About）。权威 label 表在：https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/docs/gpu-feature-discovery/README.md
- 旧仓库 https://raw.githubusercontent.com/NVIDIA/gpu-feature-discovery/main/README.md 只有 MIGRATION NOTICE（archived）。

### 2.2 生成的 label 全表（GFD 文档原表）

来源：https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/docs/gpu-feature-discovery/README.md （Generated Labels）

| Label Name | 类型 | 含义 | 示例 |
|---|---|---|---|
| `nvidia.com/cuda.driver.major` | Integer | (Deprecated) 驱动 major | 550 |
| `nvidia.com/cuda.driver.minor` | Integer | (Deprecated) 驱动 minor | 107 |
| `nvidia.com/cuda.driver.rev` | Integer | (Deprecated) 驱动 rev | 02 |
| `nvidia.com/cuda.driver-version.major` | Integer | 驱动 major | 550 |
| `nvidia.com/cuda.driver-version.minor` | Integer | 驱动 minor | 107 |
| `nvidia.com/cuda.driver-version.revision` | Integer | 驱动 revision | 02 |
| `nvidia.com/cuda.driver-version.full` | Integer | 完整驱动版本 | 550.107.02 |
| `nvidia.com/cuda.runtime.major` | Integer | (Deprecated) CUDA major | 12 |
| `nvidia.com/cuda.runtime.minor` | Integer | (Deprecated) CUDA minor | 5 |
| `nvidia.com/cuda.runtime-version.major` | Integer | CUDA major | 12 |
| `nvidia.com/cuda.runtime-version.minor` | Integer | CUDA minor | 5 |
| `nvidia.com/cuda.runtime-version.full` | Integer | 完整 CUDA 版本 | 12.5 |
| `nvidia.com/gfd.timestamp` | Integer | 生成时间戳（可选） | 1724632719 |
| `nvidia.com/gpu.compute.major` | Integer | 计算能力 major | 7 |
| `nvidia.com/gpu.compute.minor` | Integer | 计算能力 minor | 5 |
| `nvidia.com/gpu.count` | Integer | GPU 数 | 2 |
| `nvidia.com/gpu.family` | String | 架构家族 | turing |
| `nvidia.com/gpu.machine` | String | 机器型号（公有云可能为实例类型） | DGX-1 |
| `nvidia.com/gpu.memory` | Integer | 显存 (MiB) | 15360 |
| `nvidia.com/gpu.product` | String | GPU 型号（可被 sharing 策略修改） | Tesla-T4 |
| `nvidia.com/gpu.replicas` | String | 可用 replica 数 | 4 |
| `nvidia.com/gpu.mode` | String | `compute` 或 `display` | compute |
| `nvidia.com/gpu.clique` | String | GPUFabric ClusterUUID + CliqueID | 7b968a6d-...-e1e51be99c31.1 |

MIG `single` 策略附加/覆盖（同 URL）：

| Label Name | 含义 | 示例 |
|---|---|---|
| `nvidia.com/mig.strategy` | 策略名 | single |
| `nvidia.com/gpu.product`（覆盖） | 型号 + MIG 信息 | A100-SXM4-40GB-MIG-1g.5gb |
| `nvidia.com/gpu.count`（覆盖） | MIG 设备数 | 56 |
| `nvidia.com/gpu.memory`（覆盖） | 每个 MIG 设备内存 (MB) | 5120 |
| `nvidia.com/gpu.multiprocessors` | MIG 的 SM 数 | 14 |
| `nvidia.com/gpu.slices.gi` / `.ci` | GPU Instance / Compute Instance 切片数 | 1 / 1 |
| `nvidia.com/gpu.engines.copy` / `.decoder` / `.encoder` / `.jpeg` / `.ofa` | 各类引擎数 | 1 / 1 / 1 / 0 / 0 |

MIG `mixed` 策略：`MIG_TYPE=mig-<slice_count>g.<memory_size>.gb`（例 `mig-3g.20gb`），生成 `nvidia.com/MIG_TYPE.count|memory|multiprocessors|slices.ci|slices.gi|engines.copy|engines.decoder|engines.encoder|engines.jpeg|engines.ofa` 以及 `nvidia.com/mig.strategy=mixed`。

**容易被想错的几点（重要）**：
- `nvidia.com/gpu.driver-version` **不在** GFD label 表里。驱动版本相关 label 实际是 `nvidia.com/cuda.driver-version.major|minor|revision|full`（旧的 `nvidia.com/cuda.driver.major|minor|rev` 已标注 Deprecated）。
- `nvidia.com/gpu.present` **不在** GFD 生成 label 表里。它在 GPU Operator/device plugin 文档中作为**节点选择/亲和性**开关出现：device plugin helm `values.yaml` 的 nodeAffinity 注释写 "We allow a GPU deployment to be forced by setting the following label to \"true\""（https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/deployments/helm/nvidia-device-plugin/values.yaml ）；GFD 静态 DaemonSet 的 affinity 同样有 "We allow a GFD deployment to be forced by setting the following label to \"true\""（https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/deployments/static/gpu-feature-discovery-daemonset.yaml ）；GPU Operator 文档把它当作 GPU 节点集合选择器使用，`kubectl get nodes -l nvidia.com/gpu.present`（https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-driver-upgrades.html ）。

### 2.3 GFD 写 label 的路径：NFD 中介（文档化），不是直接写 Node

| 事实 | 原文 | 出处 |
|---|---|---|
| GFD 依赖 NFD local source | "NFD deployed on each node you want to label with the local source configured"; "NVIDIA GPU Feature Discovery use the `local` source so be sure to mount volumes." | GFD README Prerequisites |
| GFD 输出的是一个 feature 文件 | `--output-file=<file>` 默认 `/etc/kubernetes/node-feature-discovery/features.d/gfd` | GFD README "The GFD Command line interface" |
| 静态 DaemonSet 把宿主 `/etc/kubernetes/node-feature-discovery/features.d` 挂进容器 | `hostPath: /etc/kubernetes/node-feature-discovery/features.d`, `type: DirectoryOrCreate` | gpu-feature-discovery-daemonset.yaml |
| GFD 定位 | "NVIDIA GPU Feature Discovery for Kubernetes is a software component that allows you to automatically generate labels for the set of GPUs available on a node. It leverages the Node Feature Discovery to perform this labeling." | GFD README Overview |
| GPU Operator 中 GFD 操作 NodeFeature CR | "Fixed an issue where GPU Feature Discovery could not update a `NodeFeature` resource when the `OwnerReferencesPermissionEnforcement` admission controller was enabled. The GPU Feature Discovery role now permits deleting `NodeFeature` resources." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html （26.7.1 Fixed Issues） |
| 历史路径切换（legacy = gRPC，而非直接写 Node） | GPU Operator 23.3.0："Added support for using the NodeFeature API CRD for labeling nodes instead of labeling nodes over gRPC." | 同上（23.3.0 New Features） |

**结论**：当前文档只描述 NFD 中介路径，且有两种落地形态：
1. **feature 文件路径**：GFD 写 `/etc/kubernetes/node-feature-discovery/features.d/gfd` → nfd-worker local source 读取 → nfd-master 写 Node label（GFD README + 静态 DaemonSet）。
2. **NodeFeature CR 路径**：GFD 创建/更新 `NodeFeature` 对象 → nfd-master 消费并写 Node label（GPU Operator；23.3.0 起支持，替代旧的 gRPC 路径）。

**没有查到任何当前文档说明 GFD 直接调用 API 往 Node 对象写 label**。题面里的 "legacy direct-label path" 未能证实——见"不确定清单"。

### 2.4 GFD 版本与厂商打包关系

GPU Operator v26.7.1 的 component matrix：NVIDIA GPU Feature Discovery for Kubernetes = **0.20.1**，Node Feature Discovery = **v0.19.0**。来源：https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html

---

## 3. node-feature-discovery (NFD)

### 3.1 当前版本与 Kubernetes 兼容性

| 事实 | 原文 | 出处 |
|---|---|---|
| 当前版本 v0.20.1（2026-10-23） | "NFD v0.20.1 is a maintenance release for the v0.20 series." | https://api.github.com/repos/kubernetes-sigs/node-feature-discovery/releases |
| K8s 兼容下界 | "Requires Kubernetes v1.24 or later." / "NFD is compatible with Kubernetes v1.24 and later." | https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/README.md （Quick start / Compatibility） |
| 同一结论的正式文档 | "Node Feature Discovery is compatible with Kubernetes v1.24 and later." | https://kubernetes-sigs.github.io/node-feature-discovery/stable/reference/versions → 404；对应 Markdown 源 https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/docs/reference/versions.md |
| 支持窗口 | "The most recent two minor releases (or release branches) of Node Feature Discovery are supported." | 同上 versions.md |

最近发布（https://api.github.com/repos/kubernetes-sigs/node-feature-discovery/releases ）：

| 版本 | 发布日期 (UTC) |
|---|---|
| v0.20.1 | 2026-10-23 |
| v0.20.0 | 2026-10-16 |
| v0.19.0 | 2026-07-10 |
| v0.18.3 | 2025-11-05 |
| v0.18.2 | 2025-10-20 |
| v0.18.1 | 2025-10-07 |

（该列表按 created_at 倒序原样返回，**未出现 v0.19.x 的补丁版本**。）

v0.20.0 构建基线（release body）："Built against the Kubernetes v1.37 libraries: `k8s.io/*` v0.35.3 -> v0.37.1, `k8s.io/kubernetes` v1.35.3 -> v1.37.1"；"Built with Go 1.27"。

### 3.2 CRD 与 label 命名空间

来源：https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/docs/usage/custom-resources.md

| CRD | apiVersion | 作用 | 状态 |
|---|---|---|---|
| `NodeFeature` | `nfd.k8s-sigs.io/v1alpha1` | nfd-worker 上报 features + 请求 label；nfd-master watch 并写 Node label | — |
| `NodeFeatureRule` | `nfd.k8s-sigs.io/v1alpha1` | 规则化自定义打标（`matchFeatures`/`matchAny`，可输出 labels/annotations/taints/extendedResources） | — |
| `NodeFeatureGroup` | `nfd.k8s-sigs.io/v1alpha1` | 按 feature 对节点分组，更新 status | "NodeFeatureGroup API is an alpha feature and disabled by default" |
| `NodeResourceTopology` | `topology.node.k8s.io/v1alpha2` | NFD-Topology-Updater 生成的资源拓扑 | — |

Label 命名空间（来源：https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/docs/usage/features.md ）：
- "All built-in labels use the `feature.node.kubernetes.io` label namespace and have the following format: `feature.node.kubernetes.io/<feature> = <value>`"
- "Consecutive runs of nfd-worker will update the labels on a given node. If features are not discovered on a consecutive run, the corresponding label will be removed."
- v0.18.0 release notes：NFD 会给未加前缀的自定义 label 自动加 `feature.node.kubernetes.io/` 前缀（`DisableAutoPrefix` 当时仍为 alpha、默认关闭）。

NFD 组件（README "How it works"）：`nfd-worker`（DaemonSet，每节点）、`nfd-master`（Deployment，写 Node label/annotation、维护 NodeFeatureGroup status）、`nfd-gc`（Deployment，"Removes stale `NodeFeature` and `NodeResourceTopology` objects when nodes are deleted"）。

### 3.3 NFD 与 GFD 在 GPU Operator 中的关系

| 事实 | 原文 | 出处 |
|---|---|---|
| NFD 是 GPU Operator 的依赖，且默认由 Operator 部署 | "Node Feature Discovery (NFD) is a dependency for the Operator on each node. By default, NFD master and worker are automatically deployed by the Operator. If NFD is already running in the cluster, then you must disable deploying NFD when you install the Operator." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html |
| 检测 NFD 是否已在运行 | `kubectl get nodes -o json \| jq '.items[].metadata.labels \| keys \| any(startswith("feature.node.kubernetes.io"))'` | 同上（Prerequisites） |
| GPU 节点识别用 NFD 的 PCI label | "GPU worker nodes are identified by the presence of the label `feature.node.kubernetes.io/pci-10de.present=true`. The value `0x10de` is the PCI vendor ID that is assigned to NVIDIA." | 同上（Common Deployment Scenarios） |
| GPU Operator 用 NFD 的 OS label 拼镜像 tag | `feature.node.kubernetes.io/system-os_release.ID` + `VERSION_ID` major → `rhel9` / `rocky10` | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html |
| device plugin helm chart 把 `nvidia.com` 注册为 NFD 额外 label 命名空间 | `nfd.master.config.extraLabelNs: ["nvidia.com"]` | https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/deployments/helm/nvidia-device-plugin/values.yaml |
| device plugin helm chart 内置 NFD 依赖，默认 NFD chart 版本 v0.19.0 | v0.20.0 release body："Update the Node Feature Discovery chart to v0.19.0 and use OCI artifacts" | https://api.github.com/repos/NVIDIA/k8s-device-plugin/releases |

数据流（由上述文档拼合）：GFD（DaemonSet，`gpu-feature-discovery`）产生 `nvidia.com/*` feature（文件或 NodeFeature CR）→ NFD（worker/master）负责把 label 写到 Node 对象 → GPU Operator 与调度器消费这些 label。

---

## 4. DCGM Exporter

### 4.1 最近发布（版本 + 日期）

来源：https://api.github.com/repos/NVIDIA/dcgm-exporter/releases （tag_name + published_at）

| 版本 | 发布日期 (UTC) | 备注（release body 摘录） |
|---|---|---|
| 4.8.4 | 2026-09-18 | DCGM 4.6.1、go-dcgm v1.4611.2、Go 1.27.1 |
| 4.6.0-4.8.3 | 2026-07-15 | DCGM 4.6.0、go-dcgm v1.4601.1；新增 YAML 配置 |
| 4.5.3-4.8.2 | 2026-05-07 | 更新到 DCGM 4.5.3 |
| 4.5.2-4.8.1 | 2026-02-09 | DCGM 4.5.2 |
| 4.5.1-4.8.0 | 2026-01-28 | DCGM 4.5.1；GPU bind/unbind 监控（beta） |
| 4.4.2-4.7.1 | 2025-12-10 | 更新 XID 文本（XID errors v580） |
| 4.4.2-4.7.0 | 2025-11-18 | 安全改进、DRA 未分配 GPU 跟踪 |
| 4.4.1-4.6.0 | 2025-10-13 | pod label 白名单、hostPID |
| 4.4.1-4.5.2 | 2025-09-17 | FHS 日志路径 |
| 4.4.0-4.5.0 | 2025-08-19 | DCGM 4.4 / CUDA 13.0；K8s UID 支持 |
| 4.3.1-4.4.0 | 2025-08-07 | DRA podapi；P2P 状态 |
| 4.2.3-4.2.0 | 2025-07-11 | K8s pod label 支持 |

### 4.2 Kubernetes 版本要求

**没有查到任何 DCGM Exporter 的 Kubernetes 版本要求**。官方 README 只有"版本配对的 DCGM/exporter"要求，没有 K8s 版本：

| 原文 | 出处 |
|---|---|
| "Run DCGM Exporter with the DCGM version paired with that exporter release." | https://raw.githubusercontent.com/NVIDIA/dcgm-exporter/main/README.md （Version compatibility） |
| "Run DCGM Exporter with the DCGM version paired with that exporter release. Mismatched combinations might function, but they are not tested or supported." | https://docs.nvidia.com/datacenter/dcgm/latest/installation/install-dcgm-exporter.html |
| "For a separate DCGM host engine, the exporter's DCGM client library version must also be greater than or equal to the DCGM host engine version." | 同上 |
| 容器镜像 tag 编码配对："`<dcgm-version>-<dcgm-exporter-version>-<image-variant>`" | 同上 |

### 4.3 端口 / 指标 / 节点依赖

| 项 | 事实 | 出处 |
|---|---|---|
| 端口 | 9400；`docker run ... -p 9400:9400`；`curl --fail http://localhost:9400/metrics`；K8s 下 `kubectl port-forward service/dcgm-exporter 9400:9400` | https://docs.nvidia.com/datacenter/dcgm/latest/installation/install-dcgm-exporter.html |
| 指标格式/前缀 | Prometheus exposition format，成功响应中的名字以 `DCGM_` 开头 | 同上（"A successful metrics response contains names that begin with `DCGM_`"） |
| 需要驱动 + DCGM | Related Software 表：NVIDIA driver and NVML → "Required for: Every deployment."；DCGM → "Required for: Every deployment."；NVIDIA Container Toolkit → 容器部署必需；GPU Operator/Helm 分别用于 Operator/裸 Helm 部署 | 同上 |
| 默认连接方式 | "By default, the exporter initializes an embedded DCGM host engine inside its own process through `libdcgm`."；也可连远端 host engine（`host:port`、`tcp://`、`unix://`、`vsock://`、IPv6） | 同上 |
| 未安装 dcgmi 也可用 | GPU Operator："By default, the GPU Operator only deploys the `dcgm-exporter` while disabling the standalone `dcgm`. In this setup, the `dcgm-exporter` spawns a dcgm process locally." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/troubleshooting.html |
| 采集节奏 | `--collect-interval` 默认 30000 ms | install 文档 |
| GPU taint | 文档化了 `nvidia.com/gpu:NoSchedule` taint 上的 toleration 配置（Helm values / chart README） | https://raw.githubusercontent.com/NVIDIA/dcgm-exporter/main/deployment/README.md |
| 4.8.4 限制 | "Require an exporter restart after live Dynamic MIG creation or removal; changing the MIG layout while the exporter is running is not supported." | https://api.github.com/repos/NVIDIA/dcgm-exporter/releases |
| time-slicing 限制（GPU Operator 侧） | "DCGM-Exporter does not support associating metrics to containers when GPU time-slicing is enabled with the NVIDIA Kubernetes Device Plugin." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-sharing.html |
| GPU Operator 打包版本 | DCGM Exporter v4.6.1-4.8.4、DCGM 4.6.1-1（26.7.1） | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html |

---

## 5. 节点在集群间迁移 / 重新加入 / 集群重建（专题检索结果）

### 5.1 明确结论

- **没有找到任何官方 NVIDIA 文档专门讨论"节点从一个集群移到另一个集群"、"节点重新加入集群"或"集群重建"时的 GPU 组件行为。** GPU Operator 文档 TOC（https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/index.html ）中与生命周期相关的只有 Install / Upgrade / Uninstall / Release Notes / Troubleshooting / GPU Driver Upgrades，没有任何 rejoin / rebuild / migrate 页面。GPU Operator Uninstall 页（https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/uninstall.html ）只提到驱动模块可能仍加载（需 reboot 或 `rmmod nvidia_modeset nvidia_uvm nvidia`）与 CRD 清理，**没有 label 清理步骤**。
- 但存在若干**官方且直接相关**的碎片，主要在 NFD 和 Kubernetes 侧。

### 5.2 查到的相关事实

| # | 事实 | 原文 | 出处 |
|---|---|---|---|
| 1 | **NFD v0.19.0 专门做了"节点重建后立即重新打标"** | "Immediate node re-labeling after a node rebuild (#2545): nfd-master detects a recreated Node via the surviving NodeFeature's owner-reference / pod-UID annotation and re-labels immediately instead of waiting for the periodic reconcile." | https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.19.0 |
| 2 | 该行为的**前置条件** | "Node-rebuild re-labeling dependency (#2545): immediate re-label requires `pod` in `-owner-refs` (default) or the `POD_UID` env set on the worker; with `ds`-only/empty owner refs and no `POD_UID`, re-labeling falls back to the periodic reconcile interval." | 同上 |
| 3 | 周期性兜底受 `resyncPeriod` 控制 | "`resyncPeriod` (nfd-master): drives both the informer resync and the (new in this release) periodic full reconcile that re-applies labels and cleans up drift. Setting it to `0` disables this safety net entirely." | 同上 |
| 4 | **同名节点被删除后重建**时 nfd-gc 的行为（v0.20.0 修复） | "nfd-gc no longer deletes the NodeFeatures and NodeResourceTopology of a Node that was deleted and created again with the same name before nfd-gc handled the delete event (#2628)." / "a Node re-created in that window lost its NodeFeature-derived labels and dropped out of NodeFeatureGroups until the publisher re-created its NodeFeatures" | https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.20.0 |
| 5 | nfd-gc 的常规职责 | "Removes stale `NodeFeature` and `NodeResourceTopology` objects when nodes are deleted" | https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/README.md |
| 6 | NFD label 会在 feature 消失时被移除 | "If features are not discovered on a consecutive run, the corresponding label will be removed." | https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/docs/usage/features.md |
| 7 | **kubelet 重启/节点重入时 device plugin 自动重新注册** | "A new kubelet instance deletes all the existing Unix sockets under `/var/lib/kubelet/device-plugins` ... A device plugin can monitor the deletion of its Unix socket and re-register itself upon such an event." | https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/ |
| 8 | device plugin README 对"节点恢复在线"的说法 | "Once a node comes back online after the upgrade, you will see GPUs re-registering themselves automatically." | https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/README.md |
| 9 | GPU label 在卸载 Operator 后**不会**被清理（NVIDIA 仓库 issue，#1391，closed） | 标题 "GPU related labels persists on the nodes even after uninstalling GPU Operator"；issue body 列出的残留 label 含 `nvidia.com/gpu.present: "true"`、`nvidia.com/gpu.deploy.*: "true"`、`nvidia.com/gpu-driver-upgrade-state: upgrade-done`。搜索摘要中出现的评论："Uninstalling the operator or any other components responsible for initially labeling nodes (GFD, device plug-in) never removes those labels." | https://github.com/NVIDIA/gpu-operator/issues/1391 |
| 10 | GPU Operator 曾修复"集群 bring-up 期间残留 label 导致 ClusterPolicy 不 ready" | 26.3.2 Fixed Issues："...Kubernetes API server connectivity interruptions could leave nodes with stale `paused-for-driver-upgrade` label values during cluster bring-up or driver upgrades. The stale labels prevented operand DaemonSets from matching the node, leaving the `ClusterPolicy` in a not-ready state." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html |
| 11 | 节点级验证工具（与 GPU 无关的是 NFD 的） | v0.20.0 提到 `nfd compat validate-node`（registry referrers 校验、registry 凭据参数校验） | https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.20.0 |
| 12 | GPU Operator 的节点验证 | `nvidia-operator-validator` DaemonSet + `nvidia-cuda-validator`（一次性 Job，Completed）；验证通过的条件是 `ClusterPolicy` 为 `ready`，且 GPU 节点 allocatable 有 `nvidia.com/gpu` | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html |
| 13 | `nvidia.com/gpu.present` 的官方用法是"选择 GPU 节点/强制部署" | helm values nodeAffinity 注释 "We allow a GPU deployment to be forced by setting the following label to \"true\""；GFD DaemonSet 同样注释；文档用它做节点查询 `kubectl get nodes -l nvidia.com/gpu.present` | values.yaml / gpu-feature-discovery-daemonset.yaml / https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-driver-upgrades.html |

### 5.3 我的推断（非文档事实）

- 若"迁移"意味着**新集群**（新 etcd）：Node 对象、`NodeFeature`/`NodeFeatureRule` 都是集群内对象，不会随之迁移；新集群里 DaemonSet（driver / toolkit / device plugin / GFD / NFD / DCGM Exporter）会重新建立 label 与 allocatable 资源。→ 这是推断，官方文档未这样表述。
- 若"重新加入"意味着**同一集群内同名 Node 对象被删除后重建**：NFD ≥ v0.19.0 会立即重新打标（条件见表中 #2）；若 `-owner-refs` 不含 `pod`/无 `POD_UID`，则退化为周期性 reconcile（`resyncPeriod=0` 时无兜底）。nfd-gc 的删除竞态在 v0.20.0 已被修复（#2628）。→ 前半句是原文，后半句的"因此不会丢 label"是我基于两处原文的推断。
- 若"复用"节点上残留的老 label（未卸载 Operator、或复用同一 Node 对象跨集群/跨用途）：由 #9 可知 NVIDIA 组件**不会**主动清理 `nvidia.com/*` label，需要人工处理。→ 推断（issue 是实证，但"需人工处理"是推断）。
- device plugin 侧不需要人工干预：kubelet 启动会删 socket，插件自动重注册（#7），device plugin README 也声称节点恢复在线后 GPU 自动重新注册（#8）。

---

## 6. 不确定清单（未能证实 / 未能取得官方页面）

1. `nvidia.com/gpu.driver-version`：本次抓取的 GFD label 全表（docs/gpu-feature-discovery/README.md）与 GPU Operator 文档中**均未出现**该 label。实际存在的是 `nvidia.com/cuda.driver-version.major|minor|revision|full`。未找到任何官方页面定义 `nvidia.com/gpu.driver-version`。
2. `nvidia.com/gpu.present` 的**写入方**：本文件只找到它被官方文档当作选择器/亲和性开关使用，以及用户在 issue #1391 中贴出的节点 label dump；未找到明确说明"由谁写、何时写、何时删"的官方页面。它也不在 GFD 生成 label 表内。（另一份底稿 `nodeferry-gpu-node-migration-nvidia-stack.md` §4.1 指出写入方是 GPU Operator 的 `nodelabeling_controller.go`，两处口径需按代码/源码对齐。）
3. GFD 的 **legacy "direct-label" 路径**：未能证实 GFD 曾直接调用 API 写 Node label。当前文档只描述 NFD 中介（feature 文件 / NodeFeature CR）；最接近的历史描述是 GPU Operator 23.3.0 的 "using the NodeFeature API CRD for labeling nodes instead of labeling nodes over gRPC"（即旧路径是 gRPC 给 nfd-master，而非 GFD 直写 Node）。
4. GPU Operator 的 GFD 专页 https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-feature-discovery.html **返回 404**，当前 TOC 中已无 GFD 页面；无法确认是否已迁移到别处（未在 docs.nvidia.com 上找到替代的 GFD label 参考页）。
5. k8s-device-plugin 的 **K8s↔plugin 版本兼容表**不存在（README 无 Compatibility 章节）；Kubernetes 官方 device plugin API 矩阵只列到 **1.26**，页面明显滞后（当前 K8s 文档导航已到 v1.37），因此 **v1.27–v1.37 的 v1beta1 兼容性没有官方矩阵可引**。
6. DCGM Exporter 的 **Kubernetes 版本要求**：官方 install 文档与 README 均未给出任何 K8s 版本号/矩阵。
7. GPU Operator 的 **MPS 专页**：只找到 device plugin README 的 `sharing.mps` 配置、GPU Operator `gpu-sharing.html` 的 "Next Steps" 提到 MPS、以及 release notes 中的 `mps-control-daemon` / DRA `MPSSupport`。未找到 docs.nvidia.com 上正式的 GPU Operator MPS 配置指南页面。
8. NFD 的 **v0.19.x 补丁版本**：GitHub API 倒序返回的 6 条里 v0.19.0 之后直接是 v0.18.3，未观察到 v0.19.1/0.19.2；不排除存在但未被返回（已用 per_page=6 复核，仍无）。
9. NFD 文档站 `stable/reference/versions` 返回 **404**（GitHub Pages "Page not found"）；本报告改用仓库 Markdown 源与 README 作为 K8s 兼容性出处。
10. "节点迁移/重建"主题：**没有任何官方 NVIDIA 文档**；本主题的官方材料全部来自 kubernetes-sigs（NFD）与 Kubernetes 上游，或来自 NVIDIA 仓库的 issue（#1391）。这一缺口本身是调研结论之一。

## 7. 本报告使用的主要来源

- https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/README.md
- https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/docs/gpu-feature-discovery/README.md
- https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/deployments/static/nvidia-device-plugin.yml
- https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/deployments/static/gpu-feature-discovery-daemonset.yaml
- https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/main/deployments/helm/nvidia-device-plugin/values.yaml
- https://api.github.com/repos/NVIDIA/k8s-device-plugin/releases
- https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/README.md
- https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/docs/reference/versions.md
- https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/docs/usage/features.md
- https://raw.githubusercontent.com/kubernetes-sigs/node-feature-discovery/master/docs/usage/custom-resources.md
- https://api.github.com/repos/kubernetes-sigs/node-feature-discovery/releases
- https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.19.0
- https://github.com/kubernetes-sigs/node-feature-discovery/releases/tag/v0.20.0
- https://raw.githubusercontent.com/NVIDIA/dcgm-exporter/main/README.md
- https://raw.githubusercontent.com/NVIDIA/dcgm-exporter/main/deployment/README.md
- https://api.github.com/repos/NVIDIA/dcgm-exporter/releases
- https://docs.nvidia.com/datacenter/dcgm/latest/installation/install-dcgm-exporter.html
- https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/{index,getting-started,platform-support,gpu-sharing,troubleshooting,uninstall,release-notes}.html
- https://kubernetes.io/docs/reference/node/device-plugin-api-versions/
- https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/
- https://github.com/NVIDIA/gpu-operator/issues/1391
