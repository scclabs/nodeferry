# agent 动作真机验收 runbook（U3 收口 / P8）

> **用途**：U3 的六个动作在真机上各跑一次、再走一轮完整搬运，留下一份可复核的证据。
> 判据取**节点本地事实**与**目标集群 API 结果**，**不与旧通道输出比对**（开发计划 §9 第一条：
> 不做新旧对照测试——那会把"两边一致"当成正确性，而两边都错时它不报）。
>
> **前提**：U2（hub）已能经 `ActionChannel` 下发动作；agent 已入网（`agent run --once` 能过）。
> **分片前提（2026-11-17）**：U2 切片1 只装配得出一类动作的参数——`facts`（它不带参数），
> 因此 **§0 与 §1 在切片1 就能跑**；`prep`/`cutover`/`join`/`verify` 的参数要读集群、现取控制面配置、
> 生成 bootstrap token，属**切片2**（[开发计划](../refactor/dev-plan-by-boundary.md) §4 U2 的出口条件修订）。
> 逐动作下发用 `nodeferry hub dispatch --node <id|名字> --action <动作> --from <源> --to <目标>`——
> 它是"一台机器一个动作"的批次，走同一条提交面，不是第二条通路。
> 本文里的地址与名字一律是占位：`192.0.2.x`、`gpu-a1`/`gpu-a2`、`cp-a*`。执行前替换成现场值。
>
> **证据留存**：每条判据的原始输出（命令 + stdout）贴进验收记录；`nodeferry` 侧一律带
> `--report -`（若有）或保存 stderr 日志；节点侧用"只看不改"的命令采集。

## 0. 环境与前置检查

| 步骤 | 命令（在对应机器上） | 期望 |
|---|---|---|
| 0.0a | hub 侧 `nodeferry hub token issue --machine-id <id>` | 退出码 0；打印凭据原件路径与 CA 指纹（把该文件投放给该节点，落到它的 `~/.nodeferry/enroll.yaml`） |
| 0.0b | hub 侧 `nodeferry hub serve` | 常驻；日志出现监听地址与提交面 socket 路径（先跑它，后面的步骤才有可连的 hub） |
| 0.1 | `nodeferry agent run --once` | 退出码 0；日志出现 Enroll/Hello 与"动作流已建立" |
| 0.2 | `nodeferry agent recover --dry-run` | 退出码 0；输出"没有可收尾的东西"（此刻还没下发过动作） |
| 0.3 | hub 侧 `nodeferry status`（U2 提供，经[本机提交面](../refactor/contract-submit.md)查在线视图） | 两台节点都显示在线、心跳新鲜 |
| 0.4 | 节点侧 `ls -l ~/.nodeferry/state` | 进度账文件存在（append-only JSONL）；权限 0600/目录 0700 |
| 0.5 | 执行机 `kubectl config current-context` | **必须是目标集群**：`config init <kubeconfig>` 登记的是"当前 context 所在的集群"，context 选错就会把另一个集群登记成目标（真机踩过） |
| 0.6 | 改过 `hub.yaml` 的 `clusters` 之后重启 hub | hub 会把集群客户端**缓存**起来；`config init` 之后不重启，护栏与参数装配读到的还是旧登记（真机踩过：新登记的集群被判成"不在注册表里"） |
| 0.7 | systemd 托管时看单元里的 `Environment` | systemd 给的 `HOME` 不一定是运行用户的家目录，而三个角色的配置默认按 `~/` 找：单元里显式写 `Environment=HOME=<家目录>`（真机踩过：凭据一个都找不到） |

**为什么先跑 0.2**：带外收尾是"hub 不可达"时唯一的自愈路径。在一切正常时就确认它可用，
比出事时才发现它敲不出来要好。

## 1. `facts`（只读）

1. 下发一次 `facts`，保存返回的 `Facts` JSON。
2. 判据：
   - `host` == 该节点主机名；`kubeletState`、`containerdActive`、`kubeletVersion` 与现场一致
     （`systemctl is-active kubelet`、`containerd --version` 各对一次）；
   - `registryMirror` 与**现场**一致：`/etc/containerd/certs.d/` 下每个被引用的前缀都有 `hosts.toml`
     （对照 `grep -r config_path /etc/containerd/config.toml` 给出的根）；
   - `diskFreeMB`/`stagingMB` 量不到时是 `-1`（不是 `0`——`0` 会被读成"磁盘满了"）。
