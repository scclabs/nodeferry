# nodeferry 兼容性调研：以 kubespray v2.32.0 为唯一基线

调研时间：2026-10（以检索到的内容为准）
基线：`kubernetes-sigs/kubespray` tag **v2.32.0**（commit date 2026-09-22T04:26:09Z，release published 2026-09-22T04:37:06Z）
来源：<https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0>、
<https://api.github.com/repos/kubernetes-sigs/kubespray/commits/v2.32.0>

标注约定：**【事实】**＝可直接在来源中查证；**【推断】**＝基于事实的工程判断；**⚠️**＝与任务描述中的假设不一致，需要修正。

> 方法说明：除 Web 检索外，本文对 kubespray v2.32.0 的结论均来自该 tag 的源码压缩包
> （`https://github.com/kubernetes-sigs/kubespray/archive/refs/tags/v2.32.0.tar.gz`）本地 grep，
> 因此行号/变量名可复核。上游 K8s 结论来自 `kubernetes/kubernetes` 对应 `release-1.3x` 分支与
> `kubernetes/website` 官方文档 markdown 原文。

---

## 0. 先修正 4 个前提假设（重要）

| # | 任务中的假设 | 查证结果 | 证据 |
|---|---|---|---|
| 1 | 默认 CNI 是 Cilium | ⚠️ **错**。默认是 **calico**；Cilium 1.20.2 只是可选项 | `roles/kubespray_defaults/defaults/main/main.yml:216` → `kube_network_plugin: calico` |
| 2 | Cilium `k8sServiceHost` 默认 `127.0.0.1` | ⚠️ **错**。默认是字符串 **`localhost`** | `roles/network_plugin/cilium/templates/values.yaml.j2:10` → `k8sServiceHost: "{{ kube_apiserver_global_endpoint \| urlsplit('hostname') }}"`；`main.yml:665` 该变量为 `https://localhost:6443` |
| 3 | `kube_proxy_mode` 讨论 iptables/nftables/ipvs 三选一 | 默认是 **ipvs**（不是 iptables） | `main.yml:33-34` → 注释 `One of ['ipvs','iptables','nftables']`，值 `kube_proxy_mode: ipvs` |
| 4 | 需要在 1.28–1.35 之间都能 join | v2.32.0 只钉 **1.34/1.35/1.36** 三个 minor | `roles/kubespray_defaults/vars/main/checksums.yml` 中 `kubelet_checksums.amd64` 的 key 集合 = 1.34.0…1.36.4 |

---

## 1. v2.32.0 的组件版本清单

### 1.1 Kubernetes 版本

| 项 | 值 | 来源变量 | URL |
|---|---|---|---|
| 默认 `kube_version` | **1.36.4** | `kube_version: "{{ (kubelet_checksums['amd64'] \| dict2items)[0].key }}"` | `roles/kubespray_defaults/defaults/main/main.yml:28` |
| 最低支持 `kube_version_min_required` | **1.34.0** | `(kubelet_checksums['amd64'] \| dict2items)[-1].key` | 同上 `:31` |
| 可选版本清单 | 1.34.0–1.34.11、1.35.0–1.35.8、1.36.0–1.36.4 | `kubelet_checksums` / `kubectl_checksums` / `kubeadm_checksums` 三份 checksum 表 | `roles/kubespray_defaults/vars/main/checksums.yml` |
| 版本下限断言 | 低于 1.34.0 直接报错 | `kube_version is version(kube_version_min_required, '>=')` + msg "The current release of Kubespray only support newer version of Kubernetes than …" | `roles/validate_inventory/tasks/main.yml:48-49` |
| release notes 表述 | "Kubernetes 1.36 is the default minor version" | — | <https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0> |

**【事实】** v2.32.0 的 k8s 支持面 = **1.34 / 1.35 / 1.36**，默认 1.36.4。**1.33 及以下不在该版本的测试或 checksum 范围内。**

### 1.2 运行时 / 工具链版本

| 组件 | 默认值 | 解析方式（变量） | 来源文件 |
|---|---|---|---|
| containerd | **2.3.5** | `containerd_version` = `containerd_archive_checksums['amd64']` 首个 key（表内 1.7.0–2.3.5） | `roles/kubespray_defaults/defaults/main/download.yml:82` |
| runc | **1.4.3** | `runc_version` = `runc_checksums['amd64']` 首个 key（表内 1.1.8–1.4.3） | 同上 `:78` |
| crictl | **1.36.0** | `(crictl_checksums['amd64'].keys() \| select('version', kube_major_next_version, '<'))[0]`，即"小于 1.37 的最新 crictl" | 同上 `:132` |
| CNI plugins | **1.9.1** | `cni_version` = `cni_binary_checksums['amd64']` 首个 key（表内 1.6.0–1.9.1） | 同上 `:116` |
| etcd（k8s 1.36 / 1.35） | **3.6.14** | `etcd_supported_versions['1.36'/'1.35']` = `<3.7` 的最新 | `roles/kubespray_defaults/vars/main/main.yml:15-16` |
| etcd（k8s 1.34） | **3.5.33** | `etcd_supported_versions['1.34']` = `<3.6` 的最新 | 同上 `:17` |
| 默认 CNI：Calico | **3.31.7** | `calico_version` = `calicoctl_binary_checksums['amd64']` 首个 key | `download.yml:105` |
| 可选 Cilium | **1.20.2**（硬编码） | `cilium_version: "1.20.2"` | `download.yml:118` |
| cilium-cli | **0.20.0** | `cilium_cli_version` | `download.yml:119` |
| Helm | **3.22.0** | `helm_version` = `helm_archive_checksums` 首个 key | `download.yml:126` |
| CRI-O | 1.36.5（experimental） | `crio_version` | `download.yml:133`、README |
| Gateway API CRDs | 1.6.2 | release notes | 同上 release notes |

### 1.3 kube-proxy 模式

