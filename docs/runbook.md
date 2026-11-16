# 运行手册

> 部署形态是两台机器、两份配置：**执行机**上跑 `hub`（唯一监听方与唯一决策者）与运维敲的 `move` /
> `status`（连本机提交面）——三者读同一份 `nodeferry.yaml`；**节点**上跑 `agent`（只出站拨号），
> 读 `agent.yaml`。设计与契约见 [design.md](design.md) 与
> `docs/refactor/`；使用前提见 [requirements.md](requirements.md)。

## 0. 一次性准备

### 0.1 部署二进制（执行机与全部节点）

**只有执行机需要这一步**：节点上的二进制由执行机经 SSH 推过去（`agent install`），节点侧不需要任何人
登录、也不需要 `install.sh`。执行机与节点都没有 Go 工具链，所以在开发机构建、把产物连同仓库根的
[install.sh](../install.sh) 一起送过去，由脚本校验并落盘（带上同名 `.sha256` 脚本就自动校验，没有则只警告）：

```bash
make build-linux
# 校验和要自己生成：make build-linux 只产出二进制（Release 页那份由发布工作流生成）
(cd bin && { sha256sum nodeferry-linux-amd64 2>/dev/null || shasum -a 256 nodeferry-linux-amd64; } > nodeferry-linux-amd64.sha256)
scp install.sh bin/nodeferry-linux-amd64 bin/nodeferry-linux-amd64.sha256 root@<主机>:/root/
ssh root@<主机> 'cd /root && sh install.sh install'
```

默认装到 `/root/.nodeferry/bin/nodeferry`，项目约定**所有相关内容都在 `/root/.nodeferry/` 下**
（二进制、两份配置、PKI、状态、日志），所以它**不在 `PATH` 上**——命令、配置路径一律写绝对路径。
`install.sh` 做的是"校验 → 写临时文件 → 原子改名 → 跑一次 `version` 自检"；手工 `scp` 到同一个绝对路径
再 `chmod +x` 也等价。**落一次就够**：此后执行机自己的升级走 `nodeferry hub init`（重跑即换二进制、
旧版备份为 `nodeferry.bak`），节点的升级走 `nodeferry agent upgrade`——两个都幂等，都不再需要手工
`scp` 与 `install.sh`（设计见[SSH 化的安装与生命周期管理](refactor/design-lifecycle-ssh.md)）。

**换版本必须 hub 先行、agent 随后**（[身份与协议契约](refactor/contract-identity-protocol.md) §3.1）：新版
agent 会被旧 hub 拒绝，反过来也会——新 hub 的"最低支持版本"默认就是它自己。所以顺序是：

```bash
# 1) 执行机：先把"最低支持版本"临时压到当前在跑的 agent 版本，否则新 hub 一起来节点全掉线
#    编辑 ~/.nodeferry/nodeferry.yaml：minAgentVersion: 0.7.1（写当前版本）
nodeferry hub init --kubeconfig ~/.nodeferry/kubeconfig/maas.conf   # 重跑即换二进制 + 重启 hub

# 2) 节点逐台升级（不必停机，agent.yaml 与凭据都不动）
nodeferry agent upgrade --in maas --report upgrade.json

# 3) 就绪核对全过之后，把最低支持版本收回到"跟随 hub"（留空）再重启 hub
nodeferry status                                # 全部节点都报新版本
nodeferry agent doctor --from-file nodes.txt --report doctor.json   # 每台 FAIL 0（清单一行一个地址/名字）
#    编辑 nodeferry.yaml：minAgentVersion: ""  然后 systemctl restart nodeferry-hub
```

第 3 步不是升级的副作用：**提升最低支持版本是人的决定**，它意味着"比这更旧的 agent 一律拒绝"。

### 0.2 登记集群（执行机，一次性）

给工具 kubeconfig，它推导出集群名、CA 指纹与完整控制面列表，写 `nodeferry.yaml` 的 `clusters`、
登记凭据 `~/.nodeferry/kubeconfig/<集群名>.conf`（0600）：