3. 反例（必须能判错）：把 `hosts.toml` 临时改名后重采一次，`registryMirror` 必须变 `false`；
   **改回**后再采一次变 `true`。

## 2. `prep`（改动环境，幂等）

1. 连发**两次** `prep`，两次都保存 `Applied`/`Skipped`/`ContainerdRestarted` 与节点现场快照。
2. 判据：
   - 第一次之后：`Env.SwapOn == 0`；sysctl 十项达标（`sysctl -n <key>` 逐项对）；
     模块已加载（`lsmod | grep -E 'overlay|br_netfilter|nft_ct'` 等）；
   - **`ContainerdRestarted` 只在真改了 `config.toml` 时为 `true`**；第二次必须是 `false`、
     且 `Applied` 里不再出现刚写过的那几项（幂等 = 第二次没得改）；
   - 第二次之后节点上**只有一份** `config.toml.bak-*`（没堆备份）。
3. **GPU 节点专盯（旧脚本会抹掉的地方）**：`/etc/containerd/config.toml` 里
   `runtimes.nvidia` 段与 `imports` 指向 `/etc/containerd/conf.d/` 的注入**仍在**。
   判据命令：`grep -n -A3 'runtimes.nvidia' /etc/containerd/config.toml`、`grep -n conf.d /etc/containerd/config.toml`。
4. 反例（必须能判错）：把 `containerd` 停掉后下发 `prep` → 必须报错并点明是 `containerd` 不在跑。
5. 两点真机口径（2026-11-14）：
   - `prep` 写运行时配置时 `containerd` 会**先停再起**，单次采样会抓到 `activating`；
     判"它重新起来了"要等它回到 `active`（别用一次 `systemctl is-active` 定生死）。
   - `timedatectl set-ntp true` 在幂等重放时**也回 `Applied`**，因此这条判据只能说
     "最终 `NTP synchronized` 为 true"，不能说"这一轮改过时钟"。

## 3. `cutover`（不可逆窗口，方向性幂等）

1. 正常路径：下发 `cutover`（带 `To.TargetRef`、`OldCP`、`Join` 凭据），保存结果与现场。
2. 判据：
   - 结果 `OldIdentityRemoved=true`、`ProxyRepointed=true`，且**现场**对得上：
     `kubelet.conf`/`bootstrap-kubelet.conf`/`ssl/ca.crt`/`pki/*` 已不在；
     本地代理 upstream 只有目标控制面（`TargetRef.ControlPlanes` 全在，且顺序稳定）；
     节点上不再有旧集群残留（CNI 配置目录、`cilium_*` 链接、`kube-proxy`/`cilium` nft 表）；
   - `join-spec.json` 出现在 `~/.nodeferry/tools/join-spec.json`，权限 `0600`；
   - `ToolsDir/backup/proxy-<unix秒>/` 下留着改前的 `nginx.conf`。
3. **幂等重跑**：在"已经 purge 过"的节点上**再下发一次** `cutover`：
   - 必须**不报错**，结果字段仍然 `OldIdentityRemoved=true`、`ProxyRepointed=true`
     （语义是"最终观察到的状态"，不是"这一轮做了什么"）；
   - 现场**逐字节不变**（`nginx.conf` 的 sha256 与上一轮相同；备份目录不再增加）。
4. **裁剪是正常行为**：节点已经是目标集群成员时，决策拍会把 `cutover` 裁掉、只留 `join` 收尾
   （真机 2026-11-14：`path=verify-only nextAction=join`）。逐台看 hub 日志里那行 `决策拍`，
   判据是"最终现场对不对"，不是"这一轮跑没跑 cutover"。
5. 半途路径：手工删掉 `kubelet.conf`（模拟 purge 完成后崩溃）再下发一次：
   - 只补做代理改指与凭据补齐，不得重跑 destructive 清理；结果仍报 `true/true`。

## 4. `join`（窗口内，只能向前）

