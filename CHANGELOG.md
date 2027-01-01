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
标签自 `v0.2.0` 起（当时还没有这套发版流程，所以本文件里没有 `[0.2.0]` 段）：0.1.0 是收拢 bash 脚本的首个版本，当时未打标签（有意为之，不补打）。

## [Unreleased]

## [0.12.0] - 2027-01-01

### Added

- **批次结束通知（企业微信 / 飞书群机器人）**：配置 `notify.channels` 后，完整搬运批次结束时发送汇总（已切换 / 失败 / 跳过等台数与节点清单）；事件先落盘再异步投递，失败退避重试、24 小时后放弃，不影响批次结论；新增 `nodeferry notify test` 与 `nodeferry_notify_pending` / `nodeferry_notify_failed` 指标。默认关闭；`schedule.notifyCmd` 行为不变。降级到旧版本前须删除 `notify` 段。

## [0.11.0] - 2026-12-24

### Added

- **时间窗调度日历过期提前 30 天预警**：节假日日历距离 `# 覆盖至` 剩余不足 30 天（含最后一天）时，hub 每天在运行日志输出一次 `WARN`（`schedule: calendar expires soon`），提示到期日期与剩余天数。
- **`status --batch` 实时展示运行中动作及已耗时**：hub 在派发动作前记录 `running` 状态与开始时刻，`status --batch` 对运行中的动作直接显示已耗时（如 `prep=running (2m)`），便于快速识别卡住的动作（不改变线协议字段）。
- **`identity` 名单与 `minAgentVersion` 支持热加载，`agent install`/`agent uninstall` 优先免重启生效**：hub 在运行期按 `nodeferry.yaml` 文件变化（约 2 秒内）自动热加载 `identity.enrolled`、`identity.revoked`、`identity.allowedCIDRs` 与 `minAgentVersion`，升级期间调整最低版本或吊销节点无需重启 hub；配置解析/校验失败时 fail-safe 保留上一份有效快照并输出 WARN。`agent install` 与 `agent uninstall` 检测到运行中的同版本 hub 时等待热加载生效而不再重启 hub（旧版或未运行时自动回退重启）。
- **可选的只读 Prometheus `/metrics` 端点（`metricsListen`）**：零新增依赖，配置 `metricsListen`（默认关闭，推荐 `127.0.0.1:27444`）后暴露 hub 运行时长、在线/离线节点数、归属分布、批次状态、CA/服务端证书剩余有效期及定时调度日历剩余覆盖天数；并补充 500 台高饱和度比例延迟并发仿真测试。

## [0.10.1] - 2026-12-24

### Fixed

- **`agent upgrade` 与 `agent uninstall` 的 `--report` 现在如实记录 `operations[].changed`**：修复共用报告构造器 `lifecycleReport` 遗漏 `Changed` 字段、导致实际替换或卸载节点后 JSON 报告中 `changed` 始终为 `false` 的问题。

### Security

- **升级 Go 工具链与依赖清零全部 15 个可达漏洞，并在 CI 接入 `govulncheck` 门禁**：升级 Go 至 `1.27.5`、`google.golang.org/grpc` 至 `v1.83.2`、`golang.org/x/net` 至 `v0.64.0`、`golang.org/x/text` 至 `v0.44.0`、`golang.org/x/sys` 至 `v0.50.0`（未引入新依赖），清零 `govulncheck ./...` 检出的全部可达漏洞；新增 `make vuln` 与 CI 独立 `govulncheck` 作业，对新出现的可达漏洞失败关闭。

## [0.10.0] - 2026-12-24

### Added

- **时间窗调度支持日历与节点清单热加载，并在后台批次终态补发异常告警**：`schedule` 按文件修改时间与大小在评估周期自动热加载日历文件（`calendar`）与节点清单文件（`nodes`），无需重启 hub（加载或解析失败进入 `guard_failed`，修复后自动恢复）；`act` 提交的后台批次结束时若存在被跳过或执行失败的节点，hub 向 `notifyCmd` 补发一次 `move_failed` 告警。

### Changed

- **`nodes --discover` 识别并排除控制面节点，`agent install` 自动采集真实 K8s 节点名并硬拦截控制面安装**：`nodes --discover` 在人读表中将控制面节点标为 `control-plane`，在 `--plain` 清单中自动排除；`agent install` 探测节点时按 `kubelet.conf` 客户端证书 CN、`kubelet.env` 的 `--hostname-override`、主机名顺序采集真实 Kubernetes 节点名作为预登记名（传入的 IP 仅作 SSH 目标），并在检测到 `kube-apiserver` 静态 Pod 清单时拒绝安装。
- **含 `prep` 批次的前置门禁放行可自动修复项，并在 `prep` 完成后全量复核**：有效动作序列包含 `prep` 时，决策拍执行硬前提门禁（`gate.PrePrepFails`），放行由 `prep` 自动收敛的 5 类配置项（开启的 swap、非空主机名不可解析、sysctl 内核参数、`containerd` 的 `SystemdCgroup`/镜像加速配置、`/etc/cni/net.d` 目录）；若存在待修项，`prep` 完成后、抢占不可逆窗口许可前重新采集新鲜 `facts` 并执行全量 `gate.Fails` 复核，未收敛即判失败停止。
- **时间窗调度隔离离线受控节点**：评估阶段将离线受控节点单列为 `offline` 并隔离在本次搬动名单之外，避免连坐在线漂移节点、导致整批拒收或空耗 `.fired` 账本；存在离线受控节点时整体不判 `converged`（截止前 `waiting`，超截止 `deadline_miss`）。
- **Hub 批次内存记录与 Agent 进度账引入有界保留策略**：Hub 内存保留最近 200 个已结束批次；Agent `Journal.Compact` 自动裁剪超 30 天且在最新 500 条之外的历史终态动作记录（保留非终态、未知态及近期记录）。

### Fixed

- **Hub 集群客户端缓存去除永久错误锁死，支持 kubeconfig 变更自动重载并核对注册表 CA 指纹**：初始化集群客户端失败不再永久缓存错误，后续请求可自动恢复；kubeconfig 文件变更时自动重载客户端，并核对注册表 CA 指纹。
- **源集群 CSR 清理遇到无 `Organization` 的证书请求时不再 panic**：`nodeCSRForName` 此前直接访问 `req.Subject.Organization[0]`，当集群中存在同节点 `CommonName` 但 `Organization` 为空的 CSR 时会在不可逆窗口中途触发切片越界崩溃；现改为安全检查 `Organization` 包含 `system:nodes`。
- **`status --batch` 查询不存在的批次 ID 时错误信息不再重复尾句**：去除 `Status` 返回 `NotFound` 文案末尾无空格重复拼接的第二句提示。
- **时间窗调度的告警去重器（`Dedup`）现在记录安静周期的状态翻转**：`converged`、`waiting`、`held` 及不触发新搬动的 `act` 周期会刷新去重器的观察状态，修复故障恢复后再次发生 `guard_failed`、以及跨时间窗边界第二次及后续 `moved` / `move_failed` 通知被静默抑制的问题。
- **`cutover` 与 `reset` 现在一并清理 `kubelet.conf.bak-*` 凭据备份**：补齐 `join` 改写 `server:` 时留下的 `/etc/kubernetes/kubelet.conf.bak-<unix>` 通配清理规则，避免旧集群凭据副本长期残留在节点 `/etc/kubernetes/` 下。
- **`agent` 续期循环跨慢启动与断连保持存活，且断连或续期不再打断在途动作**：`renewLoop` 在连接尚未就绪或退避重连期间继续等待下一轮而非永久退出，会话结束时及时清理旧连接引用；有在途动作时暂缓自动续期换连，单次会话网络断连（进程未关停）时已受理动作继续运行至收尾落盘，并在重连后经 `ReportState` 补报。

## [0.9.1] - 2026-12-15

### Security

- **gRPC 升级到 v1.79.3，修复 GO-2026-4762（授权绕过）**：gRPC-Go 在 `:path` 缺少前导斜杠时可绕过基于方法路径的授权判断；hub 的 gRPC 服务端随之升级。仅升级 `google.golang.org/grpc`，未引入新依赖。
- **入网与续期的 CSR 公钥现在有强度下限**：`checkLeafPublicKey` 在签发客户端证书前检查公钥强度，RSA 必须在 2048–8192 位之间（含边界）、ECDSA 只接受 P-256 / P-384 / P-521（拒绝 P-224 等）、ed25519 接受。不满足的 CSR 被拒绝，错误只说明拒绝原因，不回显密钥或 CSR 内容。合法 agent 生成的 ECDSA P-256 密钥不受影响。
- **节点面 gRPC 现在有显式的消息大小上限（1 MiB），超限消息被拒绝**：hub 服务端与 agent 客户端此前都依赖 gRPC 默认值（接收 4 MiB），既没有写明意图，也没有按合法载荷收紧。合法载荷最大的一项实测为 prep 参数里的运行时配置（放大形态 110 KiB），其余（facts 结果、进度补报、Enroll/Renew 的 CSR 与证书链）都在 40 KiB 以内，因此上限取 **1 MiB**（约 9 倍余量），收与发两侧、hub 与 agent 两端引用同一个常量 `contract.MaxNodeMessageBytes`。超过上限的消息在解析之前就被拒（对端收到 `ResourceExhausted`）——这是对异常/恶意输入的行为变化。本机提交面（unix socket）不在此列，仍用 gRPC 默认值。

## [0.9.0] - 2026-12-11

### Added

- **hub 服务端证书可续期且热加载**：服务端证书可用同一 CA 重签（新私钥、新序列号，SAN 沿用现有证书），hub 运行中自动加载新证书，无需重启，已入网节点无需重新入网（agent 信任的是 CA 指纹）。证书与私钥不配对时保留上一份可用证书并记一条 warn。命令：`nodeferry hub cert renew`（`--add-san` 追加 SAN）。

- **证书有效期预警**：hub 启动时检查一次 CA 与服务端证书有效期，之后每 24 小时重查；服务端证书剩余不足 30 天、CA 剩余不足 180 天时输出 warn 日志，已过期时输出 error 日志。日志只含证书用途、到期时间、剩余天数与证书文件路径；不改变签发、校验与续期行为。

- **目标集群版本门禁**：hub 从目标集群 API 读 apiserver 版本，判 kubelet 不得比 apiserver 新、最多落后 3 个 minor，节点 kubeadm 不得旧于目标集群，目标 apiserver 自身也必须落在支持区间内。读不到目标版本即失败关闭；agent 侧本地复核拿不到目标版本时只记提示。

- **Cilium IPAM 验收**：`verify` 的节点本地八项通过之后，hub 读目标集群的 `CiliumNode` 与 IPAM 池，逐块判掩码一致且落在池内；`CiliumNode` 缺失、地址块读不到或不在池内都判验收失败。

- **GPU 风险告知进报告**：决策拍把节点 GPU 事实与目标集群 GPU 供给方合成 `warnings`，写进 `move --report` 的逐台报告；不阻断搬运，但驱动重装、GPU 容量丢失、MIG 配置丢失等风险可见。

### Changed

- **入网 token 与吊销生效时机的契约订正（与实现一致，不改变运行时行为）**：入网 token 是 hub 为每台机器生成的长期凭据，同一台机器可凭它重复入网（重装、换新密钥）；拒绝名单在 hub 重启后生效（hub 无配置热重载），已建立的会话在重连时按新名单拒绝。见[身份与协议契约](docs/contracts/contract-identity-protocol.md) §2.2、§2.4。

### Fixed

- **verify 的 Cilium 判据等待 cilium-agent 注册 `CiliumNode`（最多 90 秒）**：join 之后节点刚进入目标集群，cilium-agent 注册 `CiliumNode` 还需要一段时间；此前 hub 在 join 后立即读取，真实搬运大多在验收阶段被判失败（节点其实已加入目标集群、已越过不可逆点）。现在"`CiliumNode` 尚未注册"每 2 秒重读，最多等 90 秒，超时仍未注册才判失败；块不在池内、掩码不一致与读取出错仍立即失败。
- **Cilium 判据让节点验收失败时，hub 日志写出原因**：此前该失败只进批次报告，hub 日志里没有任何记录；现在写一条 warn，含批次 ID、节点名与原因。
- **多节点批次中某台被跳过时，前台 `move` 不再提前返回**：此前一台被跳过（节点级终态事件）就被当成整批结束，命令以退出码 1 报"未搬"，而仍在搬运的那台实际成功，紧接着的下一条命令还会撞上批次锁。现在前台等待整个批次结束（以 hub 的批次终态为准），并按最终逐台状态汇报。
- **命令组遇到未知子命令改为退出码 2（行为变化）**：`hub`、`hub token`、`ca`、`agent`、`config`、`service`、`completion` 等只含子命令的命令组，此前拼错子命令（如 `nodeferry hub token isue`）时打印帮助并退出 0，脚本会把拼错的命令当成成功；现在报用法错误、退出码 2，与契约 §1 一致。无参数调用命令组仍然只显示帮助并退出 0；根命令的未知子命令原本就是 2。

- **动作被中断时不再回报失败**：动作因 hub 关停或会话取消而被中断时，agent 不再回一条 error 回执（此前 hub 会把它记为 failed）；动作流直接结束，hub 记为未知，重连后由补报对账收敛。

- **配置与 token 文件的边界校验收紧（行为变化）**：以下输入此前被静默接受，现在报错：一是时长秒数超出 `time.Duration` 范围（如 `limits.cooldown: 18446744074`，此前回绕成约 0.29 秒，冷却等护栏静默失效）；二是一个文件含多份 YAML 文档（`---` 之后的内容此前被整段忽略；末尾单独的 `---` 仍然合法）；三是配置文件超过 1 MiB 或 token 文件超过 1 MiB（此前无上限）。仓库自带的配置样例均为单文档、远小于上限，不受影响。
- 本机写入安装二进制与入网凭据文件时改用同目录随机临时文件，不再跟随预置的符号链接。
- 日志消息体现在转义全部控制字符（制表符、`\x00`、DEL、C1 与 U+2028/U+2029 写成可见转义），一条记录仍占一行，防止来自外部输入的文本污染终端或注入日志。ANSI 颜色与控制序列仍整段剥离。
- agent 上报的身份摘要写日志时，upstreams 列表截断到 512 字节（超出以 `…(+N more)` 标明）；通知命令的输出写日志时截断到 1 KiB（超出标明总字节数）。
- `agent install` / `agent uninstall` 的远端临时二进制改放在节点上 `mktemp -d` 创建的私有目录（不再是可预测的 `/tmp/nodeferry-*-<时间戳>` 路径），用后整目录删除；ssh 远端命令中的二进制路径做 shell 转义。`agent upgrade` 同此。
- 远端安装或升级在调用方取消（如 Ctrl-C）时仍会删除节点上的临时目录：清理使用独立的 30 秒上限，不再随取消中止，含二进制的私有目录不会残留在节点上。取消后每个已建目录的节点最多再等 30 秒。