```bash
nodeferry config init ~/.kube/a.conf ~/.kube/b.conf
nodeferry config check                     # 两台机器的配置一次全查
```

没有 kubeconfig 时先从任一控制面取一份（工具访问 API 与读 CA 都靠它）：

```bash
scp root@192.0.2.21:/etc/kubernetes/admin.conf ./cluster-b.conf
```

生成后**自己再看一眼控制面列表**（少写一台 = 少一个 apiserver 入口；`cutover` 会拿它渲染节点本地代理的 upstream，渲染前排序去重，所以同一批节点写出同一份内容）。
集群是**按名字合并**进 `nodeferry.yaml` 的（同名覆盖、新名追加），所以重跑 `config init` 是安全的；
登记 kubeconfig 里含凭据，与来源内容不同时**不覆盖**（那可能是运维手工换过的凭据，覆盖等于悄悄换掉
「这份凭据是谁的」）——要重来就先删掉那个 `<集群名>.conf`。

### 0.3 建 CA 与 hub 证书

```bash
nodeferry ca init
```

生成四个文件（路径取自 `nodeferry.yaml` 的 `pki` 段，默认 `~/.nodeferry/pki/`）：`ca.crt`/`ca.key`
（**证书要分发到节点当信任锚，私钥必须留在执行机**）与 `hub.crt`/`hub.key`。
服务端证书的 SAN 取 `nodeferry.yaml` 的 `listen.address`（外加 hub 本机主机名）——agent 拨号时 `ServerName`
取的就是 `agent.yaml` 的 `hub` 主机，SAN 对不上握手就失败，所以写 `0.0.0.0` 或域名会被直接拒绝
（"连的是不是真 hub"另有信任锚即 CA 钉着）。已存在即整体拒绝（换 CA 要重新给所有节点入网，必须是人的决定）。

`nodeferry.yaml` 里至少要有：

```yaml
listen:
  address: 192.0.2.10      # 必须是节点能连到的具体 IP；端口默认 27443
identity:
  enrolled:                     # 预登记名单：不在名单里的节点连上来也会被拒
    - machineId: <32 位 hex>    # 节点上的 cat /etc/machine-id
      name: cn-192-168-3-50     # 只给人看，不参与准入
  allowedCIDRs: [192.168.0.0/16]  # 缺省不设门禁，hub 启动时会 Warn 一句
clusters: [ … ]            # config init 写入
```

### 0.4 起 hub

```bash
nodeferry hub serve        # 前台；生产用 systemd
```

生产单元由 `nodeferry hub init` **成文并安装**（文本在 `internal/systemd`，一处实现）：它把目录铺规范、
写好单元、`enable --now`，再自检（配置过运行期校验 + 提交面 socket 真的连得上）。要核对单元内容时看
`systemctl cat nodeferry-hub.service`。关键几行与理由：

```ini
[Service]
# 不写 Environment=HOME 的话，nodeferry.yaml 与凭据一个都找不到（见下面那段解释）
Environment=HOME=/root
ExecStart=/root/.nodeferry/bin/nodeferry hub serve
Restart=always
# 5 秒而不是 2 秒：socket 被占用会拒绝启动；慢重启让 systemd 的启动限流把它停在 failed 上
RestartSec=5
# 给“温和收尾 + 删 socket”留余量，避免收尾中间被 SIGKILL
TimeoutStopSec=30
# 同时持有几百个节点的 mTLS 连接
LimitNOFILE=65536
```

**`Environment=HOME=` 不是可有可无的一行**：两份配置默认从 `~/.nodeferry/` 下找，而
systemd 交给进程的 `HOME` 未必是运行用户的家目录（真机 2026-11-14 踩过：单元里不写它，
`nodeferry.yaml` / `agent.yaml` / 凭据一个都找不到）。上面的例子以 root 跑；换成别的用户时，
`HOME` 与 `ExecStart` 的路径都要跟着换成那个用户的家目录。

