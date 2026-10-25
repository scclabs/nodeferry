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

## [0.3.0] - 2026-10-25

首个对外发布的版本：只做"把计算节点搬到指定集群"这一件事。业务命令只有 `move` 与 `version`，
工具不持有任何状态（无台账、无快照，节点上不留副本），每次判定都基于节点现状。

### Added
- `move`：一条命令、三条路径，由节点上的 CA 指纹与 `kubelet.conf` 自动判定——已是目标集群的完整成员
  只做验收（1 步、纯只读）；属于某套已注册集群走有源 7 步（`preflight → target-prep →
  source-cleanup → detach → render-proxy → join → verify`）；不属于任何集群走无源 6 步（少了摘除与
  销毁）。`--from` 是可选断言：写了就与判定结果强校验，不一致直接拒绝。
- `move status --node <ip|name>`：只读报告**一台**节点的现状（属于谁、落脚是否完好），现算现报、
  不落状态，异常时退出码 1；落脚判据与验收共用 `verifyFinal`。
- preflight 环境类硬门禁：cgroup v2、内核 ≥ 5.13、swap 已关闭、`nft` 可用、10 项内核参数、
  containerd 运行中/`SystemdCgroup`/镜像加速、runc 可执行、CNI 插件、nginx-proxy 与 upstream、
  kubelet 配置可读且 `cgroupDriver: systemd`；不满足即拒绝执行。版本类默认阻断、`--allow-skew` 放行；
  偏离已声明支持形态的差异只警告不阻断。
- GPU 栈探测与风险告知（`nvidia-smi`、驱动状态、MIG、旧 device plugin、目标集群供给方），
  只告知不阻断：后果由目标集群那一侧的配置决定，拦住平移并不能解决它。
- 节点级排它锁用 `flock(2)`（执行机 `<user cache>/nodeferry/locks/<node>.lock`）：进程一死内核即释放，
  不存在陈旧锁；控制面的 `join-env` 临时文件按节点命名，同一节点反复执行覆盖同一份。
- 节点侧脚本内嵌在二进制里、运行时按 sha256 下发校验，节点上不散落脚本、不会版本漂移。
- `docs/requirements.md`、`docs/compatibility.md`；`nodeferry version` 增加支持范围声明。

### Changed
- SSH 传输改为**调用系统 `ssh`**：执行机已有的 `~/.ssh/config`、ssh-agent、known_hosts、ProxyJump、
  主机别名直接生效。**SSH 互信是使用前提**，工具不管理密钥、不写 known_hosts、不改变校验策略，
  只用 `BatchMode=yes` 保证绝不交互；连不上 / 主机密钥未受信任 / 免密不可用分别给出"下一步怎么做"。
- 撤销一次搬迁 = **反向再 move 一次**，没有单独的 `rollback` 语义：节点上还有旧身份就正常摘除后接入，
  已 detach 成孤儿就走无源路径。
- 配置**严格解析**：未知键直接报错并点名（拼错的 `loglevel`、已删除的 `audit.*` 都一样），
  不再静默按默认值继续跑——"取不到值 = 失败"这条纪律同样适用于配置。
- 注册表的跨集群自洽判据（**两套集群不得共用 CA 指纹、控制面 IP 不得重叠**）在加载时校验，
  任何命令都会在第一时间拒绝自相矛盾的注册表。

### Removed
- 内部迭代期存在、对外发布时不再保留的能力：`join`/`snapshot`/`rollback`/`resume`/`list`/`audit`/
  `registry`/`ssh` 子命令；`--job`/`--job-dir`/`--json`/`--format`/`--no-node-ssh`/`--check`/
  `--ssh-identity`/`--known-hosts`/`--insecure-host-key` 标志；`audit.*`、`move.jobDir`、
  `move.snapshotDir`、`ssh.identityFile`、`ssh.knownHostsFile`、`ssh.strictHostKeyChecking` 配置项。
  这些能力要么已被 `move` 就地强制执行（CA 与 `/readyz`、版本与 skew、目标侧残留归属、磁盘余量），
  要么属于环境既有的监控与 `kubeadm` 工具，要么本就该由系统 `ssh` 承担。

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

## 更早的迭代（未对外发布）

`0.1.x`–`0.2.x` 是内部迭代：0.1.0 把散落的 bash 脚本收拢成单个 Go 二进制，0.2.0 补上 preflight
门禁与版本判据。这一段的命令面与配置反复调整（`join`/`snapshot`/`rollback`/`resume`/`list`/`audit`/
`registry`/`ssh` 都出现在这一段），没有对外部署，因此不提供迁移说明。