- **hub 与 agent 的 gRPC 连接显式设置保活、握手超时与并发流上限**：半开连接由保活检出：agent 侧约 65s、hub 侧约 80s 内检出（此前只能等操作系统 TCP 超时）；连上却不完成 TLS 握手的连接 15s 内回收（此前无上限）；单连接并发流上限 32。agent 侧保活间隔 45s 高于服务端下界 30s，避免被以 too_many_pings 断开。

- **首次入网时 CA 写失败后可自愈**：agent 启动自检把信任锚 CA 缺失或不可解析也判为需要重新入网。此前证书与私钥已落盘而 CA 写入失败时，重启会判为"已入网"，随后拨号因读不到 CA 而无限退避，节点卡死、只能人工删除证书。现在重启即重新入网、补齐 CA 并恢复。

- **断连补报包含最近成功的 cutover**：agent 重连补报时，除未完成的动作外还上报最近成功的 cutover（至多 8 条）。hub 在断连期间错过的搬迁因此得以补删源集群的孤儿 Node；补删前仍先核对机器当前归属。其它已完成的动作不补报。

- **断连补报触发的源集群旧登记补删先核对机器当前归属**：机器已搬回源集群、或归属不明（无在线会话、身份摘要缺失、CA 不在注册表）时，不再误删源集群里这台机器的 Node、CiliumNode 与 CSR；只有机器明确不在源集群时才补删。

- **hub dispatch 遇到全部被拦下的批次立即退出码 3**：`hub dispatch --wait` 的批次若因熔断或冷却全部被跳过（skipped），现在立即以退出码 3（未执行）返回并逐台打出原因；此前会一直轮询到超时后退出码 1。

- **agent 识别坏掉的本地凭据并重新入网**：启动时若证书与私钥不配对，或证书已过期，agent 现在判为未入网，用本机既有的入网 token 重新入网并覆盖这对凭据。此前这种状态下 mTLS 握手必然失败，节点无限退避且无法自行恢复。

- **agent 凭据只剩一半或读不了时重新入网自愈**：证书与私钥只剩一个、或其中一个读不了或解析不了时，agent 现在判为坏凭据并用本机 token 重新入网覆盖，不再因"文件已存在"的拒绝而永久失败。覆盖时先写信任锚再换证书与私钥，信任锚写入失败时原有凭据保持不变、下次启动仍会重试。

- **cutover 清除旧身份中途失败后重跑会续跑**：清除过程中任一步失败后，重跑现在会继续清除并正确收尾；判据文件改为最后删除，残留不再被误判为"旧身份已不存在"而永久留在节点上。
- **进度账尾部半行后的记录不再丢失**：agent 崩溃留下未换行的半行后，重启追加的新动作记录会与半行拼成一行，重开后被判坏行而丢失，同一动作重发时会被再次执行；现在重开时先补换行，新记录独立成行。
- **断连对账补删源集群孤儿**：agent 重连补报 `cutover` 成功时，hub 补删源集群里这台机器的旧登记；hub 进程重启后批次不在内存时，残留对象仍需人工清理。
- **token 解析错误不再回显 token 内容**：格式错误的 token（段数、长度、非法字符）与入网校验的拒绝文案只描述结构问题，不再把 token 原文、secret 段或凭据 ID 打进错误，避免经日志或对端返回泄漏凭据。
- **进度流订阅取消与事件发布并发时不再 panic**：`move` 的 Watch 因超时或取消而退出时，与批次发布事件竞争可能触发 `send on closed channel`，使 hub 在迁移中途崩溃；现在取消与发送互斥，已修复。

- **目标集群版本缺 gitVersion 时失败关闭**：读到合法但不含 `gitVersion` 的 apiserver 版本响应时，现在直接判读取失败并拦下批次，不再把空版本当作“目标版本不可用”放行版本门禁。

- **hub 关停时调度循环最多等 5 秒**：收到停止信号后先停服务（shutdown），再取消调度循环并等它退出，最多等 5 秒；超时只记 Warn 并继续关停，此时循环可能仍在运行，关停不会无限期阻塞。

## [0.8.0] - 2026-11-25

### Added

- **时间窗调度的评估循环（observe 模式）**：`schedule.enabled: true` 时 hub 每 `evaluateInterval` 评估一次——按日历与工作时段算出期望集群，逐台判定漂移、忙闲与截止，结论追加写入决策日志（JSON Lines，按 `decisionLogRetentionDays` 清理）。observe 只评估、不发起搬动；`mode: act` 见下条。

- **时间窗调度的 act 模式**（`schedule.mode: act`）：每个边界（07:00 与 20:00）之后、`deadlineWait` 之内，若存在漂移节点则发起一批搬动——07:00 为 mlops→maas，20:00 为 maas→mlops。每个边界至多发起一次，重启后仍生效（账本 `decisionLog` 同目录的 `.fired`）；截止之后不补跑；批次被拒（如批次锁冲突）则边界视为已消耗，交给人工。搬动与人工 `move` 走同一套校验（冷却、批次锁、就绪核对），审计中以 `scheduler` 身份记录。

- **调度边界保护期拦截人工批次**（`schedule.enabled: true` 即生效，含 observe）：窗口边界前 `protectLead` 到边界后 `deadlineWait` 之间，人工 `move` 整批拒绝（`skipped` 写明原因与重试时刻），批次锁留给定时任务；定时器自身的提交不受此限。时区/窗口配置非法时同样拒绝人工批次（fail closed）。

- **调度告警 `notifyCmd`**：配置一条外部命令（绝对路径、可执行，启用时配置校验把关），`guard_failed` / `deadline_miss` / `moved` / `move_failed` 以一行 JSON（`time`/`verdict`/`reason`）从 stdin 告给它；同一结论连续出现只告一次。命令失败或超时（5 秒）只记 hub 日志，不影响评估与搬动。

### Changed

- **搬运前检查源节点的业务负载**：源集群里调度到待搬节点上的 Pod（排除 DaemonSet、静态 Pod 与已结束的）仍在时，该台**跳过**并列出 Pod，不再静默搬走（删除源 Node 对象后这些 Pod 会失去节点，工具不 drain）。
  - 放行方式：`move --allow-workloads`（`hub dispatch` 同）。放行时实际放行的 Pod 记入审计。
  - 定时调度不能放行：提交里带 `allow_workloads` 的定时搬动整批拒绝。
  - 读不到源集群的 Pod 列表时按失败处理（失败关闭），不当作没有负载。
- **门禁新增根分区与身份残留两条判据**：`/` 空闲不足 2048MB 或读不到，`/etc/kubernetes-identities` 非空，都判为阻断（决策拍与 agent 动手前复核同一份判据）。
  - 测试节点实测（5 台）均远超阈值，且该目录不存在，本次变更不会拦下它们。

### Fixed

- **调度循环在生产入口启动**：`schedule.enabled: true` 时，`hub serve` 的生产路径 `Run` 现在会启动评估循环（此前只接在测试路径上，线上循环不会运行）。启动失败时 hub 直接报错退出，不留半个 hub。
- **视图不完整时不下结论**：清单里有节点不在 hub 视图中时，调度输出 `waiting`，不再谎报 `converged`，也不基于残缺事实判定 `act`。

## [0.7.14] - 2026-11-19

### Added

- **时间窗调度的配置段 `schedule`**（默认关闭）：时区（IANA）、工作时段 `window`（可配置，不写死）、节假日日历（必须含 `# 覆盖至`，超出即拒绝）、节点清单、`mode`（默认 `observe`：只评估不搬动）、截止与边界保护时长、决策日志保留天数（默认 90）。启用时缺少依赖项即拒绝启动。
- **节点清单解析**：每行一个节点名，拒绝一行多名、非法名、重复名与空清单。

## [0.7.13] - 2026-11-18

### Changed

- **文档目录按现行代码重组**：`docs/refactor/` 改为 `docs/contracts/`（现行契约）；历史方案、计划与旧验收记录移入 `docs/archive/`（只读）；未落地的草案放入 `docs/proposals/`；`docs/README.md` 作为按读者分类的索引。已不描述现状的调研（`nvidia-k8s-compat-research`、`nodeferry-batch-concurrency-estimate`）已删除。
- **README 重写**：补充搬运流程、不可逆窗口、前提条件、安装与快速开始、常用命令、退出码与故障排查、文档索引。
- **生成物版本锁定**：`make proto` 先校验 `protoc-gen-go` v1.36.10 与 `protoc-gen-go-grpc` v1.5.1，版本不符即失败；新增 `make proto-drift`，CI 中比对 `internal/wire` 与 `proto/` 是否一致。

### Fixed

- **CI 冒烟测试里两条早已过期的断言**：空 HOME 那条找的是 `.nodeferry/config.yaml`，而配置文件早已改名 `nodeferry.yaml`（main 的 ci 从那时起一直是红的，上一次推送也是同一步失败）；`move --config /nonexistent.yaml` 那半截更早失效——`--config` 已随角色化配置发现一起删除，拿到的是 "unknown flag" 的退出码 2，**永远假通过**。现在判当前真实行为：默认位置必须被点名；配置在但不可用时 `config check` 必须退非零并点名文件与原因。

## [0.7.12] - 2026-11-17

### Changed (BREAKING)

- **`listen.address` 改为人工指定：`hub init` 首次必须给 `--listen <IP>`，不再自动推导。** 执行机通常有多张网卡，"节点能连到哪一张"只有人知道，而推错一次的代价（证书 SAN 写错 → 所有 agent 握手失败）远高于多敲一个 IP，`hub init` 又是低频命令。
  - 取值规则（判据只有一份实现 `rolecfg.Listen.Validate`，`hub init` 与 `config check` 共用）：必须是**具体 IP 字面量**，且不是 `0.0.0.0`/`::`、不是回环、不能是域名；两处都没有时按**用法错误退 2**，并打印挑 IP 的办法（`ip route get <控制面 IP>` 的 `src`）。
  - **重跑（= 执行机升级）不给 `--listen` 时沿用配置里已有的值**；给一个**与已有值不同**的值会被拒绝，并给出"真要搬 hub 该怎么做"的步骤（地址已签进证书 SAN，改配置不改证书等于让所有节点连不上）。
  - `internal/setup` 的 `DeriveListen` / `routeSourceIP` / `Options.Dial` 接缝与 `localaddr.go` 已**整体删除**——不自留一份不跑的代码。顺带消掉了 0.7.4 起"不传 `--listen` 必然失败"（`failed to derive listen.address: apiserver address "" has no hostname`）那条缺陷：代码路径本身没有了。
- **回环地址现在被配置校验拒绝**：`listen.address: 127.0.0.1`（或 `::1`）在任何位置都是错误——节点永远连不到它。此前只有 `--listen` 会被拒，手写配置能过。
- **`ca init` 在签发前用同一份规则判一次地址**（`rolecfg.Listen.Validate`）：0.0.0.0 / 回环 / 域名都不再可能被写进证书 SAN。此前它的帮助文本就写着这类值"refused outright"，而代码里没有判——文档说得到、代码做不到。

### Changed

- **`nodeferry move --help` 重写、补上 Examples**：正文按「搬什么 / 搬到哪 / 默认流水线 / 会改变这次运行的开关 / 退出码」重排，不再把 `Flags:` 那段重复一遍；新增 9 条示例（单台且按归属推断 `--from`、清单文件成批、多个 `--node`、收窄并发 + 放松冷却、`--detach` 后用 `status --batch` 跟进、`--report` 落证据、失败后重跑同一条命令、`--keep-source-node`）。退出码 3 的含义写清楚了：整批被拒**或**每台都被跳过 = 什么都没改。
- **新增 `TestMoveHelpExamplesUseRealFlags`**：示例是纯文本，编译器管不着，写错标志名或照抄已删除的旧入口评审时未必看得出来。这条测试把每条示例真解析一遍——子命令必须存在、用到的每个 `--flag` 必须是那个子命令真有的（含继承的全局标志），示例少于 5 条也算失败（已用变异验证：把 `--force-cooling` 改错一个字即失败）。

### Fixed

- **配置与证书不再可能各说一套地址**：`hub init` 复用既有四件套时用 `identity.VerifyServerCoversHost` 核对"证书 SAN 是否覆盖本次地址"，覆盖不到就**当场报错**（此前会静默复用老证书：服务起得来、自检也过，但每个 agent 都因 `ServerName` 不匹配失败，症状离原因很远）。
- **删掉一条一直假通过的断言**：`TestHubInitAmbiguousListenNeedsDecision` 只查错误串里有没有 `--listen`，而上面那条空地址报错同样带着 `--listen`，所以它在缺陷存在期间照样通过。该用例连同有缺陷的推导路径一起删除，改由"首次必填（退 2）/ 重跑沿用 / 换地址被拒 / 坏地址被拒 / 证书 SAN 不覆盖"五组用例覆盖。

## [0.7.11] - 2026-11-16

### Changed (BREAKING)

- **命令行所有用户可见输出改为英文**：子命令的 `Use` / `Short` / `Long` / `Example`、flag 说明、帮助模板（`Usage:` / `Flags:` 等）、报错、进度行与汇总行一律英文。帮助模板与 `localizeCmdTree` 由中文改回英文。
- **报告（`--report`）里的展示值改为英文**：`cluster` 字段由中文（`搬家中 A→B` / `未接入` / `待人工确认` / `未知`）改为 `migrating A→B` / `unassigned` / `pending confirmation` / `unknown`；`reason` 等随之改为英文。**脚本请改用 `membership`（机器值，始终英文）分类**，不要解析 `cluster` 的文字。
- `movable` 字段本来就是机器值（`yes` / `no` / `unknown`），不变。JSON 的键名与退出码均不变。
- 判据用的关键串随之改为英文：验收脚本 `tools/acceptance/run.sh` 的 `cooldown` 与 `already latest` 判据；hub 的冷却拦截原因改为英文（`cooldown` / `cooling check unreadable`）。