| 项 | 值 | 来源 |
|---|---|---|
| 默认模式 | **ipvs** | `main.yml:34` `kube_proxy_mode: ipvs` |
| 合法取值 | `iptables` / `ipvs` / `nftables` | `roles/validate_inventory/tasks/main.yml:170` |
| nftables 启用条件 | ① `kube_proxy_mode == 'nftables'` ② **内核 ≥ 5.13** ③ `kube_proxy_remove == false` ④ 安装 `nftables` 包 + `modprobe nf_tables` | `roles/kubernetes/preinstall/tasks/0040-verify-settings.yml:91-95`、`roles/kubernetes/node/tasks/main.yml:140-148`、`roles/system_packages/vars/main.yml:83` |
| nftables 下限内核断言原文 | `ansible_facts['kernel'].split('-')[0] is version('5.13', '>=')` | 同上 |
| ipvs 相关前置 | ipvs 内核模块 + `ipvsadm`；`kube_proxy_strict_arp` 影响 MetalLB/kube-vip | `roles/system_packages/vars/main.yml:53,67`、`main.yml:118,134` |
| 写入 kube-proxy 配置 | `mode: {{ kube_proxy_mode }}`（KubeProxyConfiguration） | `roles/kubernetes/control-plane/templates/kubeadm-config.v1beta4.yaml.j2:556` |

> 备注：在 v2.32.0 源码里 `nftables` 只出现在 `docs/ansible/vars.md:28` 一行文档和上述断言/任务中，**没有任何 nftables 的 CI 测试用例**（`tests/files/*` 只有 calico/cilium/kube-ovn/crio/docker 组合）。**【推断】** nftables 在 v2.32.0 属于"代码支持但未被 CI 覆盖"的路径。

### 1.4 OS 与内核支持矩阵

| 来源 | 内容 |
|---|---|
| `README.md:89-102` | Flatcar；**Debian** Bookworm、Trixie；**Ubuntu** 22.04 / 24.04 / 26.04；openSUSE Leap 16.x / Tumbleweed / MicroOS（**仅 containerd**）；**Rocky Linux** 9、10（10 为 experimental）；Kylin V10（exp）；Amazon Linux 2（exp）；UOS（exp）；openEuler（exp） |
| release notes（Urgent Upgrade Notes） | 新增 Ubuntu 26.04、openSUSE Leap 16.0、openSUSE MicroOS；**Debian 11 (Bullseye) 不再支持**；Debian 13 不支持 Docker（仅 containerd） |
| `docs/operations/kernel-requirements.md` | "For Kubernetes >=1.32.0, the recommended kernel LTS from the 4.x series is 4.19. Any 5.x or 6.x versions are also supported. For cgroups v2 support, the minimum version is 4.15 and the recommended version is 5.8+." 附 kernel matrix（RHEL9 5.14 / Ubuntu22.04 5.15 / Ubuntu24.04 6.6 / Debian12 6.1 / openSUSE Leap 16.0 6.12 …） |
| Cilium 内核下限 | 内核 ≥ **4.9.17**（`is version('4.9.17','>=')`）`0040-verify-settings.yml` |
| nftables 内核下限 | ≥ **5.13**（同上） |

⚠️ **文档不一致（不确定项）**：`docs/operations/kernel-requirements.md` 的 matrix 仍列 **Debian 11**，而 release notes 明确说 Debian 11 在 v2.32.0 不再支持。以 release notes 为准。

### 1.5 cgroup 与 swap

| 项 | 默认 | 来源 |
|---|---|---|
| cgroup v1 直接失败 | `kubelet_fail_cgroup_v1: true`（注释："Kubernetes 1.35+: fail on cgroup v1 by default"）；仅在 `kube_version >= 1.35.0` 时写入 kubelet 配置 | `main.yml:20-21`、`kubelet-config.v1beta1.yaml.j2:18-20` |
| 写入位置 | 同时写 kubelet 配置 `failCgroupV1` 与 kubeadm 配置 `failCgroupV1` | 同上、`kubeadm-config.v1beta4.yaml.j2:583` |
| swap | `kubelet_fail_swap_on: true`；preinstall 阶段执行：从 `/etc/fstab` 移除 swap、**mask `swap.target`**、`swapoff -a` | `main.yml:23-25`、`roles/kubernetes/preinstall/tasks/0010-swapoff.yml`、`preinstall/tasks/main.yml:2-7` |
| 若关闭 failSwapOn | 才写入 `memorySwap.swapBehavior: {{ kubelet_swap_behavior }}`（默认 `LimitedSwap`） | `kubelet-config.v1beta1.yaml.j2` 末尾 |
| containerd cgroup driver | `containerd_use_systemd_cgroup: true` → runc `SystemdCgroup = true` | `main.yml:429`、`roles/container-engine/containerd/defaults/main.yml:15-21` |

**【事实】** v2.32.0 默认 **要求 cgroup v2 且关闭 swap**。

---

## 2. v2.32.0 的节点侧约定（逐条可核对）

