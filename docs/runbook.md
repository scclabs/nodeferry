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
| `key is unknown` | 没有该主机的记录 | 核对该机指纹后 `nodeferry ssh scan <host> --yes` |
| `key mismatch` | 记录与当前密钥不一致（主机重装/换密钥） | **不要关校验**：`nodeferry ssh scan <host> --yes --replace` 换掉过期条目 |

## 1. 平移前

```bash
nodeferry audit                                   # 全局体检，先清掉所有 FAIL
nodeferry move --node <ip|name> --from A --to B --plan
```

`--plan` 是**零副作用**的完整预检，逐条打印门禁结论。必须处理的情况：

| 预检结论 | 处理 |
| --- | --- |
| 节点 CA 既不属于 A 也不属于 B（写了 `--from` 时） | 位置不明：先人工确认它到底在哪套集群；若确实是待接入的机器，去掉 `--from` 走无源路径 |
| 节点上有**完整的**旧身份（CA + `kubelet.conf`，即它正活在另一套集群里） | 直接接入会串集群，因此默认拒绝：确认要复用就加 `--reset`（旧身份先归档到节点 backup，可人工恢复） |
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

- 正常耗时 **30–40 秒**（含 Ready 等待）；每一步的耗时都打在日志里。
- 中断（Ctrl-C）是安全的：工具不落状态，**重跑同一条命令就是续跑**（按节点现状重新选路）。
- 同一节点并发执行会被锁拒绝（执行机上的 `flock` 锁文件，进程一死自动释放，不会留下陈旧锁）。

## 3. 失败处理

```bash
nodeferry move --node <ip> --to <集群>     # 修好问题后：重跑同一条命令（幂等续跑）
nodeferry move status --node <ip>          # 只读现状：属于谁 / 落地是否完好 / 从哪来
```

