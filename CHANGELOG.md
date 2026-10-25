# Changelog

本文件遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

版本号的唯一事实源是仓库根的 `VERSION` 文件，格式固定 `x.y.z`（`v` 前缀只属于 git tag）。
它表示**当前代码对应的版本号**：开发期就是“下一个要发布的号”，发版提交上则正好等于刚
发布的号。硬约束是它**不能落后于**本文件里最新的已发布版本，且 `[Unreleased]` 段必须存在。

发版流程（目标是：从 tag 构建出来的二进制报的版本号 == tag 本身）：

1. 开新开发周期时先把 `VERSION` 提到这次要发的号（例如 `0.2.1`）；
2. 发版提交：把 `[Unreleased]` 改名为 `[x.y.z] - 日期`，并新开一个空的 `[Unreleased]` 段；
   此时 `VERSION` 已经等于 `x.y.z`，提交；
3. `make tag`：给该提交打 `v<x.y.z>` 注释标签（本地打，不自动推送）；
4. `git push origin v<x.y.z>`：GitHub Actions 的 `release` 工作流接管——校验"标签 == `VERSION`"、
   跑一遍 `make ci`、构建 `linux/amd64`（附 sha256）、并用本文件对应版本段作为说明自动创建 Release。

分支上的提交永远不会产生 Release：发布只由标签推送触发。
标签自 `v0.2.0` 起：0.1.0 是收拢 bash 脚本的首个版本，当时未打标签（有意为之，不补打）。

## [Unreleased]

### Changed
- **只保留 `move` 一个编排命令：移除 `join` 子命令。** 节点属于哪套集群由工具判定（节点 CA 指纹
  与注册表比对）：有源 7 步、无源 6 步、已是目标集群的完整成员则只做验收 1 步。
- **`--from` 从必填降级为可选断言**：不写由工具判定，写了就强校验（与节点实际归属不符即拒绝并指名）。
- **撤销一次搬迁 = 反向再 move 一次**：移除 `snapshot` 步骤与 `rollback` 子命令，有源路径由 8 步降为 7 步。
- **无状态、幂等：移除作业台账与 `resume` / `list` 子命令、`--job` / `--job-dir` 标志，
  删除配置项 `move.jobDir` 与 `NODEFERRY_JOB_DIR`**（旧配置里残留的键被忽略，不报错）。
  判定每次按节点现状重新选路，**重跑同一条命令就是续跑**。
- **节点上不留任何副本**：`detach` / `purge` 直接删除旧身份文件（`kubelet.conf`、`ca.crt*`、
  `/var/lib/kubelet/pki/*`、`config.yaml`、`kubeadm-flags.env`），`snapshot` / `rollback` 子命令与
  `BACKUP_ROOT` 从节点脚本移除，配置项 `move.snapshotDir` 与 `NODEFERRY_SNAPSHOT_DIR` 删除。
  join 会重新签发客户端证书，因此没有代价；不可逆的只有误操作，防护前置为 `--plan` 预检、
  `--from` 方向断言、完整外来身份必须显式 `--reset`。
- **移除 `audit` 与 `registry` 子命令：只剩 `move` 与 `version`**。`audit` 的判据基本都在 `move`
  路径上就地强制执行（preflight 查两侧控制面的 CA 与 `/readyz`、版本与 skew 门禁、目标侧残留归属、
  磁盘余量），它不是搬迁的安全前提，而是巡检/告警的便利入口；集群健康、证书到期、磁盘水位在
  集群自己的监控与 `kubeadm` 工具里已有归宿，工具不再重复实现。随之删除 `audit.*` 配置段
  （`certWarnDays`/`certFailDays`/`minDiskMB`/`backupWarnMB`/`stagingWarnMB`/`skipNodeSSH`）、
  `--json`/`--format`/`--no-node-ssh`/`--check` 标志与 `internal/audit` 包（约 1.2k 行）。
  `registry list|validate` 一并删除：注册表是配置而非功能，任何需要集群的命令启动时都会加载并
  校验它，查看直接看 YAML 即可。注册表的跨集群自洽判据（**两套集群不得共用 CA 指纹、控制面 IP
  不得重叠**）从巡检挪进加载校验，所有命令都会在第一时间拒绝自相矛盾的注册表。