| # | 核对项 | 默认值 / 结论 | 变量名 | 来源 |
|---|---|---|---|---|
| 1 | `kube_cert_dir` | **`/etc/kubernetes/ssl`** ✅ | `kube_cert_dir: "{{ kube_config_dir }}/ssl"` | `roles/kubespray_defaults/defaults/main/main.yml:190` |
| 2 | `/etc/kubernetes/pki` 是否为软链 | **是**。`kube_cert_compat_dir: "/etc/kubernetes/pki"`，当 `kube_cert_dir != kube_cert_compat_dir` 时创建/指向它 | `kube_cert_compat_dir` | `main.yml:193`、`roles/kubernetes/preinstall/tasks/0050-create_directories.yml:48-66` | 
| 3 | kubelet 是否读 `/etc/kubernetes/kubelet-config.yaml` | **是**（`--config={{ kube_config_dir }}/kubelet-config.yaml`） | `kube_config_dir=/etc/kubernetes` | `kubelet.env.v1beta1.j2:11`、`roles/kubernetes/node/tasks/kubelet.yml:24` |
| 4 | kubelet 是否读 `/etc/kubernetes/kubelet.env` | **是**（systemd `EnvironmentFile=-{{ kube_config_dir }}/kubelet.env`） | — | `roles/kubernetes/node/templates/kubelet.service.j2:17`、`tasks/kubelet.yml:11-12` |
| 5 | 还读哪些身份文件 | `--kubeconfig=/etc/kubernetes/kubelet.conf`、`--bootstrap-kubeconfig=/etc/kubernetes/bootstrap-kubelet.conf` | — | `kubelet.env.v1beta1.j2:9-10` |
| 6 | 二进制目录 | **`/usr/local/bin`** ✅ | `bin_dir: /usr/local/bin` | `main.yml:111` |
| 7 | worker 的 `kubelet.conf` 中 `server` | **`https://localhost:6443`** ✅（默认 localhost LB 场景） | 见下方说明 | `roles/kubernetes/kubeadm/tasks/main.yml:116-126` |
| 8 | 是否部署节点本地 nginx-proxy 静态 Pod | **是**（默认） | `loadbalancer_apiserver_localhost: "{{ loadbalancer_apiserver is not defined }}"`（默认真）、`loadbalancer_apiserver_type: "nginx"` | `main.yml:657-658`、`roles/kubernetes/node/tasks/main.yml:27-34` |
| 9 | nginx-proxy 静态 Pod 路径 | `/etc/kubernetes/manifests/nginx-proxy.yml` | `kube_manifest_dir` | `nginx-proxy.yml` 任务 `dest: "{{ kube_manifest_dir }}/nginx-proxy.yml"` |
| 10 | nginx 配置文件与 upstream | `/etc/nginx/nginx.conf`，`upstream kube_apiserver { server <每个控制面 main_access_ip>:6443; }`，`listen 127.0.0.1:6443` | `nginx_config_dir: "/etc/nginx"` | `roles/kubernetes/node/templates/loadbalancer/nginx.conf.j2:11-31` |
| 11 | Cilium `k8sServiceHost` 默认 | **`localhost`**（不是 `127.0.0.1`）⚠️，且**仅在选用 Cilium 时**才存在 | `kube_apiserver_global_endpoint` → `https://localhost:6443` | `values.yaml.j2:10`、`main.yml:661-668` |
| 12 | `protectKernelDefaults` | **true** | `kubelet_protect_kernel_defaults: true` | `main.yml:616` |
| 13 | `failSwapOn` | **true** | `kubelet_fail_swap_on: true` | `main.yml:24` |
| 14 | `failCgroupV1` | **true**（k8s ≥ 1.35 才写入） | `kubelet_fail_cgroup_v1: true` | `main.yml:21` |
| 15 | `cgroupDriver` | **`systemd`**（模板 fallback；实际由 kubelet 从 CRI `RuntimeConfig` 自动探测后覆盖） | 模板 `{{ kubelet_cgroup_driver \| default('systemd') }}`，事实由 `roles/kubernetes/node/tasks/facts.yml:31-40` 探测 | `kubelet-config.v1beta1.yaml.j2:26`、`facts.yml` |
| 16 | `serverTLSBootstrap` | **false** | `kubelet_rotate_server_certificates: false` | `main.yml:613` |
| 17 | `rotateCertificates` | **true** | `kubelet_rotate_certificates: true` | `main.yml:611` |
| 18 | `authentication.x509.clientCAFile` | **`/etc/kubernetes/ssl/ca.crt`** | — | `kubelet-config.v1beta1.yaml.j2:10-11` |
| 19 | `authorization.mode` | **Webhook** | `kubelet_authorization_mode_webhook: true` | `main.yml:607` |
| 20 | `staticPodPath` | `/etc/kubernetes/manifests` | `kube_manifest_dir` | `main.yml:183` |
| 21 | CRI socket | **`unix:///var/run/containerd/containerd.sock`** | `cri_socket` | `main.yml:372-376` |
| 22 | 容器运行时 | `container_manager: containerd` | 同上 `:343` | |
| 23 | kubeadm 配置文件 API 版本 | **`kubeadm.k8s.io/v1beta4`**（kubespray 2.32 写的就是 v1beta4） | `roles/kubernetes/kubeadm/templates/kubeadm-client.conf.j2:2`、`control-plane/templates/kubeadm-config.v1beta4.yaml.j2` | |
| 24 | kubespray 自己的 join 命令 | `kubeadm join --config /etc/kubernetes/kubeadm-client.conf --ignore-preflight-errors=DirAvailable--etc-kubernetes-manifests,<kubeadm_ignore_preflight_errors> --skip-phases=...`，且带 `timeout -k` | `kubeadm_ignore_preflight_errors: []` 默认空 | `kubeadm/tasks/main.yml:85-103`、`roles/kubernetes/kubeadm_common/defaults/main.yml:23` |
| 25 | join 的 discovery | `kubeadm_use_file_discovery: "{{ remove_anonymous_access }}"`；否则 bootstrapToken，`apiServerEndpoint = kubeadm_discovery_address`，无 `ca_cert_content` 时 `unsafeSkipCAVerification: true`；`timeouts.discovery: 60s`；`caCertPath: {{ kube_cert_dir }}/ca.crt` | `kubeadm_use_file_discovery` | `roles/kubernetes/kubeadm/defaults/main.yml:4,8`、`tasks/main.yml:2-10` | 

### 2.1 关于 #7（`kubelet.conf` 的 `server`）的完整链路【事实】

1. `kube_apiserver_endpoint` 默认解析为 `https://localhost:6443`（`main.yml:669-678`，因 `loadbalancer_apiserver_localhost` 为真）。
2. `kubeadm_discovery_address` 因为 endpoint 含 `localhost`，被改写成 `first_kube_control_plane_address:6443`（即某个控制面真实 IP），用于 join 的 `discovery.bootstrapToken.apiServerEndpoint`（`kubeadm/tasks/main.yml:2-10`）。
3. join 成功后有一个 `lineinfile` 任务把 `{{ kube_config_dir }}/kubelet.conf` 中的 `server:` 行**改写为 `kube_apiserver_endpoint`**，条件是：非控制面节点、未定义 `kubeadm_config_api_fqdn`、且 discovery 地址 ≠ endpoint（默认满足）（`kubeadm/tasks/main.yml:116-126`）。
4. 结论：**worker 节点 `/etc/kubernetes/kubelet.conf` 的 `server` 最终是 `https://localhost:6443`**，即走本机 nginx-proxy。这也意味着 **nginx-proxy 的 upstream 必须覆盖目标集群全部控制面**，否则节点会 NotReady。

---

## 3. 沿用原问题的上游事实（保留为背景，但作用域限定在 1.34–1.36）

### 3.1 kubelet ↔ kube-apiserver 的 version skew 官方规则

| 组件 | 规则 | 来源 |
|---|---|---|
| kube-apiserver（HA） | 最新与最旧实例之间最多差 1 个 minor | <https://kubernetes.io/releases/version-skew-policy/> |
| **kubelet** | **不得比 kube-apiserver 新**；最多可落后 **3 个 minor**（<1.25 只能落后 2 个） | 同上 |
| kube-proxy | 不得比 apiserver 新，最多落后 3 个 minor；相对同节点 kubelet 可±3 minor | 同上 |
| kube-controller-manager / scheduler / cloud-controller-manager | 不得比 apiserver 新；期望同 minor，可落后 1 个 | 同上 |
| kubectl | 相对 apiserver 可 **新 1 个或旧 1 个** minor | 同上 |

kubeadm 自身的 skew（官方明文，进入本工具关键路径）：

