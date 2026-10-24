# 真机验证记录

本文件只记录**在真实集群上跑出来的数字与结论**，不写设计意图（设计见 [design.md](design.md)）。

## 环境

| 集群 | 控制面 | 本次涉及的计算节点 | CA 指纹（公钥 SPKI sha256） |
| --- | --- | --- | --- |
| maas | 192.168.3.21 / .22 / .23 | .50 / .51 / .52 / .53 / .54 | `cfb35f3c…36675` |
| mlops | 192.168.3.31 / .32 / .33 | （本次平移由 maas 借入 .54） | `9b36ca80…69eb9` |

k8s v1.36.4｜containerd 2.3.5｜runc 1.4.3｜Pod CIDR 与 Cilium 池 `172.24.0.0/13`（每节点 /24）｜Service CIDR `172.23.0.0/16`。

## 1. 可部署单二进制

| 项 | 结果 |
| --- | --- |
| 交叉编译 | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64`（另含 arm64） |
| 产物 | 静态链接 ELF（`file` 判定 statically linked），45 MB |
| 部署位置 | `192.168.3.21:/usr/local/bin/nodeferry`、`192.168.3.31:/usr/local/bin/nodeferry`（sha256 `3ba91b04dfe74014…`） |
| 就地运行 | 两台控制面上 `nodeferry version` 正常；巡检、`move --plan`、`join --plan` 均就地执行成功 |

## 2. 只读巡检对拍（nodeferry vs legacy bash，同一台控制面各跑一遍）

| 控制面 | nodeferry | legacy bash | 结论 |
| --- | --- | --- | --- |
| 192.168.3.21 | OK=36 WARN=0 FAIL=0（exit 0） | PASS=35 WARN=0 FAIL=0（exit 0） | 一致 |
| 192.168.3.31（修复信任库前） | **FAIL=4**（exit 1） | PASS=35 WARN=0 FAIL=0（exit 0） | **nodeferry 多抓到 4 个信任问题** |
| 192.168.3.31（修复后） | OK=36 WARN=0 FAIL=0（exit 0） | PASS=35 WARN=0 FAIL=0（exit 0） | 一致 |

逐节点数字（两边完全相同）：

| 节点 | 客户端证书剩余天数（nodeferry = legacy） | CA 归属 | 代理 upstream |
| --- | --- | --- | --- |
| .50 | 352 | 属于 maas | 指向 maas 控制面 |
| .51 | 352 | 属于 maas | 指向 maas 控制面 |
| .52 | 363 | 属于 maas | 指向 maas 控制面 |
| .53 | 363 | 属于 maas | 指向 maas 控制面 |
| .54 | 364 | 属于 maas | 指向 maas 控制面 |

**那 4 个 FAIL 是本次最有价值的发现**：从 .31 出发时，它的 known_hosts 对 `.50/.51` 是过期密钥、对
`.52/.53` 完全没有条目。legacy bash 用 `StrictHostKeyChecking=no` 连接，因此**从未校验对端是谁**；
nodeferry 默认严格校验，把它们暴露成 FAIL 并给出修复命令：

```
[FAIL] maas/192.168.3.50 采集失败: 主机密钥与 known_hosts 不一致（主机可能重装过）。
       核对新指纹后用 `nodeferry ssh scan 192.168.3.50 --yes --replace` 更新
[FAIL] maas/192.168.3.52 采集失败: 主机密钥未受信任。确认无误后执行 `nodeferry ssh scan 192.168.3.52`
```

执行修复后清掉的过期条目：`.21` 自身 1 条；`.31` 共 15 条（`.21` 3 条、`.22` 1 条、`.23` 1 条、
`.31` 3 条、`.32` 3 条、`.33` 3 条，另有 2 台节点为新增）。修复后自连与全节点采集在严格校验下全部通过。

## 3. 真实跨集群平移（往返各一次，同一台节点 192.168.3.54）

| 步骤 | maas→mlops | 说明 |
| --- | --- | --- |
| preflight | 4.3 s | 只读门禁 |
| snapshot | 0.4 s | 回滚锚点 `/root/tools/backup/rollback-pre-move-20261023-170524` |
| target-prep | 1.4 s | token + 按需推送 |
| source-cleanup | 0.5 s | 源集群 Node/CiliumNode 摘除（事后确认两对象均 NotFound） |
| detach | 7.6 s | 停 kubelet、归档身份、清运行时残留 |
| render-proxy | 0.8 s | upstream 指向目标集群三台控制面 |
| join | 8.1 s | `kubeadm join` |
| verify | 3.1 s | Ready + 地址块 + 代理 + 证书 |
| **合计** | **26.1 s**（含会话初始化全程 29 s） | 与 bash 版 30–40 s 同量级 |

反方向 mlops→maas 同样 8 步全部完成。结束后节点状态：在 **maas**、Ready、kubelet `v1.36.4`、
Cilium IPAM `172.24.11.0/24`（属 maas 池）、代理 upstream = maas 三台控制面、客户端证书 364 天；
节点自检 `PASS=10 WARN=1 FAIL=0`（WARN 是 mlops 没有 nfs-csi、节点上残留的插件 socket，无害）。
kubelet / containerd / runc 未重装、未改动。

## 4. 接入（join）命令的就地预检验证

真实 `join`（把一台干净节点接进集群）未执行——没有空闲机器，且会改动生产状态。预检（零副作用）
在控制面上验证了两个方向的判定：

| 场景 | 结论 |
| --- | --- |
| `join --node .54 --to maas` | 正确拒绝：节点已在 maas、kubelet 在跑、存在 kubelet.conf、目标侧有同名残留对象 |
| `join --node .54 --to mlops` | 正确拒绝：节点上已有其它集群身份（CA `cfb35f3c9c19…`）→ 直接接入会串集群 |

## 5. 真机跑出来的问题清单（都已修 + 用例锁定）

| # | 问题 | 影响 | 定位方式 |
| --- | --- | --- | --- |
| 1 | kubeadm 的 join hash 是**公钥 SPKI** sha256，实现误用证书 DER | 误判"token 取错集群" | target-prep 门禁 |
| 2 | 地址块判据误用 `Node.spec.podCIDR == CiliumNode.IPAM` | 会把所有健康节点判故障（现网 7/7 台不相等） | 真机对照 kubectl |
| 3 | `cilium-agent` 就绪单次采样 | 刚 join 4 s 的 Running 被误报为故障 | 第 2 段平移 |
| 4 | `resume` 依赖被跳过的 preflight 初始化会话 | 续跑时集群客户端为空 | 真机 resume |
| 5 | `latest` 软链写成 `jobDir/<id>` | `resume` 找不到作业 | 真机 resume |
| 6 | 接入模式 `resolveNode` 无条件访问 `fromClient`（nil） | **`join` 一执行就 panic** | 控制面就地 `join --plan` |
| 7 | 控制面遗留含明文 token 的 `join-env` 文件 | 凭据长期留在磁盘（实测两套集群各 1 处） | 新增 `cp-hygiene` 规则 |
| 8 | 节点脚本第二跳用 `StrictHostKeyChecking=no` | 中间人面（旧 bash 同款问题） | 代码审计 |

## 6. 结论

- `audit` 与 legacy 在同一批节点上结论一致，且能发现 legacy 因关闭校验而看不到的信任问题；
- 跨集群平移在真机完成往返，8 步全绿、可续跑、有回滚锚点，耗时与 bash 版同量级；
- 单二进制可直接部署到控制面就地运行；
- 唯一未做的真机动作是"接入一台干净节点"（需要空闲机器），其预检逻辑已在真机验证。
