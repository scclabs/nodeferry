# nodeferry

<p align="center">
  <img src="docs/logo.webp" alt="nodeferry" width="256">
  <br><br>
  <a href="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml"><img src="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/scclabs/nodeferry/releases"><img src="https://img.shields.io/badge/版本-v0.6.1-ea7233" alt="最新版本"></a>
  <img src="https://img.shields.io/badge/Go-1.27.3-007ec6" alt="Go 版本">
  <img src="https://img.shields.io/badge/许可证-Apache--2.0-67ac09" alt="许可证">
</p>

在**相互独立**（各自独立 CA 与 Pod CIDR）的 Kubernetes 集群之间摆渡物理 GPU 计算节点：节点上的
"集群身份"只有几处（`kubelet.conf`、`ssl/ca.crt`、客户端证书、代理 upstream），换掉再 `kubeadm join`
即可——**不重装** kubelet / containerd / CNI，不重建镜像缓存，一台**约 40 秒**（0.4.0 真机实测 38.4–43.2 秒/台，非 GPU 环境）。清单与依据见
[docs/design.md](docs/design.md)。

业务命令只有 `move`（搬节点）与 `version`；`config init` 是一次性动作。

## 安装

**控制面（没有 Go 工具链）**：把仓库根的 [install.sh](install.sh) 与产物放在同一个目录，它只有三个动作：

```bash
sh install.sh install      # 安装到 /root/.nodeferry/bin/nodeferry
sh install.sh update       # 更新（旧二进制备份为 nodeferry.bak）
sh install.sh uninstall    # 卸载（连同备份一起删）
```

产物取同目录下的 `nodeferry-linux-amd64`（找不到就取 `nodeferry`），同名 `.sha256` 存在即校验、
不存在只警告。落盘走"临时文件 + 原子改名"，装完自动跑一次 `version` 自检；目标已存在时 `install`
不覆盖，而是提示改用 `update`。默认装到 `/root/.nodeferry/bin`——项目约定所有相关内容都收在
`/root/.nodeferry/` 下（配置、节点清单、锁、日志、脚本与二进制同处一处）；这个位置**不在 PATH 上**，
调用一律走绝对路径。只有临时验证想换目录时才用 `NODEFERRY_BIN_DIR`。**它不联网下载**——
Release 资产的下载域名在实验网里不可达，请把产物与脚本一起送过去。

**从源码（开发机，需要 Go）**：

```bash
make build          # 本机 → bin/nodeferry
make build-linux    # 交叉编译 linux/amd64、arm64
make install        # 安装到 /root/.nodeferry/bin
```

