<div align="center">
  <img src="docs/assets/logo.webp" alt="nodeferry" width="220">
  <h1>nodeferry</h1>
  <p><strong>在相互独立的 Kubernetes 集群之间快速搬运 GPU 计算节点</strong></p>
  <p>
    <a href="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml"><img src="https://github.com/scclabs/nodeferry/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
    <img src="https://img.shields.io/badge/版本-v0.11.0-ea7233" alt="版本">
    <img src="https://img.shields.io/badge/Go-1.27.5-007ec6" alt="Go">
    <img src="https://img.shields.io/badge/许可证-Apache--2.0-67ac09" alt="许可证">
  </p>
  <p>
    <a href="#工作原理">工作原理</a> ·
    <a href="#前提条件">前提条件</a> ·
    <a href="#快速开始">快速开始</a> ·
    <a href="#常用命令">常用命令</a> ·
    <a href="#退出码与排障">退出码与排障</a> ·
    <a href="#文档导航">文档导航</a>
  </p>
</div>

---

搬运时只替换节点的**集群身份**并 `kubeadm join` 进目标集群，保留已有 kubelet、containerd、CNI 与本地镜像缓存，实测单台约 40 秒完成切换。

## 工作原理

- **中心调度（hub）**：唯一调度者，统一管理并发上限、熔断、冷却、限速与批次锁。
- **出站接入（agent）**：节点仅主动拨号回 hub，零入站端口，日常搬运免登录节点。
- **瘦客户端（move）**：仅经本机 unix socket 向 hub 提交并观察进度，零节点直连。

```mermaid
flowchart LR
  P[prep<br/>目标侧准备] --> C[cutover<br/>停 kubelet · 删源记录 · 清旧身份]
  C --> J[join<br/>kubeadm join 目标集群]
  J --> V[verify<br/>本机八项验收]
  C -. 不可逆窗口 .- J
```

> 不可逆窗口在 `cutover` 开启、`join` 成功时关闭；窗口内中断后重跑同一条 `move` 会幂等续做。

## 前提条件

每次搬运前由门禁实时校验，未通过即拒绝执行。

| 角色 | 要求 |
| --- | --- |
| **执行机（hub）** | 节点可达的具体 IP（`--listen`，须为单播 IP）；可访问各集群 apiserver（kubeconfig）；执行用户与 hub 同 uid |
| **计算节点** | `kubelet` 1.34–1.36、`containerd` ≥ 2.0.0、cgroup v2；本地已就位 `nginx-proxy.yml` 及其镜像与 CNI 资产；支持执行机 root SSH |

详细判据见 [前提条件](docs/requirements.md)、[兼容性](docs/compatibility.md) 与 [实测验收手册](docs/acceptance/agent-runbook.md)。

## 安装与升级

工具离线分发，在开发机交叉编译后拷贝至执行机：

```bash
make build-linux          # 开发机产出 bin/nodeferry-linux-amd64 与 arm64（受限环境先 source ./.goenv）
scp bin/nodeferry-linux-amd64 root@<执行机>:/root/.nodeferry/bin/nodeferry
ssh root@<执行机> 'chmod +x /root/.nodeferry/bin/nodeferry && /root/.nodeferry/bin/nodeferry version'
```

- **路径约定**：默认安装于 `/root/.nodeferry/bin/nodeferry`；下文以 `nodeferry` 简称，实际调用请写绝对路径或加入 `PATH`。
- **自动分发与升级**：`agent install` 经 SSH 自动推送节点端（附 sha256 校验）；升级时替换执行机二进制后重跑 `hub init` 与 `agent upgrade --in <集群>`（幂等，旧版备份为 `.bak`）。

## 快速开始

示例使用集群 `cluster-a` / `cluster-b` 与节点 `192.0.2.54`。

**1. 初始化执行机并启动 hub**

```bash
nodeferry hub init \
  --kubeconfig ~/.kube/cluster-a.conf \
  --kubeconfig ~/.kube/cluster-b.conf \
  --listen 10.0.0.12          # 首次必填；可用 ip route get <控制面IP> 查看 src
nodeferry config check
```

**2. 发现候选节点并入网**

```bash
nodeferry nodes --discover --in cluster-a --plain > nodes.txt
nodeferry agent install --from-file nodes.txt      # 单台用 --node 192.0.2.54
nodeferry agent doctor --node 192.0.2.54           # 只读体检
```

**3. 确认状态与可搬运候选**

```bash
nodeferry status
nodeferry nodes --in cluster-a --movable --plain
```