| 规则 | 原文 | 来源 |
|---|---|---|
| kubeadm vs Kubernetes 版本 | "kubeadm can be used with Kubernetes components that are the same version as kubeadm **or one version older**" | <https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/create-cluster-kubeadm/#version-skew-policy> |
| kubeadm vs kubelet | "kubeadm can be used with a kubelet version that is the same version as kubeadm **or three versions older**" | 同上 |
| 代码级强制 | `KubernetesVersionCheck`：若集群 Kubernetes 版本 ≥ kubeadm 的 `major.(minor+1).0-0` 则**报错**（即 kubeadm **不能比目标集群旧**） | `kubernetes/cmd/kubeadm/app/preflight/checks.go`（release-1.36）|
| 代码级强制 | `KubeletVersionCheck`：kubelet 版本必须 ≥ `MinimumKubeletVersion`（= 当前 minor − 3），且 **kubelet 不得高于控制面版本** | 同上；`constants.go:492-493` |
| 常量 | `MinimumControlPlaneVersion = getSkewedKubernetesVersion(-1)`；`MinimumKubeletVersion = getSkewedKubernetesVersion(-3)` | `cmd/kubeadm/app/constants/constants.go:490-493` |

**【推断】对本工具最硬的一条**：nodeferry 在目标集群执行 `kubeadm join` 时，**节点上现存的 kubeadm 二进制不得比目标集群版本旧**。若目标集群 1.36 而节点上还是 kubeadm 1.34，`KubernetesVersion` preflight 会直接失败。反之节点 kubeadm 比目标集群新 1 个 minor 是允许的（官方文档话术），但受 "kubeadm can be used with … one version older" 约束，**新 2 个 minor 属于未定义行为**，虽然该代码检查不会拦住（它只拦"集群比 kubeadm 新"）。

### 3.2 kubeadm JoinConfiguration 的 API 版本演进

> **对本项目不适用（已核对仓库现状）**：nodeferry 执行 `kubeadm join` 用的是 CLI flag（`nodeferry-node-join.sh` 的 `cmd_join`：`kubeadm join $JOIN_URL --token … --cri-socket … --ignore-preflight-errors=… --v=5`），**全仓库没有 JoinConfiguration 的写入方**。下面两张表只对 kubespray 自己生成的 `kubeadm-client.conf` 有意义，保留为背景。

| API 版本 | 引入 | 弃用 | 移除 | 证据 |
|---|---|---|---|---|
| `kubeadm.k8s.io/v1beta1` | ≤1.14 | 1.15（可 migrate 到 v1beta2） | **1.22** | `v1beta4/doc.go` "Migration from old kubeadm config versions" |
| `v1beta2` | 1.15 | 1.22 | **1.27**（"kubeadm v1.27.x and newer no longer support v1beta2 and older APIs"；CHANGELOG-1.27: "Kubeadm: removed the deprecated v1beta2 API"） | 同上 + `CHANGELOG/CHANGELOG-1.27.md` |
| `v1beta3` | **1.22**（"remove the deprecated kubeadm API v1beta1. Introduce a new kubeadm API v1beta3"） | **1.31**（"v1beta3 is now marked as deprecated but will continue to be supported until version 1.34 or later"） | **1.37**（"Removed the v1beta3 API which was deprecated since v1.31"，PR #136016） | `CHANGELOG-1.22.md`、`CHANGELOG-1.31.md`（PR #125029）、`CHANGELOG-1.37.md` |
| `v1beta4` | **1.28** 加入 boilerplate，**1.31** 才 "enabled"（成为默认/首选） | 未弃用 | — | `git log` of `cmd/kubeadm/app/apis/kubeadm/v1beta4/types.go`（"kubeadm: add v1beta4 API boilerplate / Create v1beta4 by copying v1beta3"，2023-06）；`CHANGELOG-1.31.md`："Kubeadm: enabled the v1beta4 API … v1beta3 is now marked as deprecated" |

**scheme 注册的硬证据**（`cmd/kubeadm/app/apis/kubeadm/scheme/scheme.go` 各 release 分支实测）：

| 分支 | 注册的 kubeadm API | 版本优先级 |
|---|---|---|
| release-1.26 | v1beta2, v1beta3 | v1beta3 |
| release-1.27 | v1beta3 | v1beta3 |
| release-1.28–1.30 | v1beta3, v1beta4 | **v1beta3** |
| release-1.31–1.36 | v1beta3, v1beta4 | **v1beta4** |
| release-1.37 | **仅 v1beta4（+ 占位 v1）** | v1beta4 |

> 注意：v1beta4 的 Go 包在 1.28 分支已存在并可被 scheme 解码，但 1.28–1.30 的版本优先级仍是 v1beta3，官方"enabled"时间是 1.31。**【推断】** 在 1.28–1.30 上使用 v1beta4 属于"能解析但非官方承诺"。

**join 场景的差异点**：

| 维度 | v1beta2（≤1.26） | v1beta3（1.22–1.36） | v1beta4（1.28+，1.31 起默认） |
|---|---|---|---|
| discovery 字段 | `discovery.bootstrapToken{apiServerEndpoint,token,caCertHashes,unsafeSkipCAVerification}`、`discovery.file.kubeConfigPath`、`discovery.tlsBootstrapToken`、`discovery.timeout` | 同左 | 同左，但 **`discovery.timeout` 被 `timeouts.discovery` 取代**（1.31 起） |
| `tlsBootstrapToken` | 有 | 有 | 有 |
| `caCertPath` | —  | 有 | 有 |
| `nodeRegistration.criSocket` | string（历史文档示例为 `/var/run/dockershim.sock` 无 scheme） | string | string；**当前校验强制 URL scheme，只接受 `unix`**（`ValidateSocketPath`：`u.Scheme != "unix"` 即报错） |
| `nodeRegistration.kubeletExtraArgs` | `map[string]string` | `map[string]string` | **改为 `[]Arg{name,value}`（支持重复）** |
| `skipPhases` | 无（1.22 才加入） | 有 | 有 |
| `patches.directory` | 无 | 有 | 有 |
| `imagePullPolicy` | 无 | 有 | 有 |
| `imagePullSerial` | 无 | 无 | 有（1.31） |
| `dryRun` | 无 | 无 | 有（1.31） |
| `timeouts.*` | 无 | 无 | 有（1.31，含 `discovery` 默认 5m、`tlsBootstrap` 默认 5m、`kubeletHealthCheck` 4m） |
| `--cri-socket` flag | 有 | 有 | 有（"Path to the CRI socket to connect. If empty kubeadm will try to auto-detect this value"） |

