# NVIDIA GPU Operator — K8s 支持矩阵 + 驱动生命周期语义（文档研究）

调研日期 ~2026-10。所有数字均来自下列已抓取页面；未标注来源的数字一律不写入。

## URL 路径规则（版本化文档用短版本号）

版本化文档站点的路径用短版本号（`YY.MM`，不带 patch）；带 patch 的写法会 404：

| 带 patch 的路径 | HTTP | 正确路径 |
| --- | --- | --- |
| `.../25.10.0/platform-support.html` | 404 | `.../25.10/platform-support.html` |
| `.../26.3.3/platform-support.html` | 404 | `.../26.3/platform-support.html` |
| `.../25.10.0/release-notes.html` | 404 | `.../25.10/release-notes.html` |
| `.../26.3.3/release-notes.html` | 404 | `.../26.3/release-notes.html` |

带 patch 的旧式路径对 24.x 有效（`24.9.2/`、`24.6.2/` 均 200），25.10 起改为短路径。

---

# 表 1：Kubernetes 支持范围（Bare Metal / VM with GPU Passthrough and NVIDIA vGPU 表）

| GPU Operator | min k8s | max k8s | min containerd | source URL |
| --- | --- | --- | --- | --- |
| 24.6.x（页面 24.6.2） | 1.23 | 1.30 | Containerd 1.4 - 1.7 | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/24.6.2/platform-support.html |
| 24.9.x（页面 24.9.2） | 1.24 | 1.31 | Containerd 1.4 - 1.7 | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/24.9.2/platform-support.html |
| 25.3.x（页面 25.3.2） | 1.29 | 1.33 | Containerd 1.6 - 2.1 | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/25.3.2/platform-support.html |
| 25.10.x（页面 25.10 → 25.10.1） | 1.30 | 1.35 | Containerd 1.7 - 2.2 | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/25.10/platform-support.html |
| 26.3.x（页面 26.3 → 26.3.3） | 1.32 | 1.36 | Containerd 1.7 - 2.3 | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.3/platform-support.html |
| 26.7.x（`latest`，当前 patch v26.7.2） | 1.33 | 1.37 | Containerd 2.0 - 2.3 | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html |

说明：每一页该表的 k8s 范围在表内各行一致（已逐行核对，非插值）。

## 「文档自述的 minimum supported Kubernetes」

平台支持页**没有**单独的 "minimum supported Kubernetes" 句子——最小值就是上表区间下界。唯一的显式声明出现在 release notes：

| 版本 | 原文 | source URL |
| --- | --- | --- |
| 25.3.0 | "Added support for Kubernetes v1.32. Note that the minimum supported Kubernetes versions has been updated to v1.29." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/25.10/release-notes.html |
| 24.3.0 | "Added support for Kubernetes v1.29 and v1.30." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/25.10/release-notes.html |
| 25.3.1 | "Added support for Kubernetes v1.33." | 同上 |
| 25.10.0 | "Added support for Kubernetes v1.34." | 同上 |
| 26.3.2 | "Added support for Kubernetes 1.36." | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html |
| 26.7.0（post-release） | "Added support for Kubernetes 1.37 to the Bare Metal / Virtual Machines with GPU Passthrough and NVIDIA vGPU, cloud service providers, and KubeVirt and OpenShift Virtualization tables." | 同上 |
| 26.7.0（post-release） | "Added support for Kubernetes 1.36 for Canonical MicroK8s to the Bare Metal / Virtual Machines with GPU Passthrough and NVIDIA vGPU table." | 同上 |
| 26.7.0 | "The minimum supported containerd version changed from 1.8 to 2.0." | 同上 |

## 未查到

- 24.6.0 / 24.9.0 的 "Added support for Kubernetes vX.Y" 行：**未查到**（在整个 release-notes 历史中不存在该措辞；其范围只来自平台支持表）。
- 26.3.0（主版本首发）的 k8s 支持声明行：**未查到**；1.36 由 26.3.2 引入。
- 26.3.3 / 25.10.0 作为**独立文档站点**：**不存在**（404），只有 `26.3` / `25.10` 站点。
- 各版本 min containerd 的"显式声明句"：**未查到**（仅表格值）。