**hub 不需要以 root 运行**：配置校验阶段就会拒绝特权端口（< 1024），其余端口禁区（NodePort 段、Linux
临时端口段、K8s 组件固定端口）也会被拦下并说明理由（见 `internal/rolecfg`）。上面那份单元示例与
`install.sh` 的默认落点都按 root 写（`/root/.nodeferry/`）——那是目录约定，不是权限要求。

### 0.5 给节点入网

```bash
nodeferry hub token issue --machine-id <机器的 machine-id>   # 节点上 cat /etc/machine-id
```

不过正常情况下**不需要手工走这一步**：`agent install` 会替你登记 machine-id、签发凭据、经 stdin 投放、
在节点本机装好二进制与配置、成文安装单元并跑一次接入自检（凭据不落 `/tmp`，也不经 scp）。

```bash
nodeferry agent install --node 192.0.2.54                    # 一台
nodeferry agent install --from-file gpu-nodes.txt            # 一批（清单可由 nodes --discover --plain 生成）
nodeferry agent doctor  --node 192.0.2.54                    # 体检：身份/权限/配置/单元与服务/接入，只读
```

`hub token issue` 是**低层入口**：连 SSH 都到不了（或要在没有执行机的环境里手工接入）时才用它——
它只签发凭据、给到路径，投放与写配置都要人来做。

要手写 `agent.yaml` 也行，最小一份长这样（其余字段取 `internal/rolecfg` 的默认值）：

```yaml
hub: 192.0.2.10:27443
trustAnchor:
  caCert: /root/.nodeferry/pki/hub-ca.crt   # hub CA 信任锚：首次入网时从 token 文件写到这个路径
tokenFile: /root/.nodeferry/enroll.yaml     # 一次性入网凭据
stateDir: /root/.nodeferry/state            # 执行进度账（0600，append-only）
toolsDir: ~/.nodeferry/tools                # 节点工作目录：窗口内那份明文 join 凭据（join-spec.json）。日志不在这里，统一在 ~/.nodeferry/logs/
```

前台跑用 `nodeferry agent run`，生产用 `systemctl start nodeferry-agent`。

agent **不开任何入站监听**：它只拨到 hub。入网成功后凭据即失效，之后一律 mTLS；信任锚缺失时
**拒绝连接**（没有"连上了就信"这条路径）。

### 0.5.1 搬完之后源集群那边会怎样

搬一台机器时，**源集群里那条 Node 登记会在 `cutover` 成功后由 hub 删掉**（连它的 `CiliumNode`
与这台机器的 CSR 一起，见[动作契约](refactor/contract-actions.md) §2.3）。不删的话它是一条永远
`NotReady` 的僵尸：节点一直挂在源集群里，绑在它名下的 Pod 停在那里不再起作用（DaemonSet 的
Pod 归 DaemonSet 所有，删 Node 对象不会删它们；只有 owner 为 Node 的镜像 Pod 会跟着消失），
`CiliumNode` 还占着那台机器的 IPAM 声明，而且这台机器以后要搬回源集群时会撞上 `kubeadm join`
的 `a Node with name … already exists`。

要留着那条记录（审计痕迹、或马上搬回去）就带 `--keep-source-node`，并接受"搬回去之前手工
`kubectl delete node <名字>`"。清理是**尽力而为**：源集群 API 读不到或删除失败时只在 hub 日志里
留一条 Warn，不会把已经跨过不可逆点的那台机器判失败——需要人工确认时按日志里的 `batchId` /
`machineId` / `node` 查。

### 0.6 自检

```bash
nodeferry config check                 # 两台机器的配置
nodeferry status                       # 提交面可达 + agent 在线视图（连不上退 4）
```

`status` 报的"在线"只证明**通道活着**，不代表节点健康；节点健不健康要看 `facts` 与集群 API 的结论。

## 1. 平移前