### Fixed

- `nodes` / `status` 的判断不再比较中文显示词：可迁移判断比较 hub 的英文结论，归属分组比较结构化的 `membership`；`nodes --discover` 的内部状态改为英文稳定值（`enrolled` / `candidate` / `conflict`），显示词单独渲染。这样改显示文字不会让"要不要进清单"的判断静默失效。

## [0.7.10] - 2026-11-18

### Changed

- **所有日志统一落在 `~/.nodeferry/logs/`**（运维只看这一个目录）：
  - hub / agent 运行日志按天切分为 `hub-YYYY-MM-DD.log` / `agent-YYYY-MM-DD.log`，保留最近 14 天，过期自动删除（程序内切分，不依赖 logrotate）；
  - join 的 kubeadm 原文日志 `kubeadm-join-<unix秒>.log` 从 `toolsDir/logs` 移到 `logs/`，**不自动删除**。
- 守护进程（`hub serve` / `agent run`）的日志同时写 stderr 与当天文件；stderr 保留进 journal，作为启动失败时的兜底出口。
- `nodeferry service logs`（本机）优先读当天的 hub 运行日志文件，文件不存在时退回 journal，并在输出里标明来源。

### Migration

- 升级后 agent 启动时，旧的 `toolsDir/logs/kubeadm-join-*.log` 整体移到 `logs/archive/`（**只移不删**；同名冲突时改名保留）。
- **只对新日志生效**：不回溯迁移旧运行日志（旧版本的运行日志只在 journal 里，不做搬运）。
- 旧 join 日志不会被自动删除；排障结束后由运维人工清理 `logs/archive/`。

## [0.7.9] - 2026-11-17

### Changed

- **`nodeferry status` 的提交面行改为 `hub 可达（<hub 版本>，已运行 <时长>）`**：不再把 hub.sock 的路径打在人读视图里。路径属于实现细节，运维要看时可以用 `--report` 或直接查 socket。

## [0.7.8] - 2026-11-16

### Changed

- **`nodeferry nodes` / `status` 的默认表格去掉"归属采集"列**：归属是快照，可以合法地陈旧很久，按时间阈值提示只会制造噪声。采集时刻改在 `nodes <名字> --why`（"摘要采集于"）与 `--report` 里给出；默认视图只在归属本身不可信时给原因（未知 / 身份不齐 / 搬家中 / 归属存疑）。
- **`nodeferry nodes` 的说明列**：可搬时只写"可搬"；冷却中写"冷却中，还剩 12m（--force-cooling 可放行）"，不再是整句判据原文。
- **`nodeferry status` 改为每个已登记集群一行摘要**（0 台也保留，集群名来自本机注册表）；全部在线时不逐台列出，只列离线节点的名字与离线多久。逐台清单用 `nodeferry nodes`。

### Added

- 协议 `NodeStatus.cooldown_remaining_seconds`（`optional int64`，字段号 17）：冷却中的剩余秒数（向上取整），由 hub 在与 `movable` 同一次源集群 `Node` 读取中算出。`optional` 用来区分"旧 hub 不提供"与"0"——0 绝不能被读成"冷却已过"；冷却已过时不填该字段。旧 CLI 忽略它，新 CLI 连旧 hub 时回退到原文。

## [0.7.7] - 2026-11-16

### Added

- 全流程真机验收手册 [`docs/acceptance/procedure.md`](docs/acceptance/procedure.md)：清零基线 + 两条入口
  （默认升级、明确要求时从零）+ P0–P10 阶段判据，长期复用、每轮另写一份记录。
- 采集壳 [`tools/acceptance/run.sh`](tools/acceptance/run.sh)：按阶段跑命令、留证据、机械判退出码与
  关键串、末尾汇总；判不了的标 `未判定`，动节点的阶段要显式 `--confirm`。

### Fixed

- **`agent install` 装到执行机自己时不再崩**（真机 2026-11-16）：清单里含本机时走的是进程内 hub 签发
  入网凭据，而这条 CLI 路径没有建日志器（`LocalHub.Log` 是 nil 的 `*slog.Logger`）。带类型的 nil 装进
  接口后不等于 nil，`hub.New` 里 `opts.Log == nil` 判不出来，签发成功那一刻的 `s.log.Info` 直接 SIGSEGV
  （退出码 2 + 满屏栈）。现在 `hub.New` 把两种"没给日志"（无类型 nil、带类型的 nil）都归一成丢弃式
  日志，`LocalHub.EnsureToken` 缺省用进程默认日志器；并补上这条路径此前完全没有的回归测试。
  - 判据：`go test ./internal/lifecycle/ -run TestLocalHubEnsureToken`——回退修复即 SIGSEGV。

## [0.7.6] - 2026-11-15

### Fixed

- **搬完之后归属不再停在旧集群**（真机 2026-11-15）：`move --node cn-192-168-3-53 --to mlops` 全部动作
  成功后，`status` / `nodes` 仍说它在 `maas`、而且"可迁移=是"——同一台机器上 `kubectl get no` 已经
  看不到它了。根因不是判据，而是判据的**输入**：hub 手里的身份摘要是一份 per-connection 快照，只由
  `Hello` 写入，搬完之后没有任何东西让它更新（agent 证书有效期 8760h，重连可能远在天边）。现在：
  - **改了就重新声明**：`cutover` / `join` / `reset` 跑完之后（成功与失败都算），agent 在**同一条
    连接上**用新增的 `ReportIdentity` RPC 重新声明一次身份；hub 按采集时刻**单调合并**，旧摘要一律
    不采纳（`accepted=false` 如实回给节点）。不采用周期性重采（心跳只表达"通道活着"），也不采用
    搬完强制重连（断开会把动作流一起废掉，搬运中途断流发不下去后续动作）。
  - **facts 回执也并入视图**：`facts` 的结果里本来就有归属判据的全部输入，因此 `nodeferry hub dispatch
    --action facts` 现在是一根**手动刷新**杠杆（回执一回来视图就跟着节点的事实走）。
  - **快照有多旧一眼可见**：`status` 与 `nodes` 的默认表格新增"归属采集"列（`15:04:05（12s 前）`，
    没上报过为 `—`）——真机那次表上连一句提示都没有，人只能开始怀疑数据坏了。
  - **资产视图与提交面同判**：缺省 `--from` 推断出来的源集群里没有这台机器的登记时，`nodes` 不再
    说"能搬"（改成 `未知` 并说明快照采集时刻），与 `move` 的整批拒绝完全一致——否则表说能搬、
    提交却被拒，两边都没法信。
- **`collected_at_unix = 0` 不再被当成"1970 年采的"**：线格式里"没带时刻"是 0，而 `time.Unix(0, 0)`
  不是 Go 的零值时间，用 `IsZero()` 判会把"这次声明没带时刻"读成一个看似合理的旧时刻。现在由
  `nodefacts.Identity.HasCollectedAt()` 统一判定；没带时刻的声明一律拒绝（`InvalidArgument`），
  也绝不覆盖视图里已有的摘要。

## [0.7.5] - 2026-11-15

### Changed

- **`move` / `hub dispatch` 的 `--from` 改为可选**：缺省时 hub 按每台机器的**当前归属**推断源集群
  （用节点上报的 kubelet CA 指纹命中注册表——与 `nodes` 里"身份=<集群>"同一份判据），并把推断值
  记进批次（`SubmitResponse.from_cluster`、报告与审计一致）。推不出来时**整批拒绝**（退 3）并逐条
  说明：归属未知/不齐/搬家中/未接入、清单里写的是在线视图不认识的 node 名、或一批分属两套集群
  ——这些场景显式写 `--from` 即可继续（孤儿机器、窗口内中断、跨集群分批依然靠它）。
  收益不只是少打一个参数：冷却判据读的就是 `--from` 指的那个集群的 Node 年龄，而 hub 从不核对
  它与机器真实归属是否一致——写成一个存在但不相干的集群时，判据会以"源集群里没有这台机器的登记"
  空读通过（`submit.go` 的 `errSourceNodeAbsent`，那是为"重跑同一条命令"设计的正常路径），
  护栏被静默旁路；改成推断后这个输入变成 hub 自己核对过的答案。显式 `--from` 仍然优先。
- **推断值多一道核对**：源集群是推断出来的、而那个集群里**没有这台机器的 Node 登记**时整批拒绝（退 3），
  理由带上"hub 手里的身份摘要是什么时候采的"。真机 2026-11-15 就是这么发现的：机器刚搬进 maas、
  agent 还没重连，hub 的归属快照仍是 mlops，而 mlops 里那条登记已被上一次搬离清掉——冷却判据于是
  "不适用"，一条"刚搬来的不马上再搬走"的护栏被静默摘掉。显式 `--from` 不做这道核对（写对方向时，
  冷却判据读的就是真实源集群，护栏照常生效）；只读的 `facts`/`verify` 批次也不做（排障不该被挡）。

## [0.7.4] - 2026-11-15

### Removed

- **`deploy/` 整套部署脚本与单元模板（P6，2026-11 开发期）**：`hub-install.sh`、`agent-install.sh`、
  `agent-ctl.sh`、`deploy/systemd/*.service` 与 `deploy/README.md` 全部删除。安装与生命周期只剩
  **二进制一条路径**：执行机 `hub init`（装自己、写单元、起服务、自检），节点 `agent install`
  （推二进制 + 投放凭据 + 本机安装 + 接入自检），体检 `agent doctor`，服务与日志 `service`，
  升级 `agent upgrade`，卸载 `agent uninstall`，候选发现 `nodes --discover`。
  systemd 单元文本改由 `internal/systemd` 一处成文写出；仓库根的 `install.sh` 保留——它是"机器上
  还没有 nodeferry"时把第一份二进制放下去的引导脚本，每个装机现场最多用一次。

### Added

- **[设计稿：SSH 化的安装与生命周期管理](docs/archive/plans/design-lifecycle-ssh.md)**：把执行机与节点两侧的
  安装、升级、卸载、体检、服务与日志收进 `nodeferry` 一个二进制——`hub init` 装好执行机，
  `agent install|doctor|upgrade|uninstall` 与 `service status|restart|logs` 全部由执行机经 SSH 远程完成，
  节点侧不需要手工步骤、也不手写配置；用户只提供 kubeconfig 与节点清单（k8s Node 列表生成候选 +
  人工清单文件）。业务面（迁移、facts、就绪核对、批次）仍只走 agent 的动作通道。设计已对齐，
  实现顺序见[开发计划](docs/archive/plans/dev-plan-by-boundary.md) §12（该文 §10 是摘要），按 P0–P6 六个阶段落地。

- **`nodeferry nodes --discover`：装机候选从集群 API 来（P5，2026-11 开发期）**：
  没装 agent 的机器在 hub 的在线视图里根本不存在，而"哪些机器还没装"正是装机前唯一要知道的事——
  因此 `nodes --discover --in <集群>` 改读**归属集群的 API `Node` 列表**，逐条与在线视图
  **先按 IP、再按 node 名**对齐：对齐不上的就是候选。在线但归属**别的集群**的机器单列一类
  （既不是候选也不该去装——那多半是搬迁未完成）。
  `--plain` **只打未接入的那些**（每行一台，直接喂 `agent install --from-file`），
  汇总与注释走 stderr；本命令只读：不改名单、不装东西、不碰节点。hub 连不上退 4
  （要对齐在线视图，否则分不清"接没接入"——猜错会让人去重装已经在跑的机器）。
  代码：`internal/cli/nodesdiscover.go`、`internal/hub`（`ClusterClient` 与 hub 内部同一份构造）。

- **`nodeferry agent upgrade` 与 `nodeferry agent uninstall`：升上去与卸干净（P4，2026-11 开发期）**：
  `agent upgrade --node|--in|--from-file` 把节点上那份二进制换成**执行机上正在运行的那一份**——
  推临时路径 → 节点侧 sha256 比对 → 同目录 tmp + `rename` 原子替换 → 旧版备份 `nodeferry.bak` →
  重启服务并等它变成 active。执行升级的是**推上去的那份新二进制**（升级逻辑属于要装上去的版本）；
  内容一致时**什么都不做**（不换 inode、不重启服务）；**不自动回滚**，报告里写清备份在哪；
  升级**不碰 hub**，所以 hub 挂着也能升级；没装的机器直接拒绝（那该用 `agent install`）。
  `agent uninstall --node|--from-file [--keep-registry]` 把安装反过来做干净：停服务 → 删单元 →
  `daemon-reload` → 清 `~/.nodeferry` → **复核**目录与单元真的不在 → 从执行机的 `identity.enrolled`
  撤销这几台的 machine-id 并重启一次 hub（`--keep-registry` 时名单一个字都不动）。已经干净的机器
  不装作做了事，也不算失败（幂等）。退役不是一条命令：先 `uninstall` 卸干净、再用 `move` 挪机器。
  两份报告 kind `agent-upgrade` / `agent-uninstall`，退出码 0 / 1 / 2 / 4 / 5。
  代码：`internal/lifecycle/agentupgrade.go`、`internal/lifecycle/agentuninstall.go`、`internal/cli/agentupgrade.go`。

- **`nodeferry agent doctor` 与 `nodeferry service`：体检与养机器（P3，2026-11 开发期）**：
  `agent doctor --node|--from-file` 只读体检——机器身份、配置、目录权限（0700/0755）、关键文件
  （凭据与私钥必须 0600）、单元与服务状态、接入自检（`agent run --once`），FAIL 退 1。
  它**不推任何文件、不改任何配置、不重启任何服务**：“这台机器还没装”是一条结论（退 1）而不是工具故障；
  服务已经在跑时接入自检记 **skip**——体检不扰动被测对象，而“没查”与“查过没问题”必须分得开。
  `service status|restart|logs [--node <地址> | --in <集群>] [--lines N]` 一个命令管两种机器：
  不给 `--node`/`--in` 就是**本机 hub**（直接 `systemctl` / `journalctl`，不经 SSH），给了就是**节点上的
  agent**（经 SSH 调节点本机的 `agent service --local`，远程仍然只跑 nodeferry 自己的子命令）。
  `status` 在报告现状（单元没在跑也是成功回答，原文照打），`restart` 在改变现状（`systemctl restart`
  返回 0 不等于服务好了，必须轮询到 active，否则算失败并把日志尾巴带上）。报告 kind `agent-doctor` /
  `service`，退出码 0 / 1 / 2 / 4 / 5。
  代码：`internal/lifecycle/agentdoctor.go`、`internal/lifecycle/nodeservice.go`、`internal/cli/agentdoctor.go`、`internal/cli/service.go`。

