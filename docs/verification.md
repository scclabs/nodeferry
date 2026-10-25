# 真机验证记录

本文件只记录**在真实集群上跑出来的数字与结论**，不写设计意图（设计见 [design.md](design.md)）。
集群名与地址一律写成文档占位（集群 A / 集群 B、`192.0.2.0/24`）——具体地址属于环境，不属于项目；
日期、耗时、`PASS/WARN/FAIL` 计数与全部结论都是实测原值。

> 这是**当时那一版实现**的快照，对应 0.2.x 时期：命令面还是 `move` / `join` / `audit` / `registry` /
> `ssh`，平移带一步快照。此后工具收敛为 `move` + `version`、节点上不再留任何副本、SSH 传输改为
> 调用系统 `ssh`，因此文中的命令名与步骤数不再等于当前版本；数字仍可作量级参考，但传输层与
> 节点侧行为变了，下次上真机时应整体重测。

## 环境

| 集群 | 控制面 | 本次涉及的计算节点 | CA 指纹（公钥 SPKI sha256） |
| --- | --- | --- | --- |
| 集群 A | 192.0.2.21 / .22 / .23 | .50 / .51 / .52 / .53 / .54 | `1f0c2d3e…e9a7` |
| 集群 B | 192.0.2.31 / .32 / .33 | （本次平移由集群 A 借入 .54） | `2a1b3c4d…f809` |

k8s v1.36.4｜containerd 2.3.5｜runc 1.4.3｜Pod CIDR 与 Cilium 池 `10.244.0.0/13`（每节点 /24）｜Service CIDR `10.255.0.0/16`。

## 1. 可部署单二进制

| 项 | 结果 |
| --- | --- |
| 交叉编译 | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64`（另含 arm64） |
| 产物 | 静态链接 ELF（`file` 判定 statically linked），45 MB |
| 部署位置 | `192.0.2.21:/usr/local/bin/nodeferry`、`192.0.2.31:/usr/local/bin/nodeferry`（sha256 `3ba91b04dfe74014…`） |
| 就地运行 | 两台控制面上 `nodeferry version` 正常，`move --plan` 就地执行成功 |

## 2. 发现的控制面信任问题

从 192.0.2.31 出发采集节点时，工具报出 4 项 FAIL：它的 `known_hosts` 对 `.50/.51` 是过期密钥、
对 `.52/.53` 完全没有条目；旧的 bash 工具链用 `StrictHostKeyChecking=no` 连接，因此**从未校验对端
是谁**。按提示核对指纹并更新 `known_hosts` 后，全部采集在严格校验下通过（清掉的过期条目：`.21`
自身 1 条，`.31` 共 15 条）。

结论与实现无关，今天仍然成立：**执行机的 `known_hosts` 必须真实可信**。当前版本把这件事完全交给
系统 `ssh`——工具既不代管也不放宽校验，用错信任库会立刻连接失败（见 [runbook.md](runbook.md) §0）。

## 3. 真实跨集群平移（往返各一次，同一台节点 192.0.2.54）

| 步骤（当时的划分） | 集群 A→集群 B | 说明 |
| --- | --- | --- |
| preflight | 4.3 s | 只读门禁 |
| snapshot | 0.4 s | 当时的回滚锚点（该步骤与 `rollback` 后来一起删除） |
| target-prep | 1.4 s | token + 按需推送 |
| source-cleanup | 0.5 s | 源集群 Node/CiliumNode 摘除（事后确认两对象均 NotFound） |
| detach | 7.6 s | 停 kubelet、清理身份与运行时残留 |
| render-proxy | 0.8 s | upstream 指向目标集群三台控制面 |
| join | 8.1 s | `kubeadm join` |
| verify | 3.1 s | Ready + 地址块 + 代理 + 证书 |
| **合计** | **26.1 s**（含会话初始化全程 29 s） | 与机器重装（几十分钟）不是一个量级 |

> 表里的 `source-cleanup` / `detach` / `render-proxy` 三步后来合并成一步 `cutover`（顺序固定为
> 停 kubelet → 删源集群记录 → 销毁旧身份 → 代理指向目标）：动作与耗时不变，只是记在同一步里；
> “源集群记录已删”这条核对也从“删完立刻读”移到了这一步的**出口**（kubelet 已停、身份已毁，
> 不再可能被 kubelet 自己重新注册回来）。

反方向（集群 B→集群 A）同样跑完全部步骤。结束后节点状态：在 **集群 A**、Ready、kubelet `v1.36.4`、
Cilium IPAM `10.244.11.0/24`（属集群 A 池）、代理 upstream = 集群 A 三台控制面、客户端证书 364 天；
节点自检 `PASS=10 WARN=1 FAIL=0`（WARN 是集群 B 没有 nfs-csi、节点上残留的插件 socket，无害）。
**kubelet / containerd / runc 未重装、未改动**——这正是这套机制要证明的事。

## 4. 接入路径的就地预检（当时叫 `join`）

真实接入（把一台干净节点接进集群）没有执行——当时没有空闲机器，且会改动生产状态。预检（零副作用）
在控制面上验证了两个方向：

| 场景 | 结论 |
| --- | --- |
| 对已在集群 A 的 .54 接入集群 A | 正确拒绝：kubelet 在跑、存在 `kubelet.conf`、目标侧有同名残留对象 |
| 对已在集群 A 的 .54 接入集群 B | 正确拒绝：节点上已有其它集群身份（CA `1f0c2d3e…`）→ 直接接入会串集群 |

## 5. 真机跑出来的问题清单（都已修 + 用例锁定）

| # | 问题 | 影响 | 定位方式 |
| --- | --- | --- | --- |
| 1 | kubeadm 的 join hash 是**公钥 SPKI** sha256，实现误用证书 DER | 误判"token 取错集群" | target-prep 门禁 |
| 2 | 地址块判据误用 `Node.spec.podCIDR == CiliumNode.IPAM` | 会把所有健康节点判故障（真机 7/7 台不相等） | 真机对照 kubectl |
| 3 | `cilium-agent` 就绪单次采样 | 刚 join 4 s 的 Running 被误报为故障 | 第二段平移 |
| 4 | 接入路径的无源分支无条件访问源集群客户端（nil） | 接入一执行就 panic | 控制面就地预检 |
| 5 | 控制面遗留含明文 token 的 `join-env` 文件 | 凭据长期留在磁盘（实测两套集群各 1 处） | 现改为 `defer` + `context.WithoutCancel` 清理 |
| 6 | 节点脚本第二跳曾用 `StrictHostKeyChecking=no` | 中间人面（旧 bash 同款问题） | 代码审计 |

## 6. 结论

跨集群平移在真机上往返全绿（26.1 s，含会话初始化 29 s），节点上的 kubelet / containerd / runc
一个字节没动；单二进制部署到控制面即可就地运行。唯一没做的真机动作是"把一台干净节点接进集群"
（需要空闲机器），它的预检逻辑已在真机验证。

**注意时效**：这份记录之后，SSH 传输层换成了系统 `ssh`、节点侧不再留归档、命令面收敛为
`move` + `version`。这些改动都跑过单元测试，但**没有重上真机**——下一次动作应按
[runbook.md](runbook.md) 先做 `move status` 与 `move --plan`，再走一次完整往返。
