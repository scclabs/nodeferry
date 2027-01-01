# nodeferry

<p align="center">
  <img src="docs/assets/logo.webp" alt="nodeferry" width="256">
  <br><br>
  <a href="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml"><img src="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <img src="https://img.shields.io/badge/版本-v0.12.0-ea7233" alt="版本">
  <img src="https://img.shields.io/badge/Go-1.27.5-007ec6" alt="Go">
  <img src="https://img.shields.io/badge/许可证-Apache--2.0-67ac09" alt="许可证">
</p>

在相互独立的 Kubernetes 集群之间搬运 GPU 计算节点。搬运时只更换节点的**集群身份**，然后 `kubeadm join` 进目标集群：不重装 kubelet / containerd / CNI，不重建镜像缓存，单台约 40 秒。

## 目录

- [它做什么](#它做什么)
- [前提条件](#前提条件)
- [安装](#安装)
- [快速开始](#快速开始)
- [常用命令](#常用命令)
- [风险操作](#风险操作)
- [故障排查](#故障排查)
- [文档](#文档)
- [开发](#开发)

## 它做什么

- 每个集群有独立的 CA 与 Pod CIDR，节点在两者之间迁移。
- **执行机（hub）是唯一调度者**：并发、熔断、冷却、限速、批次锁都在它一侧。
- **节点上的 agent 只出站拨号**回 hub，节点不开任何入站端口，也不需要人登录。
- `move` 只提交任务并观察进度，不直连节点。

一次搬运的默认流水线：

```mermaid
flowchart LR
  P[prep<br/>目标侧准备] --> C[cutover<br/>停 kubelet · 删源记录 · 销毁旧身份]
  C --> J[join<br/>kubeadm join 目标集群]
  J --> V[verify<br/>本机八项验收]
  C -. 不可逆窗口 .- J
```

窗口在 `cutover` 开启、`join` 成功时关闭。窗口内中断的节点，重跑同一条命令会接着往下做。

## 前提条件

**执行机（运行 hub）**

- 一个节点能连到的**具体 IP**（用于 `--listen`，不能是 `0.0.0.0`、回环地址或域名）
- 能访问所有相关集群的 apiserver（kubeconfig）
- 运行 `move` 等命令的用户，与 hub 是同一个 uid（提交面只接受同 uid 的本机连接）

**节点**

- kubelet 1.34–1.36，containerd ≥ 2.0.0，cgroup v2
- 代理清单 `nginx-proxy.yml` 及其中的镜像已在节点本地就位（工具不提供镜像，也不联网拉取）
- CNI 插件与运行时资产已就位
- 执行机可以 SSH 到节点（`agent install` 经 SSH 投放；当前部署约定为 root）

以上条件由门禁每次现算，不满足即硬失败。详细判据见 [前提条件](docs/requirements.md)（裸机需要具备的条件见其 §A–§H）。

## 安装

工具**不联网下载二进制**，产物需要手工送到执行机。

```bash
# 开发机（需要 Go，工具链版本见 go.mod；受限环境先 source ./.goenv）
make build-linux        # 产出 bin/nodeferry-linux-amd64 与 arm64

# 送到执行机
scp bin/nodeferry-linux-amd64 root@<执行机>:/root/.nodeferry/bin/nodeferry
ssh root@<执行机> 'chmod +x /root/.nodeferry/bin/nodeferry && /root/.nodeferry/bin/nodeferry version'
```

- 安装位置统一为 `/root/.nodeferry/`，不在 PATH 上，调用一律使用绝对路径。
- 节点侧的 agent 二进制由 `agent install` 自动推送（带 sha256 校验），无需手工拷贝。
- 升级：执行机重跑 `nodeferry hub init`；节点执行 `nodeferry agent upgrade --in <集群>`。两者都是幂等的，旧版会备份为 `.bak`。

## 快速开始

示例中的集群为 `cluster-a` / `cluster-b`，节点为文档地址 `192.0.2.54`。

**1. 执行机：登记集群，启动 hub**

```bash
nodeferry hub init \
  --kubeconfig ~/.kube/cluster-a.conf \
  --kubeconfig ~/.kube/cluster-b.conf \
  --listen 10.0.0.12          # 节点能连到的具体 IP
nodeferry config check
```

- `--listen` 只在首次初始化时需要，之后沿用配置。写错会导致所有节点连不上；可用 `ip route get <任一控制面 IP>` 查看 `src` 来选。
- `hub init` 幂等：重跑只报告"已是最新"，不会重建 CA，也不会重启运行中的 hub。

**2. 发现候选节点，入网**

```bash
nodeferry nodes --discover --in cluster-a --plain > nodes.txt   # 还没有 agent 的机器
nodeferry agent install --from-file nodes.txt                    # 单台用 --node 192.0.2.54
nodeferry agent doctor --node 192.0.2.54                         # 只读体检
```

`agent install` 会推送二进制、投放凭据，并在节点本机完成接入自检。重跑安全，节点上不需要人工操作。

**3. 确认现状**

```bash
nodeferry status
nodeferry nodes --in cluster-a --movable --plain
```

> `--movable` 只检查静态条件：在线、已预登记、不在冷却期、是当前集群的完整成员、不在运行中的批次，不查询节点上的业务 Pod。执行 `move` 时，hub 决策拍会自动检查源节点上的业务负载（排除 DaemonSet、静态 Pod 与已结束的 Pod）并按台跳过仍有负载的节点；确认可中断后需显式传入 `--allow-workloads` 放行（详见 [runbook](docs/runbook.md#31-搬运前检查)）。

**4. 搬一台**

```bash
nodeferry move --from cluster-a --to cluster-b --node 192.0.2.54
nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt   # 多台
```

`move` 幂等：中断后重跑同一条命令，只处理尚未完成的机器。

## 常用命令

| 命令 | 用途 |
| --- | --- |
| `move --from A --to B --node X` 或 `--nodes F` | 搬运节点（会进入不可逆窗口） |
| `nodes [--in C] [--movable] [--discover] [--why]` | 查看每台属于哪个集群、能否迁移 |
| `status [--batch ID]` | 在线视图与批次进度 |
| `agent install / doctor / upgrade / uninstall` | 节点入网、体检、升级、卸载（经 SSH） |
| `service status / logs` | 节点 agent 状态（`--node`），或本机 hub 日志 |
| `hub init` / `hub dispatch` / `hub cert renew` | 执行机部署；`dispatch` 为排障入口，可指定一台或多台节点与动作（`--action` / `--actions`），同样经过全部护栏；`cert renew` 续期 hub 服务端证书（运行期热加载） |
| `notify test` | 向已配置的群机器人通道发送测试消息（企业微信 / 飞书） |
| `completion <shell>` | 输出 shell 补全脚本（见下文） |
| `config check` | 校验两侧配置 |
| `version` | 打印版本 |

`--report <file>` 输出机器可读的 JSON（schema `nodeferry.report/v1`）。低层命令（`ca init`、`config init`、`hub serve`）见 [runbook](docs/runbook.md)。

**shell 补全**（可选）：

```bash
source <(nodeferry completion bash)                                 # 当前 shell 临时生效
nodeferry completion bash > /etc/bash_completion.d/nodeferry        # 永久生效（需 bash-completion）
```

zsh、fish、PowerShell 同样支持，`nodeferry completion <shell> --help` 给出各自的安装方式。

## 风险操作

> [!WARNING]
> - **`move`** 会停 kubelet、删除源集群记录并销毁旧身份。`join` 成功之前，节点处于半迁移状态。
> - **`reset`** 清理节点上的全部身份，**不可撤销**，只能显式点名执行。
> - **`agent uninstall`** 卸载节点 agent 并撤销预登记。

操作前请确认：

1. 用 `nodeferry nodes --movable` 取得候选，并人工核对节点上的业务负载。
2. `nodeferry status` 中没有其他进行中的批次（批次锁会拒绝对撞，但不替你判断）。
3. 首次使用先在测试集群完整跑通一台。
4. 通过 hub 操作，不要直接在节点上手工改 `kubelet.conf` 等身份文件，那会绕过护栏。

hub 侧护栏包括：窗口并发上限、源集群冷却期（默认 2 小时）、连续 2 台 B 段失败即熔断、apiserver 限速、批次锁。细节见 [design](docs/design.md)。

## 故障排查

| 退出码 | 含义 | 处理 |
| --- | --- | --- |
| 0 | 成功（已在目标集群、只做验收也记 0） | — |
| 1 | 业务失败（配置非法、门禁未过、节点失败） | 看 `--report` 中 `nodes[].actions[].reason` |
| 2 | 用法错误 | 检查参数与子命令 |
| 3 | 本次未执行（批次锁、就绪核对拒绝、全部被冷却/熔断跳过） | 节点未被触碰，重跑即可 |
| 4 | 连不上 hub 提交面 | 检查 hub 是否运行（`nodeferry service status` / `service logs`），什么都没提交，重跑即可 |
| 5 | 连不上节点（SSH 不可达，仅生命周期命令） | 检查执行机到节点的 SSH 连通性与凭据，节点未被改动 |

几个容易误判的点：

- 节点显示 `online` 只说明通道在线，不代表节点健康。健康与否看 `agent doctor` 和集群 API。
- 节点 CA 指纹在注册表里找不到，该节点会被整台跳过，不会被强行处理。
- 完整契约见 [CLI 与退出码](docs/contracts/contract-cli-errors.md)。

## 文档

| 文档 | 内容 |
| --- | --- |
| [runbook](docs/runbook.md) | 部署、入网、systemd、提交与观察、定时调度（§4）、失败处理 |
| [design](docs/design.md) | 分层、决策拍、护栏、不变量 |
| [requirements](docs/requirements.md) | 前提条件与门禁判据 |
| [compatibility](docs/compatibility.md) | 兼容范围与部署形态 |
| [agent-runbook](docs/acceptance/agent-runbook.md) · [procedure](docs/acceptance/procedure.md) | 实测验收手册与全流程验收 |
| [contracts](docs/contracts/) | 身份协议、提交面、动作、CLI 退出码、报告、调度、通知 |
| [examples](examples/) | `nodeferry.yaml` 与 `agent.yaml` 示例 |
| [CHANGELOG](CHANGELOG.md) | 版本变更记录 |

## 开发

```bash
make ci        # 格式、vet、race 测试、文档检查、构建（与 CI 同一道门禁）
make badges    # 修改 VERSION 或 go.mod 后执行，否则 docs-check 会失败
make help      # 查看全部目标
```

版本号以 `VERSION` 为唯一来源；发版流程见 [CHANGELOG](CHANGELOG.md)。

## 许可证

[Apache-2.0](LICENSE)