- **`nodeferry hub init`：执行机一条命令装好（P1，2026-11 开发期）**：从 kubeconfig 一路做到
  "hub 在跑"——登记集群 → 从**到 apiserver 的路由源地址**推出 `listen.address`（多张网卡推出不同结果时
  必须 `--listen` 指定，绝不猜）→ 建 CA 与服务端证书（SAN 取该地址）→ 落盘配置与登记凭据 →
  把**正在运行的这一份二进制**装到 `~/.nodeferry/bin/nodeferry`（旧版留 `.bak`）→ 成文并安装
  systemd 单元 → 启动 → 自检（配置过运行期校验 + 提交面 socket 真的连得上）。
  幂等：重跑逐项报"已是最新"，内容一致不重写文件、也不重启在跑的 hub；**重跑永不重建 CA**。
  `--dry-run` 只推导并打印计划；退出码 0 / 1 / 2 / 4（新增的 5 只属于连不上节点的场景）。
  `config init` 与 `ca init` 保留为低层命令，与 `hub init` 调用**同一份实现**。
  代码：`internal/lifecycle` / `internal/setup` / `internal/identity` / `internal/payload` / `internal/systemd`。

- **`nodeferry agent install`：节点一条命令装好并接入（P2，2026-11 开发期）**：执行机经 SSH（系统
  `ssh` / `scp`，沿用运维现有 key）把节点从“刚上电、只有一个 IP”推到“agent 在跑并接进 hub”，
  节点侧零手工步骤。四轮编排（`internal/lifecycle`）：① 逐台推二进制并 `sha256sum` 校验、
  让节点报出自己的 machine-id 与现状；② 把这批 machine-id **一次性**登记进 `identity.enrolled` 后
  **重启一次 hub**（hub 没有配置热重载）；③ 逐台取/签一次性入网凭据（已存在则沿用）；
  ④ 凭据**经 stdin** 交给节点上刚推过去的那份二进制，由它在本机完成写入（二进制、`agent.yaml`、
  单元、`agent run --once` 接入自检、起服务）。一台失败不停，末尾逐台汇总；
  幂等：重跑逐项报“已是最新”，不重写文件、不重启服务、名单没变就不重启 hub。
  `--dry-run` 不碰任何一台节点；`--report` 每台一条 `operations[]`。
  退出码：0 / 1（节点上执行失败）/ 2 / 4 / 5（SSH 连不上——那台机器没有被碰过，重跑即可）。
  节点本机形态 `agent install --local` 是同一份实现的节点侧入口（凭据走 stdin，stdout 只出四行 kv），
  供执行机调用与现场排障。代码：`internal/lifecycle/{ssh,agentinstall,agentlocal}.go`。

### Changed

- **生命周期管理先收口契约与计划（P0，2026-11 开发期）**：新增退出码 **5 = 连不上节点（SSH 不可达）**（既有 0–4 语义不动）；`contract-cli-errors.md` §2 命令面补上 `hub init` / `agent install|doctor|upgrade|uninstall` / `service` / `nodes --discover`；`contract-report.md` 新增 §4 `operations[]`（生命周期留痕字段，含幂等判据 `changed`）；[开发计划](docs/archive/plans/dev-plan-by-boundary.md) 新增 §12 承接一期顺序与出口条件（设计稿 §10 降为摘要），并把 §11.3 末行的"无 SSH 残留"判据限定在业务面。同批拍板：`listen.address` 由 `hub init` 从路由源地址推导（`--listen` 可覆盖）、`hub init` 重跑永不重建 CA、登记名单靠"先登记 → 重启一次 hub → 再入网"生效、SSH 走系统 `ssh`/`scp`（沿用运维现有 key，`BatchMode=yes` + `StrictHostKeyChecking=accept-new`）。

### Fixed

- **SSH 通道把 stdout 与 stderr 合并了**：节点本机形态把数据放 stdout、人读文本放 stderr，
  而 `SSHSession` 用合并输出当返回值，于是所有解析器都会读到人话——真机部署 0.7.4 时
  `agent upgrade --from-file` 五台机器全报"节点侧输出了无法解析的一行 …（这一般是版本不一致）"，
  而节点上其实一个字节都没动。现在 SSH 会话只取 stdout，stderr 只在失败时拼进错误信息。
- **`nodes --discover` 把已装好的机器当成候选**：在线视图的 `Address` 带着 agent 拨号的临时端口
  （`192.0.2.50:57300`），而 API 侧给的是裸 InternalIP——IP 这条对齐路永远走不通，只能靠名字兜底
  （真机 2026-11-15 踩过：5 台已接入的机器整批列进候选，汇总还写着"已接入的不打进 stdout"）。
  现在按主机部分对齐，名字只作兜底。
- **`agent install` 会用目标地址盖掉已登记的名字**：`identity.enrolled[].name` 是人的抓手
  （预登记时写下、清单与 `nodes <名字>` 引用它），而 install 传进来的是"这次用的目标"（常常是 IP）。
  真机 2026-11-15 踩过：一次 `agent install --from-file`（清单里是 IP）把 5 台机器从
  `cn-192-168-3-50` 之类改成了 IP，引用旧名字的清单会静默失效。现在名字为空时才填，已有名字不动
  （要改名就直接改 `nodeferry.yaml`）。
- **`nodes --discover` / `nodes --movable` 在 kubeadm 的 kubeconfig 上用不了**：集群短名是从文件路径推导的
  （kubeadm 的集群名 `cluster.local` 是通用名，被 `setup` 判为不能用，于是 `…/maas.conf` → `maas`），
  而代码要求 kubeconfig 里有一个**同名 context**——context 名（`kubernetes-admin@cluster.local`）与文件路径
  毫无关系，两者永远对不上。现在名字对不上且**文件里只有一个 context** 时回退到它（那时这个文件不可能是
  别的集群的）；多个 context 仍然报错，并给出 `kubectl config rename-context` 这条修法。
- **`agent install` 的报告永远说 `changed=false`**：执行机看不到节点上的文件，"这次动没动过"只有节点那一端
  说得准，而节点侧的 stdout 里没有这一项，于是重跑与"真的写了凭据/配置/单元"在报告里长得一模一样
  （真机 2026-11-15 踩过：五台机器都新写了 `enroll.yaml`，报告却全是"未改动"）。现在节点侧在真装时多报一行
  `changed=<bool>`（`--dry-run` 不报，更旧的节点不报时按"不知道"处理，不冒充"没改动"），报告与那一步的措辞都听它。
- **`agent doctor` 把"证书权限 0644"当成问题，而 identity 层就是按 0644 写证书的**：于是每一台健康
  节点都报一条永远修不掉的 FAIL（真机 2026-11-15 看到 5/5 台全红）。体检现在按"秘密 0600、证书 0644"
  判：入网凭据与 agent 私钥 0600，agent 证书与信任锚 0644——与 `identity` 的 `fileModeCert` 一致。
- **`--in <集群>` 把 hub 在线视图里的临时端口当成了 SSH 目标**：在线视图的 `Address` 是 hub 看到的
  对端地址（`192.0.2.50:57300`，端口是 agent 拨号时的临时端口），`agent upgrade --in maas` 于是
  报 `scp: dest open "57300:/tmp/…": No such file or directory`。现在只取主机部分（没有地址时退回名字），
  并补了 IPv6 括号形式的处理。

## [0.7.3] - 2026-11-15

### Added

- **`nodeferry nodes`：资产视图**——一条命令回答现场最常问的那句"cn01 此刻在 maas 还是 mlops"。
  点查（`nodes cn01`，名字 / IP / machine-id 都认）与筛候选（`--in <集群>` / `--movable`）；`--why` 附逐条
  依据（身份 / 指向 / 在线与动作流 / 冷却 / 名单 / 摘要时刻），`--plain` 每行一台、可直接重定向成
  `move --nodes` 的清单文件。退出码 0 / 1 / 2 / 4，**永不退 3**（只读查询，不碰节点、不提交批次）：
  点查未命中退 1（脚本里拿到空输出却退 0 会把打错的名字伪装成"这台不在集群里"），`--in` 的集群名
  不存在退 2（错误里列出可用集群名），筛出空退 0。筛空时会逐台说明候选为什么没通过——"筛出 0 台"
  配上"mlops 2"会让人以为工具坏了。
- **归属视图（这台现在算谁的）**：agent 在 `Hello` 里自报一份只读、极轻的身份摘要（CA 指纹 /
  `kubelet.conf` 在不在 / 客户端证书 CN / kubelet 是否在跑 / 代理 upstream / 窗口凭据 / 采集时刻），
  hub 用它与执行机注册表推出 `assigned` / `incomplete` / `unassigned` / `unconfirmed` / `migrating` /
  `unknown`。要么是某套集群的完整成员，要么明确说出是哪一种"不齐"，不再需要人翻注册表比对 CA 指纹。
- **可迁移候选清单**：`nodes --movable` 给出三态结论 `yes` / `no` / `unknown` 与最短原因。判据与
  受理共用同一份实现（在线且有动作流、在预登记名单内、不在冷却期、不在正在跑的批次里）；`unknown`
  的含义是**判据读不到**（例如归属集群的 API 连不上），**不算可迁移**。只看静态条件——节点上有没有
  在跑的活不在判据里，`--why` 会明确写出"未核对：节点上的负载"，所以它是候选清单，不是"可以动手"的批准。
- `--report` 新增 `nodes[].cluster` / `membership` / `movable` / `movableReason` / `identityAt`
  （字段只增不改；`identityAt` 是摘要的采集时刻，读报告的一方别把它当实时状态）。

### Changed

- **`status` 的节点表新增"集群"列与一行汇总**（没有归属的那几类按词归类，那才是要找的），header 补上
  hub 版本与已运行多久（"批次怎么没了"的第一解释），连不上 hub 的提示与 `move` / `hub dispatch`
  合并成同一句。行的取值与 `nodes` **完全一致**（同一份取值层）：`status` 不逐台判可迁移——判可迁移
  要读每套集群的 API，某套集群半死不活时会把这张表也拖住。
- **命令帮助收敛为一屏中文**（做什么 / 必须知道 / 退出码）：`--help` 从"贴一段实现说明"变成能一眼看完的
  用法；根命令补上上手顺序（`ca init` → `config init` → `config check` → `hub serve`）。
- **`--log-level` / `--log-format` / `--quiet` 成为真正的全局标志**：`completion` / `help` 这类没有自己
  pre-run 的命令也会校验，写错的值按用法错误退 2（此前只在部分命令上生效）。
- `version` 输出第 2、3 行改为「协议版本 … | 支持形态 …」与「K8s 门禁放行 …」；**第一行机器可读的形状
  （`nodeferry <x.y.z> (commit …, built …)`）不变**——发布工作流用 `awk 'NR==1 {print $2}'` 与标签比对。

### 迁移（0.7.2 → 0.7.3）

**没有配置变更**（0.7.2 的"每台机器一份文件"继续有效），按老规矩**hub 先行、agent 随后**（版本协商
要求两边版本相等，顺序反了会互相拒绝）：

1. **执行机**：`sh deploy/hub-install.sh update`。若节点还没跟上，先把 `minAgentVersion` 临时写成
   `0.7.2`（留空 = 跟随 hub 自身版本），否则新 hub 会把未升级的节点挡在门外。
2. **节点**（逐台，不必停机）：`sh deploy/agent-install.sh update`。
3. **就绪后收紧**：`nodeferry nodes` 看到全部节点都报出了归属、`agent-ctl.sh doctor` 全过之后，把
   `minAgentVersion` 改回 `""` 并重启 hub。

**还没升级的 agent 会显示"未知"**：旧 agent 不上报身份摘要，`nodes` / `status` 的"集群"一列显示 `未知`，
可迁移显示 `否` 并写明"这台没有上报身份摘要……先升级这台节点的 agent"（不确定就不许搬，与"判据读不到
不能当通过"同源）。这是预期行为、不阻断连接——agent 升上来重连后会自动补上，归属随即变成集群名。

### Fixed

- **补上版本协商缺的那一半测试**：既有用例只覆盖"agent 版本高于 hub"，而"hub 已升级、agent 还是旧
  版本"这条最平常的升级路径没人钉住。新用例断言 hub 明确拒绝并回报该升到哪个版本、被拒的 agent
  **不进在线视图**（这正是"节点怎么全没了"的现场）、以及按迁移说明放宽 `minAgentVersion` 后它能
  立刻连上（归属未知 → 可迁移否，原因指出先升 agent）。

## [0.7.2] - 2026-11-15

### Changed

- **配置面收敛成"每台机器一份文件"**（**破坏性变更：升级步骤见本节末尾的"迁移"**）：执行机上的 hub 与
  `move` / `status` / `hub dispatch` 合并读同一份 `~/.nodeferry/nodeferry.yaml`（原 `hub.yaml`），`move`
  的 `timeout` 收进它的 `move:` 子段；节点的 `agent.yaml` 不变。提交面 `socket` 从此**只有一处**——
  "hub 监听 A、客户端连 B"这类只能靠日志猜的假故障在结构上不再可能。`move` / `status` / `hub dispatch`
  只校验 `socket` 与 `move` 段（不要求 `listen.address`/名单/证书就绪），所以执行机还没配完时 `status`
  依旧能用来排障。示例见 [`examples/nodeferry.yaml`](examples/nodeferry.yaml)（新 schema）与
  [`examples/agent.yaml`](examples/agent.yaml)（新增）。

### Removed

- **删掉 v0.6.x 的旧配置 `~/.nodeferry/config.yaml` 与整个 `internal/config` 包**：过渡期已结束——这份
  文件最后只剩下"给 `move` 当集群非空的门禁"和"给 `--config` 找个落点"两个用途，而它自己的 `Registry()`
  早已没有任何调用方。`config init` 不再生成它。
- **删掉 `~/.nodeferry/move.yaml`（`internal/rolecfg/move.go`）与根命令的 `--config` 标志**：`move` 不再
  有自己的文件；`--config` 会让人以为配置位置可选，而落点一直是固定的 `$HOME/.nodeferry/`（一份文件、
  没有第二个开关）。
