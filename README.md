# nodeferry

<p align="center">
  <img src="docs/logo.webp" alt="nodeferry" width="256">
  <br><br>
  <a href="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml"><img src="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/scclabs/nodeferry/releases"><img src="https://img.shields.io/badge/版本-v0.7.12-ea7233" alt="最新版本"></a>
  <img src="https://img.shields.io/badge/Go-1.27.3-007ec6" alt="Go 版本">
  <img src="https://img.shields.io/badge/许可证-Apache--2.0-67ac09" alt="许可证">
</p>

在**相互独立**（各自独立 CA 与 Pod CIDR）的 Kubernetes 集群之间摆渡物理 GPU 计算节点：节点上的
"集群身份"只有几处（`kubelet.conf`、`ssl/ca.crt`、客户端证书、代理 upstream），换掉再 `kubeadm join`
即可——**不重装** kubelet / containerd / CNI，不重建镜像缓存，一台**约 40 秒**（0.4.0 真机实测 38.4–43.2 秒/台，非 GPU 环境，[原始记录](docs/archive/verification.md)）。

**架构上永远只存在一个调度者**：执行机上的 `hub`。它同时是唯一的监听方（节点面 mTLS + 本机提交面
unix socket），并发、熔断、冷却、限速、批次锁都由它一侧说了算；`move` 只提交并看进度，`agent` 只**出站**
拨号回 hub、在自己那台机器上执行动作。没有 SSH 全链，也没有"绕过 hub 的单台旁路"——直连节点意味着
进程内的第二个调度者，而那几个护栏保护的是**不可逆窗口**。

业务命令只有 `move`（搬节点）、`nodes`（看每台现在属于哪套集群、哪些能搬）、`status`（看现状）与
`version`；`hub` / `agent` / `ca` / `config` 是部署动作与一次性动作。

## 安装

**执行机与节点（没有 Go 工具链）**：在开发机构建产物，手工送到目标机的绝对路径并设为可执行，不依赖任何安装脚本：

```bash
make build-linux
scp bin/nodeferry-linux-amd64 root@<主机>:/root/.nodeferry/bin/nodeferry
ssh root@<主机> 'chmod +x /root/.nodeferry/bin/nodeferry && /root/.nodeferry/bin/nodeferry version'
```

默认位置是 `/root/.nodeferry/bin/nodeferry`。项目约定所有相关内容都收在 `/root/.nodeferry/` 下
（配置、PKI、状态、日志、二进制同处一处）；这个位置**不在 PATH 上**，调用一律走绝对路径。
之后的升级由 `nodeferry hub init`（执行机）与 `nodeferry agent upgrade`（节点）完成，两者都幂等，
旧版备份为 `nodeferry.bak`。细节见 [docs/runbook.md](docs/runbook.md) §0.1。
**它不联网下载**——Release 资产的下载域名在实验网里不可达，请把产物直接送过去。

**这套脚本只在"机器上还没有 nodeferry"时用一次**。之后的安装与生命周期都由二进制自己做：执行机
`nodeferry hub init` 装好自己并起服务，节点由 `nodeferry agent install` 经 SSH 推二进制、投放凭据、
在本机装好并自检；体检与服务用 `agent doctor` / `service`，升级与卸载用 `agent upgrade` /
`agent uninstall`（幂等、留 `.bak` 回滚点）。systemd 单元不再由脚本安装——它由二进制成文写入，
一处实现（`internal/systemd`）。

**从源码（开发机，需要 Go）**：

```bash
make build          # 本机 → bin/nodeferry
make build-linux    # 交叉编译 linux/amd64、arm64
make install        # 安装到 /root/.nodeferry/bin
```