---

## 驱动生命周期（gpu-driver-upgrades / 源码 / 驱动容器脚本）

Source: https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-driver-upgrades.html

## 何时（重）安装 / 何时 no-op

官方开篇：

> "The NVIDIA driver daemon set requires special consideration for upgrades because the driver kernel modules must be unloaded and loaded again on each driver container restart. Consequently, the following steps must occur across a driver upgrade: 1. Disable all clients to the GPU driver. 2. Unload the current GPU driver kernel modules. 3. Start the updated GPU driver pod. 4. Install the updated GPU driver and load the updated kernel modules. 5. Enable the clients of the GPU driver."

官方 Note：

> "The GPU Operator only manages the lifecycle of containerized drivers. Drivers which are pre-installed on the host are not managed by the GPU Operator."

**no-op 的判定机制**（源码级证据）：

- 驱动容器脚本 `init()` 先判断 `_should_skip_kernel_module_reload`，为真则走 `_userspace_install`（只重挂 rootfs + 存 digest + 等待，不重编译）。
- digest 存于 `/run/nvidia/nvidia-driver.state`，来源环境变量 `DRIVER_CONFIG_DIGEST`；`_store_driver_digest()` 实现。
- digest 由 operator 计算并注入：PR "[GPU Driver Container Resiliency] Compute and propagate driver configuration digest via environment variables" — "Computes digest in operator controller and propagates via DRIVER_CONFIG_DIGEST env var ... Enables downstream components to detect unchanged configuration and skip driver uninstall/reinstall" — https://github.com/NVIDIA/gpu-operator/pull/2024
- `_should_skip_kernel_module_reload` 为真时，`FORCE_REINSTALL` 前置于 `shouldSkipUninstall` 内可绕过该短路。

## 节点标签 / 注解（精确含义）

| 名称 | 类型 | 文档/源码含义 | source |
| --- | --- | --- | --- |
| `nvidia.com/gpu.deploy.driver=true` | node label | 驱动 DaemonSet 的 nodeSelector 值；troubleshooting 输出中 `NODE SELECTOR: nvidia.com/gpu.deploy.driver=true` | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/troubleshooting.html |
| `nvidia.com/gpu.deploy.driver=false` | node label | "Preventing Installation of NVIDIA GPU Driver on Some Nodes"：`kubectl label nodes $NODE nvidia.com/gpu.deploy.driver=false` | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html |
| `nvidia.com/gpu.deploy.driver=pre-installed` | node label | 由驱动 Pod 的 init container（`k8s-driver-manager`）写入，使驱动 Pod 终止且不再被调度到该节点。文档原文见下"pre-installed 检测" | https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html |
| `nvidia.com/gpu.deploy.operands=false` | node label | "Preventing Installation of Operands on Some Nodes" | getting-started（同上） |
| `nvidia.com/gpu-driver-upgrade-state` | node label | 官方："You can determine if an upgrade is in progress by checking the node label `nvidia.com/gpu-driver-upgrade-state != upgrade-done`."；失败态 `upgrade-failed`，手动重试 `nvidia.com/gpu-driver-upgrade-state=upgrade-required` | gpu-driver-upgrades.html / troubleshooting.html |
| `nvidia.com/gpu-driver-upgrade-enabled` | **node annotation**（非 label） | `driverAutoUpgradeAnnotationKey = "nvidia.com/gpu-driver-upgrade-enabled"` | https://github.com/NVIDIA/gpu-operator/blob/main/controllers/state_manager.go (L88) |
| `nvidia.com/gpu-driver-upgrade.skip=true` | node label | 文档 "Skipping Driver Upgrades"：跳过该节点的驱动升级 | gpu-driver-upgrades.html |
| `nvidia.com/gpu-driver-upgrade-drain.skip` | **pod label** | drain 的 PodSelector 默认值 `nvidia.com/gpu-driver-upgrade-drain.skip!=true` | https://github.com/NVIDIA/gpu-operator/blob/main/controllers/upgrade_controller.go (L72) |