- **删掉只为生成旧配置存在的 `setup.Render`、`setupNoClusters`、`App.Cfg` 与零调用的 `App.Registry()`**。

### Fixed

- **`move` 的用法错误不再被"配置读不到"抢先**：标志校验移进 cobra 的 `Args`（执行顺序：校验参数 →
  读配置 → `RunE`），写错参数的人先拿到退出码 2，而不是一个会把人引向环境排查的报错。

### 迁移（0.7.x → 0.7.2）

**顺序是 hub 先行、agent 随后**——更新的 agent 会被旧 hub 拒绝，反之亦然，所以顺序不能反（见
[身份与协议契约](docs/contracts/contract-identity-protocol.md) §3.1）：

1. **执行机**：`mv /root/.nodeferry/hub.yaml /root/.nodeferry/nodeferry.yaml`，把 `~/.nodeferry/move.yaml`
   与 `~/.nodeferry/config.yaml`（若存在）删掉；在 `nodeferry.yaml` 里把 `minAgentVersion` 临时写成旧版本
   （例如 `minAgentVersion: 0.7.1`）——否则新 hub 一起来就会把所有还没升级的节点挡在门外。然后
   `sh deploy/hub-install.sh update`（换二进制 + 单元 + 重启）。
2. **节点**（逐台，不必停机）：`sh deploy/agent-install.sh update`。`agent.yaml`、`pki/`、`enroll-tokens/`
   都不用动；脚本发现 `agent.yaml` 与模板一致时会明确写"已是最新（内容一致，未改动）"。
3. **就绪后再收紧**：`nodeferry status` 看到全部节点都是新版本、`agent-ctl.sh doctor` 全过之后，把
   `minAgentVersion` 改回 `""`（留空 = 跟随 hub 自身版本）并重启 hub。这一步是"最低支持版本"的**提升**，
   它是人的决定，不是升级动作的副作用。

### Added

- **部署面 `deploy/`**：hub 与 agent 的 systemd 单元，执行机脚本 `hub-install.sh`、节点脚本 `agent-install.sh`（目录规范 / install / update / uninstall + 接入自检）与 `agent-ctl.sh`（`doctor` 只读体检），以及 `deploy/README.md`（该目录已在 P6 整体删除，那套脚本的职责由 `hub init` / `agent install` 等子命令接管，见 `[Unreleased] → Removed`）的部署步骤（执行机与节点各一段可直接照抄的命令序列）。二进制的安装规则仍只有 `install.sh` 一份，新脚本只调用它。

## [0.7.1] - 2026-11-14

### Changed

- **文档按 v0.7 重构后的实现逐条校正**（`README.md`、`docs/runbook.md`、`docs/requirements.md`、
  `docs/design.md`）：删掉"两侧控制面 `/readyz` 是硬门禁"的说法——hub 从不探集群 `/readyz`
  （`cluster.ReadyZ` 没有调用点），判据是"这次要用到的 API 调用成不成功"；把 GPU 供给方、Cilium IPAM
  归属、非 DaemonSet 负载三条**未接线**的判据明确标成人工核对清单，并登记进 `docs/requirements.md` §I；
  同步冷却/熔断/批次锁与退出码 0–4 的口径、`join`/`verify` 的实际判据（8 项节点本地检查）、
  `containerd ≥ 2.0.0` 门禁与安装路径。**这一版改的是文档与文案，行为一个字没动。**

- **`docs/verification.md` 归档为 `docs/archive/verification.md`**：实测数字与当时的结论**原样保留**
  （改写等于篡改历史），只同步了因搬家而失效的相对链接；`README.md` 与 `docs/runbook.md` 里仍在用的
  "约 40 秒/台"补上指向该记录的溯源链接。

- **`config init --help` 的说明改对**：`~/.nodeferry/config.yaml` 是 `move` 启动时会加载校验的 v0.6.x
  旧配置，`config check` **不读**它（`configcheck.go` 的 PreRun 直接返回），原文写成"config check 会读它"。

- **退出码 3 的说明改准**（`exitcode.Text` 与根命令帮助）：批次锁争用、整批被就绪核对拒绝，或全部节点
  被跳过（冷却/熔断）——与 `docs/contracts/contract-cli-errors.md` 和 `move` 的实际分支一致；原文的
  "节点未连上"会把一种成因说成独立情形。

- **`internal/gate` 的 CNI 插件注释改对**：`requiredCNIPlugins` 随基线形态（kubespray 的 Cilium 部署）
  落到 `/opt/cni/bin`，不由 nodeferry 下发——staging 下发已随 U5 删除，注释还留着旧形态。

- **`make probe` 从"跑不通的目标"改成能用的**：原命令 `move status` 早已不存在（`make help` 里一直挂着
  一条必然失败的目标），改为 `hub dispatch --node … --action facts --from … --to … --wait`，语义仍是
  "只读查看单台节点现状"，参数守卫与 `hub dispatch` 的必需参数对齐。

- **Release 正文里的部署路径改对**：从 `scp` 到 `/usr/local/bin/nodeferry` 改为 runbook §0.1 的
  `sh install.sh install`（装到 `/root/.nodeferry/bin/nodeferry`，该目录不在 `PATH` 上，调用写绝对路径）。

### Added

- **`docs/archive/` 归档目录与索引**（`docs/archive/README.md`）：写明收录范围、每个文档的归档原因、
  当前替代文档，以及"归档文档只改路径链接、不动内容"的维护约定；首个归档文档是 `verification.md`，
  `docs/research/` 与 `docs/archive/plans/dev-plan-by-boundary.md` 里的引用一并收敛到新路径。

## [0.7.0] - 2026-11-14

### Changed

- **`tick-win.sh` 的并发度仍默认钉 1，但 crontab 显式给 `CONCURRENCY=100`**（可用
  `CONCURRENCY=<1-100>` 覆盖，坏值退 2 并告警）。0.6.0 起 `--nodes` 路径默认取 `move.concurrency`
  （默认 4），ferry 只有 3 台、`→ maas` 还带 `--force`，跟随默认值等于让三台同时进不可逆窗口，
  与"爆炸半径 1 台"的既有口径不符，所以脚本的默认值不变。2026-11-13 起 crontab 两格显式给 100：
  注意**实际并发 = `min(CONCURRENCY, 清单台数)`**，清单仍是 3 台时等价于并发 3，与 11-11/11-12 已实测
  跑通的值一致，只在清单长大时才真正生效。证据：2026-11-12 07:00（0.6.0 首次 `--force`）的
  `执令：` 行没有 `--concurrency`，日志写着"并发 3，最坏 3 台同时处于不可逆窗口"（3/3 成功、48 s、
  退出 0）；同日 `DRY_RUN=1` 预演带上 `--concurrency 1`，工具回显"并发 1（最坏 1 台同时处于不可逆
  窗口）"，零副作用。

- **并发硬上限 16 → 100**（`config.MaxConcurrency`；`deploy/scheduled-ferry/tick-win.sh` 的
  `CONCURRENCY_MAX` 同步为 100）。动机是生产要迁几百台节点，16 会先成为工具层的堵点。**语义一个字
  没变**：该值仍等于"最坏情况下同时处于不可逆窗口的机器数"，超限仍按用法错误退 2 而不静默钳值。
  上限现在只在一处定义（`config.MaxConcurrency`），CLI 帮助文本改为**引用常量**派生、不再硬编码
  数字——16→100 那次就是因为帮助文案写死而漏改。证据：`--concurrency 100` 被接受（预检正常执行）、
  `--concurrency 101` 报"合法区间 1-100"退 2；清单 3 台时 `DRY_RUN=1` 预演回显"并发 3"。

- **`tick-win.sh` 抬高文件描述符上限**（`ulimit -n 65535`）。cron 继承 systemd 的
  `DefaultLimitNOFILESoft=1024`，而每个并发 SSH 在父进程占约 3 个管道 fd（stdout/stderr/stdin），
  加上 HTTPS 连接与日志，几十并发就会撞到。实测 `sh` 下 1024 → 65535（硬限 1048576）。

### Fixed

- **`tick-win.sh` 的人读日志现在记下真正执行的命令**（`执令：…`）。此前只写一行任务标题，边界核对时
  无法从日志确认"这次带没带 `--force`"，只能读代码推断。现可直接 grep，试验台也把它做成断言。

- **`internal/move` 的假 SSH 客户端超时给足（2s → 30s），消除一个真实的 flaky**。那些测试验的是
  "命令怎么跑、结果怎么判"，不是"多久算超时"；而假 ssh 是个 `/bin/sh` 脚本，机器在 `-race` 且全包
  并行时，一次正常的进程启动会偶发超过 2s，被判成超时（本机实测约 50% 概率失败，报
  `命令在 node1 上超时（2s）`）。同类假阳性在 `internal/sshx/sshx_test.go:101` 早有记录、那里也已把
  超时给足到 30s，只有 `internal/move` 这两处漏了。超时现在收敛成共享常量 `fakeSSHTimeout`，
  避免再各写各的。修后连跑 5 次全包 `-race` 全绿。

## [0.6.0] - 2026-11-11

### Added

- **批量并发 `move`（`--concurrency` / `move.concurrency`，默认 4、上限 16）**：`--nodes` 路径
  从"一台一台进不可逆窗口"改成"同时最多 N 台"。N 直接等于**最坏情况下同时在 limbo 的机器数**，
  所以上限是硬的：`--concurrency 17` 按用法错误退 2，而不是静默钳到 16（钳值会让人以为"我设的 100
  生效了"，而那是两次完全不同的作业）。需求动机是 100 台量级：按单台 38.4–43.2 秒算，串行约 67
  分钟，并发 4 约 17 分钟。三条语义一个字没动：**一台失败不中断其余**（有意不做 fail-fast）；结果表
  与 `--report` 的 `items[]` **恒按列表顺序**（与完成顺序无关，保序靠按下标写回而不是 channel）；
  **中断只对"没轮到的"停投喂，在跑的会被取消当前步骤**：没轮到的记 `interrupted`（从未被碰过）；
  已经在跑的（实测打断点是 `cutover` 里的"停 kubelet"）会停在中间态并记成 `failed`，要人跟进；
  唯一的例外是凭据清理——`join-env` 与 bootstrap token 的删除走 `WithoutCancel`，中断后也会执行完，
  不会在控制面磁盘上留下明文 token。并发只改变"同时有几台在窗口里"，不改变任何一台内部的步骤顺序——"顺序即
  安全"约束的是单台内部的 `target-prep`（token 等）→ 破坏性步骤顺序。日志按节点归因（每条都带
  `node`/`nodeName`），失败不中断其余也不会把别人的输出搅成无法归属的一团。
- **按时间窗自动切换的 cron 入口 `deploy/scheduled-ferry/tick-win.sh`**（附日历模板
  `calendar.example.tsv`）。生产要求是"工作日 07:00–20:00 GPU 节点在 maas、其余时间（含节假日与
  周末）在 mlops"，而原来的 A/B 两个脚本只会沿固定方向往返。现在方向由"当前时刻 + 日历"算出：
  窗口内期望 maas（`mlops→maas`，带 `--force`），窗口外期望 mlops（`maas→mlops`，绝不 `--force`）；
  crontab 只需 `0 7` / `0 20` 两条，且每天都触发（调休可能落在周末、假日可能落在工作日），
  非窗口时刻的触发退化成只读验收。日历里 `# 覆盖至 YYYY-MM-DD` 是硬门槛：缺这行或已过期一律
  拒搬并告警——否则 2027 年安排没补进来时，元旦会被当成普通工作日搬走。
- **`tools/docscheck` 多查一件客观可判定的事（检查 E）**：`tick-a.sh` / `tick-b.sh` / `tick-win.sh`
  各带一份"报告 → 12 列台账"的 jq 程序，列序是跨脚本契约，此前只能靠人眼同步。现在逐字比对
  （忽略缩进），某一份单独改列就会被 `make docs-check`（已在 `make ci` 里）拦下。

### Changed

- **`elapsedMs` 改为真实流逝（口径不变，实现修正）**：报告头与 `summary` 的 `elapsedMs` 一直是
  "本次实际总耗时"，但实现是**逐台求和**——串行时二者碰巧相等，并发之后会差 N 倍（4 台各 40 秒
  会报 160 秒）。现在按 `startedAt` 到收尾的墙钟计算；逐台耗时仍在 `items[].elapsedMs` 与结果表
  的"耗时"列里，没有丢。`schema` 仍为 `nodeferry.report/v1`，不新增时间字段。
- **中断时的退出码优先级：被碰过的机器算失败**。SIGINT/SIGTERM 一取消 ctx，**在跑的步骤立刻中止**
  （实测打断点是 `cutover` 里的"停 kubelet"），这几台记 `failed`（它们可能停在 limbo）；`RunBatch`
  要等这些 worker 把取消结果交回之后才返回，因此批次锁一定晚于最后一台释放。进程退出码与报告
  `exitCode` 都按"失败优先"给 **1**；只有"一台都没失败、只是没轮到"才是 **3**——此前中断一律退 3，
  既与报告里按内容算出的 `exitCode` 打架，也会让看表的人以为那几台没动过。未启动的仍标 `interrupted`。
- **报告新增 `concurrency` 字段**：本次批量实际使用的并发度（单台路径与 `kind=status` 缺省，
  `omitempty`）。只加字段，不改任何已有字段的语义。
- **批量锁的释放时机被写死成契约**：`wg.Wait()` 要等所有 worker 收尾才返回，因此 `defer release()` 一定
  晚于最后一台——"看起来结束了"却已经放锁，等于让另一个作业插进还在窗口里的机器。有测试钉住。
- **台账口径在文档里统一为"统计以报告流为准，台账用于交叉校验"**，12 列的列序表落进
  `deploy/scheduled-ferry/README.md`（此前只存在于执行机上的那份 README）。README 的"定时执行"
  一节改为以**生产形态**（两条 crontab）开头，15 分钟往返压测明确降级为历史/测试用法；
  测试方案里补上了全期复核数字、危险失败那一次的原文、以及测试终止与形态切换的收尾记录。

### Fixed

