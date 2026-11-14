# 真机验收记录（hub + agent，无 SSH）

> **用途**：按 [agent-acceptance-runbook.md](agent-acceptance-runbook.md) 在真机上逐条跑判据，把**原始输出**
> 留成可复核的证据。本文件只记**已经跑过的**段落与结果，没跑的一律标"未跑"——不做推测性记录。
>
> **现场（按项目约定写成占位）**：执行机 `exec-01`（`192.0.2.10`，同时是集群 A 的控制面之一），
> 节点 `cn-a1` / `cn-a2`（`192.0.2.51` / `192.0.2.52`，集群 A 的 worker）；集群 A = `maas`
> （控制面 `192.0.2.10-12`），集群 B = `mlops`（控制面 `192.0.2.20-22`）。真实地址不写进仓库，
> 原始输出（含真实地址）留在执行机的 `/root/.nodeferry/cs/` 下，文件名在下面每节标出。
>
> **被测产物**：`nodeferry 0.6.1`，自报 `commit 3926004`，`linux/amd64`，
> sha256 `35411e83…`（验收用二进制放在 `/root/.nodeferry/cs/nodeferry`，**不覆盖** `/root/.nodeferry/bin/nodeferry`：
> 那一个是 v0.6.x 的旧产物，仍在被 crontab 里的定时摆渡脚本使用）。

## 0. 环境与前置（2026-11-14）

| 步骤 | 命令 | 结果 | 证据 |
| --- | --- | --- | --- |
| 0.0a | `hub token issue --machine-id <id>` | 退出码 0；凭据落到 `~/.nodeferry/enroll-tokens/<id>.yaml`（0600，含 `hub` / `token` / `caCert`） | 提交面 stdout |
| 0.0b | `hub serve` | 常驻；日志三行：提交面已监听（socket 0600）、入网网段门禁已开启、`listen=192.0.2.10:27443` | `/root/.nodeferry/cs/hub.log` |
| 0.1 | `agent run --once`（两台） | 退出码 0；节点日志：`本地没有可用身份，开始首次入网` → `首次入网完成`；hub 日志：`已签发 agent 客户端证书` → `agent 已连接` | 节点 stdout + hub.log |
| 0.2 | `agent recover --dry-run` | 退出码 0；输出"没有可收尾的东西…剩余未完成动作：0"，并明说"进度账未被写入" | 节点 stdout |
| 0.3 | `status` | 两台在线、心跳新鲜（≤15s）；提交面可达 | `evidence-status-online.txt` |
| 0.4 | `ls -l ~/.nodeferry/state` | `actions.jsonl` 存在、0600，目录 0700；入网后 `pki/` 里有 `agent.crt`(0644) / `agent.key`(0600) / `hub-ca.crt`（信任锚，取自 token 文件） | 节点 stdout |

**0.2 的顺序有意义**：带外收尾是"hub 不可达"时唯一的自愈路径，趁一切正常时先确认它敲得出来。

## 1. `facts`（只读）

下发方式：`hub dispatch --node cn-a1 --action facts --from maas --to mlops --wait`。
结果：批次 `b-<日期>-0001` 受理 1 台、动作 `facts=成功`，退出码 0（证据 `evidence-01-facts-cn-a1.txt`）。
原始结果从节点进度账（`state/actions.jsonl` 的 `result`，protobuf）解出 protojson 存成
`evidence-facts-cn-a1.json`。

判据逐条对照（左侧 = 下发结果，右侧 = 节点现场命令的原始输出）：