来源：<https://kubernetes.io/docs/reference/config-api/kubeadm-config.v1beta3/>、
<https://kubernetes.io/docs/reference/config-api/kubeadm-config.v1beta4/>、
`cmd/kubeadm/app/apis/kubeadm/v1beta{3,4}/doc.go`、
`cmd/kubeadm/app/apis/kubeadm/validation/validation.go:693-711`（release-1.36）、
`docs/reference/setup-tools/kubeadm/generated/kubeadm_join/_index.md`。

**【推断】"1.28–1.35 都能 join"的写法**（若将来要放宽范围）：
- 只用 `v1beta3`：1.28–1.36 可用，**1.37+ 直接解析失败**。字段必须用 v1beta3 语义（`kubeletExtraArgs` 是 map、`discovery.timeout`）。
- 只用 `v1beta4`：1.31–1.37 稳；1.28–1.30 优先级仍是 v1beta3（可解析但非承诺）。
- 最不脆的做法：**按目标集群 minor 动态选择 API 版本**（≥1.31 用 v1beta4，1.28–1.30 用 v1beta3），并且两份模板都只使用**跨版本交集字段**（`discovery.bootstrapToken.*`、`discovery.tlsBootstrapToken`、`nodeRegistration.{name,criSocket}`、`caCertPath`），避免 `kubeletExtraArgs` 这种表示法变更的字段。
- **在"只支持 kubespray v2.32.0"的前提下，这个纠结基本消失**：目标集群恒为 1.34–1.36 ⇒ **统一写 `kubeadm.k8s.io/v1beta4`**，与 kubespray 自己生成的 `kubeadm-client.conf` 完全一致。

### 3.3 TLS bootstrapping 与"直接放置证书"的冲突

**官方机制**【事实】（<https://kubernetes.io/docs/reference/access-authn-authz/kubelet-tls-bootstrapping/>、`/docs/reference/setup-tools/kubeadm/implementation-details/`）：

1. kubelet 启动 → 若 `--kubeconfig` 指向的文件**不存在**，才使用 `--bootstrap-kubeconfig`（kubeadm 场景 `/etc/kubernetes/bootstrap-kubelet.conf`）。
2. kubelet 以 bootstrap token 认证，user = `system:bootstrap:<token id>`，group = `system:bootstrappers`（kubeadm 的 token 额外给 `system:bootstrappers:kubeadm:default-node-token`）。
3. 提交 CSR（signerName `kubernetes.io/kube-apiserver-client-kubelet`），由 `csrapproving` controller 自动批准（kubespray/kubeadm 建立的 ClusterRoleBinding：`kubeadm:kubelet-bootstrap` → `system:node-bootstrapper`；`kubeadm:node-autoapprove-bootstrap` → `...:nodeclient`；轮换用 `kubeadm:node-autoapprove-certificate-rotation` → `...:selfnodeclient`）。
4. **kubelet 自己写 `/etc/kubernetes/kubelet.conf`**：`clusters.default-cluster.server` = 引导用的 server，`users.default-auth.client-certificate` = `client-key` = **`store.CurrentPath()`（即 `/var/lib/kubelet/pki/kubelet-client-current.pem` 符号链接）**，`current-context: default-context`。证书目录由 `--cert-dir` 决定，默认 `/var/lib/kubelet/pki`。
   - 来源：`pkg/kubelet/certificate/bootstrap/bootstrap.go:179-208`（release-1.36）、`cmd/kubelet/app/options/options.go:140`。
5. kubeadm join 完成后**删除** `bootstrap-kubelet.conf`。

**证书有效期**【事实】：
- kube-controller-manager `--cluster-signing-duration` 默认 **`8760h0m0s`（1 年）**；单个 CSR 可用 `spec.expirationSeconds` 请求更短。来源：<https://kubernetes.io/docs/reference/command-line-tools-reference/kube-controller-manager/>。
- kubeadm 自己签发（非 bootstrap）的非 CA 证书默认 **1 年**，CA **10 年**：`CertificateValidityPeriod = time.Hour*24*365`、`CACertificateValidityPeriod = 24*365*10`（`cmd/kubeadm/app/constants/constants.go:47-50`）；v1beta4 可用 `ClusterConfiguration.certificateValidityPeriod` / `caCertificateValidityPeriod` 调整。文档：<https://kubernetes.io/docs/tasks/administer-cluster/kubeadm/kubeadm-certs/>（"Client certificates generated by kubeadm expire after 1 year"）。
- 轮换触发点：证书剩余寿命的 **30%~10%** 区间内 kubelet 自动发起新 CSR（<https://kubernetes.io/docs/tasks/tls/certificate-rotation/>）。

**直接放置/复制证书会撞上什么**【事实 + 推断】：

| 冲突点 | 机制 | 依据 |
|---|---|---|
| 信任锚不同 | 客户端证书必须由**目标集群**的 `--client-ca-file` 信任。从集群 A 复制的证书在 B 里一律 401 | TLS bootstrapping 文档"certificate having been signed by a CA trusted by the kube-apiserver" |
| 会踩掉 TLS bootstrap | kubelet 只在 `--kubeconfig` 文件**不存在**时才 bootstrap。预先放好 `kubelet.conf` ⇒ 完全走不到 CSR 路径 | bootstrap.go:85 "Current kubeconfig file contents are still valid, no bootstrap necessary"；kubelet-integration 文档 |
| 与 `rotateCertificates: true` 冲突 | kubespray v2.32.0 默认 `kubelet_rotate_certificates: true`，kubelet 会在临近过期时用 `system:nodes` 身份重新申请证书，**并重写 `kubelet.conf`**（把 `client-certificate-data` 换成 `/var/lib/kubelet/pki/kubelet-client-current.pem`）。工具写死的证书/配置会被 kubelet 覆盖 | `main.yml:611`；kubelet-certs 文档明确 `kubelet.conf` 因"rotatable certificates under /var/lib/kubelet/pki"而不在 `check-expiration` 列表内 |
| 过期后无自动修复 | 直放证书若 1 年到期且轮换失败，节点直接失去身份；官方修复流程是 `kubeadm certs renew` + 修 `kubelet.conf` | <https://kubernetes.io/docs/tasks/administer-cluster/kubeadm/kubeadm-certs/#check-certificate-expiration>、troubleshooting "Kubelet client certificate rotation fails" |
| 身份语义 | 证书 CN 必须是 `system:node:<nodeName>`，O 必须含 `system:nodes`（kubeadm 的 spec：`ClientName: "system:node:" + cfg.NodeRegistration.Name`，`Organizations: [system:nodes]`） | `cmd/kubeadm/app/phases/kubeconfig/kubeconfig.go:449-517` |
| **kubeadm join 会因此报 preflight 错** | `FileAvailableCheck` 对 `/etc/kubernetes/kubelet.conf` 报错，名字为 `FileAvailable--etc-kubernetes-kubelet.conf` | `cmd/kubeadm/app/preflight/checks.go:300-315` |