- **`--node` 配 `--lock` 时不再谎报取锁**。批次锁只在批量路径（`--nodes <文件>`）里取——单台 `--node`
  是交互式手动搬运，不该被一把自动作业的锁挡住。但此前单台路径仍把路径写进报告的 `batchLockFile`，
  等于宣称取了一把实际没取的锁（契约里该字段的语义是"空 = 没取锁"），而命令行上给的 `--lock` 又被
  静默忽略：人会以为手动这一刻不会被定时作业插进来。现在单台路径不写该字段，并在给了 `--lock` 时
  明确提示"只在 `--nodes` 批量路径生效"。互斥行为零变更（那条路径本来就没取过锁）。
- **`tick-win.sh` 的预演会污染统计口径**。`DRY_RUN=1` 走 `--plan`，此前仍会写报告流与台账，于是
  `summarize.sh` 把预演当真搬计入（还会打破"台次 = ok + failed + skipped"）。现在预演只写人读日志。
- **启动前的拒搬没有任何告警**。日历缺失/格式错/过期、时区不符、清单与二进制缺失此前只写
  `errors.log`——而"没人看"正是这类失败最危险的形态。现在这些都调用 `NOTIFY_CMD`（方向未定时传 `-`），
  且正常运行的告警条件从"真有台被搬动"扩成"真有台被搬动**或退出码非 0**"：门禁拒绝、一个节点都
  没动的失败，以前是静默的。
- **`$DIR：` 这类"变量紧跟全角字符"的写法**。在把高位字节吃进变量名的 `sh` 实现上会炸
  （macOS 的 bash 3.2 实测 `DIR：: unbound variable`），三个脚本统一改成 `${DIR}：`。
- **`tick-win.sh` 的日历校验只看第二列**：日期不补零（`2026-1-1`）、同一天写两遍（甚至 `holiday`
  与 `workday` 冲突）都会静默按"最后一行说了算"生效。现在逐行校验并拒搬；`hold` 冻结也会在台账
- **`summarize.sh` 混用两个时间域：新鲜度算出负数，台账↔报告每次跨秒都是假错位**。执行机时区从
  `Etc/UTC` 改成 `Asia/Shanghai` 后报告 `startedAt` 带本地偏移（`2026-11-11T03:59:20.003557476+08:00`），
  但脚本把它截成 19 个字符当 UTC 用：真机上"最近一次运行"报 `-431 分钟前`，判决里还附`末次运行时间
  晚于本机时钟`。现在两域分开：窗口筛选、缺口时隙、台账配对都用**墙钟**（报告去掉偏移后的 19 个字符，
  与台账第 1 列、文件名日期同源，跨时区切换前后的历史产物不会被整体平移），只有"数据新鲜度"用
  `startedAt` 自带的偏移还原真 epoch（没有偏移时按本机墙钟兜底并在 stderr 告警）。台账比报告早约 1 秒
  （台账 TS 在启动 `nodeferry` **之前**取）此前被逐字比对成一对假"只在台账/只在报告"，改为 ±2 秒容差
  配对。实测同一条真实产物：`-431 分钟前` + `只在台账 1 / 只在报告 1` → `53 分钟前` + `0 / 0`；而窗口
  纳入范围（`--since/--until/--days`）在真实产物上修前修后完全一致（11-09 窗口 96 次、11-09→11-11 窗口
  97 次）。测试方案 §6 里"台账与报告差 8 小时""`--days` 会丢掉首日本地 00:00–07:59 的运行"两条结论
  同时**证伪并撤掉**（报告不是 UTC，窗口按文件名日期 + 墙钟本来自洽）。
- **`summarize.sh` 把 `--plan` 预演当成真搬计入统计**。预演项是 `planned`（既不计 ok 也不计
  failed/skipped），第 14 列算了却没人用，于是"台次 = ok + failed + skipped"被打破、多出假的"连续
  同向真搬"、往返均耗时也被拉低（实测 `平均一轮` 从 540.0 秒变成 120.4 秒）。现在运行次数/台次/往返
  配对/耗时分布/`--list` 一律排除预演，输出里单列"预演排除 N 次"；台账对账与缺口网格仍保留预演行
  （否则预演那条台账会变成假的"只在台账"）。
- **`summarize.sh` 的往返均耗时混了单位**：`dt = nd[i+1] + el[i+1] - nd[i]` 把"秒"和"毫秒"相加。
  改为 `dt = (nd[i+1] - nd[i]) * 1000 + el[i+1]`，实测 A 09:00→B 09:07（120 秒耗时）从 `120.4` 秒
  回到正确的 `540.0` 秒。
- **`summarize.sh` 四处"静默降级"改成就地报错**：`--known-gaps` 指向不存在的文件会让 awk 打不开、
  缺口判据被静默关掉却仍退出 0；`--node` 未命中任何台次时台次/危险失败全 0，判决却可能给"通过"；
  `--days 0` / `--days 08` 会让日期窗口算不出来，退化成"扫描全部文件"（`08` 还会先报一个八进制
  错误）且退出码仍为 0；`--dir` 里带空格时路径被按空白拆开，报"窗口内没有运行记录"并 exit 2。
  现在前三个一律 `die`（退出码 2，消息里带上具体值），`--dir` 改走文件清单 + `while IFS= read -r`
  迭代，含空格目录可正常统计。

## [0.5.2] - 2026-11-10

### Fixed

- **README 页头的三个徽章在页面上显示成红色的 `repo not found`**。`github/v/tag`、
  `github/go-mod/go-version`、`github/license` 都是 shields.io 的**动态**徽章，要回源查 GitHub；
  本仓库是私有仓库，shields.io 读不到，三个徽章必然失败（实测文案分别是 `tag: repo not found`、
  `Go: repo not found, branch not found, or go.mod missing`、`license: repo not found`，颜色
  `#dd4343`，宽度 118 / 330 / 138px）——居中那一行因此格外杂乱，且看上去像仓库坏了。现在改成
  **静态**徽章（值写在 URL 里、不回源），配色沿用原动态徽章的取值：版本 `#ea7233`、
  Go `#007ec6`、许可证 `#67ac09`。
- **text 日志里的 `\"` 转义没有了**。`--log-format` 缺省的 text 格式此前走 `slog.TextHandler`：
  msg 在第三位，带空格就要加引号，消息里本来就有的 `"` 还要转义成 `\"`。而本工具的消息大量
  抄自远端原文——kubeadm 的输出里满是 `"Connecting to runtime service" endpoint="unix:///…"`
  这种成对引号——于是日志里出现成片的 `\"`，`join: …` 段尤其难读，想把命令行原样贴回去还得
  手工去转义。现在 text 格式改成"属性在前、msg 在最后且不加引号"（`internal/logging` 的
  `textHandler`）：`msg=` 之后的所有字节就是原文，引号原样保留；属性仍在 msg 之前按 logfmt
  加引号/转义（它们必须能被解析）。消息里的换行仍转义成 `\n`，一条记录占一行不破。
  时间戳格式（RFC3339 + 毫秒）与 `--log-format json` 一律不变——JSON 是给日志系统的机器格式，
  转义本来就是它该做的事。
- **日志键名 `状态=` 改成 `state=`**：唯一的非 ASCII 键名会让 `grep`/解析多切一次输入法，
  也与其余键（host/node/step/ca…）不一致；该是中文的**值**仍是中文。
- **远端输出的级别归位**。节点脚本用行首 `[WARN]`/`[FAIL]` 表达判定，kubeadm 用行首的
  `W/E/F` 表达级别；这些行此前一律按 INFO 搬进日志，等于把"警告"和"通过"抹平——
  `--log-level warn` 一条警告都看不到，人只能肉眼在几百行里找。现在按行首标记定级别
  （`scriptLineLevel`）：`[FAIL]`/`[ERROR]` 与 klog 的 `E`/`F` 走 ERROR，`[WARN]` 与 `W` 走 WARN，
  其余仍是 INFO。只认行首：`PASS=8  WARN=2  FAIL=0` 这种汇总行里也含 `WARN=`/`FAIL=`，
  按包含匹配会把汇总行误标成警告。副作用要知道：`--quiet`/`--log-level warn` 从此能看到
  kubeadm 自己的警告（例如 `bindAddress` 那条），那本来就是警告。
- **超长清单不再刷屏**。GPU Operator 会在一台机器上留几十个已终结的 Pod，此前那一行是
  2.5KB 的 INFO，真正的结论（"不计入打断"）反而被挤出屏幕。现在这类清单只列前 5 项 + 总数
  （`…（共 49 个）`），**全量以 debug 写出**（`--log-level debug`）——信息不丢，只是默认不吵。
  同一规矩用于：已终结的 Pod、`--force` 放行时会被打断的 Pod、目标集群的 GPU 供给方。
  不加 `--force` 时的**错误信息**刻意不缩水：要不要放行得看被打算断的到底是哪些 Pod。
- **journal 原文不再铺满默认输出**。节点脚本 `verify` 用 `journalctl -u kubelet | tail -10` 取回近期
  错误当证据，那些行是 kubelet/klog 的原文，值里带 klog 自己的 Go 风格转义
  （`err="… desc = \"transport: …\""`），日志里因此残留成片的 `\"`。**那些反斜杠是原文自带的，
  不是本工具加的**：同一行里非字段的引号（`"GenericPLEG: Unable to retrieve pods"`）并没有被转义，
  `textHandler` 对引号也一个字节都不动。就地解码等于改写第三方日志，所以只把它们从默认输出里请
  出去：默认留一行 `N 行 journal 原文只在 debug 输出（kubelet/klog 自带反斜杠转义）：加
  --log-level debug 看`，原文一行不丢。kubeadm 自己打到 stdout 的 `I/W/E1110 …` 行不受影响
  （那是命令输出本身，仍在默认级别显示）。

### Added

- **`make badges` 与 docs-check 的“页头徽章一致性”门禁**。静态值不会自己更新，所以
  `tools/docscheck` 多查一件客观可判定的事：README 页头徽章里的版本号必须等于 `VERSION`、
  Go 版本必须等于 `go.mod` 的 `go` 指令、许可证名必须由 `LICENSE` 判定出来（换成非 Apache-2.0 时
  该判定直接失败，逼着人把徽章一起改），并且禁止在 README 里用回 shields 的 `github/*` 动态徽章。
  改完版本号跑一次 `make badges` 重写徽章；漏跑会被 `make ci`（含 release 工作流里的那一次）拦下。
## [0.5.1] - 2026-11-10

### Fixed

- **`config init`：kubeconfig 里的 cluster 没有名字时不再生成失败**。kubeconfig 里 `name` 键缺失、
  写空串或写 `null`，clientcmd 都会解析出一个键为 `""` 的 cluster 而且不报错；取名器此前把这个空串
  当成合法集群名收下，于是一路走到运行期校验才报 `clusters[0] (): name 不能为空`——既看不出是哪个
  文件，也浪费了工具本来就能从文件名推出的名字（`sd1-maas.yaml` → `sd1-maas`）。现在空名（含纯空白）
  与含空格/斜杠的名字都按“不能用”处理，回退到文件路径推导，并把原因（日志里的 `why`）一并写出来。
- **校验报错把 `clusters[i]` 对回来源文件**：`registry` 按下标点名，而人手里拿的是文件。校验失败时
  错误信息尾巴上现在附一份 `clusters[0] ← <文件>：用…`，不用自己数下标。
- **“非 DaemonSet 负载”门禁不再把已终结的 Pod 算成会被打断的负载**：GPU Operator 的
  `nvidia-cuda-validator` 是**一次性 Job**（见 `docs/research/nvidia-k8s-compat-research.md`），
  跑完 Completed 后 Pod 一直挂在节点上。此前它会让预检永远报“节点上有非 DaemonSet 负载”，
  `--force` 于是从“确认可接受”退化成“习惯动作”。现在判据看 Pod phase：Succeeded/Failed 不拦，
  但会在日志里单独列一行（“不拦”与“没看见”必须能分出来）。
- **目标集群 GPU 供给方探测不再漏 `gpu-operator` 命名空间**：`cluster.GPUProviderDaemonSets()`
  原先只扫 `kube-system`（`apps/v1` 的 `DaemonSets("kube-system")`），而 GPU Operator 的 chart
  默认装在自己的 `gpu-operator` 命名空间——于是“目标集群明明有供给方”会被读成“没有供给方”，
  把一条风险告知说反。现在扫全部命名空间并带上命名空间前缀，并补上第二条证据
  `cluster.GPUCapacityNodes()`（有没有节点在 `allocatable` 里真在卖 `nvidia.com/gpu`），
  与设计意图对齐（`docs/research/nodeferry-gpu-node-migration-nvidia-stack.md` §10 第 2 条）。
- **`join` 的 CA 交叉核对不再把“没核对”报成“核对通过”**：节点 → 目标控制面的第二跳 SSH 不通时
  （真机上很常见：免密未建 / known_hosts 冲突 / 22 被拦），旧写法照样 `ok "已存在的 ca.crt 与
  集群一致"`、`ok "CA hash 与控制面一致"`。取不到值 ≠ 一致：现在两处都走三态 helper
  `master_ca_agreement`（取不到 → WARN 并带上 ssh 给的原因；不一致 → `die` 中止并给出处置建议），
  与 `verify` 的交叉校验语义一致。
- **`target-prep` 在目标控制面上写 join-env 不再因“目录不存在”而失败**：工具只在**节点**上
  建过 `toolsDir`（下发节点脚本时），目标控制面上不一定有；旧写法直接
  `cat > /root/tools/join-env-X.sh`，会以
  `bash: line 1: /root/tools/join-env-g0008.sh: No such file or directory` 失败，而报错看上去
  像“文件写不进去”，完全指不到真因——整个搬运停在第二步。现在与节点侧一致：
  `umask 077; mkdir -p <toolsDir> && cat > …`（目录 0700，里面是明文 token）。
- **搬运中途失败不再把 bootstrap token 留在目标集群里**：以前只在 join 成功路径删除，
  于是 target-prep / cutover / join 任一失败都会留下一个 TTL（默认 24h）内可用的准入凭据，
  重跑还会不断累积。现在 token 一签发就记下 Secret 名，任何步骤失败都由步骤循环兜底删除。