> 注意：官方文档把这组 `nvidia.com/gpu-driver-upgrade-*` 里的 `-enabled` 写成 "node label"，但 operator 源码里它是 **annotation key**（本节表格按源码标注）。

## autoUpgrade 与 drain / cordon

- Helm values：`driver.upgradePolicy.autoUpgrade: true`（注释原文 "# global switch for automatic upgrade feature / if set to false all other options are ignored"），`maxParallelUpgrades: 1`。
  Source: https://github.com/NVIDIA/gpu-operator/blob/main/deployments/gpu-operator/values.yaml
- `upgrade_controller.go` L172-176：若 `DrainSpec.PodSelector` 为空则置为 `UpgradeSkipDrainLabelSelector`，否则追加 `,"nvidia.com/gpu-driver-upgrade-drain.skip!=true"`。
- cordon/uncordon 由 NVIDIA Driver Manager for Kubernetes 执行。26.7.1 release note："NVIDIA Driver Manager now retries cordon and uncordon requests"（见 latest release-notes）。
- driver manager 的升级动作清单（官方 README 原文）：
  > "1. Check for already installed kernel modules. 2. Perform Drain on the node ignoring Daemonset pods. 3. Evict GPU Operator components like Device-Plugin, GPU Feature Discovery, DCGM Exporter etc. 4. Unload kernel-modules. 5. Unmount Driver root filesystem mounted on the host previously under /run/nvidia/driver. 6. Uncordon the node."
  Source: https://github.com/NVIDIA/k8s-driver-manager

## v26.3.0「reuse kernel modules」原文（逐字）

> "Improved NVIDIA Driver resiliency when the driver container is removed. In previous versions, the NVIDIA Driver would unload the kernel modules and perform the driver compilation process, which could take several minutes to complete, delaying the driver container from restarting. In v26.3.0, if there is no change to the CUDA driver version (or other driver configuration) in the ClusterPolicy, the NVIDIA Driver will reuse the kernel modules that are available on the node. This reduces the time to recover from the driver container removal from minutes to seconds."