**【推断】官方推荐做法**：让 kubelet 走标准 TLS bootstrap（kubeadm join 自带），或按 kubeadm 官方"自定义 kubelet 凭据"流程用 `kubeadm kubeconfig user --org system:nodes --client-name system:node:$NODE` 生成（**需要目标集群 `/etc/kubernetes/pki/ca.key`**），然后用 `--ignore-preflight-errors=FileAvailable--etc-kubernetes-kubelet.conf` 跳过冲突检查。见 <https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-join/#use-of-custom-kubelet-credentials-with-kubeadm-join>。

### 3.4 bootstrap token discovery

| 项 | 事实 | 来源 |
|---|---|---|
| 格式 | `[a-z0-9]{6}\.[a-z0-9]{16}`，形如 `abcdef.0123456789abcdef`；**1.18 起 stable** | <https://kubernetes.io/docs/reference/access-authn-authz/bootstrap-tokens/> |
| 存储 | `kube-system` 中 type=`bootstrap.kubernetes.io/token`、name=`bootstrap-token-<id>` 的 Secret | 同上 |
| 认证身份 | username `system:bootstrap:<token id>`，group `system:bootstrappers`（可用 `auth-extra-groups` 追加 `system:bootstrappers:*`） | 同上 |
| 有效期 | 由 Secret 的 `expiration` 字段（RFC3339 UTC）控制；**`kubeadm token create` 的 `--ttl` 默认 `24h0m0s`**，设为 `0` 永不过期（`kubeadm init` 生成的初始 token 同样是 24h） | <https://kubernetes.io/docs/reference/setup-tools/kubeadm/generated/kubeadm_token/kubeadm_token_create/>、implementation-details："The token has a limited validity, default 24 hours" |
| 过期行为 | 认证被拒；签名场景被忽略；`tokencleaner` controller 删除过期 token | bootstrap-tokens 文档 |
| `cluster-info` ConfigMap | `kube-public/cluster-info`：`kubeconfig` 成员（含 `certificate-authority-data`、`server`）+ JWS(HS256) 签名 `jws-kubeconfig-<token id>`，用 token secret 作为共享密钥；由 `bootstrapsigner` controller 签名，**未认证用户可读** | 同上 |
| discovery 三种模式 | ① token + CA pinning（默认，`--discovery-token-ca-cert-hash sha256:...`）② token 不 pinning（`--discovery-token-unsafe-skip-ca-verification`）③ file/HTTPS discovery（`--discovery-file`，kubeconfig 格式） | <https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-join/> |
| 近期变化 | v1beta4 把 `discovery.timeout` 换成 `timeouts.discovery`（默认 5m）；kubespray v2.32.0 自己用 `timeouts.discovery: 60s` | v1beta4 doc.go、`roles/kubernetes/kubeadm/defaults/main.yml:4` |
| 未认证访问的缓解开关 | `remove_anonymous_access` 会让 kubespray **改用 file discovery**（`kubeadm_use_file_discovery: "{{ remove_anonymous_access }}"`） | `roles/kubernetes/kubeadm/defaults/main.yml:8` |

### 3.5 `--ignore-preflight-errors` 的错误名是否稳定接口

**【事实】**
- 错误名是**运行时由代码生成**的，不是版本化 API：`FileAvailableCheck.Name()` → `fmt.Sprintf("FileAvailable-%s", strings.Replace(path, "/", "-", -1))`，`DirAvailableCheck` 同理，`FileExistingCheck` 同理；错名集合随 kubeadm 内部 check 的增删而变。来源：`cmd/kubeadm/app/preflight/checks.go:263-345`。
- `JoinConfiguration.nodeRegistration.ignorePreflightErrors` / flag 只接受**自由格式字符串列表**，文档只举例 `IsPrivilegedUser,Swap`、`all`，未承诺错误名的兼容性。来源：<https://kubernetes.io/docs/reference/config-api/kubeadm-config.v1beta4/>、`kubeadm join --help`。
- kubeadm 官方文档对 preflight 的稳定性表述仅限于命令本身："The user can skip specific preflight checks or all of them with the `--ignore-preflight-errors` option."（implementation-details）。

**【推断】** `/etc/kubernetes/kubelet.conf` 这种**路径派生的名字**（`FileAvailable--etc-kubernetes-kubelet.conf`，注意是两个连字符）在实践中稳定，因为它只依赖被检查的文件路径；但**没有任何上游兼容性承诺**。工具应：① 优先用 `all` 或按路径动态拼名；② 把名字集中成常量并随 k8s minor 做回归测试；③ 不要依赖"某个名字永远存在"。

### 3.6 CRI / 容器运行时

| 项 | 事实 | 来源 |
|---|---|---|
| CRI API 版本要求 | "Kubernetes starting v1.26 **only works** with v1 of the CRI API. If a container runtime does not support the v1 API, the kubelet will not register as a node." | <https://kubernetes.io/docs/setup/production-environment/container-runtimes/> |
| dockershim 移除 | v1.24 起 kubelet 内置 dockershim 被移除（1.20 宣布弃用）；v1.24.0 released 2022-05-03 | container-runtimes 文档、`commits/v1.24.0` |
| CRI socket 默认路径 | containerd：`/run/containerd/containerd.sock`（Windows `npipe://./pipe/containerd-containerd`）；CRI-O：`/var/run/crio/crio.sock`；cri-dockerd：`/run/cri-dockerd.sock` | container-runtimes 文档 |
| kubeadm 侧 | `ValidateSocketPath` 要求 `url.Parse` 成功且 scheme == `unix`（无 scheme 的旧式 `/var/run/dockershim.sock` 会被判非法） | `cmd/kubeadm/app/apis/kubeadm/validation/validation.go:693-711`（release-1.36） |
| kubeadm 自动探测 | 已知 socket 列表 = containerd / CRI-O / docker（cri-dockerd）；**探测到 >1 或 0 个时报错**，必须显式 `criSocket` | `cmd/kubeadm/app/util/runtime/runtime.go:38-42,262-288` |
| cgroup driver 自动探测 | `KubeletCgroupDriverFromCRI`：alpha 1.28（默认 false）→ beta **1.31**（默认 true）→ stable **1.34**。需要运行时支持 `RuntimeConfig` CRI 调用：**containerd ≥ 2.0.0**、**CRI-O ≥ 1.28.0**。不支持的运行时，kubelet 回落到 `cgroupDriver` 配置。 | <https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/KubeletCgroupDriverFromCRI/> |
| 回落移除时间 | 该 feature gate 页写"kubelet 将在 **1.36** 停止回落"；container-runtimes 页写"**In Kubernetes 1.38**, this fallback behavior will be dropped, and older versions of containerd will fail with newer kubelets"（后者原文为 "containerd 1.y and below"，疑似文档占位符未替换） | 同上 + container-runtimes 文档 |
| kubespray v2.32.0 的口径 | containerd **2.3.5**（≥2.0.0 ⇒ 支持 `RuntimeConfig`）；`containerd_use_systemd_cgroup: true`；`cri_socket: unix:///var/run/containerd/containerd.sock` | 见第 1、2 节 |

