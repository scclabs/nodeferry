# 运行手册

## 0. 一次性准备

1. 部署二进制到控制面（推荐在**目标集群**的控制面上执行平移）：

   ```bash
   make build-linux
   scp bin/nodeferry-linux-amd64 root@192.168.3.21:/usr/local/bin/nodeferry
   ssh root@192.168.3.21 'chmod +x /usr/local/bin/nodeferry'
   ```

2. 写配置：`/etc/nodeferry/config.yaml`（复制 `examples/nodeferry.yaml` 后改路径与集群）。
   注意 `ssh.identityFile` 与 `ssh.knownHostsFile` 要指向控制面上真实存在的文件。
3. 建立主机密钥信任（严格校验模型下必须显式做一次）：

   ```bash
   nodeferry ssh scan --clusters      # 先看指纹
   nodeferry ssh scan --clusters --yes  # 核对无误后写入 known_hosts
   nodeferry ssh check 192.168.3.21 192.168.3.31 192.168.3.54
   ```
4. 设定期巡检（可选，systemd timer 或 cron）：

   ```
   10 6 * * * /usr/local/bin/nodeferry audit --format json --quiet >> /var/log/nodeferry-audit.log 2>&1
   ```
   退出码：0 = 无 FAIL，1 = 有 FAIL（可接告警）。

### 主机密钥报错怎么办