```bash
nodeferry status                                   # 先确认 hub 在听、机器在线
cat > nodes.txt <<'EOF'
192.0.2.54        # 机架 A
192.0.2.55
gpu-06
EOF
nodeferry move --from A --to B --nodes nodes.txt --detach   # 只提交，不等结果
nodeferry status --batch <批次 id>                          # 看进度
```

**没有"预检"子命令**：门禁在 hub 的决策拍里现算（采 `facts` → 门禁 → 定位），它发生在窗口打开
**之前**，零副作用；不通过的机器要么按失败留痕、要么整台跳过，都不会被碰。想只看结论就加 `--detach`
再 `status`，或用 `hub dispatch --action facts` 单台排障。

提交前值得人工确认的几件事：

| 情况 | 处理 |
| --- | --- |
| 节点身份定位不了（CA 既不属于源也不属于目标） | 整台跳过并留痕：先人工确认它到底在哪套集群；确实是要接入的机器就把它登记进注册表或走无源形态 |
| 节点上有**完整的**外来身份（CA + `kubelet.conf`，正活在另一套集群里） | 属于源集群时按正常有源路径处理；CA 不在注册表里则**定位判为归属不明、整台跳过并留痕**——人工确认后确实要复用，再用 `hub dispatch --action reset` 显式清理（不可逆） |
| 源集群里有非 DaemonSet 负载 | 工具**不**检查这一点，纯人工：与业务确认可中断，或先驱逐。**已终结**（Succeeded/Failed）的 Pod 不算：GPU Operator 的 `nvidia-cuda-validator` 是一次性 Job，拿它拦人等于永远拦不下去 |
| 目标集群有同名对象且是**这台机器的死记录** | 无需操作：工具自动清理后按全新节点加入（清理动作记在 hub 日志里，报告里没有这一项） |
| 目标集群有同名节点，且是**活的成员或归属不明** | 拒绝执行并说明原因：先弄清楚这个名字属于哪个集群 |
| 节点刚被搬来过（源集群里该 `Node` 年龄小于冷却阈值） | 本批**跳过**（不是失败）：确认要立刻搬回就加 `--force-cooling` |
| 批次被就绪核对整批拒绝（退出码 3） | 什么都没提交，按报告里的原因处理后重跑 |
| 连不上 hub（退出码 4） | hub 没启动或 `socket` 两端不一致：**什么都没提交**，修好后重跑 |

## 2. 执行

```bash
nodeferry move --from A --to B --node 192.0.2.54          # 一台
nodeferry move --from A --to B --nodes nodes.txt          # 一批（默认等它跑完）
nodeferry move --from A --to B --nodes nodes.txt --detach # 提交即返回
nodeferry move --to B --node 192.0.2.54                   # --from 可省：按这台的当前归属推断
```

- `--from` **可省**：缺省时 hub 按每台机器上报的 CA 指纹在注册表里查它现在属于谁（就是 `nodes` 里
  "身份=A"那一列的判据），用它当源集群。省掉它不影响任何护栏——冷却判据读的仍是这台机器**真正**
  所在的集群，反而不会因为手抄错一个名字而空读。显式写下的 `--from` 优先。
- 推断不出来时整批**拒绝**（退 3）并逐条说明原因，常见三种：这批机器分属两套集群（一次提交只能记
  一个方向，请分批）；有机器归属未知/不完整/搬家中/未接入（`nodeferry nodes --why` 看得到）；清单里
  写的是在线视图不认识的 node 名（按 node 名解析要读源集群的 Node 对象，而源集群正是要推断的东西）。
  这三种场景**明确写出 `--from`** 即可继续（孤儿机器、窗口内中断、跨集群分批都靠它）。