也可以在 [Releases](https://github.com/scclabs/nodeferry/releases) 取 `nodeferry-linux-amd64` 与同名 `.sha256`，校验后再用。
工具链版本以 `go.mod` 为准；受限环境（不能写全局 GOPATH）先 `source ./.goenv`（它会把
GOROOT 与 `go.mod` 要求对不上时直接 `unset`）。`make build` 另有一道 `verify-toolchain` 自检：
`go` 与它实际使用的 GOROOT 不同源会当场失败，并给出两种改法。

## 快速开始

三步：装执行机 → 起 hub → 给节点入网，然后就可以反复搬。

```bash
# 1) 执行机：一条命令从 kubeconfig 装到“hub 在跑”——登记集群 → 写入 listen.address（节点要连
#    的那个 IP，**由 --listen 给**：执行机常有多张网卡，哪一张节点能连到只有人知道，工具不猜）
#    → 建 CA 与服务端证书 → 装二进制 → 装 systemd 单元 → 启动 → 自检
nodeferry hub init --kubeconfig ~/.kube/a.conf --kubeconfig ~/.kube/b.conf --listen 10.0.0.12
# 必须是节点能连到的**具体 IP**（不能写 0.0.0.0、不能是回环、不能写域名）：hub 绑它，服务端证书
# 的 SAN 也取它，写错就是所有节点都连不上。挑法：执行机上 `ip route get <任一控制面 IP>`，取它
# 打印的 src（或看 `ip -4 addr`）。
# 首次初始化必须给 --listen；重跑（升级）可以不给——配置里已有就沿用，给一个不同的值会被拒绝：
#   nodeferry hub init --kubeconfig ~/.kube/a.conf --kubeconfig ~/.kube/b.conf
nodeferry config check                       # 两台机器的配置一次全查

# hub init 是幂等的：重跑只报“已是最新”，不重建 CA、也不重启在跑的 hub。
# 要精细控制（例如只要证书、先不装服务）时用低层命令——它们与 hub init 是同一份实现：
#   nodeferry config init ~/.kube/a.conf ~/.kube/b.conf   # 只登记集群
#   nodeferry ca init                                     # 只建 CA 与服务端证书
#   nodeferry hub serve                                   # 前台起 hub（排障用）

# 2) 先发现候选：从集群 API 的 Node 列表里找出还**没有** agent 的机器（--plain 只列未接入的）
nodeferry nodes --discover --in maas --plain > gpu-nodes.txt
# 再给节点入网：执行机经 SSH 把节点装好并接进来（节点侧零手工）
nodeferry agent install --node 192.0.2.54
nodeferry agent install --from-file gpu-nodes.txt   # 成批：文件每行一台

# 它做四件事：推二进制（sha256 校验）→ 一批一次登记 machine-id 并重启 hub → 投放入网凭据（经 stdin）
# → 在节点本机装二进制/配置/单元并跑一次接入自检。幂等：重跑不改动、不重启。
# 节点上不需要任何人登录：agent 只出站拨号，不开任何入站监听。
# 要手工复现同一条路径（排障）：cat ~/.nodeferry/enroll.yaml | nodeferry agent install --local
# 连 SSH 都还到不了时用低层入口：nodeferry hub token issue --machine-id <id>（凭据自己投放）
# 3) 体检与养机器：体检是只读的；服务与日志一条命令拿到（不给 --node/--in 就是本机 hub）
nodeferry agent doctor --node 192.0.2.54          # 逐项：身份/权限/配置/单元与状态/接入自检
nodeferry service status --node 192.0.2.54        # 节点上的 agent（经 SSH）
nodeferry service logs --lines 200                # 本机 hub 的日志（不经 SSH）

# 3.1) 升级与退役：升级只换二进制（旧版留 .bak），退役 = 先卸干净、再 move 把机器挪走
nodeferry agent upgrade --in cluster-a                  # 把这一群的 nodeferry 换成本次运行的那一份
nodeferry agent uninstall --from-file retiring.txt      # 卸干净并撤销预登记（--keep-registry 可留名单）
nodeferry hub init --kubeconfig maas.yaml               # 执行机自己的升级：重跑 hub init（不必再给 --listen，沿用配置；同样留 .bak、幂等）

# 4) 看现状：每台现在属于哪套集群、哪些能搬（可迁移只看静态条件，节点上的负载要人工核对）
nodeferry status
nodeferry nodes --in cluster-a --movable --plain        # 每行一台，可直接喂给下面的 --nodes

# 5) 搬一台
nodeferry move --from cluster-a --to cluster-b --node 192.0.2.54
nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt   # 多台
```

`move` 是**幂等**的：hub 在开窗口之前先看清每台机器的现状（事实 → 门禁 → 定位），因此重跑同一条命令
只会处理还没成的那些——已经是目标集群成员的机器只做验收，窗口内中断的机器接着往前做完。
一台也是一批（`--node X`），护栏照常生效。

## 架构：一个调度者，两处契约面

| 契约面 | 谁跟谁 | 传输与鉴权 | 契约 |
| --- | --- | --- | --- |
| **节点面** | hub ↔ agent | mTLS（TLS 1.3），七个 RPC：`Hello`/`Heartbeat`/`Enroll`/`Renew`/`ActionChannel`/`ReportState`/`ReportIdentity` | [身份与协议契约](docs/refactor/contract-identity-protocol.md) |
| **提交面** | move ↔ hub | 本机 unix socket `~/.nodeferry/hub.sock`（0600，目录 0700），鉴权 = 对端 uid 必须等于 hub 的 uid（内核 `SO_PEERCRED`/`LOCAL_PEERCRED`），**不提供 TCP 提交入口** | [提交面契约](docs/refactor/contract-submit.md) |

- hub 不碰节点本地事实、不落动作台账：**节点是唯一事实源**（动作结果先落节点本地进度、再回报），
  hub 重启后靠 agent 重连与补报恢复视图；批次运行态不落盘，要重新提交。
- agent 未入网时读一次性 token 文件（cloud-init / 平台 metadata 投放），凭它调 `Enroll` 换正式证书；
  入网后一律 mTLS，信任锚取 `agent.yaml` 的 `trustAnchor.caCert`。两者都没有时**拒绝连接**。
- `status` 报的"在线"只证明**通道活着**，不代表节点健康——节点健不健康要看 `facts` 与集群 API 的结论。

## 一次搬运发生什么

六个动作，默认流水线四条：**`prep → cutover → join → verify`**（`facts` 是只读的现状采集，`reset` 不在
默认流水线里，只有显式点名才会跑）。

| 动作 | 做什么 | 窗口 |
| --- | --- | --- |
| `facts` | 只读采集节点本地事实（身份、运行时、CNI、GPU、版本） | 只读 |
| `prep` | 目标侧准备：引导 token（走 API 写 Secret）、按需下发运行时配置与镜像加速 | 写入拍（会重启 containerd，宽度默认比窗口窄一档） |
| `cutover` | **打开不可逆窗口**：停 kubelet → 删源集群记录 → 销毁旧身份 → 代理指向目标 | 窗口 |
| `join` | `kubeadm join` 进目标集群；**成功那一刻窗口关闭** | 窗口 |
| `verify` | 验收（节点本地八条）：kubelet 在跑 · `kubelet.conf` · 节点 CA 指纹 == 注册表 · kubelet 的 server · 客户端证书 CN == 主机名 · 10250 监听 · containerd 在跑 · 本机 API 入口 `/healthz` | 只读（不占窗口） |
| `reset` | 按节点本地事实清理全部身份（不可逆，需显式点名） | 窗口 |

**决策拍**：开窗口之前，hub 先对每台机器拍一次决策——采 `facts` → 跑门禁 → 用 CA 指纹在注册表里
**定位**它现在属于谁 → 据此裁剪动作序列（已是目标成员的只留 `verify`；窗口内中断的直接 `join`；
判不了归属的**整台跳过并留痕**）。所以"这台该不该搬、从哪一步接着走"由现场决定，不由命令行决定。

**护栏**（都在 hub 侧，客户端只能收窄、不能放宽）：

| 护栏 | 语义 | 旋钮 |
| --- | --- | --- |
| 并发 | 同时处于**不可逆窗口**的机器数上限（不是"同时处理的台数"：只读与验收不占窗口） | `nodeferry.yaml` 的窗口宽度；`move --concurrency` 只能收窄 |
| 冷却 | 源集群里该 `Node` 年龄 < 冷却期的机器本批跳过（刚搬来的别马上搬回去）；源集群里查无此登记算正常（冷却不适用），读失败才按跳过 | `nodeferry.yaml` 的 `limits.cooldown`（默认 2 小时，0 = 不设冷却）；只读批次不适用；`--force-cooling` 放宽 |
| 熔断 | 连续 2 台在 B 段失败即暂停放行新窗口（跳过不加计数、也不清零；成功清零） | 无旋钮：阈值固定 2 台（`internal/hub/breaker.go`） |
| 限速 | hub 访问每个集群 apiserver 的 QPS/Burst（client-go 默认值会把大批次限成龟速） | `nodeferry.yaml` 的 `limits.apiQPS`/`apiBurst` |
| 批次锁 | 同一台执行机上不允许两个搬运作业对撞 | 提交面：整批拒绝 → 退出码 3 |

## 前提（门禁）

工具**只搬运身份，不安装组件、不提供镜像**——节点侧的代理清单（含镜像）、运行时资产、CNI 插件必须
已经就位；因此节点上**不留任何副本**，摘除就是删除旧身份文件（没有快照、没有归档）。裸机（只有 OS +
IP）的先决准备见[真机验收手册](docs/acceptance/agent-runbook.md)与 [前提条件](docs/requirements.md) 的 A–D 节。

判据每次现算：**环境形态**只有一份实现（`internal/gate`），两处调用（hub 的决策拍、`cutover` 动手前的本地复核）；**身份归属**是另一个纯函数（`contract.Locate`），由 hub 的决策拍调用。

| 前提 | 判据（每次现算） | 不满足时 |
| --- | --- | --- |
| 身份归属 | 节点 CA 指纹 + `kubelet.conf` / kubelet 状态 | 归属不明 → **整台跳过**（不碰它） |
| 环境形态 | 系统与内核 · cgroup v2 · 运行时 · CNI 与本地代理 · kubelet 配置 · **版本区间**（kubelet 1.34–1.36、containerd ≥ 2.0.0） | 缺任何一项 → **硬失败，不给开关**（唯一例外：containerd 版本读不到只记 WARN） |
| 源集群 | 该机器在源集群的 `Node` 对象（冷却判据读它的年龄，清单里的 node 名靠它解析成 IP）· 注册表里的 CA 指纹（定位它属于谁） | 读不到 → 该台按跳过；`cutover` 后的清理由 machine-id 认自己，失败只记 Warn，不改这一台的结论 |
| 目标集群 | 节点 CA 指纹 == 注册表里的目标集群 CA（`verify` 比对）· `join` 前的同名 `Node` 残留（按 machine-id 认自己） | 同名对象是**在跑的别人** → 拒绝；是本机自己的旧登记 → 删掉后照常加入 |
| GPU 栈 | 只在 `facts` 里**采集**（`nvidia-smi` · 驱动 · MIG 等），不做判据、不阻断也不告警 | 风险需人工按 [前提条件](docs/requirements.md) §H 核对；目标侧 device plugin 的探测尚未接进报告 |

**取不到值 = 失败**：判据要求两侧非空且格式合法，杜绝"空值比较通过"的假绿灯。例外只有一处：
containerd 版本读不到只记 WARN（运行时由 `prep` 负责，判不了不等于会坏），kubelet 版本读不到仍是硬失败。
反过来，判据之外的**冗余交叉校验**取不到值只能算"这次跳过"（WARN），不能把已经成立的判据翻成失败——
假红灯会诱导操作者去撤销一次本来就成功的搬迁。

## 配置

配置按**机器**分，不按进程分——每台机器只有一份文件，默认都在 `~/.nodeferry/` 下（按 `$HOME` 改落点）；
`config check` 一次全查（`--role hub|agent` 只查一台）：

| 文件 | 谁读 | 关键字段 |
| --- | --- | --- |
| `nodeferry.yaml` | **执行机**：hub，以及本机的 `move` / `status` / `hub dispatch` | `listen.address/port`（必须是节点能连到的**具体 IP**，默认端口 27443；首次初始化由 `hub init --listen` 给出、此后重跑沿用，它同时是服务端证书的 SAN）· `pki`（`ca init` 生成）· `identity.enrolled`（预登记名单）· `clusters`（名字/控制面/CA 指纹）· `limits`（护栏）· `socket`（提交面：hub 监听、客户端连接，**同一个值只写一遍**）· `move.timeout`（等批次结束的上限，默认 0 = 不限） |
| `agent.yaml` | **节点**：agent | `hub`（`host:port`）· `trustAnchor.caCert`（信任锚，必需）· `tokenFile`（一次性入网凭据）· `stateDir`（本地进度）· `toolsDir`（节点工作目录，默认 **`~/.nodeferry/tools`**：窗口内那份明文 bootstrap token 落在 `join-spec.json`；日志不在这里，统一在 `~/.nodeferry/logs/`） |

为什么 `move` 没有自己的文件：它与 hub 同机（提交面是 unix socket，只有本机同 uid 的调用方能连），
读的就是执行机那一份。分成两份只会让 socket 被写两遍，改了一边就得到"hub 明明在跑、move 报连不上"
的假故障。两份带注释的示例见 [`examples/nodeferry.yaml`](examples/nodeferry.yaml) 与
[`examples/agent.yaml`](examples/agent.yaml)。

文件不存在**不算错**（那是"还没生成配置"的正常状态，用默认值继续，由校验决定这份默认配置能不能跑）。
配置**严格解析**：写错的键、别的机器的键都会被拒绝并点名——把执行机的键写进 `agent.yaml`（或反过来）
都当场报错，不会被静默忽略。优先级是**命令行参数 > `NODEFERRY_LOG_LEVEL` / `NODEFERRY_LOG_FORMAT`
> 配置文件 > 内置默认值**（环境变量只有这两个，其余一律走文件：少一个"我改的为什么没生效"的来源）。

**代理镜像不由工具提供**：渲染本机代理时用的镜像一律取自节点上现成的 `nginx-proxy.yml`（读不出来就是
门禁硬失败）——凭空挑一个镜像等于把"联网拉镜像"塞进 join 那一刻。节点本地没有该镜像时门禁会明确提示。

## 安全模型

- **节点面 mTLS（TLS 1.3）**：hub 在线签发入网与续期证书；agent 靠**信任锚**钉住 CA
  （`trustAnchor.caCert`，可另填 `fingerprint` 做冗余核对），并要求服务端证书 SAN 匹配拨号主机
  （`ServerName` 取 `agent.yaml` 的 `hub`）——没有"连上了就信"这条路径；
- **提交面不出机器**：unix socket（文件 0600、目录 0700），鉴权是内核对连接的断言——对端 uid 必须
  等于 hub 的 uid；**不做 TCP 转发**，运维与 hub 同机；
- **token 不进命令行、不进日志**：以 0600 落在 hub 侧，投放给节点后由 agent 读取，入网成功即失效；
- **CA 必须对得上**：决策拍据节点上报的 CA 指纹在注册表里定位它属于谁（不在注册表里 → 整台跳过），
  `verify` 再拿同一个指纹和目标集群的 CA 比一次；`join` 的 `--discovery-token-ca-cert-hash` 由登记
  kubeconfig 里的目标集群 CA 离线算出；
- **hub 不需要以 root 运行**：配置校验阶段就拒绝特权端口（< 1024）、NodePort 段、Linux 临时端口段与 K8s 组件固定端口，默认端口 27443 落在非特权区间。当前部署约定仍装到 `/root/.nodeferry/bin`、systemd 示例也以 root 跑——那是目录约定，不是权限要求。

## 退出码

| 码 | 含义 |
| --- | --- |
| 0 | 成功（"已经在目标集群、本次只做验收"也记 0） |
| 1 | 业务失败：配置/注册表非法或缺失、门禁未通过、批次的节点真的失败了、`status` 发现异常 |
| 2 | 用法错误：参数、标志、子命令写错 |
| 3 | 本次**未执行**：批次锁被别的作业占着、整批被就绪核对拒绝，或全部节点都被跳过（冷却/熔断）。被跳过的节点**没有被碰过**，重跑即可 |
| 4 | **连不上 hub 的提交面**：hub 没启动或 socket 不一致——什么都没提交，重跑即可 |

3 与 1 刻意分开："没执行"不该计入成功率分母，也不该触发上层的熔断计数。4 单列的理由是
"hub 不可达"与"节点失败"的处置完全不同：前者没进入任何破坏性步骤，后者可能已经动过节点。
分类不出来时一律 1——绝不能让一个没人认识的错误"退 0"。完整契约见
[CLI 与退出码契约](docs/refactor/contract-cli-errors.md)。

日志走 stderr，报告走 stdout；`--log-format json` 便于接日志系统，脚本判成败看退出码。

## 机器可读结果（`--report`）

退出码只回答"这次整体怎么样"；要看**每一台**的结论，用 `--report`：

```sh
nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt --report /root/.nodeferry/logs/last.json
nodeferry status --batch <批次 id> --report - | jq '.batches[0].nodes[] | {node, state, reason}'
```

报告是**纯输出物**：写文件或 stdout，不落任何工具状态，也**不改变退出码**（写失败只提示，不会把一次
成功的搬运翻成失败）。`--report -` 写 stdout 时，人读输出（进度、表格）改走 stderr——管道里只剩结果。
`status` 与 `move` 用**同一套 schema**（同一份 `wire.StatusResponse`），字段冻结在
[机器可读报告契约](docs/refactor/contract-report.md)（代码里新增字段而契约没写会被 `make ci` 拦下）。

关键字段：

| 字段 | 含义 |
| --- | --- |
| `schema` | 格式版本（当前 `nodeferry.report/v1`）；字段只增不改语义，改语义换版本 |
| `kind` | `status`（只读查询）或 `move`（一次搬运） |
| `batches[].state` | `running` / `succeeded` / `failed` / `skipped`；结果未知时是 `unknown` |
| `batches[].accepted` | 真正进入窗口的机器数（被跳过的**不计入**） |
| `batches[].skipped[]` | **受理阶段**就被跳过的机器与原因（冷却/熔断）——它们在逐台结果里没有记录 |
| `batches[].nodes[].state` | `pending` / `running` / `done` / `failed` / `skipped` / `unknown` |
| `nodes[].actions[]` | 这台机器逐个动作的状态、落盘时间与原因（失败原因就是给人照做的那句话） |
| `nodes[].online` / `lastHeartbeat` | 心跳只证通道活着，**不等于节点健康** |
| `nodes[].cluster` / `membership` | 这台**现在**属于哪套集群（人读词 / 机器可读值），与 `nodeferry nodes` 是同一份判定 |
| `nodes[].movable` / `movableReason` | `yes` / `no` / `unknown`（`unknown` = 判据读不到，别当 `no` 用）；只有 `nodes` 会判，`status` 省略 |
| `nodes[].identityAt` | 身份摘要的**采集时刻**——它是快照，不是实时状态 |

## 观察现状与排障入口

```sh
nodeferry status                                    # 在线视图 + 批次进度（连不上 hub 退 4）
nodeferry status --batch <id>                       # 只看一个批次
nodeferry nodes                                     # 每台现在属于哪套集群（含一行汇总）
nodeferry nodes cn01 --why                          # 单台点查：名字/IP/machine-id 都认，附逐条依据
nodeferry nodes --in cluster-a --movable --plain    # 可迁移清单（每行一台，可直接喂 move --nodes）
nodeferry hub dispatch --node X --action facts \
    --from cluster-a --to cluster-b --wait          # 单动作排障（走同一个提交面、同一批护栏）
```

`nodes` 的"可迁移"只看**静态条件**（在线且有动作流、在预登记名单内、不在冷却期、是当前集群的完整
成员、不在正在跑的批次里）：节点上有没有在跑的活**不在判据里**，要人工核对——所以它是候选清单，
不是"可以动手"的批准。判据读不到时显示"未知"，且**不算可迁移**。

`hub dispatch` **不是旁路**：它就是普通批次，单台单动作只是它的最小形态。所有批次（含排障批次）
都走 hub 的并发/熔断/冷却/限速，因此"排障"永远不会变成绕过护栏的第二次改动。

## 开发与文档

```bash
make ci      # 格式检查 + go vet + go test -race + 文档一致性 + 构建（CI 的门禁就是这一条；CI 另跑 go mod verify、交叉编译与冒烟测试）
make badges  # 改完 VERSION / go.mod 后重写 README 页头徽章（漏跑会被 docs-check 拦下）
make help    # 查看全部目标
```

版本号唯一事实源是 `VERSION`（`x.y.z`，`v` 前缀只属于 git tag），发版流程见 [CHANGELOG.md](CHANGELOG.md)。
当前设计与契约在 `docs/refactor/`：[总体计划与边界](docs/refactor/dev-plan-by-boundary.md) ·
[身份与协议](docs/refactor/contract-identity-protocol.md) · [提交面](docs/refactor/contract-submit.md) ·
[动作与门禁](docs/refactor/contract-actions.md) · [CLI 与退出码](docs/refactor/contract-cli-errors.md) ·
[机器可读报告](docs/refactor/contract-report.md) · [真机验收手册](docs/acceptance/agent-runbook.md) ·
[全流程真机验收](docs/acceptance/procedure.md)（清零基线 + P0–P10，长期复用；采集壳在
`tools/acceptance/run.sh`）。
兼容范围（含唯一支持的部署形态）见 [docs/compatibility.md](docs/compatibility.md)。

页头三个徽章（版本 / Go / 许可证）是**静态**的（值写在 URL 里）：本仓库是私有仓库，shields.io 的
`github/*` 动态徽章回源查不到数据，只会渲染成红色的 `repo not found`。这三个的取值由 `make badges`
从 `VERSION` / `go.mod` / `LICENSE` 重写，`make docs-check` 负责盯着不让它漂。页头还有一个 CI 徽章，
那是 GitHub Actions 的原生徽章（由 CI 工作流维护），私有仓库下对未登录的读者同样取不到。

## 许可证

[Apache-2.0](LICENSE)