也可以在 [Releases](https://github.com/scclabs/nodeferry/releases) 取 `nodeferry-linux-amd64` 与同名 `.sha256`，校验后再用。
工具链版本以 `go.mod` 为准；受限环境（不能写全局 GOPATH）先 `source ./.goenv`（它会把
GOROOT 与 `go.mod` 要求对不上时直接 `unset`，见下）。

构建前会自检 `go` 与它使用的 `GOROOT` 是否同一套安装（`make verify-toolchain`）。两者混用时
（典型：官方 pkg 安装器写进 shell 配置的 `export GOROOT="/usr/local/go"` 是一套旧 Go，而 `go`
来自另一套），构建会喷出上百行 `compile: version ... does not match go tool version ...`，
单上看像是代码或依赖坏了；现在只给一句 `unset GOROOT` 的提示。

## 快速开始

```bash
nodeferry config init ~/.kube/a.conf ~/.kube/b.conf       # 一次性：登记两套集群
nodeferry move --node 192.0.2.54 --to cluster-b --plan    # 零副作用预检（源集群自动判定）
nodeferry move --node 192.0.2.54 --from cluster-a --to cluster-b   # 真实执行
nodeferry move status --node 192.0.2.54                   # 只读现状：属于谁 / 落脚是否完好
nodeferry move --node 192.0.2.54 --to cluster-a           # 撤销：反向再搬一次

nodeferry move --nodes nodes.txt --to cluster-b --plan    # 多台：先预检整批
nodeferry move --nodes nodes.txt --to cluster-b           # 再执行（可中断、可重跑）
```

`move` 是幂等的：中断在任何一步都能重跑续跑；**`--from` 是断言，身份已变时按提示去掉它再跑**（工具会打印确切命令）。

## 只有一条编排命令

判定读节点上的 CA 指纹与 `kubelet.conf`、与注册表比对，三种结果三条路径、同一个命令：

| 判定 | 路径 | 步骤 |
| --- | --- | --- |
| 已是目标集群的成员 | 只做验收 | `verify`（纯只读，重跑一次就是一次体检） |
| 属于某套已注册集群 | 有源 | `preflight → target-prep → cutover → join → verify` |
| 不属于任何集群 | 无源 | `preflight → target-prep → node-prep → join → verify` |

- `--from` 是**可选断言**：写了就必须与判定结果一致，防复制粘贴时敲错源集群；
- 节点上存在"不属于目标集群"的**完整**旧身份时默认**拒绝**（那正是会串集群的情形），确认复用加 `--reset`；
- 无源路径覆盖：新节点上线、重装后接入、被从源集群摘除、源集群不可达、上次 `move` 中途失败留下的孤儿。

多台用 **`--nodes <列表文件>`**（每行一个 IP 或 node 名，`#` 注释）：**并发执行**，同时最多 4 台
（`--concurrency` 可调，1–100；1 就是原来的"一次一台"）。**一台失败不中断其余**，结尾给出结果表与
逐台的重跑命令。结果表与 `--report` 的 `items[]` 恒按列表顺序（与完成顺序无关）。中断时还在跑的
机器算**失败**（它们被碰过、可能停在 limbo），尚未开始的才是"未执行"（表里分开标出）。

## 前提

工具**只搬运身份，不安装组件、不提供镜像**——节点侧的代理清单（含镜像）、运行时资产、CNI 插件必须
已经就位；因此节点上**不留任何副本**，摘除就是删除旧身份文件（没有快照、没有归档）。裸机（只有 OS +
IP）的先决准备见 [`docs/runbook.md` §3.6](docs/runbook.md)。

五级前提，判据每次现算：

| 前提 | 判据（每次现算） | 不满足时 | 放行开关 |
| --- | --- | --- | --- |
| 身份归属 | 节点 CA 指纹 + `kubelet.conf` / kubelet 状态 | 归属不明、或带另一套集群的完整身份 → **拒绝** | `--reset` |
| 环境形态 | 系统 · 运行时 · CNI 与本地代理 · kubelet | 缺任何一项 → **硬失败，不给开关** | — |
| 源集群 | CA == 注册表 · `/readyz` · node 对象 · 非 DaemonSet 负载 | 负载未确认 → **拒绝**（搬走会打断它们） | `--force` |
| 目标集群 | CA == 注册表 · `/readyz` · 版本与运行时 · 同名残留 | 偏离、或残留归属不明 → **拒绝** | `--allow-skew`、`--allow-runtime-drift` |
| GPU 栈 | `nvidia-smi` · 驱动 · MIG · 目标有没有 device plugin | 有风险 → **只警告**（拦不住对岸的配置问题） | — |

## 平移的 5 个步骤

![工作原理：身份平移的 5 个步骤](docs/how-it-works.svg)

**顺序即安全**：破坏性动作只有相邻的两步——有源是 `cutover`、无源是 `node-prep`，打开不可逆窗口，`join`
关上它；token 等"稍后必需的东西"全部在窗口打开前备好。有源路径的 `cutover` 内部顺序固定：**停 kubelet →
删源集群记录 → 销毁旧身份 → 代理指向目标**（理由见 [docs/design.md](docs/design.md)）。每步都是
**Do → Ver**，入口门禁集中在 `preflight`：任一步不过就停下，并打印可照抄的下一步命令。

**搬完的判据**：Ready · CiliumNode 有 IPAM 且地址块属于目标池 · cilium-agent 就绪 · 代理 upstream == 目标控制面。

## 配置

优先级 **命令行参数 > `NODEFERRY_*` 环境变量 > 配置文件 > 内置默认值**。配置**严格解析**：未知键
（拼错的键名、旧版本删掉的配置段）会直接报错并点名。配置**默认只有一个位置**：
`~/.nodeferry/config.yaml`；`--config <路径>` 可以显式指向别处（逃生门），但**没有搜索顺序**、
没有环境变量——省掉"我改的那份为什么没生效"。

远端工作目录（`toolsDir`）默认 **`~/.nodeferry/tools`**：节点脚本、join-env、staging、
日志与代理备份都落在那儿（与执行机上的 `~/.nodeferry/bin` 同属一套约定）。`~` 按**各主机自己的
`$HOME` 展开**（默认 root 即 `/root/.nodeferry/tools`）；要固定位置就写绝对路径，例如 `toolsDir: /srv/nodeferry`。

**不用手写**：`nodeferry config init ~/.kube/a.conf ~/.kube/b.conf`——输入只有 kubeconfig
（一个文件里有多个集群也行），其余全部推导：

| 推导项 | 来源 |
| --- | --- |
| 集群短名 | kubeconfig 里的 cluster 名（缺失、重复或过于通用时用文件路径推导） |
| `caFingerprint` | kubeconfig 的 CA 公钥 DER 的 sha256（离线算出，不碰集群） |
| `controlPlanes` | API 里带控制面角色的节点 InternalIP——**完整列表**，节点代理 upstream 的期望值 |
| `apiServer` | 控制面列表的第一个 |

生成的文件只有集群名、控制面 IP 与 CA 指纹，**不含任何密钥**，且走与运行期同一套校验（集群名重复、
共用 CA、控制面 IP 冲突当场拦住）。kubeconfig 的 `server` 常是 LB VIP 或域名，而工具要 SSH 进控制面节点，
因此它只用来访问 API。没有 kubeconfig 就先取一份：
`scp root@<控制面 IP>:/etc/kubernetes/admin.conf ./cluster-b.conf`。

手写也行，**必须写的只有 `clusters`**，其余全有默认值（完整清单见
[`examples/nodeferry.yaml`](examples/nodeferry.yaml)）：

```yaml
clusters:
  - name: cluster-b                                       # --from/--to 的取值，名字随你起
    controlPlanes: [192.0.2.21, 192.0.2.22, 192.0.2.23]   # 必须写全：节点 nginx-proxy 的 upstream 期望值
    caFingerprint: 1f0c…e9a7                              # 公钥 DER 的 sha256（64 位小写十六进制，此处仅占位）
```

指纹是"这台节点属于哪套集群"的唯一判据，算法就一行：
`openssl x509 -in ca.crt -pubkey -noout | openssl pkey -pubin -outform der | sha256sum`。
`ssh.user`/`ssh.port` 留空即不传 `-l`/`-p`，把"连谁"交给执行机的 `~/.ssh/config`。常用环境变量：
`NODEFERRY_SSH_USER`、`NODEFERRY_LOG_LEVEL`、`NODEFERRY_TOOLS_DIR`。

**代理镜像不由工具提供**：渲染本机代理时用的镜像一律取自节点上现成的 `nginx-proxy.yml`（读不出来就是
预检硬失败）——凭空挑一个镜像等于把"联网拉镜像"塞进 join 那一刻。节点本地没有该镜像时预检会明确提示。

## 安全模型

- **SSH 互信是使用前提**：工具不管理密钥、known_hosts 或校验策略，只调用系统 `ssh`（`BatchMode=yes`，
  绝不交互），执行机的 `~/.ssh/config`、agent、ProxyJump 直接生效；**节点 → 目标控制面的第二跳**也要能
  免密 SSH（`verify` 的冗余 CA 交叉校验走这一跳），预检探一次，不通只 WARN 并给出修法，不影响搬迁本身
  （报错对照表见 [`docs/runbook.md`](docs/runbook.md)）；
- **token 不进命令行、不进日志**：以 0600 写在控制面，临时下发到节点 0600，`join` 步骤后立即删除；
- **CA 必须对得上**：每次动作前用注册表里的 CA 指纹核对"我连的是不是目标集群"，并校验 `kubeadm` 给出的
  `--discovery-token-ca-cert-hash` 属于目标集群 CA；
- **取不到值 = 失败**：所有**判据**（决定节点属于哪个集群的那种比较）都要求两侧非空且格式合法，
  杜绝"空值比较通过"的假绿灯。反过来，判据之外的**冗余交叉校验**取不到值只能算"这次跳过"（WARN），
  不能把已经成立的判据翻成失败——假红灯会诱导操作者去撤销一次本来就成功的搬迁。

## 退出码

| 码 | 含义 |
| --- | --- |
| 0 | 成功 |
| 1 | 业务失败：配置/注册表非法或缺失、门禁未通过、`move` 任一步失败、`move status` 发现异常 |
| 2 | 用法错误：参数或标志写错 |
| 3 | 本次未执行（跳过）：批次锁被占、节点正被另一次搬运占用、或整批被中断。被跳过的节点**没有被碰过**，重跑即可 |

3 与 1 刻意分开："没执行"不该计入成功率分母，也不该触发上层的熔断计数。一次批量里只要
真有节点失败就退 1（失败优先于跳过）；具体明细看结果表或日志。

日志走 stderr，报告走 stdout；`--log-format json` 便于接日志系统，脚本判成败看退出码。

text 格式（缺省）是 `time=… level=… 属性… msg=<原文到最后>`：属性在前、**msg 在最后且不加引号**，
所以远端原文（kubeadm 那种成对引号的输出）原样保留，`msg=` 之后整段就是消息。远端输出按行首标记
定级别（`[WARN]`/`W` → WARN，`[FAIL]`/`[ERROR]`/`E` → ERROR）；超长清单（例如已终结的 Pod）在
INFO 里只列前 5 项 + 总数，完整清单加 `--log-level debug` 看。kubelet 的 journal 原文
（`journalctl` 取回的近期错误，值里带 klog 自己写的反斜杠转义）同样不进默认输出，默认只报行数，
加 `--log-level debug` 看原文——**那些 `\"` 是 kubelet/klog 原文自带的，不是本工具加的**。

## 机器可读结果（`--report`）

退出码只回答"这次整体怎么样"；要看**每一台**的判定与结论，用 `--report`：

```sh
nodeferry move --nodes nodes.txt --to maas --report /root/.nodeferry/logs/last.json
nodeferry move --nodes nodes.txt --to maas --plan --report - | jq '.items[] | {node, path, outcome}'
```

报告是**纯输出物**：写文件或 stdout，不落任何工具状态，也不改变退出码（写失败只提示，
不会把一次成功的搬运翻成失败）。`--report -` 写 stdout 时会抑制表格等人类可读输出，
保证整份 stdout 就是一份 JSON。`move status` 用同一套 schema，改用 `nodes` 字段。

关键字段：

| 字段 | 含义 |
| --- | --- |
| `schema` | 格式版本（当前 `nodeferry.report/v1`）；字段只增不改语义，改语义换版本 |
| `exitCode` | 与进程退出码同源（0/1/3），只拿到文件的消费方也能判定 |
| `items[].outcome` | `ok` / `failed` / `skipped` / `planned` 四者互斥 |
| `items[].skipReason` | 仅 `skipped` 有值：`busy`（节点被占）/ `batch_locked`（批次锁被占）/ `interrupted`（整批被中断） |
| `items[].migrationDone` | 失败发生在所有破坏性步骤之后（搬迁动作已走完、只剩验收）；据此决定重跑验收还是反向搬 |
| `summary` | 逐项计数；**跳过单独计数，不并进 `failed`** |

完整字段（含公共头、`items[]` 全部键、`status` 的 `nodes[]` 全部键）与版本策略冻结在
[`docs/ferry/contract.md`](docs/ferry/contract.md)——那里是输出契约的唯一事实源，
本节只列脚本最常用的几个。

`move status` 的 `nodes[]` 里，事实是**结构化**的（不必再解析 `notes` 文本）：

| 字段 | 含义 |
| --- | --- |
| `cluster` / `clusterKind` | 归属集群；`clusterKind` 说身份完不完整：`member` / `half-join` / `bootstrap` / `detached` / `unregistered` |
| `caFingerprint` | 节点实际信任的 CA（公钥 sha256） |
| `kubeletState` / `kubeletConf` / `bootstrapKubeletConf` | `kubelet` 状态；两个 conf 是否存在（`half-join` 就是"有 CA 没 kubelet.conf"） |
| `clientCertCN` / `certDaysLeft` | 客户端证书 CN 与剩余天数（负=已过期） |
| `hasLocalProxy` / `proxyUpstreams` / `kubeletServer` | **必须成对看**：`hasLocalProxy` 说这台机器**该不该**有本地代理，`proxyUpstreams` 说实际指向哪。控制面 `hasLocalProxy` 缺省（=false）且无 upstream 是**正常**；计算节点 `hasLocalProxy=true` 但 upstream 为空才是故障 |
| `kubeletVersion` / `containerdVersion` / `gpuDevices` | 版本与 GPU 设备数（`gpuDevices` 缺省=0，即无 GPU） |
| `health` / `notes` | 人读文本：`health` 是问题清单，`notes` 是事实说明。**措辞会变，不要拿它做断言** |

> **零值约定**：bool/int 事实字段带 `omitempty`，**缺省即 false/0**（例如 `hasLocalProxy` 缺省表示这台机器不需要代理）。
> 但 `error` 非空表示采集失败——那时其余事实一律缺省，**不得**把缺省读成"采到了、值就是 false"。

## 定时执行（crontab）

执行机上操作，以 root、装在 `/root/.nodeferry/` 为例。

**生产形态：按时间窗自动切换**（工作日 07:00–20:00 在 maas、其余时间——含节假日与调休——在 mlops）。
照 [`deploy/scheduled-ferry/README.md`](deploy/scheduled-ferry/README.md) 落 `tick-win.sh` 与 `calendar.tsv`，
crontab 只有两行：

```cron
0 7  * * * sh /root/.nodeferry/bin/tick-win.sh
0 20 * * * sh /root/.nodeferry/bin/tick-win.sh
```

cron **每天都要触发**：调休可能落在周末、假日可能落在工作日；非窗口时刻的触发会退化成只读验收，
不改动任何东西。验收判据是"危险失败 = 0"（台账第 11 列，列序见上面那份 README）；
日历文件每年要更新一次，缺了或过期脚本会拒搬并告警，不会猜。

### 测试形态：15 分钟往返压测（历史，别当生产用）

它每 7.5 分钟真搬一次（每个方向 15 分钟一次；一天约 190 次真搬、96 个完整往返），用来压稳定性与台账口径；**生产环境不要照抄**。下面几步保留给
**新环境 / 重装**参考。

**1. 备好目录与文件**

```sh
install -d -m 0755 /root/.nodeferry/bin /root/.nodeferry/logs
sh install.sh install        # 装二进制（见上文）
ls /root/.nodeferry/bin/nodeferry /root/.nodeferry/config.yaml /root/.nodeferry/nodes.txt
```

**2. 落脚本**（在检出仓库的机器上跑，`<执行机>` 换成实际主机）

```sh
scp deploy/scheduled-ferry/tick-a.sh deploy/scheduled-ferry/tick-b.sh \
    deploy/scheduled-ferry/summarize.sh root@<执行机>:/root/.nodeferry/bin/
ssh root@<执行机> 'chmod 0755 /root/.nodeferry/bin/*.sh &&
  sh -n /root/.nodeferry/bin/tick-a.sh && sh -n /root/.nodeferry/bin/tick-b.sh && echo 语法自检通过'
```

**3. 改两个脚本顶部的变量**

| 变量 | tick-a.sh | tick-b.sh |
|---|---|---|
| `FROM` / `TO` | 源集群 → 目标集群（名字同 `config.yaml`） | 反过来 |
| `DIR` | `A`（日志前缀） | `B` |
| `ROOT` | `/root/.nodeferry`（装到别处才改） | 同左 |

**4. 验证（两条都要过）**

先空环境预演（零副作用），`--from` / `--to` 用第 3 步填的那对集群名：

```sh
env -i HOME=/root PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  /root/.nodeferry/bin/nodeferry move --nodes /root/.nodeferry/nodes.txt --from maas --to mlops --plan
```

再手工各跑一次：

```sh
ssh root@<执行机> 'sh /root/.nodeferry/bin/tick-a.sh; echo "退出码=$?"; tail -1 /root/.nodeferry/logs/tally.tsv'
ssh root@<执行机> 'sh /root/.nodeferry/bin/tick-b.sh; echo "退出码=$?"; tail -1 /root/.nodeferry/logs/tally.tsv'
```

退出码 `0`、台账末行第 3 列为 `0`，即成功。

**5. 装 crontab**

```sh
crontab -e
```

```cron
*/15 * * * * sh /root/.nodeferry/bin/tick-a.sh
7-59/15 * * * * sh /root/.nodeferry/bin/tick-b.sh
```

产物在 `/root/.nodeferry/logs/`：`A-<日期>.log`、`A-<日期>.jsonl`、`tally.tsv`（每轮新增一行）。
统计：`/root/.nodeferry/bin/summarize.sh --list`。判据与排查见 [定时往返摆渡测试](docs/scheduled-ferry-test.md)。

## 开发与文档

```bash
make ci      # 格式检查 + go vet + go test -race + 文档/脚本一致性 + 构建（与 CI 完全一致）
make badges  # 改完 VERSION / go.mod 后重写 README 页头徽章（漏跑会被 docs-check 拦下）
make help    # 查看全部目标
```

版本号唯一事实源是 `VERSION`（`x.y.z`，`v` 前缀只属于 git tag），发版流程见 [CHANGELOG.md](CHANGELOG.md)。
其余文档：[设计](docs/design.md) · [使用前提](docs/requirements.md) · [兼容性](docs/compatibility.md) ·
[真机往返验证](docs/verification.md) · [定时往返摆渡测试](docs/scheduled-ferry-test.md) · [运行手册](docs/runbook.md) ·
[上层协调器与节点摆渡 PRD](docs/ferry/README.md)（需求/核对/执行/契约/架构提案五层）；
执行侧仍以 [design.md](docs/design.md) 为准。

页头三个徽章是**静态**的（值写在 URL 里）：本仓库是私有仓库，shields.io 的 `github/*` 动态徽章
回源查不到数据，只会渲染成红色的 `repo not found`。它们的取值由 `make badges` 从 `VERSION` /
`go.mod` / `LICENSE` 重写，`make docs-check` 负责盯着不让它漂。

## 许可证

[Apache-2.0](LICENSE)