- 另有一种**刚搬完**的现场（真机 2026-11-15 遇到）：机器的归属摘要只在 agent 连接/重连时上报，
  所以它刚搬到 B、agent 还没重连时，hub（连 `nodes` 那列）仍然说它属于 A。此时不带 `--from`
  再搬它会整批**拒绝**（退 3），理由写明"推断出的源集群 A 里没有这台机器的 Node 登记 + 摘要采集时刻"：
  照它说的 `nodeferry nodes --why <机器>` 核实真实归属，再显式写 `--from B`。写对之后冷却判据才读得到
  "它在 B 里有多新"，那道"刚搬来的不马上再搬走"的护栏也就回来了（实测：`--from B` 时该台按冷却跳过）。

- 正常耗时**约 40 秒**/台（0.4.0 真机实测 38.4–43.2 秒/台，含当时的 Ready 等待，非 GPU 环境，见[原始记录](archive/verification.md)。
  该数字来自身份平移本身，与客户端形态无关；当前实现的 `verify` 只等本机 API 入口，不等集群侧 Ready）；
- 进度按事件流实时打印；`--detach` 时只给"已提交"的报告，之后用 `status` 看；
- 中断（Ctrl-C）是安全的：**重跑同一条命令就是续跑**（hub 每次都按节点现状重新定位与裁剪动作）；
- 护栏全在 hub 一侧：窗口宽度（默认 50）、写入拍宽度（默认 10）、冷却（默认 2 小时）、熔断（默认连续
  2 台失败）、apiserver 限速。`--concurrency` 只能**收窄**窗口宽度，放宽要在 `nodeferry.yaml` 里改。

结果怎么看：

```bash
nodeferry status --batch <批次 id>                        # 人读的进度表
nodeferry move --from A --to B --nodes nodes.txt --report /root/.nodeferry/logs/last.json
```

报告（`nodeferry.report/v1`）给每台机器逐动作的状态与原因，受理阶段被跳过的机器在
`batches[].skipped[]` 里单列。字段冻结在 [contract-report.md](refactor/contract-report.md)。

退出码：**0 成功 · 1 有节点真的失败 · 2 用法错误 · 3 本次未执行（批次锁争用、整批被拒或全部跳过）· 4 连不上 hub**。
3 与 1 刻意分开："没执行"不该计入成功率分母。

## 3. 失败处理

```bash
nodeferry status --batch <批次 id>          # 先看停在哪一步、原因是什么
nodeferry move --from A --to B --node <ip>  # 修好问题后：重跑同一条命令（幂等续跑）
```

按失败动作处理（"哪一步失败 → 节点处于什么状态"见 [design.md](design.md) 的状态机与失败恢复一节）：

- `facts` / `prep` 失败：节点未动（`prep` 可能重启过 containerd），修问题后重跑；
- `cutover` 失败：**重跑**继续。删源集群记录与代理渲染都是幂等的（删已删的对象、渲染收敛到同一份
  配置）；若中断在"停 kubelet 之后、销毁身份之前"，节点处于"半摘除"，重跑时会按节点现状接着做完，
  不要求额外参数。决定不搬了就**掉头**：`nodeferry move --from B --to A --node <ip>`；
- `join` 失败：错误里会带 `kubeadm join` 的原文、完整日志路径与日志尾部（日志落在 `~/.nodeferry/logs/kubeadm-join-<unix秒>.log`）；
  常见原因是节点时间不同步、代理未生效、目标集群侧准入被拒。kubelet 侧不会自动附带，要看
  `journalctl -u kubelet`。修好后**重跑**（会重新准备 token 并再 join 一次）；
- `verify` 失败：报告里给的是八条判据里哪几条不通过（`kubelet-active` / `kubelet-conf` / `ca-fingerprint` /
  `kubelet-server` / `client-cert-cn` / `kubelet-port` / `containerd-active` / `api-healthz`）。
  **地址块不在其中**：工具不判 `CiliumNode` 的 IPAM，加载项与地址块归属要人工核对；集群侧残留对象的
  清理判据是"已死且确属本机"（活的成员会拒绝）。

