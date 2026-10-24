# 调研底稿（证据层，非规范）

这里的文件是 `docs/requirements.md` 与 `docs/compatibility.md` 里那些断言的**证据来源**：
版本号、默认值、路径与行为语义都附了 URL 或源码位置，便于复核。

**规范以那两份文档为准**；本目录只是底稿，措辞、结构、甚至局部结论都不保证与最终判断一致
（例如底稿里可能同时列出"kubespray 默认 Calico+ipvs"与"现网用 Cilium+nftables"，
最终只承诺后者）。发现底稿与规范冲突时，改规范并回来补证据，不要反过来照底稿改行为。

| 文件 | 内容 |
|---|---|
| `kubespray-v2.32.0-baseline.md` | kubespray v2.32.0 的实际默认值：支持的 k8s 区间、组件版本、目录与文件布局、CNI/kube-proxy 默认、kubelet 参数 |
| `nodeferry-gpu-node-migration-nvidia-stack.md` | GPU 节点跨集群平移的 NVIDIA 栈风险：[事实]/[推断] 分开标注，含"未查到"清单 |
| `nvidia-gpu-operator-k8s-matrix-and-driver-lifecycle.md` | GPU Operator 的 k8s 支持矩阵与驱动生命周期语义（何时不碰宿主驱动、何时 rmmod 重装） |
| `nvidia-k8s-compat-research.md` | NVIDIA 各组件与 k8s 版本的兼容性（较早的一次调研，与上面两份有重叠） |

底稿是"当时查到的"，不是"永远如此"：上游改默认值不会通知我们，
所以**支持区间与门禁判据以代码为准**（`internal/move/version.go` 是唯一事实源，
并由 `internal/move/version_test.go` 与 `docs/compatibility.md` 对账）。