⚠️ **不确定**：`RuntimeConfig` 回落"在 1.36 还是 1.38 移除"两处官方文档口径不一致（feature-gate 页 vs container-runtimes 页）。以实际 1.36 kubelet 行为为准需实测。

---

## 4. 结论与建议

### 4.1 对外声明支持的 k8s minor

**【推断】首发声明：只支持 `1.34` / `1.35` / `1.36`，且默认/首要测试目标是 `1.36.4`。**

理由（全部落在查证事实之上）：
1. kubespray v2.32.0 的 checksum 表只覆盖 1.34.0–1.36.4，并有 `kube_version is version(kube_version_min_required,'>=')` 断言（min=1.34.0）。**超出这个区间的集群不可能是 v2.32.0 的产物**，因此不在"唯一基线"的语义内。
2. 这三个 minor 全部支持 `kubeadm.k8s.io/v1beta4`，与 kubespray 自身生成的 `kubeadm-client.conf` 一致，不需要双模板。
3. 1.37 已移除 v1beta3、加入占位 v1 API；kubespray v2.32.0 也不支持 1.37。**明确拒绝**目标集群 ≥1.37。
4. `failCgroupV1` 只在 ≥1.35 写入，但 1.34 节点仍受 `kubelet_fail_cgroup_v1` 语义影响（变量存在于所有版本，仅 1.35+ 落盘）。**【推断】** 1.34 与 1.35 之间的差异主要在 cgroup v1 的失败行为，可在 runbook 里注明。

### 4.2 必须与目标集群核对一致的项（不一致就应该拒绝或告警）

| 必须一致 | 期望值（v2.32.0） | 不一致的后果 |
|---|---|---|
| kubelet / kubeadm 二进制 minor | 与目标集群同 minor（或 kubeadm 新 1 个 minor 以内、绝不更旧） | `KubernetesVersion` / `KubeletVersion` preflight 直接失败 |
| kubelet 二进制不得高于控制面 | 强约束 | preflight 报 "the kubelet version is higher than the control plane version" |
| containerd 版本 | **≥ 2.0.0**（v2.32.0 钉 2.3.5） | <2.0 不支持 `RuntimeConfig`，cgroupDriver 回落路径在后续版本会失败 |
| CRI socket | `unix:///var/run/containerd/containerd.sock` | kubeadm 探测到 0 个或多个 socket 会报错；格式必须是带 `unix://` 的 URL |
| CA 信任 | 目标集群 CA（`/etc/kubernetes/ssl/ca.crt`，`/etc/kubernetes/pki` 为软链） | 401 / 节点无法注册 |
| 控制面 endpoint | `https://localhost:6443`（worker 侧经 nginx-proxy） | 若节点上没有 nginx-proxy 或 upstream 不含目标控制面 IP ⇒ NotReady |
| cgroup 版本 | cgroup v2（`failCgroupV1: true`） | 节点 kubelet 启动失败 |
| swap | 已关闭（swap.target 被 mask） | `failSwapOn: true` ⇒ kubelet 启动失败 |
| kernel | ≥5.13（基线形态就是 nftables 模式，`docs/requirements.md` §A 列为硬门禁）；Cilium 自身需 ≥4.9.17 | preflight `SystemVerification` / 运行时异常 |
| CNI | 默认 calico（不是 Cilium） | 工具若硬编码 Cilium 假设会误判 |

### 4.3 应当**明确拒绝**的组合

1. 目标集群 k8s **< 1.34** 或 **≥ 1.37**（超出 v2.32.0 支持面）。
2. 目标集群 k8s 与节点上 `kubeadm` 二进制 minor 差 ≥2，或节点 kubeadm **旧于**目标集群。
3. 节点 kubelet **高于**目标控制面版本。
4. 目标集群 containerd **< 2.0.0**。
5. 节点为 **cgroup v1**，或 swap 处于开启状态（针对 1.35+）。
6. 目标集群未部署 nginx-proxy（或 `loadbalancer_apiserver_type != 'nginx'`），而工具依赖 localhost:6443 —— 除非工具同时改写 endpoint 为真实控制面 IP。
7. `kube_proxy_mode == 'nftables'` 且内核 < 5.13。

### 4.4 "能跑但不该承诺"

- k8s **1.34**（v2.32.0 名义支持，但 release notes 强调 1.36 为默认 minor，且 failCgroupV1 行为在 1.35 才落盘）。
- 节点上 crictl/crictl 版本与集群不齐（工具不依赖，但排查会误导）。
- 节点为 Cilium 集群时：`k8sServiceHost` 是 **`localhost`** 而非 `127.0.0.1`，如果工具按 `127.0.0.1` 做字符串匹配会静默不生效。
- nftables 模式：代码支持但 v2.32.0 无 CI 覆盖。

### 4.5 给 nodeferry 的具体工程建议【推断】

1. **不适用**：nodeferry 不生成 JoinConfiguration，join 走 CLI flag（见 §3.2 的现实核对）——「统一写 `kubeadm.k8s.io/v1beta4`」只对 kubespray 自己生成的 `kubeadm-client.conf` 有意义。
2. **优先让 kubelet 走标准 TLS bootstrap**：工具删掉/备份旧的 `/etc/kubernetes/kubelet.conf` 与 `bootstrap-kubelet.conf`，由 `kubeadm join` 生成新身份；这样自动继承 1 年有效期与 `rotateCertificates` 轮换。
3. 若必须**直放证书**：
   - 证书 CN 必须是 `system:node:<nodeName>`、O 含 `system:nodes`；
   - 必须由**目标集群 CA**签发（否则需 `ca.key`）；
   - 必须在 join 时加 `--ignore-preflight-errors=FileAvailable--etc-kubernetes-kubelet.conf`（注意双连字符）；
   - 必须预期 kubelet 在轮换时会**重写 `kubelet.conf`**，把 `client-certificate-data` 换成 `/var/lib/kubelet/pki/kubelet-client-current.pem`；工具不要把它当作稳定状态去回读。