| 报错 | 含义 | 处理 |
| --- | --- | --- |
| \`key is unknown\` | 没有该主机的记录 | 核对该机指纹后 \`nodeferry ssh scan <host> --yes\` |
| \`key mismatch\` | 记录与当前密钥不一致（主机重装/换密钥） | **不要关校验**：\`nodeferry ssh scan <host> --yes --replace\` 换掉过期条目 |

真机实例：某控制面自身的 known_hosts 里留着一条哈希化的旧密钥（\`SHA256:KAP2I8Y…\` vs 实际
\`SHA256:evufDpvx…\`），严格校验会（正确地）拒绝自连；旧 bash 工具用
\`StrictHostKeyChecking=no\` 把这件事掩盖了过去。

## 1. 平移前

```bash
nodeferry audit                                   # 全局体检，先清掉所有 FAIL
nodeferry move --node <ip|name> --from A --to B --plan
```

`--plan` 是**零副作用**的完整预检，逐条打印门禁结论。必须处理的情况：

| 预检结论 | 处理 |
| --- | --- |
| 节点 CA 既不属于 A 也不属于 B | 节点位置不明，先人工确认它到底在哪套集群 |
| 源集群里有非 DaemonSet 负载 | 与业务确认可中断，或先驱逐；确认后加 `--force` |
| 目标集群有同名对象，且是**这台机器的死记录** | 无需操作：工具自动清理后按全新节点加入（日志会写明清理了什么） |
| 目标集群有同名节点，且是**活的成员或归属不明** | 工具拒绝执行并说明原因：先人工弄清这个名字到底属于哪个集群，处理后再跑 |
| 版本不一致 | 对齐版本，或确认可互换后加 `--allow-skew` |
| 运行时文件（containerd 配置/runc）不一致 | 确认可接受后加 `--allow-runtime-drift`，并人工核对 staging 里的差异文件 |
| 运行时文件在节点与目标控制面上都不存在 | 不算通过（工具会 WARN 说明"未参与核对"）：先确认该组件是否本来就没有这个文件 |
| 控制面 CA 与注册表不一致 | CA 轮换过：先更新注册表里的 `caFingerprint` |

## 2. 执行

```bash
nodeferry move --node <ip|name> --from A --to B
```

- 正常耗时 **30–40 秒**（含 Ready 等待）；步骤耗时写在台账里。
- 中断（Ctrl-C）是安全的：状态已落盘，重跑 `nodeferry move resume` 会从第一个未成功步骤继续。
- 同一节点并发执行会被锁拒绝（`jobs/.lock-<node>`）。

## 3. 失败处理

```bash
nodeferry move status          # 看哪一步失败、报什么错、各步耗时
nodeferry move list            # 历史作业
```

按失败步骤处理：

- `preflight`/`snapshot`/`target-prep` 失败：节点未动，修问题后重跑；
- `source-cleanup` 失败：源集群对象没删干净 → 修权限后 `resume`；
- `detach`/`render-proxy` 失败：节点处于 limbo，`resume` 继续；若决定放弃则：

  ```bash
  nodeferry move rollback        # 用快照恢复身份并回到源集群
  ```

- `join` 失败：日志会附上节点 `kubelet` 最近 25 行；常见原因是 token 过期（`--token-ttl`）、
  节点时间不同步、代理未生效。修好后 `resume`（会重新生成 token 并把 join 再跑一遍）。
- `verify` 失败：看具体门禁。地址块那条比的是"目标集群里同名对象的 `CiliumNode` 地址块是否落在
  目标集群 IPAM 池内、掩码是否与 `cluster-pool-ipv4-mask-size` 一致"。不满足说明节点带着源集群
  的旧块 join 了：先弄清残留对象归谁（工具**只**自动清理"已死且确属本机"的记录，活的成员会拒绝），
  处理后再 `resume`。注意：`Node.spec.podCIDR` 与 `CiliumNode` 的 IPAM 不相等**本身不是故障**。

回滚语义：`rollback` 用快照把身份文件恢复回去并重新加入源集群；它**不**恢复目标集群里
被删掉的 Node 对象——这不是问题，节点重新 join 后会新建，但 podCIDR 会重新分配。

## 3.5 单集群接入（join）

适用：一台已装好 kubelet/containerd 的计算节点要接进某套集群（节点上没有旧集群身份）。

```bash
nodeferry join --node <ip|name> --to <集群> --plan     # 只读预检
nodeferry join --node <ip|name> --to <集群>            # 执行
nodeferry join status / resume                         # 台账 / 续跑
```

预检会拦住三类情况：节点上已有其它集群的 CA、kubelet 仍在运行、存在
`/etc/kubernetes/kubelet.conf`。确认要复用这台机器时加 `--reset`：工具会把旧身份
归档到节点 backup 目录（可人工恢复）并清理运行时残留；干净节点上这一步是空操作。

接入作业**没有** `rollback`（没有源集群可回去）：要让节点离开目标集群，用
`nodeferry move` 平移到别的集群，或在节点上执行 `kubeadm reset`。

## 4. 平移后

```bash
nodeferry audit
```

确认：节点在目标集群 Ready、CA 属于目标集群、代理 upstream 等于目标控制面清单、
Cilium 分配的地址块落在目标集群 IPAM 池内、cilium-agent 就绪、客户端证书有效期正常。

> `Node.spec.podCIDR` 与 `CiliumNode` 的 IPAM 不相等是**正常现象**：前者由
> kube-controller-manager 顺序切分，Cilium（cluster-pool）根本不读它。只有当 Cilium 的块
> 不在集群池内（跨集群残留）时才是故障。
>
> 刚 join 完的十几秒内 `cilium-agent` 可能"Running 但未就绪"，属正常收敛；验收会轮询等待。

清理建议：节点 `/root/tools/staging` 与 `/root/tools/backup` 会随作业累积，
`audit` 会在超过阈值时给出 WARN；确认无需回滚后删除旧快照。

## 5. 定时巡检接入

`audit --format json` 输出结构：

```json
{"meta": {"collectedAt": "...", "host": "cp1", "clusters": ["maas","mlops"], "nodes": 5},
 "report": {"findings": [{"check":"cluster-ca","level":"OK","target":"maas","message":"..."}],
            "summary": {"ok": 34, "warn": 0, "fail": 0}},
 "failed": false, "hasWarnings": false}
```

`failed=true` 与进程退出码 1 等价，可直接作为告警条件。