- **移除 `ssh` 子命令与整套 SSH 信任管理**：删除 `ssh scan` / `ssh check`、`--ssh-identity` /
  `--known-hosts` / `--insecure-host-key` 标志，以及配置项 `ssh.identityFile`、`ssh.knownHostsFile`、
  `ssh.strictHostKeyChecking` 与 `NODEFERRY_SSH_IDENTITY` / `NODEFERRY_SSH_KNOWN_HOSTS` /
  `NODEFERRY_SSH_STRICT_HOST_KEY`（旧配置里残留的键被忽略，不报错）。
  SSH 传输改为**调用系统 `ssh`**：执行机已有的 `~/.ssh/config`、ssh-agent、known_hosts、ProxyJump、
  主机别名直接生效。**SSH 互信是使用前提**，工具不读取密钥、不写 known_hosts、不改变校验策略；
  只用 `BatchMode=yes` 保证绝不交互，失败时给出"下一步怎么做"的提示（连不上 / 主机密钥未受信任 /
  免密不可用分别有明确指引）。
- `move` 的前提条件写入门禁：源与目标两侧各查一次 CA 指纹与 apiserver `/readyz`，一侧不健康即拒绝执行。
- `node-reset` 自动清理“上一次没做完”的残留（只有 CA、只剩 `bootstrap-kubelet.conf`、kubelet 空转），
  只有完整的**外来**身份（CA + `kubelet.conf`）才要求 `--reset`。
- 节点级排它锁改用 `flock(2)`（执行机 `<user cache>/nodeferry/locks/<node>.lock`）：进程一死内核即释放，
  不存在陈旧锁；`join-env` 临时文件按节点命名，同一节点反复执行覆盖同一份。

### Added
- `move status --node <ip|name>`：只读报告**一台**节点的现状（属于谁、落脚是否完好），
  现算现报、不落状态，异常时退出码 1；落脚判据与验收共用 `verifyFinal`。
- preflight 环境类硬门禁：cgroup v2、内核 ≥ 5.13、swap 已关闭、`nft` 可用、10 项内核参数、
  containerd 运行中/`SystemdCgroup`/镜像加速、runc 可执行、CNI 插件、nginx-proxy 与 upstream、
  kubelet 配置可读且 `cgroupDriver: systemd`；不满足即拒绝执行。
- `move` 的第三条路径：节点已是目标集群**完整**成员时只做验收（1 步、纯只读）。
- 偏离“已声明支持形态”的差异只警告不阻断；GPU 栈探测与风险告知（`nvidia-smi`、驱动状态、MIG、
  旧 device plugin、目标集群供给方）。
- `docs/requirements.md`、`docs/compatibility.md`；`nodeferry version` 增加支持范围声明。

### Fixed
- 漏写 `--to` 现在与漏写 `--node` 一样在加载配置之前就被拦成用法错误（退出码 2）：此前 `--to` 的
  "必填"标注因标错了标志集而**静默失效**，实际报错发生在连集群之后，退出码是 1。
- **无源路径的预检缺陷**：kubelet 状态检查被写了两处，其中一处对**所有**路径生效，于是干净新节点
  （kubelet 本来就没在运行）在接入路径上必然预检失败。门禁收敛为一个纯函数
  （`internal/move/gates.go`）并按路径取值，`internal/move/gates_test.go` 穷举锁死。
- 内核判据按 5.13 比较（此前只比 major，5.4 会被误判通过；节点侧脚本那一处仍未回写，
  见 `docs/requirements.md` §I）；swap 状态读不到不再当成“已关闭”。
- 版本门禁改为“支持区间 + skew 规则”（1.34–1.36、kubelet 不得高于 apiserver、最多落后 3 个 minor、
  kubeadm 不得旧于目标、containerd ≥ 2.0.0），不再用三元组字符串全等（同 minor 不同 patch 会被误拒）。

## [0.2.0] - 2026-10-24

### Fixed
- `join` 失败不再把明文 bootstrap token 留在目标控制面：`join-env`（控制面 + 节点两份）的
  删除改为 `defer` + `context.WithoutCancel`，成功/失败/中断三条路径都会清理。
- 节点级排它锁改在解析节点身份**之后**、按解析出的节点名获取（`rollback` 同步修正）：
  此前同一台机器用 IP 与用名字会拿到两把不同的锁。
- `--clean-target` 开关**删除**：目标集群里的同名对象改为**按集群事实判定**——Ready 的
  活成员、IP 不属于本机、或读不到事实，一律拒绝执行；确认是本机的死记录才自动清理。
  授权式开关忘掉时属于失败开放（继续执行、带着旧 podCIDR 静默加入），按事实判定是幂等的，
  不需要记忆，也就不存在"上次允许过、这次忘了"的窗口。