| 字段 | facts 的取值 | 节点现场 | 结论 |
| --- | --- | --- | --- |
| `host` / `hostname` | `cn-a1` | `hostname` → `cn-a1` | 一致 |
| `kubeletState` | `active` | `systemctl is-active kubelet` → `active` | 一致 |
| `containerdActive` | `true` | `systemctl is-active containerd` → `active` | 一致 |
| `kubeletVersion` | `v1.36.4` | `kubelet --version` → `Kubernetes v1.36.4` | 一致（且在支持区间内） |
| `containerdVersion` | `v2.3.5` | `containerd --version` → `…/v2 v2.3.5 …` | 一致（≥ 2.0.0） |
| `runcVersion` | `1.4.3` | `runc --version` → `runc version 1.4.3` | 一致 |
| `diskFreeMb` | `252893` | `df -Pm /` 的 avail 列 → `252893` | 一致（逐字相同） |
| `stagingMb` | `-1` | `ls -d <toolsDir>/staging` → 不存在 | 一致：**量不到是 -1，不是 0** |
| `registryMirror` | `true` | `grep config_path /etc/containerd/config.toml` → `/etc/containerd/certs.d`；该目录下每个被引用的前缀（含 sandbox 镜像所在的 `mir.blsc.cn`）都有 `hosts.toml` | 一致 |
| `caFingerprint` | `cfb35f3c…` | 注册表里集群 A 的 `caFingerprint` | 一致（身份判据成立） |
| `proxyUpstreams` | 集群 A 的三台控制面 | 现场 nginx 配置 | 一致（说明它现在确实在集群 A 里） |
| `kubeletServer` | `https://localhost:6443` | kubespray worker 惯例 | 一致 |
| `clientCertCn` / `certDaysLeft` | `system:node:cn-a1` / `362` | 节点证书 | 一致 |
| `env.cgroupVersion` / `nftOk` / `hostResolvable` | `cgroup2fs` / `true` / `true` | `stat -fc %T /sys/fs/cgroup`、`nft --version`、`getent hosts` | 一致 |
| `env.sysctl`（10 项） | 与期望值全等 | `sysctl -n <key>` 逐项 | 一致 |
| CNI 插件 | `cilium-cni`/`portmap`/`host-local`/`loopback`/`bridge` 齐 | `/opt/cni/bin` 逐个 `test -x` | 一致 |

§1 的**反例**（临时改名 `hosts.toml` → `registryMirror` 必须翻成 `false`，再改回）**未跑**：
它要动生产节点的 `/etc/containerd/certs.d`，等人工确认窗口后再做。

## 2. 由这次真机跑发现的缺陷（已修）

`nodeferry move --help` 在真机上渲染成：

```
--detach nodeferry status --batch <id>   提交后就返回，不跟着看进度…
```

`--detach` 是 bool，类型位置却变成了一句话。原因：pflag 把帮助文本里**第一对反引号**的内容
当成占位符，用来替换 `--flag <type>` 那一段。修法与守卫见提交 `561902a`：帮助文本去掉反引号，
并补一条遍历整棵命令树、断言任何 flag 的 Usage 里都不含反引号的测试（先确认它真能抓到——临时把
反引号塞进另一个 flag 的帮助里，测试立刻点名该 flag 与原文）。

**这正是 U3 真机验收的价值**：本地 `make ci` 全绿、单测覆盖了那些 flag 的行为，但没有一条判据
看"渲染出来的帮助长什么样"。

## 3. 未跑的段落（需要单独的窗口）

| 段落 | 为什么还没跑 | 前置 |
| --- | --- | --- |
| §1.3、§2.4、§3.4、§5.3 的**反例注入** | 要临时改节点的 `/etc/containerd`、`kubelet.conf`、token，属"改生产节点文件" | 人工确认窗口 |
| §2 `prep` | 会重启节点 containerd（写入拍） | 同一窗口；建议先在一台非定时摆渡清单里的节点上做 |
| §3/§4 `cutover` + `join` | **不可逆窗口**：摘身份、停 kubelet、重新 join | 明确要搬的机器 + 目标集群 + 无人依赖它们的时段 |
| §5 `verify` | 只读，但要在"已 join"的现场才有意义 | 跟在 §4 之后 |
| §6 `reset` | 清身份，不可逆 | 单台演练节点 |
| §7 端到端（两台） | 同上 | 与 §3/§4 同一个窗口 |
| §8 带外 recover 演练 | 要在窗口中途停 hub | 同上 |

**与定时摆渡的关系**：执行机上的 crontab 仍按时间窗用**旧产物**自动摆渡三台节点
（工作日 07:00 / 20:00 各一次）。上面的破坏性段落必须在"下一次 cron 触发之前"跑完并确认现场干净，
否则会出现两套机制同时对同一批机器动手。
