# 调研底稿

这里是 `requirements.md` 与 `compatibility.md` 中断言的**证据来源**：版本号、默认值、路径与行为语义附有 URL 或源码位置，便于复核。

**规范以 `requirements.md` 与 `compatibility.md` 为准。** 底稿记录的是调研时查到的内容，不保证与最终判断一致；其中标注了"现状"的条目（如 nvidia 底稿第 10 节）已按现行代码核对更新。上游默认值变化不会通知本项目，所以支持范围与门禁判据以代码为准（`internal/gate/versions.go`，由 `internal/gate/versions_test.go` 与 `compatibility.md` 对账）。

| 文件 | 内容 |
| --- | --- |
| [kubespray-v2.32.0-baseline.md](kubespray-v2.32.0-baseline.md) | kubespray v2.32.0 的默认值：支持的 k8s 区间、组件版本、目录布局、CNI 与 kube-proxy 默认、kubelet 参数 |
| [nvidia-gpu-operator-k8s-matrix-and-driver-lifecycle.md](nvidia-gpu-operator-k8s-matrix-and-driver-lifecycle.md) | GPU Operator 的 k8s 支持矩阵，以及驱动生命周期（何时不动宿主驱动、何时需要卸载重装） |
| [nodeferry-gpu-node-migration-nvidia-stack.md](nodeferry-gpu-node-migration-nvidia-stack.md) | GPU 节点跨集群迁移的 NVIDIA 栈风险，事实与推断分开标注，含未查到的清单 |