1. 正常路径：`cutover` 之后下发 `join`，保存结果与现场。
2. 判据：
   - `kubelet.conf` 生成且**非空**；`server:` 被改写成 hub 下发的 `ServerOverride`
     （kubespray worker 惯例 `localhost:6443`；**空 = 不改写**，见动作契约 §2.4）；
   - `kubelet.conf.bak-<unix秒>` 存在且内容是改写**之前**的原件；
   - 节点在目标集群里注册：目标集群 `kubectl get node <名字>` 可见、状态 `Ready`
     （这一步由 hub 侧确认；节点侧只看 `NodeRegistered` 这个**代理判据**）；
   - **`join-spec.json` 已消失**（明文 token 不留在节点上）；
   - `~/.nodeferry/tools/logs/kubeadm-join-<unix秒>.log` 存在、权限 0600、**日志里没有明文 token**。
3. 反例（必须能判错）：让 `kubeadm join` 失败（例如给错 token）→ 必须报错、错误里带日志尾部、
   **`join-spec.json` 仍在**（可重试）。
4. 幂等：成功之后再下发一次 `join` → 不重跑 `kubeadm`、`KubeletConfGenerated=true`、
   不得在节点上堆出第二份 `kubelet.conf.bak-*`。

## 5. `verify`（只读）

1. 下发 `verify`（`PullImages=false`），保存 `Checks` 全量。
2. 判据：
   - 每条 `CheckResult` 的 `Name` 稳定、`Detail` 能复现：`ca-fingerprint` 拿节点
     `/etc/kubernetes/ssl/ca.crt` 的公钥 sha256 与 hub 下发的 `Expect.CAFingerprint` 逐字比；
     `kubelet-server` 与 `Expect.APIServer` 比（**hub 必须下发节点本地入口 `localhost:6443`**，
     下发控制面 IP 会得到假失败）；
   - `OK=false` 是数据不是异常：**只读性必须成立**——比对动作前后的关键文件（`kubelet.conf`、
     `ca.crt`、`nginx.conf`）sha256 不变；
   - 节点上没有任何文件被创建（`find /etc/kubernetes -newer <打点文件>` 为空）。
3. 失败注入：临时改掉 `kubelet.conf` 的 `server:` → `kubelet-server` 必须 `OK=false` 且 Detail 给出对比值；
   改回。
4. `PullImages=true` 的单独一轮：只验证"确实发起过拉取"与"结果如实报告"，**不要求成功**
   （窗口内镜像可能拉不到）。

## 6. `reset`（清身份，幂等）

1. 下发 `reset`（目标集合留空 = 按契约顺序全清），保存 `Removed`/`Remaining`。
2. 判据：
   - `Remaining` 为空，**或**能逐条解释（例如节点没装 `kubeadm` 时 `plugins_registry` 留在那里——
     这是**故意**的：kubeadm 的领地不手工删，它出现在 `Remaining` 里就是"缺 kubeadm"的可见性）；
   - 保留清单**仍在**：`kubelet.env`、`kubelet-config.yaml`、`manifests/` 下的静态 Pod 清单、
     `nginx.conf`、containerd 配置、`ToolsDir` 本身；
   - 明文凭据（`join-spec.json`）优先被删。
3. **`reset` 只清节点本地**：集群侧对象一个都不动（`reset` 不与任何集群绑定，它没有 `--from/--to`
   可依据）。因此重置过的节点要重新入网时，先按需 `kubectl delete node <名字>`，否则 `kubeadm join`
   会以 `a Node with name "<…>" and status "Ready" already exists in the cluster` 失败
   （真机 2026-11-14）。
   **走 `move`/`cutover` 时不用人工删**：目标侧的同名旧登记由 hub 在派发 `join` 之前按
   machine-id 判掉，源侧的墓碑由 hub 在 `cutover` 成功后清掉（见[动作契约](../refactor/contract-actions.md) §2.3）。
4. 幂等：紧接着**再下发一次** `reset` → `Removed` 必须为空、`Remaining` 与上一轮相同。
5. 反例（必须拒绝而不是误删）：`ResetArgs.Targets` 里给一个未知名字 → 必须报错并列出可用名字，
   且**零改动**。

## 7. 端到端一轮（两台 GPU 节点）