4. **nginx upstream 改写点**：`/etc/nginx/nginx.conf` 的 `upstream kube_apiserver { server <ip>:6443; ... }`，逐个控制面 `main_access_ip`；改完需要让静态 Pod 重载（nginx 静态 Pod 挂载 `/etc/nginx`）。
5. **`server` 字段核对**：worker 的 `kubelet.conf` 期望 `https://localhost:6443`；若目标集群是外部 LB 场景，kubespray 会把它改成 `kube_apiserver_endpoint`（外部 LB 地址），工具必须跟随而不能假定 localhost。
6. **已实现**：脚本里的 `IGNORE_PREFLIGHT` 已硬编码这四项路径派生名，`TestIgnorePreflightErrorsAreLocked` 与 `TestIgnorePreflightErrorsArePathDerived` 锁住（`internal/move/script_invariants_test.go`）。

---

## 5. 不确定清单（不猜）

| # | 不确定项 | 现状 |
|---|---|---|
| 1 | `KubeletCgroupDriverFromCRI` 回落移除的具体版本 | feature-gate 页写 1.36，container-runtimes 页写 1.38；两处矛盾 |
| 2 | container-runtimes 页 "containerd 1.y and below" | 原文含未替换的占位符 `1.y`，无法确定具体版本号（但 feature-gate 页明确 `RuntimeConfig` 自 containerd **2.0.0** 起支持） |
| 3 | v1beta4 在 1.28–1.30 是否被官方"支持" | scheme 已注册但版本优先级为 v1beta3，官方 "enabled" 表述在 1.31。是否有 preflight/validation 拒绝，未逐版本验证 |
| 4 | `kubeadm.k8s.io/v1` 占位 API | CHANGELOG-1.37 称"placeholder v1 API，copy of v1beta4，flagged as experimental and cannot be used yet"，未来何时转正未知 |
| 5 | v2.32.0 对 k8s 1.34 的 `failCgroupV1` 实际行为 | 变量在模板中受 `kube_version >= 1.35.0` 保护，1.34 节点是否仍因其他路径失败未验证 |
| 6 | kubespray v2.32.0 是否对 cgroup v1 有硬断言 | 源码 grep 未发现 cgroup v1 的 assert（只有 `failCgroupV1` 写入），因此 cgroup v1 节点的行为取决于 kubelet 自身 |
| 7 | `docs/operations/kernel-requirements.md` 与 release notes 的 Debian 11 冲突 | 以 release notes 为准（Debian 11 已移除） |
| 8 | nftables 在 v2.32.0 的成熟度 | 代码路径存在但 `tests/files/*` 无 nftables 用例 |
| 9 | `kubespray_defaults` 角色改名 | v2.32.0 中目录为 `roles/kubespray_defaults/`（下划线），另有遗留 `roles/kubespray-defaults/tasks/main.yml`；写自动化脚本时注意 |

---

## 附：主要来源 URL

**kubespray v2.32.0**
- Release：<https://github.com/kubernetes-sigs/kubespray/releases/tag/v2.32.0>
- 源码 tag：<https://github.com/kubernetes-sigs/kubespray/tree/v2.32.0>
- `roles/kubespray_defaults/defaults/main/main.yml`、`.../download.yml`、`.../vars/main/checksums.yml`、`.../vars/main/main.yml`
- `roles/kubernetes/node/templates/kubelet-config.v1beta1.yaml.j2`、`kubelet.env.v1beta1.j2`
- `roles/kubernetes/kubeadm/templates/kubeadm-client.conf.j2`、`roles/kubernetes/kubeadm/tasks/main.yml`
- `roles/kubernetes/node/templates/loadbalancer/nginx.conf.j2`、`.../manifests/nginx-proxy.manifest.j2`
- `roles/kubernetes/preinstall/tasks/0040-verify-settings.yml`、`0050-create_directories.yml`、`0010-swapoff.yml`
- `docs/operations/kernel-requirements.md`、`README.md`

**Kubernetes 上游**
- Releases / EOL：<https://kubernetes.io/releases/>
- Version skew policy：<https://kubernetes.io/releases/version-skew-policy/>
- kubeadm version skew：<https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/create-cluster-kubeadm/#version-skew-policy>
- kubeadm config v1beta3：<https://kubernetes.io/docs/reference/config-api/kubeadm-config.v1beta3/>
- kubeadm config v1beta4：<https://kubernetes.io/docs/reference/config-api/kubeadm-config.v1beta4/>
- kubeadm join：<https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-join/>
- kubeadm implementation details：<https://kubernetes.io/docs/reference/setup-tools/kubeadm/implementation-details/>
- kubelet integration：<https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/kubelet-integration/>
- TLS bootstrapping：<https://kubernetes.io/docs/reference/access-authn-authz/kubelet-tls-bootstrapping/>
- Bootstrap tokens：<https://kubernetes.io/docs/reference/access-authn-authz/bootstrap-tokens/>
- Certificate rotation：<https://kubernetes.io/docs/tasks/tls/certificate-rotation/>
- kubeadm certs：<https://kubernetes.io/docs/tasks/administer-cluster/kubeadm/kubeadm-certs/>
- Container runtimes：<https://kubernetes.io/docs/setup/production-environment/container-runtimes/>
- kube-controller-manager flags：<https://kubernetes.io/docs/reference/command-line-tools-reference/kube-controller-manager/>
- KubeletCgroupDriverFromCRI feature gate：<https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/KubeletCgroupDriverFromCRI/>
- CHANGELOG 1.22 / 1.27 / 1.31 / 1.37：<https://github.com/kubernetes/kubernetes/tree/master/CHANGELOG>
- 源码：`cmd/kubeadm/app/apis/kubeadm/scheme/scheme.go`、`cmd/kubeadm/app/preflight/checks.go`、`cmd/kubeadm/app/constants/constants.go`、`cmd/kubeadm/app/apis/kubeadm/validation/validation.go`、`pkg/kubelet/certificate/bootstrap/bootstrap.go`