- `join` 模式的 `--clean-target` 此前只授权不执行（删除逻辑只存在于 move 的 source-cleanup
  步骤里，而 join 没有该步骤），属于失败开放；现在两种流程共用同一实现，join 在 target-prep 真正执行。
- 运行时文件核对改为显式三态（相同 / 一侧缺失 / 两侧都缺失）：不再把远端命令非 0 退出
  当成"文件不存在"，杜绝两侧都空时的"空 == 空 判一致"。
- `PoolContains` 掩码取不到（≤0）时报错，不再静默跳过；`CiliumPool` 在
  `cluster-pool-ipv4-mask-size` 缺失/非法时报错。
- `audit` 读不到任何节点的 kubelet/运行时版本时给出明确 WARN，不再输出空的"版本分叉: "。
- `detach` / `node-reset` / `rollback` 显式传 `MASTER=`，不再依赖节点脚本里写死的真机 IP 默认值。
- `join` 的 `node-reset` 验收不再因未启用 `--reset` 而整个跳过：无论本步有没有做清理，终态判据
  都是"kubelet 未运行 + 无残留 kubelet.conf"，避免"跳过"与"通过"在日志里无法区分。

### Changed
- 模块路径改为 `github.com/scclabs/nodeferry`，与远端仓库一致。
- `move.snapshotDir` / `move.stepTimeout` / `move.allowSkew` 接上消费者（此前只在文档里）；
  `stepTimeout` 默认改为 0（不限制），并新增 `NODEFERRY_STEP_TIMEOUT`。
- 台账只记**事实**（作业身份/快照/步骤结果），不再记**授权**：风险确认类开关
  （`--force`/`--allow-skew`/`--allow-runtime-drift`/`--reset`）一律失败关闭，忘掉任何一个的
  后果都是"拒绝执行并指名该加哪个"，因此不需要优先级规则、`*Set` 三态标志或回写逻辑。
  相应删除 `Options.*Set`、`reconcileOptions()`、`Job.CleanTarget/Force/Reset` 与 `--clean-target` 标志。
- 版本号改为 `x.y.z` 规范：新增仓库根 `VERSION` 文件作为唯一事实源（当前 0.2.0），
  Makefile 读它注入 `Version` 并在构建前校验格式（不合规直接失败）。`git describe` 不再参与
  版本号——此前 `nodeferry version` 打印的是 `a972f75-dirty` 这类提交串，既不是版本号，
  也已经由 `Commit` 字段表达过了；现在 SHA 与构建时间只走 `Commit`/`Date`。
- 巡检 JSON 增加 `collectMs`（整轮采集耗时）；移除从未赋值的 `ClusterState.CollectElapsed`。

### Added
- 回归测试：sha256 输出三态解析、目标集群同名对象的判定（含幂等性）、`PoolContains` 掩码缺失、
  空版本发现项、`stepTimeout` 语义与配置接线。
- `.goenv`：把 `GOPATH`/`GOCACHE`/`GOMODCACHE` 指到工作区内，不污染共享模块缓存。
- `.gitignore`、`.github/workflows/ci.yml`。
- `VERSION`（当前 0.2.0）与 `make version` / `make tag` 两个目标：后者打 `v<x.y.z>` 注释标签，
  已存在同名标签时拒绝并保持零改动（不自动推送）；只允许给"发版提交"打标签——CHANGELOG 里
  必须先出现 `[x.y.z]` 发布标题，否则拒绝并说明要先做什么（防止 tag 指向一个还写着
  `[Unreleased]` 的提交，导致二进制报的版本号与 tag 对不上）。
- 单测锁定版本号的不变量：格式为 `x.y.z`、`Version` 只有两个合法来源（构建注入或 `0.0.0-dev` 默认值）、
  `VERSION` 不得落后于 CHANGELOG 最新已发布版本（可相等：发版提交上就等于刚发布的号），
  且 `[Unreleased]` 段必须存在。
- `.github/workflows/release.yml`：**只由标签推送触发**的发布工作流（分支提交永不发布）。发布前
  三道失败关闭的门禁：标签必须是 `vX.Y.Z` 且等于仓库里的 `VERSION`；被打标签的提交必须过 `make ci`；
  产物跑起来自报的版本号必须等于标签。然后构建 `linux/amd64`（`CGO_ENABLED=0` 静态链接）、
  生成 sha256，并用 `gh release create --verify-tag` 创建 Release（说明取自 CHANGELOG 对应版本段）。
  只用官方 action 与预装的 `gh`，不引入第三方发布 action。
