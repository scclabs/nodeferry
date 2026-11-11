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
| `nvidia-k8s-compat-research.md` | NVIDIA 各组件与 k8s 版本的兼容性（较早的一次调研，与上面两份有重叠）。**重叠部分以 `nvidia-gpu-operator-k8s-matrix-and-driver-lifecycle.md` 为准**，本文件只作补充 |
| `nodeferry-ssh-trust-and-high-level-automation.md` | SSH 信任模型与高层自动化的**评估草案**（非证据、未实施）：凭据收敛的三档路线（控制面转 API / 受限命令或短时证书 / 常驻 agent）、定时执行的最小实现、空闲度/优先级迁移的拆分，以及对"管理 k8s + systemd agent + operator + cluster-autoscaler 插件"参考架构的逐条评估 |
| `nodeferry-concurrent-batch-move.md` | 并发批量搬运（默认 4 台）的**评估草案**（未实施）：逐项并发安全审计（`Session` 隔离 / `sshx` 无状态 / 日志锁 / 两层锁）、索引保序的 worker 池设计、中断与失败的新规则、报告 `elapsedMs` 口径（D1 已定：语义不变、只修实现）、目标控制面每台 6–8 条重复 root SSH 的扇出问题与批次级共享缓存，以及逐条待决策项 |

底稿是"当时查到的"，不是"永远如此"：上游改默认值不会通知我们，
所以**支持区间与门禁判据以代码为准**（`internal/move/version.go` 是唯一事实源，
并由 `internal/move/version_test.go` 与 `docs/compatibility.md` 对账。底稿里的**建议**同理可能已被实现或已失效，读之前先核对代码现状。

例外的只有 `nodeferry-ssh-trust-and-high-level-automation.md`：它是**评估草案**而不是证据底稿，
不给上面那两份规范提供断言依据，只回答"这两个方向值不值得做、按什么顺序做"。
