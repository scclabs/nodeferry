# 运行手册

## 0. 一次性准备

**生成配置**（一次性）：给工具 kubeconfig，它推导出集群名、CA 指纹与完整控制面列表，
写成 `~/.nodeferry/config.yaml`（只有集群名、控制面 IP、CA 指纹，不含任何密钥）：

```bash
nodeferry config init ~/.kube/a.conf ~/.kube/b.conf
```

没有 kubeconfig 时先从任一控制面取一份（工具运行期本来就依赖这条 SSH 通路）：

```bash
scp root@192.0.2.21:/etc/kubernetes/admin.conf ./cluster-b.conf
```

生成后**自己再看一眼控制面列表**（少写一台 = 少一个 apiserver 入口；`verify` 会拿它核对节点）。
已存在的文件不会被覆盖：要重来就删掉它，或让 `--config <路径>` 指向别处（逃生门，例如在别的机器上试跑）。

1. 部署二进制到控制面（推荐在**目标集群**的控制面上执行平移）。控制面上没有 Go 工具链，所以在
   本机构建、把产物连同仓库根的 [install.sh](../install.sh) 一起送过去，由脚本校验并落盘
   （把 Release 附带的 `.sha256` 一起送过去，脚本就会自动校验）：

   ```bash
   make build-linux
   scp install.sh bin/nodeferry-linux-amd64 bin/nodeferry-linux-amd64.sha256 root@192.0.2.21:/root/
   ssh root@192.0.2.21 'cd /root && sh install.sh install'
   ```

   升级 `sh install.sh update`（旧二进制备份成 `nodeferry.bak`），卸载 `sh install.sh uninstall`。
   默认装到 `/root/.nodeferry/bin/nodeferry`：项目约定**所有相关内容都在 `/root/.nodeferry/` 下**
   （二进制、`config.yaml`、`nodes.txt`、`lock`、`logs/`、脚本都收在这一处），所以它**不在 `PATH` 上**
   ——命令、`--config`、节点清单一律写绝对路径。脚本做的就是"校验 → 写临时文件 → 原子改名 → 跑一次
   `version` 自检"；不用它、手工 `scp` 到同一个绝对路径再 `chmod +x` 也等价。

2. 写配置：`~/.nodeferry/config.yaml`（`nodeferry config init` 生成，或复制 `examples/nodeferry.yaml` 后改）。
3. 确认 SSH 互信（**使用前提**，工具不做这件事）：执行机能免密登录每个控制面与计算节点，
   且这些主机都已在 `known_hosts` 里。复用你们既有的运维流程即可；本工具只调用系统 `ssh`，
   `~/.ssh/config`、ssh-agent、ProxyJump、主机别名都直接生效。自检：

   ```bash
   ssh -o BatchMode=yes root@192.0.2.21 true   # 无输出、退出码 0 即就绪
   ```

### SSH 报错怎么办

工具只做解释，修法都在执行机自己的 ssh 配置上：

| 报错 | 含义 | 处理 |
| --- | --- | --- |
| `主机密钥不在执行机的 known_hosts 里或已变化` | 没记录过，或主机重装换了密钥 | 先人工 `ssh <host>` 核对指纹；确认无误后按你们的流程更新 `known_hosts`（**不要**改工具去跳过校验） |
| `免密登录不可用` | 密钥/agent 没配好 | 用既有流程把执行机的公钥下发到目标机 |
| `网络不可达` / `端口未监听` | 网络或 sshd | 先手工 ssh 通了再跑工具 |
| 节点 → 目标控制面的第二跳不通（预检 WARN） | 节点上留着目标控制面过期的 host key | 在节点上 `ssh-keygen -f /root/.ssh/known_hosts -R <目标控制面>` 清掉记录后重试 |

## 1. 平移前

```bash
nodeferry move --node <ip|name> --from A --to B --plan    # 零副作用预检
```

`--plan` 是**零副作用**的完整预检，逐条打印门禁结论。必须处理的情况：