撤销语义：**撤销一次搬迁就是反向再搬一次**，没有单独的 `rollback` 子命令。只要节点上还有一套能用的
身份与组件，`move --from B --to A` 就能把它搬回去：还持有旧身份就正常摘除后接入，已被摘除成孤儿
（无身份）就走无源形态，无需先判断自己卡在哪一步。搬回去是重新接入（新客户端证书、新 Node 对象），
不恢复源集群里被删掉的 Node 对象：重新 join 后会新建，但 podCIDR 会重新分配。

> **例外：kubelet 已经被停掉时，先把节点站起来再重跑**（真机实测，2026-11-11）。`cutover` 的第一步
> 就是停 kubelet，所以中断落在这里会留下"kubelet inactive、身份文件还在、节点在源集群里 NotReady"
> 的机器。此时两条自动路径都到不了终点：正向的 `join` 判"这台已经注册"时要求 kubelet active，
> 反向走"只做验收"时 `verify` 的 `kubelet-active` 那条会判不通过。
> 正确顺序是先让它站起来：
>
> ```bash
> ssh root@<节点> systemctl start kubelet              # 身份没坏，起来就重回原集群
> nodeferry move --from A --to B --nodes nodes.txt     # 再按原计划重跑（幂等）
> ```
>
> 本次实测：两台被中断的机器 `systemctl start kubelet` 后约 30 秒重回原集群、`status` 报正常，
> 随后整份清单（5 台）重跑一次 **5/5 成功**。

### 3.1 hub 重启、agent 掉线

| 现场 | 语义与处理 |
| --- | --- |
| hub 重启 | **批次不恢复**（运行态不落盘）：agent 重连后补报状态，在线视图自动恢复；要接着搬就重新提交同一批（幂等） |
| agent 掉线 | 这台机器在视图里变 `offline`；已下发的动作在节点上继续落进度账，重连后补报。恢复不了就上节点看 `stateDir`（进度账）与 `~/.nodeferry/logs/`（运行日志与 join 原文日志） |
| 动作卡住 | `status` 看是哪个动作、卡多久；过程输出与 `join` 原文都在节点 `~/.nodeferry/logs/agent-<日期>.log` 与 `kubeadm-join-*.log` |
| 需要单动作排查 | `nodeferry hub dispatch --node <ip> --action facts --from A --to B --wait`（走同一个提交面、同一批护栏，**不是旁路**） |

### 3.2 新节点上线前的准备（nodeferry 不做这一步）

**nodeferry 不安装任何集群组件。**它假设这台机器已经是 kubespray 部署出来的计算节点形态。
一台只装了操作系统、配了 IP 的裸机会在门禁被拦下（零副作用），逐条列出缺什么；
"新节点上线"这条路径需要的五类东西都必须**先存在**（逐条判据命令见
[requirements.md](requirements.md) 的 A–D 节）：

| 类别 | 必须已具备 |
| --- | --- |
| 操作系统 | cgroup v2、内核 ≥ 5.13、swap 已关、`nft` 可用、10 项内核参数、主机名可解析 |
| 容器运行时 | containerd 已装且在跑、版本 ≥ 2.0.0、`SystemdCgroup = true`、`/etc/containerd/certs.d` 镜像加速、runc 可执行 |
| kubelet | `/etc/kubernetes/kubelet-config.yaml` 读得到且 `cgroupDriver = systemd`、kubelet 版本落在支持区间（1.34–1.36）、`systemctl` 起得来（`join` 与 `verify` 都要求 active） |
| 本地 API 代理 | `/etc/kubernetes/manifests/nginx-proxy.yml` + `/etc/nginx/nginx.conf`（upstream 非空）；清单里要能读出 `image`，且该镜像最好已在本地（工具只沿用，不提供镜像） |
| CNI | `/opt/cni/bin` 含 `cilium-cni/portmap/host-local/loopback/bridge`；`/etc/cni/net.d` 存在（不要手写配置） |