- **构建前自检 `go` 与 `GOROOT` 是否同源**（`make verify-toolchain`，`Makefile` 的
  `build`/`build-linux-*` 都依赖它）：两套 Go 混用时，构建会喷出上百行
  `compile: version "go1.23.0" does not match go tool version "go1.27.3"` 与
  `asm: flag provided but not defined: -std`，每一行都指向标准库，看上去像代码或依赖坏了，
  真因却是“编译器来自 `GOROOT`、驱动是另一套”（对比 `-goversion` 与 `runtime.Version()`）。
  现在只给一句话与两条修法。另：`.goenv` 不再只提醒——发现 `GOROOT/VERSION` 与 `go.mod`
  要求不一致时直接 `unset GOROOT`（本文件本就是为“让构建跑起来”存在的）。
- **远端工作目录默认改为 `~/.nodeferry/tools`**（原 `/root/tools`）。节点脚本、join-env、
  staging、日志与代理备份都落到项目约定的 `~/.nodeferry/` 下（与执行机的 `~/.nodeferry/bin`
  同一套约定）；`~` 按**各主机自己的 `$HOME`** 展开（节点与目标控制面各问一次），因此
  `ssh.user` 换成非 root 也不用改配置。配置写绝对路径时不做任何额外 SSH（老配置零变化），
  节点上残留的 `/root/tools` 不会再被读写，可手工删除。
- **`toolsDir` 只接受绝对路径或 `~/` 开头**（相对路径会在各主机上落到不同位置）；`~` 的展开在
  `internal/move`（问远端要 `$HOME`）——本地展开会把执行机的主目录写到节点上。
- staging 占用这个事实（`nodefacts`）不再写死 `/root/tools/staging`：它现在量的是配置的工作目录，
  否则换了默认值以后报告里永远是 0，看不出异常。
- 每个搬运步骤用的工作目录都改由 `Session.toolsDirOn()` 解析（按主机缓存）：以前直接把配置值
  拼进远端命令，遇上 `~` 会建出一个名字真叫 `~` 的目录。

- **超时预算比 ssh 启动还短时，报的是“启动 ssh 失败”而不是“超时”**：`proc.Start()` 在预算用光
  后返回的是 `context.DeadlineExceeded`，而那时只在 `Wait` 之后判超时，于是把“时间不够”说成了
  “命令/ssh 有问题”——排查方向直接被带偏（`make ci` 并行跑 `-race` 时这条路径真的会走到，
  表现为 `sshx` 的超时用例随机失败）。现在只要到点了，不管卡在启动还是卡在命令，都统一报超时。
- **示例配置里的 `caFingerprint` 抄错了一位**：`examples/nodeferry.yaml` 里 cluster-a 那枚只有 63 位，
  而抬头写着“cp 到 `~/.nodeferry/config.yaml` 后按实际环境修改”——照抄的第一步就会被严格校验
  拒掉（`caFingerprint 必须是 64 位小写十六进制`）。从 0.3.1 起一直没人发现。现在补成 64 位，
  并新增用例 `TestExampleConfigIsLoadable`：示例必须能被**真实加载器**完整校验通过，
  免得文档里的假值再偷偷退化成“照抄就报错”。
- **运行时文件一致性门禁不再对 GPU Operator 的注入误报**。这条门禁比的是“节点 vs 目标控制面”的
  `config.toml` 与 `runc`，而两者是**不同类别**的机器：GPU Operator 会在有 GPU 的节点上注入
  `imports = ["/etc/containerd/conf.d/*.toml"]` 与 `runtimes.nvidia` 那一段，控制面上没有 GPU、
  也就没有——两套集群完全同构也必然命中，于是搬 GPU 节点只能靠操作者每次都加
  `--allow-runtime-drift`，把一个确定性误报变成例行操作（久了就是“闭眼加旗标”，那才是真风险）。
  现在差异先做**内容级判定**：每行挂上它所属的表路径后排序比较，所以注释/空行/缩进/**键序/表序**/
  引号写法这些形式差异都不再算差异（真机抓样：GPU Operator 用 `containerd config dump` 风格整份
  重写了节点 `config.toml`，键按字母序、子表挤到父表标量之后，语义上只差那一行 `imports`）；
  去掉这两类注入后仍不一致的才算真差异——照旧拒绝，且错误里直接给出**差异行**（如 `sandbox_image`
  两侧不同、`imports` 出现了 conf.d 之外的路径、键被挪进了另一张表）——决定要不要放行靠的是
  “差在哪”，而不是两个 sha256 前缀。

## [0.5.0] - 2026-11-09

### Added

- `install.sh`：控制面上的安装 / 更新 / 卸载三动作脚本（`install` / `update` / `uninstall`，
  没有其他选项）。产物取自脚本同目录（`nodeferry-linux-amd64`，找不到就取 `nodeferry`），
  同名 `.sha256` 存在即校验；落盘用"同目录临时文件 + 原子改名"，更新前把旧二进制备份成
  `nodeferry.bak`，装完自动跑一次 `version` 自检。目标已存在时 `install` 不覆盖而是提示改用
  `update`。默认装到 `/root/.nodeferry/bin`：项目约定所有相关内容都在 `/root/.nodeferry/` 下
  （二进制、`config.yaml`、`nodes.txt`、`lock`、`logs/`、脚本同处一处），因此它不在 `PATH` 上，调用
  走绝对路径；只有临时验证才用 `NODEFERRY_BIN_DIR` 换目录。
  不联网下载：Release 资产的下载域名在实验网里不可达，产物与脚本一起送过去。
- 项目约定收敛：`make install`、README 的 crontab 示例与 `docs/runbook.md` §0 的部署位置一并
  改到 `/root/.nodeferry/`（此前是 `/usr/local/bin` 与 `/var/log/nodeferry`）。

### Changed

- **配置默认位置改为 `~/.nodeferry/config.yaml`**（原来是 `~/.config/nodeferry/config.yaml`）。
  项目约定：与 nodeferry 相关的一切都收在 `~/.nodeferry/` 下——对 root 就是 `/root/.nodeferry/`，
  二进制、配置、节点清单、锁、日志、脚本同处一处。位置仍然**只有一个、没有搜索顺序**，
  `--config <路径>` 仍是显式逃生门。
  **升级**：把旧配置搬过去即可（`install -d ~/.nodeferry && mv ~/.config/nodeferry/config.yaml ~/.nodeferry/`），
  或重跑 `nodeferry config init <kubeconfig>...`（现在会写到新位置）；也可以继续用
  `--config ~/.config/nodeferry/config.yaml` 指向旧文件。

## [0.4.0] - 2026-11-06

> **升级须知（行为变更）**：本次新增退出码 **3**，表示"本次未执行（跳过）"。此前"跳过"与"真失败"
> 都退 1，按"非 0 即失败"写的脚本与告警会把它误报成失败——升级时必须同步调整判据：真失败看 **1**，
> 没执行看 **3**（配合 `items[].skipReason` 决定要不要重跑），混合批次里失败优先、仍退 1。
> 判据与全部字段见 `docs/ferry/contract.md`（该目录随 U5 的文档收敛删除）。

### Added
- **`--step-timeout` 旗标**：单步超时上限（0=不限）。此前只有配置项 `move.stepTimeout`，
  没有旗标——另两个超时（`--ready-timeout` / `--token-ttl`）都有，只这一项例外会被读成"没实现"。
  优先级：命令行 > 配置 > 默认（0=不限）。`--step-timeout 0` 是"明确不限"，可用来关掉配置里的上限。
- **`make docs-check` 文档一致性门禁**（`tools/docscheck`，已并入 `make ci`）：三件客观可判定的事——
  相对链接可达、表格列数自洽、`internal/move/report.go` 的每个 JSON 字段都写进了 `docs/ferry/contract.md`。
  最后一条是"新增字段忘了冻进契约"的守门人。刻意**不**查行号指向与散文里的文件名：试过，
  误报压过收益（上游 kubeadm/kubespray 路径、历史文件名、裸文件名都会误伤）。
- **`move status` 的事实结构化**：`nodes[]` 里现在逐字段给出 `caFingerprint` / `kubeletState` /
  `kubeletConf` / `bootstrapKubeletConf` / `clientCertCN` / `certDaysLeft` / `hasLocalProxy` /
  `proxyUpstreams` / `kubeletServer` / `kubeletVersion` / `containerdVersion` / `gpuDevices`，
  不必再解析 `notes` 里的人读文本。`hasLocalProxy` 与 `proxyUpstreams` 要成对看：控制面
  （不需要代理）与坏掉的计算节点（该有代理但读不出）upstream 都是空的，只有前者能把两者分开。
  字段只增不改；零值事实带 `omitempty`，缺省即 false/0；`error` 非空时其余事实一律缺省
  （"没采到"不得读成"采到了、值就是假"）。

- **新增 `docs/ferry/` 主题区（上层协调器 / `ferryctl`）**：按仓库已有的 `docs/research/` 做法
  组织为「子目录 + `README.md` 索引」，文件名统一英文 kebab 命名，四份文档分层：需求层 `prd.md`
  （要什么）、核对层 `p0-checklist.md`（现状差多少，逐条附代码判据）、执行层 `dev-plan.md`
  （nodeferry 本轮做什么）、**契约层 `contract.md`**（交出去的面：退出码 / 报告字段 / 锁与跳过语义，
  唯一事实源）、架构提案层 `control-plane.md`；`docs/ferry/README.md` 声明四层职责与冲突裁决顺序。
  原 `docs/ferry-control-plane.md` 与 `ferry-control-plane.svg` 一并迁入并改名，全仓引用同步更新。
- **`dev-plan.md` 明确协调器层暂缓**：把 P0 里属于协调器的护栏/留痕（上限、冷却、熔断、紧急停止、
  最小保留量、锁定、审计、触发来源）排除在 nodeferry 之外——它们全是"决策 + 状态"，塞进来会破坏
  无状态与不做决策这两个设计前提。只保留 nodeferry 能独立交付的四项：结果机器可读（`--report`）、
  跳过与失败可编程区分（含退出码语义）、两种跳过与 limbo 在数据模型里分开、只读现状输出结构化。
  协调器命名定为 **`ferryctl`**（独立二进制，复用 `internal/move` 而非 shell 包装 `nodeferry move`）。
- **README 补一节"定时执行（crontab）"**：给一份"每天 08:00 `mlops → maas`、19:00 搬回"的双向示例，
  两条共用一把批次锁 `--lock`（抢不到就立刻放弃，两个方向不会对撞）。并点明三条容易踩的：
  cron 环境里没有 `PATH`/`SSH_AUTH_SOCK`（靠 ssh-agent 的免密会直接失效，要换成无口令密钥 +
  `~/.ssh/config` 里的 `IdentityFile`）；`--from` 是断言、写全两个方向（已在目标集群时会忽略断言只做
  验收，位置不明/半成品则拒绝并给出下一步）；节点上常驻非 DaemonSet 负载时预检会拒绝，需显式 `--force`。
- **新增批次锁 `--lock <file>` 与退出码 3（跳过）**：把"因为别人在跑而本次没执行"从一段错误文本
  升级为可编程判定的事实。`internal/move` 导出哨兵 `ErrNodeBusy` / `ErrBatchBusy`，调用方用 `errors.Is`
  判定；`BatchItem` 新增 `SkipReason`（`busy` / `batch_locked` / `interrupted`），被跳过的节点不再算失败、
  不计入失败集合；`Execute` 据此把"没执行"映射为退出码 **3**（真实失败仍是 1，**失败优先于跳过**）。
  同时把 README 的 crontab 示例从外层 `flock -n` 改为 `--lock`——外层锁拿不到时进程根本没启动，
  退出码无从表达；由工具自己持锁，"没执行"才能如实报出。退出码表补齐：0 成功 / 1 失败 / 2 用法 / 3 跳过。
- **新增 `--report`：机器可读的判定与执行结果（`nodeferry.report/v1`）**。退出码只回答"整体怎么样"，
  要看**每一台**的判定与结论得读日志文本；现在 `--report <文件>`（或 `--report -` 写 stdout）输出一份
  JSON：逐台的 `outcome`（`ok`/`failed`/`skipped`/`planned`）、`skipReason`、`failedAt`、`elapsedMs`，
  以及 `migrationDone`——它把"失败发生在所有破坏性步骤之后（搬迁其实已走完、只剩验收）"与"搬了一半"
  分开，正是判断该重跑验收还是反向搬的判据。报告是**纯输出物**：不落工具状态、不改变退出码
  （写失败只提示，不会把一次成功的搬运翻成失败），`--report -` 时抑制表格以保证 stdout 整份是 JSON。
  `move status` 用同一套 schema（改用 `nodes` 字段），采集失败的节点也留痕（带 `error`），
  否则报告里"少了一台"看不出来。`--plan --report` 即是零副作用的计划报告。
- **预检新增"节点 → 目标控制面第二跳"探测（只 WARN，不拦）**：`verify` 的冗余 CA 交叉校验要走
  节点 → 控制面这一跳，而 `cutover` 不可逆——所以现在在预检阶段就用与节点脚本一致的 ssh 选项探
  一次，不通时直接给出可照抄的修法：host key 变更 → 在节点上 `ssh-keygen -f /root/.ssh/known_hosts
  -R <master>`；免密未建 → 补 `authorized_keys`；22 不通 → 查防火墙与 sshd 监听。两侧 ssh 选项
  的漂移由不变量用例钉住。

### Changed
- **Cilium 的 `k8sServiceHost` 写法统一为 `localhost`**：节点脚本的注释与预检提示、`steps.go` 的注释里
  原先把上游取值写成 `127.0.0.1`（`preconditions.go` 一直写 `localhost`），现在三处一并对齐——`127.0.0.1`
  只是本机监听地址，配置项的真值是 `localhost`，两种写法混用会让"按 `127.0.0.1` 匹配"的排查思路留在文档里。
- **跳过 kubelet 报错检查时给出补做方法**：宽限期内跳过会让人以为这一项永远不做，现在直接说明
  "等 45s 后重跑一次就会补上"。
- **步骤数不再写死在注释里**：`move.go` / `locate.go` 写着 7 步 / 6 步，而实际是 5 步 / 5 步
  （`docs/design.md` 早已是 5 步）。注释改为指向 `DefaultSteps` / `NoSourceSteps`，避免再次漂移。

### Fixed
- **`--report` 的 help 显示成 `--report -`**：usage 字符串里写了 `` `-` ``，而 pflag 会把第一段反引号
  内容当成旗标的**取值占位**，于是渲染出 `--report -`——看起来像不收参数。改为不含反引号的措辞后
  正常显示 `--report string`。已加测试扫全部旗标，再犯即红。