失败输出最后会直接给出"重跑 / 掉头 / 看现状"三行可照抄的命令，通常照着执行即可。
按失败步骤处理（"哪一步失败 → 节点处于什么状态"见 [design.md §5](design.md#5-状态机与不变量)）：

- 非破坏性两步（`preflight`/`target-prep`）失败：节点未动，修问题后重跑；
- 无源路径没有 `source-cleanup`/`detach` 两步，恢复方式与有源路径一致（重跑）；
- `source-cleanup`/`detach`/`render-proxy` 失败：**重跑**继续（删除已是空操作；`detach` 中断后
  节点处于"半摘除"，预检会识别并继续，不要求额外参数）；决定不搬了就“掉头”——
  `nodeferry move --node <ip> --to <原集群>`（反向再搬一次）；
- `join` **步骤**（各路径共用）失败：日志会附上节点 `kubelet` 最近 25 行；常见原因是 token 过期（`--token-ttl`）、
  节点时间不同步、代理未生效。修好后**重跑**（会重新生成 token 并把 join 再跑一遍）；
- `verify` 失败：看具体门禁。地址块那条判的是"`CiliumNode` 的地址块落在目标集群 IPAM 池内、
  掩码与 `cluster-pool-ipv4-mask-size` 一致"；不满足说明节点带着源集群的旧块 join 了——
  先弄清残留对象归谁（工具**只**自动清理"已死且确属本机"的记录，活的成员会拒绝），再**重跑**。

> 为什么没有 `resume`：工具不写台账，"接着上次跑到哪"没有可靠来源；而每一步都能安全重做，
> 因此**重跑本身就是续跑**，并且永远基于节点现状（不会照着过期记录走）。

撤销语义：**撤销一次搬迁就是反向再搬一次**，没有单独的 `rollback` 子命令。无论节点处于哪个
中间态，`move --to <原集群>` 都能把它搬回去：还持有旧身份就正常摘除后接入，已 detach 成孤儿
（无身份）就走无源路径，无需先判断自己卡在哪一步。搬回去是重新接入（新客户端证书、新 Node 对象），
不恢复目标集群里被删掉的 Node 对象：重新 join 后会新建，但 podCIDR 会重新分配。

## 3.5 无源路径（新节点上线 / 孤儿节点）

**没有单独的命令**：仍然用 `move`，只是不写 `--from`——工具读节点上的 CA 指纹发现它不属于
任何已注册集群，就走无源路径（少 source-cleanup / detach 两步）。
适用：一台**已就绪**的计算节点（已装 kubelet/containerd+runc/CNI/本地 API 代理）要接进某套集群；
“接入”指的是**换身份 + kubeadm join**，不是装机：只有 OS + IP 的裸机见 §3.6。

```bash
nodeferry move --node <ip|name> --to <集群> --plan     # 只读预检
nodeferry move --node <ip|name> --to <集群>            # 执行
nodeferry move status --node <ip|name>                 # 执行后看现状
```

预检对"半成品"是自动处理的：上一次 join 没做完留下的残留（只有 CA、只剩
`bootstrap-kubelet.conf`、kubelet 空转）会在 `node-reset` 步骤被**自动**归档清理后重做，
不需要额外参数。只有节点上存在**完整的旧身份**（CA + `/etc/kubernetes/kubelet.conf`，
即它正活在另一套集群里）才会拒绝执行——确认要复用这台机器时加 `--reset`：工具会把旧身份
归档到节点 backup 目录（可人工恢复）并清理运行时残留；干净节点上这一步是空操作。

撤销同样不靠单独的机制：`move --node <ip> --to <原集群>` 反向再搬一次。

## 3.6 新节点上线前的准备（nodeferry 不做这一步）

**nodeferry 不安装任何集群组件。**它假设这台机器已经是 kubespray 部署出来的计算节点形态。
一台只装了操作系统、配了 IP 的裸机会在 `preflight` 被拦下（零副作用），逐条列出缺什么；
“新节点上线”这条路径需要的四类东西都必须**先存在**（逐条判据命令见
`docs/requirements.md` §A–§D）：

| 类别 | 必须已具备 |
|---|---|
| 操作系统 | cgroup v2、内核 ≥ 5.13、swap 已关、`nft` 可用、10 项内核参数、主机名可解析 |
| 容器运行时 | containerd 已装且在跑、`SystemdCgroup = true`、`/etc/containerd/certs.d` 镜像加速、runc 可执行 |
| kubelet | `/usr/local/bin/kubelet`、`kubelet.service`、`/etc/kubernetes/kubelet.env`、`/etc/kubernetes/kubelet-config.yaml` |
| 本地 API 代理 | `/etc/kubernetes/manifests/nginx-proxy.yml` + `/etc/nginx/nginx.conf`（upstream 非空） |
| CNI | `/opt/cni/bin` 含 `cilium-cni/portmap/host-local/loopback/bridge`；`/etc/cni/net.d` 存在（不要手写配置） |

两条准备途径：

1. **用 kubespray 把这台机器部署成节点**（项目基线就是 kubespray v2.32.0 的产物）；
2. **从一台已就绪的同型节点拷运行时资产**：实测 `/root/tools/staging` 约 123M
   （containerd 配置 + certs.d 镜像加速 + `/opt/cni/bin` + runc），拷过去后跑内嵌脚本的
   `prepare` 子命令铺好内核参数与目录。

注意：`prepare`/`check` 这两个子命令 **Go 流程从不调用**（见 `docs/requirements.md` §I）——
当前 `move`（各条路径）只支持“已就绪节点”。要自动化纳管裸机，得先把 `prepare` 纳入流程或
写一份可执行的下发清单。

## 4. 平移后

```bash
nodeferry move status --node <ip>    # 单台：属于谁 / 落地是否完好 / 从哪来（含归档恢复入口）
nodeferry audit                     # 全局：注册表与所有节点的规则化巡检
```

确认：节点在目标集群 Ready、CA 属于目标集群、代理 upstream 等于目标控制面清单、
Cilium 分配的地址块落在目标集群 IPAM 池内、cilium-agent 就绪、客户端证书有效期正常。

> `Node.spec.podCIDR` 与 `CiliumNode` 的 IPAM 不相等是**正常现象**，判据只看 Cilium 的块是否
> 落在集群池内（原因见 [design.md §2](design.md#2-关键洞察节点上的集群身份只有几处)）。
>
> 刚 join 完的十几秒内 `cilium-agent` 可能"Running 但未就绪"，属正常收敛；验收会轮询等待。

清理建议：节点 `/root/tools/staging` 与 `/root/tools/backup` 会随作业累积，
`audit` 会在超过阈值时给出 WARN；`backup/` 里是 `detach-*`（旧身份归档）与 `rollback-*`
（detach 内建快照，含 `restore.sh`）——确认不再需要人工恢复后再删。

## 5. 定时巡检接入

`audit --format json` 输出结构：

```json
{"meta": {"collectedAt": "...", "host": "cp1", "clusters": ["maas","mlops"], "nodes": 5},
 "report": {"findings": [{"check":"cluster-ca","level":"OK","target":"maas","message":"..."}],
            "summary": {"ok": 34, "warn": 0, "fail": 0}},
 "failed": false, "hasWarnings": false}
```

`failed=true` 与进程退出码 1 等价，可直接作为告警条件。