上表每一行都是门禁的**硬失败**判据，例外只有两处、门禁只记一行 WARN 放行：containerd 版本读不到
（运行时由 `prep` 负责，判不了不等于会坏）、代理镜像不在本地。另有几项属**形态偏离**（kubelet 二进制不在
`/usr/local/bin`、缺 `/etc/kubernetes/kubelet.env`、没开 `protectKernelDefaults`、开了 `serverTLSBootstrap`），
工具照样搬，只在门禁输出里提示一句——逐条见 `internal/gate`。

准备途径：**用 kubespray 把这台机器部署成节点**（项目基线就是 kubespray v2.32.0 的产物）。
搬运行时资产的老办法（`prepare` 子命令、staging 下发）已随 U5 的脚本面清理删除：`prep` 现在直接写
`/etc/containerd/config.toml` 与 `/etc/containerd/certs.d/<前缀>/hosts.toml`（改前先备份，权限 0644），
不在节点上留副本；`toolsDir/staging` 已无人写入（只有 `facts` 还在量它的占用），工具不承担"纳管裸机"。

## 4. 平移后

```bash
nodeferry status --batch <批次 id>       # 每台的动作状态与原因
```

工具替你判的（`verify` 的八条）：节点 CA 指纹属于目标集群、`kubelet.conf` 在且 server 指向目标入口、
客户端证书 CN == 主机名、kubelet 与 containerd 在跑、10250 在听、本机 API 入口 `/healthz` 通。
工具**不**判、要人工确认的：目标集群里该节点 `Ready`、`CiliumNode` 的地址块落在集群 IPAM 池内、
`cilium-agent` 就绪、代理 upstream 与目标控制面清单一致。

> `Node.spec.podCIDR` 与 `CiliumNode` 的 IPAM 不相等是**正常现象**，要看的是 Cilium 的块是否
> 落在集群池内（原因见 [design.md](design.md) 的"谁决定节点的地址块"）。这条要人工核对：
> `verify` 不查 IPAM。
>
> 刚 join 完的十几秒内 `cilium-agent` 可能"Running 但未就绪"，属正常收敛；`verify` 只对节点本机的
> API 入口 `/healthz` 轮询等待（上限 30 秒），集群侧的收敛要自己看。

### 日志在哪里看

所有日志都在 `~/.nodeferry/logs/`（执行机与节点各一份）：

```bash
ls -la /root/.nodeferry/logs/                      # 总览
nodeferry service logs --lines 200                 # 执行机：当天的 hub 日志尾部（文件不在时退回 journal）
tail -f /root/.nodeferry/logs/hub-$(date +%F).log  # 实时跟随
tail -f /root/.nodeferry/logs/agent-$(date +%F).log  # 节点上
```

- 运行日志按天切分（`hub-YYYY-MM-DD.log` / `agent-YYYY-MM-DD.log`），保留最近 14 天，过期自动删除。
- `kubeadm-join-<unix秒>.log` 是 join 的原文，**不会自动删除**；确认排障结束后再人工清理。
- 升级前的 join 日志（旧位置 `toolsDir/logs`）会在 agent 启动时被移到 `logs/archive/`，不会删除。
- 启动失败、systemd 层面的报错仍在 `journalctl -u nodeferry-hub`（或 `-agent`）里，这是兜底出口。

清理建议：`~/.nodeferry/logs/` 里运行日志（`agent-*.log`）按天轮转、默认保留 14 天，自动清理；join 日志（`kubeadm-join-<时间戳>.log`，以及升级时从旧位置归档到 `logs/archive/` 的）**不自动删除**，排障确认后人工清理；
`toolsDir/join-spec.json` 是窗口内落盘的明文 bootstrap token（工具不主动删——它是窗口内"只能向前"的依据，
要清就跑 `reset`，`join-credential` 排在清理列表最前）；`staging` 目录当前已无人写入。
`stateDir` 的进度账是**事实记录**，保留即可（很小）。
`~` 指该主机自己的 `$HOME`（默认 root 即 `/root/.nodeferry`）。
旧版本的 `/root/tools` 与 `/root/tools/jobs`（台账残留，当前版本不再写入）可以直接删除。