Source: https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html (### 26.3.0 → Improvements)

对应已知问题规避（同页）：`FORCE_REINSTALL=true` 注入 `spec.driver.manager.env`；另有 26.7.x 已知问题"driver uses a fast-path optimization that skips recompilation"导致 `nvidia-peermem` sidecar 失败，需 `FORCE_REINSTALL=true`。

## 驱动容器写到哪里 / 谁加载 kernel module

官方文档陈述（唯一直接的 `/run/nvidia/driver` 说明）：

> "Configure toolkit to use the root directory of the driver installation as `/run/nvidia/driver`, because this is the path mounted by driver container."
Source: https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html ("Pre-Installed NVIDIA Container Toolkit (but no drivers)")

驱动容器脚本证据（NVIDIA/gpu-driver-container, rhel8/nvidia-driver）：

| 动作 | 代码/路径 | 含义 |
| --- | --- | --- |
| 挂载 rootfs | `_mount_rootfs()`：`mount --make-runbindable /sys; mount --make-private /sys; mkdir -p ${RUN_DIR}/driver; mount --rbind / ${RUN_DIR}/driver`；注释 "# Mount the driver rootfs into the run directory with the exception of sysfs."；`RUN_DIR=/run/nvidia` | `/run/nvidia/driver` = 容器自身 `/` 的 rbind，暴露给宿主 |
| 安装模块 | `_install_driver()`：`rm -rf /lib/modules/${KERNEL_VERSION}/video`；`IGNORE_CC_MISMATCH=1 nvidia-installer --kernel-module-only --no-drm --ui=none --no-nouveau-check -m=${KERNEL_TYPE}` | 模块编译进容器 rootfs 的 `/lib/modules/$KVER`，经上一行 rbind 在宿主可见为 `/run/nvidia/driver/lib/modules/$KVER` |
| 加载模块 | `_load_driver()`：`modprobe -a i2c_core ipmi_msghandler ipmi_devintf`；`modprobe nvidia`；`modprobe nvidia-uvm`；`modprobe nvidia-modeset`；（RDMA 时）`modprobe -a nvidia-peermem` | 容器与宿主共享内核，容器内 modprobe 即向宿主内核加载 |
| peermem 重载 | `chroot /run/nvidia/driver modprobe nvidia-peermem "${NVIDIA_PEERMEM_MODULE_PARAMS[@]}"` | 显式 chroot 进 `/run/nvidia/driver` 再 modprobe |
| 内核升级钩子 | `_write_kernel_update_hook()` → 写宿主 `/run/kernel/postinst.d/update-nvidia-driver`，内容含 `nsenter -t "${NVIDIA_DRIVER_PID}" -m -- nvidia-driver update --kernel "$1"` | 确实使用 **nsenter**（进入驱动容器 mount namespace） |
| digest | `_store_driver_digest()` → `${RUN_DIR}/nvidia-driver.state` = `/run/nvidia/nvidia-driver.state` | no-op 判定输入 |
| 健康状态 | `_set_daemons_status()` → `/run/nvidia/validations/.driver-daemons-status` | validator 读取 |
| filenames | `init()` 顺序：`_unload_driver` → `_unmount_rootfs`（`umount -l -R /run/nvidia/driver`）→ `_build` → `_load` | 每轮先卸载旧的 host mount |

Source: https://github.com/NVIDIA/gpu-driver-container/blob/main/rhel8/nvidia-driver

**未查到**：官方文档**没有**任何一句说驱动容器写宿主 `/usr/lib/modules` 或宿主 `nvidia.ko`。/usr/lib/modules 该说法**未查到**。文档可证实的是容器 rootfs 的 `/lib/modules/$KVER` 经 `/run/nvidia/driver` rbind 暴露，且模块由容器内 `modprobe` 载入共享宿主内核。

---

## 卸载（uninstall.html）

Source: https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/uninstall.html

官方步骤（逐字命令）：

1. `kubectl get gpucluster gpu-cluster` / `kubectl get resourceclaim --all-namespaces`；必要时 `kubectl delete gpucluster gpu-cluster` + `kubectl wait --for=delete gpucluster/gpu-cluster --timeout=5m`
2. `kubectl get nvidiadrivers`；`kubectl delete nvidiadriver demo-gold`；`kubectl delete crd nvidiadrivers.nvidia.com`（`demo-gold` / `gpu-cluster` 是官方页面的示例资源名，不是真实名称）
3. `helm delete -n gpu-operator $(helm list -n gpu-operator | grep gpu-operator | awk '{print $1}')`
4. `kubectl get pods -n gpu-operator`

CRD 残留（官方）：

> "By default, Helm does not support deleting existing CRDs when you delete the chart. As a result, the `clusterpolicy` CRD and `nvidiadrivers` CRD will still remain, by default." / "The `gpuclusters.nvidia.com`, `computedomains.resource.nvidia.com`, and `computedomaincliques.resource.nvidia.com` CRDs also remain after a `GPUCluster` installation."

清理入口：`--set operator.cleanupCRD=true`（默认禁用，pre-delete hook）；该 hook 删 `gpuclusters.nvidia.com`，但**不**删两个 ComputeDomain CRD，需手动：
`kubectl delete crd computedomains.resource.nvidia.com` / `kubectl delete crd computedomaincliques.resource.nvidia.com`，或 `kubectl delete crd clusterpolicies.nvidia.com`。

**宿主残留（官方唯一明确项）**：

> "After uninstalling the Operator, the NVIDIA driver modules might still be loaded. Either reboot the node or unload them using the following command: $ sudo rmmod nvidia_modeset nvidia_uvm nvidia"

**未查到**（该页未涉及，明确记录）：
- 卸载后**哪些 node label 会保留**：该页**未提及**任何 node label → 未查到。
- 驱动是否从宿主被卸载：该页**未说**会卸载宿主驱动；只说 modules 可能仍 loaded → 需 `rmmod`/重启。
- containerd 配置清理：**未查到**（该页无 containerd 内容）。
- CDI specs 清理：**未查到**（该页无 CDI 内容）。
- `/run/nvidia/driver` 挂载点清理：**未查到**（该页无此路径）。

旁证（第三方，非 NVIDIA 官方）：Cozystack 文档称 `nvidia.com/gpu.deploy.driver=pre-installed` **不会**被自动清理（见「节点迁移 / 重新入集群」一节），修复命令 `kubectl label node <NODE> nvidia.com/gpu.deploy.driver-`。

---

## validator（troubleshooting.html）

Source: https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/troubleshooting.html

官方可确证：

- Pod 名单与 4 个 init 容器：troubleshooting 的 "GPU Operator pods are stuck in Init" 示例输出含 `nvidia-operator-validator-th4w7  0/1  Init:0/4` → validator 有 **4 个 init container**。
- 存在 `driver-validation` 容器：infoROM 段落给 `kubectl logs -n gpu-operator nvidia-operator-validator-xxxxx -c driver-validation`。
- validator 的 selector queue：getting-started 的 "Verifying Operator Health" 示例输出含 `nvidia-operator-validator-m2h8f 1/1 Running` 与 `nvidia-cuda-validator-5m8l6 0/1 Completed`。
- validator 在**宿主**上校验驱动（官方 release notes，latest）：
  - "Fixed an issue where host driver validation could incorrectly report that `nvidia-smi` was missing when `/usr/bin` was an absolute symlink. The validator now resolves the symlink within the mounted host file system."
  - "Fixed host driver and vGPU Manager validation so that the validator finds `nvidia-smi` in additional host locations, including `/usr/sbin`, `/opt/bin`, and the Windows Subsystem for Linux driver path. Symlinks are resolved within the mounted host file system."
- 历史官方 release note："Driver Validation container is run as an initContainer within device-plugin Daemonset pods. Thus driver installation on each NVIDIA GPU/vGPU node will be validated."（v1.5.0）

四个 init container 的具体名称与各自校验对象——**单一官方页面未给出完整清单**。可得证据：

| 校验 | 证据 | source |
| --- | --- | --- |
| `driver-validation` | 官方 `-c driver-validation`；"Attempting to validate a pre-installed driver on the host" / "Validating containerized driver installation" | troubleshooting.html；https://github.com/NVIDIA/gpu-operator/pull/3086 |
| `toolkit-validation` | pod 名 `nvidia-operator-validator-...-toolkit-validation` RunContainerError | https://github.com/NVIDIA/gpu-operator/issues/1982 |
| `plugin-validation` | NVIDIA 论坛（smerla）："The only difference between cuda-validation and plugin-validation is we ensure that GPU resources are advertised by the plugin to the kubelet and run `nvidia-smi` with explicit resource request." | https://forums.developer.nvidia.com/t/gpu-operator-validator-pods-are-failing/226781 |
| `cuda-validation` | 同上；另有独立 `nvidia-cuda-validator` pod | getting-started.html |

**宿主 vs 容器**（关键，来自 PR/issue 正文而非文档页）：`driver-validation` 先 `validateHostDriver`（`chroot` 进 `/host` 跑 `nvidia-smi`），失败后落入 `validateDriverContainer` 的无条件重试循环；宿主探测只在进入循环前做**一次**，没有回到宿主检查的路径，只能删 pod 恢复。Source: https://github.com/NVIDIA/gpu-operator/pull/3086 、 https://github.com/NVIDIA/gpu-operator/issues/3085

validator 承认的 `nvidia.com/gpu.deploy.*` label（文档中出现的完整集合；valued node label 实例见 getting-started/medium 节点 dump）。**注意**：另一份底稿 `nodeferry-gpu-node-migration-nvidia-stack.md` §4.2 的"源码级权威"清单**没有** `.node-status-exporter`，两处清单尚未对齐，以 operator 源码为准：
`nvidia.com/gpu.deploy.operator-validator`、`.device-plugin`、`.gpu-feature-discovery`、`.dcgm`、`.dcgm-exporter`、`.container-toolkit`、`.mig-manager`、`.nvsm`、`.node-status-exporter`、`.driver`（`true`/`false`/`pre-installed`）、`.operands`。

---

## 节点迁移 / 重新入集群

## 查到的事实

**C1 — 官方文档（最直接）**：pre-installed 检测由**驱动 Pod 的 init container** 完成并给节点打 label。

> "If you do not specify the `driver.enabled=false` argument and nodes in the cluster have a pre-installed GPU driver, the init container in the driver pod detects that the driver is preinstalled and labels the node so that the driver pod is terminated and does not get re-scheduled on to the node. The Operator proceeds to start other pods, such as the container toolkit pod."

Source: https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html#pre-installed-nvidia-gpu-drivers

**C2 — 维护者明确否认"Operator 会重配已装驱动的宿主"**（`rajathagasthya`, author_association=CONTRIBUTOR，issue #2150）：

> "Yes, you need to uninstall the driver from the host first. The operator cannot 'overwrite' the driver. The k8s-driver-manager checks for pre-installed driver on the host and gets terminated."

同 issue 维护者结论： > "Closing this as driver installation behavior works as expected."
Source: https://github.com/NVIDIA/gpu-operator/issues/2150 （正文 + comments；正文作者自述 "In my tests I can observe the nvidia drivers are not being installed by the gpu operator as it seems the operator recognizes they are installed already."）

**C3 — 维护者确认 init container 就是设这个 label 的地方**（`shivamerla`, CONTRIBUTOR，issue #381）：

> "@samavedulark Yes, this is expected with version `v1.11.0`, with `v1.11.1` it will auto-disable itself when driver is preinstalled by adding label `nvidia.com/gpu.deploy.driver=pre-installed`. With v1.11.0 you would need to manually label the node to disable the containerized driver."

Source: https://github.com/NVIDIA/gpu-operator/issues/381#issuecomment-1206073127

**C4 — 上游 k8s-driver-manager 的守卫逻辑（issue 正文，引用源码行号；issue 仍 OPEN）**：

- `isHostDriver`（`cmd/driver-manager/main.go:424`）执行 `chroot /host nvidia-smi --query-gpu=driver_version --format=csv,noheader`，stdout 非空即判定宿主有驱动。
- `uninstallDriver`（同文件 269-281）首分支：若 `isHostDriver()` → 打日志 "NVIDIA GPU driver is already pre-installed on the node, disabling the containerized driver" → `disableContainerizedDriver()` → `time.Sleep(60 * time.Second)` → `return fmt.Errorf("driver is pre-installed on host")`。
- 实测日志：`Host driver detected: 580.82.07` / `NVIDIA GPU driver is already pre-installed on the node, disabling the containerized driver` / `Labeling node <node> with nvidia.com/gpu.deploy.driver=pre-installed`。
- **`FORCE_REINSTALL` 不能绕过该守卫**：它只绕过 `shouldSkipUninstall` 内的 digest 比较短路，"structurally unreachable before `isHostDriver()` returns true at line 273"。当前无任何 env/flag/config 可绕过。
- 2026-09-27 有贡献者表示将实现 `FORCE_HOST_DRIVER_UNBIND`，截至该评论未合入。

Source: https://github.com/NVIDIA/k8s-driver-manager/issues/191

**C5 — 一个节点从集群迁到另一个集群相关的最接近的官方/半官方材料：无。**

- 我没有找到任何 NVIDIA 官方文档、release note 或维护者声明，讨论"GPU 节点从集群 A 删除后重新加入集群 B"。
- 我也没有找到讨论"同一节点在不同集群间搬运时 label 状态"的官方材料。
- 明确记录：**关于"节点从一个集群删除并重新加入另一个集群"的官方或维护者声明，未查到。**

**C6 — 相关的第三方（非 NVIDIA）运营文档：stale label 不会被自动清理**（Cozystack，作者同时是 k8s-driver-manager#191 的提交者；自称 "Verified 2026-05-28 against the `gpu-operator` chart v26.3.1 with `nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.10.0`, on an Ubuntu 24.04 host carrying `nvidia-driver-580-open` 580.82.07"）：

> "One label is **not** cleaned up automatically. The init container set `nvidia.com/gpu.deploy.driver=pre-installed`, and the operator's success path restores only the operand labels — `rescheduleGPUOperatorComponents` in `k8s-driver-manager` v0.10.0 touches the validator, toolkit and device-plugin labels, not `deploy.driver`. So the node keeps `pre-installed` indefinitely: ... it would disable the containerized-driver DaemonSet if the node later switches to a container workload."

修复：`kubectl label node <NODE> nvidia.com/gpu.deploy.driver-`
Source: https://cozystack.io/docs/v1.6/operations/troubleshooting/gpu-operator-host-driver/

**C7 — 节点 label 不会被"搬迁"带走**：node label 存于集群 API server，属集群作用域。这是 k8s 语义，不是引文。

---

# 不确定清单

1. **`/usr/lib/modules` 与宿主 `nvidia.ko`**：任务假设驱动容器写宿主 `/usr/lib/modules`。**未查到**任何页面支持。我能证实的仅是容器 rootfs `/lib/modules/$KVER` + `/run/nvidia/driver` rbind 暴露 + 容器内 modprobe 载入共享内核。**是否同时也写宿主真实 `/usr/lib/modules`，未查到。** 另注：26.3.1 release note 提到 "mounting /lib/modules from the host when using precompiled drivers"，说明 precompiled 模式下 `/lib/modules` 有从宿主挂载的行为，与默认编译模式不同——细节未深挖。
2. **`nvidia.com/gpu-driver-upgrade-enabled` 的类型**：任务称其为 node label；operator 源码 `state_manager.go:88` 是 **annotation** key，节点 dump 里也出现在 `Annotations:`。不排除文档别处把它当 label 描述，但**我未查到**官方散文描述其语义。
3. **`nvidia.com/gpu-driver-upgrade-drain.skip` 的官方文档页面**：**未查到**任何 NVIDIA docs 页面描述它；依据是源码常量 `UpgradeSkipDrainLabelSelector`（upgrade_controller.go:72）与 issue #2570 正文。其语义（作用于 pod 而非 node）来自代码与第三方文章，非官方散文。
4. **卸载后保留的 node label 清单**：**未查到**（uninstall.html 完全未提 label）。C6 是第三方文档。
5. **卸载后 containerd 配置 / CDI specs 是否残留**：**未查到**。25.10.0 release note 提到 "The GPU Operator now configures containerd and cri-o to use drop-in files for container runtime config overrides by default"，说明确实写 drop-in 文件，但**未查到**卸载是否回收它们。
6. **validator 四个 init container 的官方完整清单**：**未查到**单一权威页面列出。`toolkit-validation`/`plugin-validation`/`cuda-validation` 名称分别来自 GitHub issue 与 NVIDIA 论坛，非 docs 页面。
7. **24.6.0 / 24.9.0 的 "Added support for Kubernetes vX.Y" 行**：**未查到**。
8. **26.3.0 / 26.7.0 主版本首发的 k8s 引入行**：**未查到**（表格值可靠，但无对应"Added support"句）。
9. **`k8s-driver-manager` 的 `isHostDriver` 行为**属 issue 正文（作者非 NVIDIA 员工，author_association=NONE），但引用了具体文件行号、版本 `v0.10.0`，且与 NVIDIA 维护者 #2150/#381 的表述一致。算强证据但非官方文档。
10. **Cozystack C6 的 `rescheduleGPUOperatorComponents` 只还原 operand label 一说**：单一第三方来源（该文档作者同时是 #191 提交者），我**未**独立核验 `k8s-driver-manager` 源码中该函数。
11. **`latest` 页面对应的具体 patch**：getting-started 显示 "The current patch release of this version of the NVIDIA GPU Operator is `v26.7.2`"，因此 `latest` = 26.7.x。任务假设的 "26.7.x" 与此一致。