| 预检结论 | 处理 |
| --- | --- |
| 节点 CA 既不属于 A 也不属于 B（写了 `--from` 时） | 位置不明：先人工确认它到底在哪套集群；若确实是待接入的机器，去掉 `--from` 走无源路径 |
| 节点上有**完整的**旧身份（CA + `kubelet.conf`，即它正活在另一套集群里） | 直接接入会串集群，因此默认拒绝：确认要复用就加 `--reset`（旧身份会被直接删除，节点上不留副本） |
| 源集群里有非 DaemonSet 负载 | 与业务确认可中断，或先驱逐；确认后加 `--force`。**已终结**（Succeeded/Failed）的 Pod 不算：GPU Operator 的 `nvidia-cuda-validator` 是一次性 Job，跑完就留在节点上，拿它拦人等于永远拦下去（日志会把这类 Pod 单独列一行） |
| 目标集群有同名对象，且是**这台机器的死记录** | 无需操作：工具自动清理后按全新节点加入（日志会写明清理了什么） |
| 目标集群有同名节点，且是**活的成员或归属不明** | 工具拒绝执行并说明原因：先人工弄清这个名字到底属于哪个集群，处理后再跑 |
| 版本不一致 | 对齐版本，或确认可互换后加 `--allow-skew` |
| 运行时文件（containerd 配置/runc）不一致 | **形式差异与两类确定性注入默认不再拦**。“形式差异”指注释/空行/缩进/**键序/表序**/引号写法——真机上 GPU Operator 会用 `containerd config dump` 风格整份重写节点 `config.toml`（键按字母序、子表挤到父表标量之后），节点 vs 目标控制面必是这种形态，而语义可能只差一行；“两类注入”指 `imports = ["/etc/containerd/conf.d/*.toml"]` 与 `runtimes.nvidia` 那段（真实运行时配置落在 `conf.d/99-nvidia.toml`，本就不参与比对）。两个理由：这条比的是**节点 vs 目标控制面**这两个**不同类别**的机器，GPU 节点上必然命中；而且目标集群同样装了 GPU Operator 时，它的 toolkit 一上来就会按目标集群的口味重写这些文件（见 `docs/research/nodeferry-gpu-node-migration-nvidia-stack.md` §5.4）。逼着每次加旗标就变成了例行操作。其余差异照旧拒绝，错误里直接给出**差异行**（如 `sandbox_image` 不同、`imports` 带了 conf.d 之外的路径、键被挪进另一张表；`runc` 比整文件 sha256）——确认可接受后加 `--allow-runtime-drift`，并人工核对 staging 里的差异文件。`move` 路径**不会**用 staging 覆盖节点现网文件（只有新节点上线时手工执行脚本的 `prepare` 才会，且先备份）：所以这一项要确认的是“节点带着源集群的运行时配置去连目标集群”可不可以，而不是“即将被改掉”。拿不准时用 `diff -u` 或 `containerd config dump` 看过再决定 |
| 运行时文件在节点与目标控制面上都不存在 | 不算通过（工具会 WARN 说明"未参与核对"）：先确认该组件是否本来就没有这个文件 |
| 控制面 CA 与注册表不一致 | CA 轮换过：先更新注册表里的 `caFingerprint` |

## 2. 执行

```bash
nodeferry move --node <ip|name> --from A --to B
```

- 正常耗时**约 40 秒**（含 Ready 等待；0.4.0 真机实测 38.4–43.2 秒/台，非 GPU 环境）；每一步的耗时都打在日志里。
- 中断（Ctrl-C）是安全的：工具不落状态，**重跑同一条命令就是续跑**（按节点现状重新选路）。
- 同一节点并发执行会被锁拒绝（执行机上的 `flock` 锁文件，进程一死自动释放，不会留下陈旧锁）。

## 2.5 批量迁移多台

节点列表写成文件（每行一个 IP 或 node 名，`#` 注释），先预检整批、再执行：

```bash
cat > nodes.txt <<'EOF'
192.0.2.54        # 机架 A
192.0.2.55
gpu-06
EOF

nodeferry move --nodes nodes.txt --from A --to B --plan   # 先看整批：每台的判定与门禁结论
nodeferry move --nodes nodes.txt --from A --to B          # 再执行
```

一次执行（或一次预检）的结果表：

```
节点        路径        结果  耗时   说明
192.0.2.54  source      成功  38.2s
192.0.2.55  verify-only 成功   2.1s  已是目标集群成员，只做了验收
gpu-06      no-source   失败  12.4s  preflight: 节点上有完整的旧身份…（要复用加 --reset）

共 3 台：成功 2，失败 1
重跑 gpu-06：nodeferry move --node gpu-06 --to B
```