1. `facts`（两台）→ 规划 → `prep`（两台）→ `cutover` → `join` → `verify` → 目标集群侧确认
   Node/CiliumNode/CSR 清理与节点 `Ready`。
2. 判据只看两处：**目标集群 API 的真实状态**、**节点本地事实**。
3. 记录：每步的 `actionId`、耗时、结果字段、节点侧关键命令输出。

## 8. 带外 recover 演练（必做）

1. 造现场：`cutover` 成功之后、`join` **之前**，把 hub 停掉（或让节点无法访问 hub）。
2. 在节点本地（BMC/SOL 或平台控制台）执行：
   - `nodeferry agent recover --dry-run` → 必须只打印计划，**进度账不被写入**；
   - `nodeferry agent recover` → 必须把 join 做完（复用同一份动作实现），结果字段与正常路径一致；
   - 再跑一次 → 幂等：没有可收尾的东西，明说理由。
3. 反向演练：只下发过 `cutover`、本地**没有**凭据时执行 `recover` → 必须不动作、只说
   "需要 hub 才能做"，**不得**清身份或改代理指向。
4. 三条真机口径（2026-11-14，都在 `docs/acceptance/records/0.6.1-live.md` §9 有原始输出）：
   - **窗口凭据只在"批次还没跑完"时有意义**：批次一结束 hub 就回收引导 token。造现场要把 hub
     **在 join 跑完之前**弄死（真机做法：`cutover,join` 下发后立刻 `kill -9`），否则回收过的
     token 会让 recover 以一条与真实原因无关的 JWS/TLS 报错结束。
   - **那条 JWS 报错意味着“重试也没用”**：token 被回收后，kubeadm 会每 5 秒重试一次，直到它自己的
     发现阶段上限才认输——2026-11-14 实测**整整 300 秒**，那段时间节点上没有任何输出，看起来就像挂死了
     （当时曾被据此误判过一次）。nodeferry **不设**自己的限时：试过给 kubeadm 加 `--discovery-timeout`，
     目标集群这台 kubeadm 不认这个旗标，直接 `unknown flag` 退出，反而让每一次 join 都失败。
     它能做的是两件事：动手前先打一行 `开始 kubeadm join（目标 …）：这一步可能安静几分钟…`；
     失败时在错误里补一句“这通常意味着引导 token 已不可用”。所以看到那行之后就安静是正常的，
     安静到 5 分钟以上才需要去查。
   - **目标集群里同名 `Ready` Node 对象还在时，recover 会停在 `kubelet-start`**：这是 kubeadm
     自己的保护，先 `kubectl delete node` 再重试。
   - `kubeadm` 失败会留下 `/etc/kubernetes/bootstrap-kubelet.conf`（明文 token）与半程的
     `kubelet.conf`；`join` 已经会清前者、并在"只有 `kubelet.conf` 没有客户端证书"时重跑
     `kubeadm`（见 [contract-actions.md](../refactor/contract-actions.md) §2.1.1）。

## 9. 判定总表（U3 的出口证据）

| 判据 | 出处 | 证据形式 |
|---|---|---|
| 六个动作各跑一次，结果与本地事实一致 | 本文 §1–§6 | 每动作的返回 JSON + 节点命令输出 |
| `ContainerdRestarted` 是真实观察（没改就不重启） | §2 | 两次 `prep` 的 `Applied`/`Skipped` 对比 |
| GPU 节点 nvidia 注入未被抹掉 | §2 | `config.toml` 相关片段 |
| `cutover` 幂等且方向性正确 | §3 | 重跑结果字段 + `nginx.conf` sha256 |
| `join` 成功后凭据消失、失败后保留 | §4 | `ls -l` 两次 |
| `verify` 只读且 `OK=false` 是数据 | §5 | 前后 sha256 + `Checks` 全量 |
| `reset` 幂等且保留清单完好 | §6 | 两次 `Removed`/`Remaining` |
| 带外 recover 能在 hub 不可达时把 join 做完 | §8 | 带外通道上的会话记录 |
| 全程**没有**新旧通道对照比较 | 开发计划 §9 | 验收记录里不出现"与旧输出一致"这类判据 |