- **`move status` 静默接受四个它根本不用的旗标**：`--lock` / `--force` / `--allow-skew` /
  `--allow-runtime-drift` 原挂在持久标志上（理由写的是"status 也用得到"），但 status 只读，
  它的健康清单只由"连不上控制面"与"落地验收不过"构成，这四个一个都不参与——写了等于没写，
  与 `--nodes` 单台锁失效是同一类问题。现在收回 `move` 本地，`move status` 写它们会明确报用法错误（退 2）。
  同时把 `--nodes` / `--from` 的 help 改成对两个子命令都成立的说法。
- **`--nodes` 列表里只有一台时，`--lock` 会被静默忽略**：命令按"节点个数 == 1"决定走单台路径
  还是批量路径，而**批次锁只在批量路径里取**，于是 `--nodes one.txt --lock /x.lock` 走的是单台路径，
  锁根本没建（真机实测：外部持锁时它照跑不误，退 0）。两个并发的定时作业若各用一份单台列表，
  会同时开跑——与该旗标"取不到就跳过（退 3）"的承诺不符。现在判据改为**输入形式**：
  用 `--nodes` 给的一律走批量路径（列表里一台也是批量作业），`--node` 才走单台路径
  （交互式、按设计不取批次锁）。
- **配置里的 `move.readyTimeout` 其实是死配置**：`move.Run` 的规则是"选项值 <= 0 才取配置"，
  而 `--ready-timeout` 的旗标默认值是 `5m`（非零），于是**不写旗标时也永远压过配置**——
  配置里改了 `readyTimeout` 完全不生效，而 `--help` 只字未提还有个配置。现在改成
  **只有命令行显式给过才覆盖配置**（判据是"有没有给过"，不是"值是不是零"），
  `--help` 也写明了回落关系。这个判据对 `--step-timeout` 尤其必要：它的 `0` 本身有意义（不限），
  拿 0 当"没给"就没法表达"明确不限"。

- **控制面节点不再被 `status` 误报成"落地未通过验收"**：验收里的「代理 upstream 必须等于目标控制面」
  这条判据假定的是**计算节点**布局（nginx-proxy 静态 Pod + `kubelet.conf` 指向 `localhost:6443`）；
  控制面自带 apiserver、kubelet 直连自己的 `:6443`，本来就没有也不需要 nginx-proxy。原先对控制面
  也套用这条判据，于是读 `/etc/nginx/nginx.conf` 失败 → 报 `maas 里落地未通过验收: 读取 … 的
  nginx upstream 失败` → **退出码 1**，把一台完全健康的机器报成异常（真机实测：2026-11-06，
  控制面节点无 nginx-proxy.yml、`kubelet.conf` server 指向自身 IP；计算节点
  有 nginx-proxy.yml、指向 localhost）。现在判据先问"这台机器该不该有本地代理"（取 nginx-proxy
  清单在不在，**不**取 kubelet.conf 是否写 localhost——那样会把"代理没起来"误判成"不需要代理"），
  控制面跳过核对并在报告里写明跳过了什么。`verifyCutover` 是搬运流程内部步骤、必然跑在计算节点上，
  保持严格核对不放松。同一次一并把 upstream 比较拆成 `checkUpstreams` 以便单测穷举
  （这条判据原先只能靠改坏活节点上的 nginx 才能验证）。
- **verify 不再把"取不到目标控制面 CA"误报成"CA 不一致"**：节点 → 控制面的第二跳 SSH 没打通
  （known_hosts 冲突 / 免密未建立 / 22 被拦）时，节点侧自检原本会打印 `[FAIL] … 与 MASTER=… 的
  集群 CA 不一致（?）` 并以退出码 1 结束——而 join 门禁与节点侧硬判据都已通过，等于把一次成功的
  搬迁判成失败，失败提示里还并列着"掉头（撤销）"。现在三态分明：取不到 → WARN 跳过交叉校验并
  带出 ssh 给出的原因（`Host key verification failed.` 这类最后一句，而不是 `@@@@` 横幅首行）；
  取到且一致 → OK；取到但不一致 → FAIL。
- **节点自检的容器计数少算一行**：`printf '%s' … | wc -l` 数的是换行符，真机日志里出现过
  "本机容器: 7 个"下面却列了 8 行。改为补上换行后计数。
- **节点自检不再把 join 后的必然噪声算成错误**：报错回看窗口改为从"kubelet 本次启动 + 45s"
  开始（启动不足 45s 时明确跳过），而不是固定回看 10 分钟——join 后头几十秒的
  `NetworkPluginNotReady` 与投影卷 `not registered` 是 CNI 与身份刚落地时的必然过程。
- **"带出失败原因"的诊断其实从未生效**（真机验证发现）：`crosscheck_master_ca` 原来用
  `mfp="$(master_ca_fp)"` 取值，而命令替换是子 shell——函数里设的 `MASTER_FP_ERR` 传不出来，于是
  WARN 里永远只有"SSH 未打通"，没有 `Host key verification failed.` 这句真正说明问题的原因。
  改为直接调用 `master_ca_fp` 并从 `MASTER_FP_OUT` 取结果，补端到端 bash 用例（去掉修复即可复现
  "没有原因"）；同时剥掉 ssh 告警里的 CR——原样进日志就是乱码。
- **节点脚本失败时不再丢输出，错误摘要自带失败项**：`join` 失败时脚本 stdout 整段被丢弃（里面
  正有脚本自己的 `[FAIL]` 行），而 `verify` 的失败摘要只有 `<内嵌脚本 N 字节>`。现在两者都无条件
  转发脚本输出，并把 `[FAIL]` 行与 `PASS=/WARN=/FAIL=` 汇总附在错误后面（最多 5 条，多出来的只报数）。
- **验收没过不再说成"搬迁失败"**：破坏性步骤已全部走完、失败只发生在验收（纯只读）时，失败提示
  先说明这一点，并给"掉头（撤销）"加上前提——否则等于用一次不可逆动作去回应一个出在自检
  自身的问题。
- **旧集群的 kubelet 插件残留现在会被清掉**：`hygiene` 清了容器/沙箱/CNI/BPF/nft，却没清
  `plugins_registry/*.sock` 与各驱动目录——旧驱动随容器一起消失后，那个 socket 成了没人监听的死
  文件，kubelet 的 plugin watcher 便一直连接失败、按 1m/2m 退避重试。真机上 maas 留下的
  `nfs.csi.k8s.io-reg.sock` 就这样刷了几个小时，把"kubelet 近期报错"这项验收一直顶成 WARN，直到
  下一次搬迁才好。现在 `hygiene` 顺手清死 socket 与 `plugins/` 下非 `kubernetes.io` 的驱动目录
  （`kubernetes.io` 是 kubelet 自己的，含 CSI 卷挂载记账，一律保留）。
- **join 命令回显不再漏明文 bootstrap token**：README 承诺过"token 不进命令行、不进日志"，但节点
  脚本用 `info "kubeadm ${args[*]}"` 回显了完整 argv——真机日志里就出现过 `--token swog7m.…`，而该
  token 在 TTL（默认 24h）内一直是可用的集群准入凭据。现在回显走 `join_cmd_display`（值遮成
  `****`），Go 侧解析 `--print-join-command` 失败时的报错也先过 `redactJoinToken`。
- **bootstrap token 用完即删**：join 成功后立刻删掉它在 kube-system 里的 Secret
  （`bootstrap-token-<id>`），不再留一个 TTL 内有效的准入凭据；删不掉只记 WARN 并给出可照做的
  命令，绝不改变 join 的结果（token 形状异常时宁可不删，也不猜名字去动别的 Secret）。

## [0.3.2] - 2026-10-28

### Changed
- **日志输出统一为纯文本**：节点脚本不再输出 ANSI 颜色码，判定结果由行首标记
  `[ OK ] / [WARN] / [FAIL]` 表达；同时在日志/错误信息边界加了兜底
  （`internal/logging.StripANSI`），远端原文（节点上的旧脚本副本、ssh stderr、
  kubelet 日志）里的控制码一律先剥掉。原先日志里 `msg="hygiene: \x1b[32m[ OK ]\x1b[0m …"`
  这种乱码不会再出现；`--log-format=json` 同样受益。

### Fixed
- 节点脚本输出里的空行不再被逐行搬成 `msg="join: "` 这类只有前缀的空消息
  （`step()` 前后各留一个空行，此前会成片刷出来）。

## [0.3.1] - 2026-10-25

在 0.3.0 之上的一轮收敛：把"多一个等价选择就多一份心智负担"落到**输入面**上——配置读哪里、
`config init` 收什么、一次动几台节点，各自都只剩一种写法；步骤表也从 7 步收敛为 5 步。

### Added
- **批量迁移**：`nodeferry move --nodes <列表文件>`（每行一个 IP 或 node 名，`#` 注释）一次处理多台，
  策略只有两条，都服务"爆炸半径始终是 1 台"：**顺序执行**（不并发，不让 N 台同时卡在不可逆窗口里）、
  **一台失败不中断其余**（每台有独立门禁与独立窗口，结尾汇总结果表并以非 0 退出，逐台给出可以照抄的
  重跑命令）。中断时剩下的节点**根本不会开始**，结果表里标成"未执行"——与"失败"严格区分（没跑过和
  跑失败，在不可逆作业里是两件事）。列表重复项按第一次出现的位置去重；`--node` 仍然只服务单台
  （给多次是笔误，直接拦成用法错误）。`move status` 吃同一份列表，打印只读汇总表。
- **`nodeferry config init <kubeconfig>...`**：把 kubeconfig 变成集群注册表的唯一入口，**输入只有一种**
  （kubeconfig 位置参数，一个文件里多套集群也行），其余全部由工具推导——集群短名取自 kubeconfig 的
  cluster 名（重复或过于通用时用文件路径推导，kubespray 的 `inventories/<集群名>/artifacts/admin.conf`
  因此得到 `<集群名>`）、`caFingerprint` 离线由 kubeconfig 的 CA 算出、`controlPlanes` 取自 API 里带
  控制面角色的节点 InternalIP（完整列表）、`apiServer` 默认取列表第一个。生成的文件**不含任何密钥**，
  且走与运行期同一套校验（集群名重复、共用 CA、控制面 IP 冲突当场拦住）。
- `move --nodes` 与 `move --node` 的输入校验发生在**加载配置之前**：没给节点、两种输入同时给、
  `--node` 给多次、列表文件读不了或为空，一律是用法错误（退出码 2），而不是伪装成业务失败。

### Changed
- **步骤 7 → 5**：`source-cleanup` / `detach` / `render-proxy` 本来就是同一个 kubelet 停机窗口里的
  三件事，合并为一步 `cutover`（无源路径是它的退化形态 `node-prep`）；`--plan` 与流程图上也因此
  只剩一段破坏性色带。
- **配置默认只读一个位置**：`~/.config/nodeferry/config.yaml`。删除 `NODEFERRY_CONFIG` 与
  "当前目录 → `/etc` → 家目录"的搜索顺序——多一个位置就多一类"我改的那份为什么没生效"，也让
  "机器 A 读 `/etc`、机器 B 读当前目录"这种同命令不同行为消失。`--config <路径>` 只是**逃生门**
  （显式路径必须存在），`config init` 默认写到上面的位置（目录自动创建），命令行不再有 `--out`。
  配置缺失或 `clusters` 为空时报错直接给出位置与下一步命令；`version` 完全不读配置
  （配置为空、连 `$HOME` 都没有也要能跑）。
- **配置面收窄到"必须写的只有 `clusters`"**：`apiServer` 可以省略（默认取 `controlPlanes` 的第一个）；
  `ssh.user` / `ssh.port` 留空即不传 `-l` / `-p`，把"连谁"交回执行机的 `~/.ssh/config`。
- **渲染本机代理不再可能凭空挑一个镜像**：镜像一律取自节点上现成的 `nginx-proxy.yml`（预检读不出来
  就是硬失败），并新增"镜像是否已在本地"的探测——本地没有时预检就明确提示"join 时 kubelet 会联网
  拉取"。
- **已属于目标集群的节点不再被 `--from` 拦住**：这种节点本次只做验收（纯只读，风险为零），于是
  "重跑同一条命令就是续跑"对已经搬完的节点也成立——否则中断后重跑整批，必然在最前面几台上失败。
- 仓库里不再出现**任何具体环境的专有名与地址**：集群名统一用 `cluster-a`/`cluster-b`，地址统一用
  RFC 5737 文档地址段 `192.0.2.0/24`，CA 指纹一律为占位值。内嵌的节点侧脚本随之改名为
  `nodeferry-node-join.sh`（原名里带着某一套集群的名字），下发时自动清理节点上同家族的历史副本；
  脚本也不再自带控制面地址默认值——缺 `MASTER` 直接报错，而不是替使用者猜一套集群出来。
- README 按**使用者视角**重写：只留"怎么用"（快速开始、三条路径、配置推导表、安全不变量、退出码），
  设计理由与细节下沉到 `docs/design.md` / `docs/runbook.md`，篇幅约减三成——文档太长没人读，关键
  信息反而被淹掉。

### Removed
- 配置面里从未被任何业务逻辑读取的项：`ssh.concurrency` 配置项、`NODEFERRY_SSH_CONCURRENCY` 环境
  变量、`--concurrency` 标志（只出现在帮助文本里，删掉不改变行为）；以及"节点上没有代理清单时兜底"的
  `move.proxyImage` 及其写死的默认值——给一个默认镜像等于把一次联网拉取塞进不可逆窗口。
- `NODEFERRY_CONFIG` 环境变量、配置搜索顺序，以及 `config init --out`。

### Fixed
- **摘除顺序缺陷**：原先"删源集群记录"排在"停 kubelet"之前，而随后的核对读的只是"删除调用刚返回"
  的那一瞬间——kubelet 只要在窗口内被重启（节点重启、systemd 拉起）就会把自己重新注册回源集群，
  这个 ghost 记录再也没人复核。现在顺序固定为 **停 kubelet → 删源集群记录 → 销毁旧身份 → 代理指向
  目标**：删记录只发生在 kubelet 已停之后，终态核对（kubelet 已停、旧身份已删、源集群无 `Node`
  对象、代理指向目标）也随之移到"不再可能被重建"的时刻；删记录仍排在销毁身份之前，失败时留得出
  回源集群的退路。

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