- **并发有上限**：同时最多 `--concurrency` 台（默认 4，上限 100；1 = 原来的"一次一台"），它同时就是
  "最坏情况下同时在 limbo 的机器数"，拿不准就用 1；本次用了多少可以从日志里的 `批量开始：` 那行看；
- **一台失败不中断其余**：表尾给出失败台的逐条重跑命令，只处理没成的那几台（幂等）；
- **中断（Ctrl-C）**：没轮到的记成"未执行"（**从未被碰过**）；**已经在跑的会被取消当前步骤**、
  按"失败"记——它们可能停在 limbo（实测：SIGINT 落在 `cutover` 里会留下"kubelet 已停、身份还在"的
  机器），恢复见 §3.4。批次锁要等这些 worker 交出结果才释放；凭据（`join-env` / bootstrap token）的
  删除走 `WithoutCancel`，中断后照样执行完。
- 列表重复项按第一次出现的位置去重；`--from` 在"已经是目标成员"的节点上不再拦人（只做验收），
  因此**重跑整份列表**是安全的，也是补跑的标准做法；
- 旧办法（同一个列表文件起多个进程、各带 `--node`）已不需要：它没有上限、没有统一结果表与退出码。

## 3. 失败处理

```bash
nodeferry move --node <ip> --to <集群>     # 修好问题后：重跑同一条命令（幂等续跑）
nodeferry move status --node <ip>          # 只读现状：属于谁 / 落脚是否完好
```