- `make build-linux-amd64` / `build-linux-arm64`（`build-linux` 仍是两者之和）。

## [0.1.0] - 2026-10-24

首个可投产版本：把"跨集群平移计算节点"从散落的 bash 脚本收拢为一个 Go 二进制。

### Added
- `join`：单集群接入（preflight → target-prep → node-reset → render-proxy → join → verify），
  与 `move` 共用 token/代理/join/验收实现；默认拒绝带旧身份或运行中 kubelet 的节点，`--reset` 可归档清理。
- `legacy/`：V0.1 之前的 bash 工具链整体迁入并冻结（含逐项对照表与一致性锚点）。
- 作业台账新增 `kind`（move/join），`resume` 以台账为准重建步骤表。
- `audit`：只读巡检，7 类规则（注册表、集群 CA 身份、集群健康与版本、节点本地状态、节点双归属、执行机卫生），
  支持 `--json`、`--check`、`--node`、`--no-node-ssh`；存在 FAIL 时退出码为 1。
- `move`：8 步状态机（preflight → snapshot → target-prep → source-cleanup → detach → render-proxy → join → verify），
  每步三段式门禁（Pre/Do/Ver）；台账 `jobs/<id>/job.json` 支持 `resume` / `rollback` / `status` / `list`。
- `ssh scan`：严格主机密钥校验（默认开启），支持 `--clusters` 一次性信任注册表内全部控制面与计算节点。
- `registry list|validate`：集群注册表查看与校验。
- 配置分层：命令行 > `NODEFERRY_*` 环境变量 > 配置文件 > 内置默认值；`--config` 指定路径。
- 工程化：`Makefile`、GitHub Actions CI、单元测试覆盖判据与解析逻辑。

### Changed
- 不再 shell 调用 `kubectl`：集群访问全部走 `client-go`（类型化，消除 jsonpath 引号被二次解析的问题）。
- CA 指纹与 `--discovery-token-ca-cert-hash` 全部在 Go 内计算（不依赖节点 `openssl`）。
- 节点侧仍需执行 kubeadm 相关动作的脚本改为内嵌进二进制并按 sha256 下发校验，节点上不再散落脚本。

### Fixed
- 主机密钥校验默认开启；未知主机明确提示 `ssh scan`，不再静默接受任何主机密钥。
- 所有"取不到值"的场景一律判 FAIL，杜绝空值比较通过的假绿灯。
- `--discovery-token-ca-cert-hash` 改为按 kubeadm 的算法（公钥 SPKI 的 sha256，等同集群 CA 指纹）；
  早期实现误用证书整体 DER 的 sha256，被 target-prep 门禁当场拦下。
- `resume` 不再依赖被跳过的 preflight 来初始化会话（否则续跑拿到空集群地址）；台账身份优先，
  不需要操作者重新敲 `--node/--from/--to`。
- 台账 `latest` 软链改用相对本目录的目标（此前写成 `jobDir/<id>`，导致 `resume` 找不到作业）。
- 地址块验收改为"属于目标集群 Cilium IPAM 池 + cilium-agent 就绪"；不再比较
  `Node.spec.podCIDR` 与 `CiliumNode` IPAM（该比较在现网会把所有健康节点误判为故障）。
- \`join\` 在接入模式下 \`resolveNode\` 无条件访问源集群客户端（nil）导致 **panic**；改为
  "有源集群用源集群、否则用目标集群，都没有就按 IP + SSH 主机名"，并按名字给出可操作提示。
- 新增 \`ssh scan --replace\`：主机重装后换掉过期的 known_hosts 条目（支持 OpenSSH 的哈希化条目），
  错误提示区分"未知主机"与"密钥变更"，不再靠关闭校验绕过。
- 节点脚本的"节点 → 控制面"第二跳不再使用 `StrictHostKeyChecking=no`（等于放弃主机密钥校验），
  收紧为 `accept-new` 并显式固定 known_hosts。
- `cilium-agent` 就绪改为轮询等待（刚 join 完 Running-but-not-Ready 属正常收敛）。
- 台账目录可用 `--job-dir` / `NODEFERRY_JOB_DIR` 指定（本机试跑、共享卷场景）。
- 新增 `cp-hygiene` 巡检规则：控制面遗留的 `join-env`（含明文 bootstrap token）判 WARN。