> `--movable` 仅检查静态条件；`move` 会自动跳过仍有业务 Pod 的节点，确认可中断后传入 `--allow-workloads` 放行（见 [搬运前检查](docs/runbook.md#31-搬运前检查)）。

**4. 执行搬运**

```bash
nodeferry move --from cluster-a --to cluster-b --node 192.0.2.54
nodeferry move --from cluster-a --to cluster-b --nodes nodes.txt   # 批量；--from 可省略，由 hub 按归属推断
```

## 常用命令

| 命令 | 说明 |
| --- | --- |
| `move --to B [--from A] (--node X \| --nodes F)` | 搬运节点（进入不可逆窗口） |
| `nodes [--in C] [--movable] [--discover] [--why]` | 查看集群归属、可迁移状态或发现未入网节点 |
| `status [--batch ID]` | 查看 hub 在线视图与批次实时进度 |
| `agent install / doctor / upgrade / uninstall` | 节点入网、只读体检、升级、卸载（经 SSH） |
| `service status / restart / logs [--node X \| --in C]` | 管理本机 hub 或指定节点的 agent 服务与日志 |
| `hub init` / `hub dispatch` / `hub cert renew` | 初始化 hub；按动作排障下发（含 `reset`）；证书热轮换 |
| `config check` / `version` / `completion <shell>` | 校验配置、打印版本、输出 shell 补全脚本 |

支持 `--report <file>` 输出机器可读 JSON（`nodeferry.report/v1`）。低层与应急命令（`ca init`、`config init`、`hub serve`、`agent recover`）见 [运维手册](docs/runbook.md) 与 [CLI 契约](docs/contracts/contract-cli-errors.md)。

<details>
<summary>可选：启用 Shell 自动补全（bash / zsh / fish / PowerShell）</summary>

```bash
source <(nodeferry completion bash)                              # 当前 shell 临时生效
nodeferry completion bash > /etc/bash_completion.d/nodeferry     # 永久生效（需 bash-completion）
```

其他 shell 运行 `nodeferry completion <shell> --help` 查看安装方式。

</details>

## 风险操作与护栏

> [!WARNING]
> - **`move`**：停 kubelet、删源集群节点记录并销毁旧身份，`join` 完成前节点处于半迁移状态。
> - **`hub dispatch --action reset`**：清理节点全部集群身份，**不可撤销**，仅支持显式点名执行。
> - **`agent uninstall`**：卸载节点 agent 并撤销预登记名单（热加载免重启生效）。

所有操作请统一经由 hub 下发，以保持护栏生效（窗口并发上限、默认 2 小时源集群冷却、不可逆窗口连续 2 台失败自动熔断、apiserver 限速与批次锁，详见 [设计文档](docs/design.md)）；首次使用建议先在测试集群单台跑通。

## 退出码与排障

| 退出码 | 含义 | 处理建议 |
| :---: | --- | --- |
| `0` | 成功（已在目标集群、仅做验收也记 0） | — |
| `1` | 业务失败（配置非法、门禁未过、节点失败） | 查看 `--report` 中 `nodes[].actions[].reason` |
| `2` | 用法错误 | 检查参数与子命令 |
| `3` | 本次未执行（批次锁争用、归属不满足、全部冷却/熔断跳过） | 节点未触碰，排查后重跑 |
| `4` | 无法连接 hub 提交面 | 用 `service status / logs` 检查本机 hub，重跑即可 |
| `5` | 无法连接节点（仅 SSH 生命周期命令） | 检查执行机到节点的 SSH 连通性与凭据，重跑即可 |

- `online` 仅表示通道在线，节点健康请以 `agent doctor` 与集群 API 为准；CA 指纹未命中注册表的节点会被整台跳过。完整定义见 [CLI 与退出码](docs/contracts/contract-cli-errors.md)。

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [运维手册](docs/runbook.md) | 部署、入网、systemd、提交与观察、定时调度（§4）、故障处置 |
| [设计文档](docs/design.md) | 架构分层、决策拍、状态不变量与护栏机制 |
| [前提条件](docs/requirements.md) · [兼容性](docs/compatibility.md) | 门禁判据、支持矩阵与部署形态约束 |
| [实测验收手册](docs/acceptance/agent-runbook.md) · [全流程验收](docs/acceptance/procedure.md) | 裸机准备、动作判据与真机全流程验收 |
| [接口契约](docs/contracts/) | 身份协议、提交面、动作、CLI 退出码、报告与定时调度契约 |
| [配置示例](examples/) · [更新日志](CHANGELOG.md) | `nodeferry.yaml` / `agent.yaml` 示例与版本变更记录 |

## 开发与许可证

```bash
make ci        # 格式、vet、race 测试、文档一致性检查与构建
make badges    # 修改 VERSION 或 go.mod 后同步页头静态徽章
make help      # 查看全部构建目标
```

版本号以仓库根 `VERSION` 为唯一来源，发版流程见 [CHANGELOG](CHANGELOG.md)。基于 [Apache-2.0](LICENSE) 许可证开源。