失败输出最后会直接给出"重跑 / 掉头 / 看现状"三行可照抄的命令，通常照着执行即可。
按失败步骤处理（"哪一步失败 → 节点处于什么状态"见 [design.md §5](design.md#5-状态机与不变量)）：

- 非破坏性两步（`preflight`/`target-prep`）失败：节点未动，修问题后重跑；
- 无源路径没有源集群可摘除（`cutover` 退化成 `node-prep`），恢复方式与有源路径一致（重跑）；
- `cutover` 失败：**重跑**继续。删源集群记录与代理渲染都是幂等的（删已删的对象、渲染收敛到
  同一份配置）；若中断在“停 kubelet 之后、销毁身份之前”，节点处于“半摘除”，预检会识别并继续，
  不要求额外参数，此时带着旧身份重启 kubelet 就能回到原集群；决定不搬了就“掉头”——
  `nodeferry move --node <ip> --to <原集群>`（反向再搬一次）；
- `join` **步骤**（各路径共用）失败：日志会附上节点 `kubelet` 最近 25 行；常见原因是 token 过期（`--token-ttl`）、
  节点时间不同步、代理未生效。修好后**重跑**（会重新生成 token 并把 join 再跑一遍）；
- `verify` 失败：看具体门禁。地址块那条判的是"`CiliumNode` 的地址块落在目标集群 IPAM 池内、
  掩码与 `cluster-pool-ipv4-mask-size` 一致"；不满足说明节点带着源集群的旧块 join 了——
  先弄清残留对象归谁（工具**只**自动清理"已死且确属本机"的记录，活的成员会拒绝），再**重跑**。

撤销语义：**撤销一次搬迁就是反向再搬一次**，没有单独的 `rollback` 子命令。只要节点上还有一套能用的
身份/组件，`move --to <原集群>` 就能把它搬回去：还持有旧身份就正常摘除后接入，已被摘除成孤儿
（无身份）就走无源路径，无需先判断自己卡在哪一步。搬回去是重新接入（新客户端证书、新 Node 对象），
不恢复目标集群里被删掉的 Node 对象：重新 join 后会新建，但 podCIDR 会重新分配。

> **例外：kubelet 已经被停掉时，先把节点站起来再重跑**（真机实测，2026-11-11）。`cutover` 的第一步
> 就是停 kubelet，所以 Ctrl-C 落在这里会留下"kubelet inactive、身份文件还在、节点在源集群里 NotReady"
> 的机器。此时两条自动路径都不通：`--to <目标>` 被 preflight 拦住（"节点 kubelet 状态为 inactive
> （源集群里应为 active）"），`--to <原集群>` 走"只做验收"、会一直等 Ready 直到 `move.readyTimeout`
> （默认 300 s）才报超时——看着像卡死，其实是在等一个永远不会 Ready 的节点。正确顺序是先让它站起来：
>
> ```bash
> ssh root@<节点> systemctl start kubelet              # 身份没坏，起来就重回原集群
> nodeferry move --node <节点> --to <原集群> --plan     # 只读确认：应报"只做验收"
> nodeferry move --to <目标> --nodes <列表文件>          # 再按原计划重跑（幂等）
> ```
>
> 本次实测：两台被中断的机器 `systemctl start kubelet` 后约 30 秒重回原集群、`move status` 报正常，
> 随后整份清单（5 台）重跑一次 **5/5 成功**。

## 3.5 无源路径（新节点上线 / 孤儿节点）

**没有单独的命令**：仍然用 `move`，只是不写 `--from`——工具读节点上的 CA 指纹发现它不属于
任何已注册集群，就走无源路径（没有源集群可摘除，`cutover` 退化成 `node-prep`）。
适用：一台**已就绪**的计算节点（已装 kubelet/containerd+runc/CNI/本地 API 代理）要接进某套集群；
“接入”指的是**换身份 + kubeadm join**，不是装机：只有 OS + IP 的裸机见 §3.6。

```bash
nodeferry move --node <ip|name> --to <集群> --plan     # 只读预检
nodeferry move --node <ip|name> --to <集群>            # 执行
nodeferry move status --node <ip|name>                 # 执行后看现状
```

预检对"半成品"是自动处理的：上一次 join 没做完留下的残留（只有 CA、只剩
`bootstrap-kubelet.conf`、kubelet 空转）会在 `node-prep` 步骤被**自动**清理后重做，
不需要额外参数。只有节点上存在**完整的旧身份**（CA + `/etc/kubernetes/kubelet.conf`，
即它正活在另一套集群里）才会拒绝执行——确认要复用这台机器时加 `--reset`：工具会直接删除旧身份
（节点上不留副本）并清理运行时残留；干净节点上这一步是空操作。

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
| 本地 API 代理 | `/etc/kubernetes/manifests/nginx-proxy.yml` + `/etc/nginx/nginx.conf`（upstream 非空）；清单里要能读出 `image`，且该镜像最好已在本地（工具只沿用，不提供镜像） |
| CNI | `/opt/cni/bin` 含 `cilium-cni/portmap/host-local/loopback/bridge`；`/etc/cni/net.d` 存在（不要手写配置） |

两条准备途径：

1. **用 kubespray 把这台机器部署成节点**（项目基线就是 kubespray v2.32.0 的产物）；
2. **搬一份运行时资产过去**：把 `containerd` 配置、`certs.d` 镜像加速、`/opt/cni/bin` 与
   `runc`（实测约 123M）放到该节点的 `~/.nodeferry/tools/staging`，再执行内嵌脚本的 `prepare`
   子命令——它铺内核参数与目录、同步这些资产；节点上没有暂存目录时它会改为直接去控制面拉取。

注意：`prepare`/`check` 这两个子命令 **Go 流程从不调用**（见 `docs/requirements.md` §I）——
当前 `move`（各条路径）只支持“已就绪节点”。要自动化纳管裸机，得先把 `prepare` 纳入流程或
写一份可执行的下发清单。

## 4. 平移后

```bash
nodeferry move status --node <ip>    # 属于谁 / 落脚是否完好（只读，现算现报）
```

确认：节点在目标集群 Ready、CA 属于目标集群、代理 upstream 等于目标控制面清单、
Cilium 分配的地址块落在目标集群 IPAM 池内、cilium-agent 就绪、客户端证书有效期正常。

> `Node.spec.podCIDR` 与 `CiliumNode` 的 IPAM 不相等是**正常现象**，判据只看 Cilium 的块是否
> 落在集群池内（原因见 [design.md §2](design.md#2-关键洞察节点上的集群身份只有几处)）。
>
> 刚 join 完的十几秒内 `cilium-agent` 可能"Running 但未就绪"，属正常收敛；验收会轮询等待。

清理建议：节点 `~/.nodeferry/tools/staging` 与 `~/.nodeferry/tools/backup`（每次下发代理前对
`nginx.conf` / `nginx-proxy.yml` 做的备份，见 `internal/move/steps.go` 的代理渲染步骤）都会随作业累积，
可定期清理。`~` 指该主机自己的 `$HOME`（默认 root 即 `/root/.nodeferry/tools`）；
旧版本的 `/root/tools` 与 `/root/tools/jobs`（台账残留，当前版本不再写入）已不再使用，可以直接删除。

