# nodeferry

在**相互独立**的 Kubernetes 集群之间摆渡同一批物理计算节点（GPU 节点）：只替换节点上的集群身份，
**不重装** kubelet / containerd / CNI，也不重建镜像缓存。

解决的问题：一批昂贵的 GPU 机器需要在多个独立集群（各自独立的 CA、各自的 Pod CIDR）之间重新归属。
重装一台机器要几十分钟并丢失本地镜像；而节点上的"集群身份"其实只有少数几处
（`kubelet.conf`、`ssl/ca.crt`、kubelet 客户端证书、nginx-proxy 的 upstream），
按正确顺序换掉它们并重新 `kubeadm join` 即可，实测 **30–40 秒**完成一台。

## 它做了什么

| 命令 | 作用 |
| --- | --- |
| `audit` | 只读巡检：注册表漂移、CA 轮换、证书到期、代理指错集群、节点双归属、控制面凭据残留、磁盘堆积 |
| `join` | 把节点接入一套集群（单集群接入：token → 代理 → kubeadm join → 验收） |
| `move` | 把节点从 A 集群平移到 B 集群（8 步状态机，可续跑、可回滚） |
| `registry list\|validate` | 查看 / 校验集群注册表（集群身份的唯一来源） |
| `ssh scan` | 记录主机密钥（严格校验模型下的首次信任），`--clusters` 可一次覆盖全集群 |

## 安装

```bash
make build          # 本机 → bin/nodeferry
make build-linux    # 交叉编译 linux/amd64 与 arm64（部署到控制面）
make install        # 安装到 /usr/local/bin
```

也可以直接取现成的二进制：在 [Releases](../../releases) 里下载 `nodeferry-linux-amd64` 与
`nodeferry-linux-amd64.sha256`，`sha256sum -c nodeferry-linux-amd64.sha256` 校验后再用。
Release 只由推送 `vX.Y.Z` 标签触发（见下），分支提交不会产生发布。

工具链版本以 `go.mod` 为准（当前 `go1.27.3`），无需改动系统 Go。
若在受限环境（无法写全局 GOPATH），先 `source ./.goenv` 把缓存放到项目内。

## 快速开始

```bash
cp examples/nodeferry.yaml nodeferry.yaml     # 按实际环境修改集群与路径
$EDITOR nodeferry.yaml

nodeferry registry validate                    # 配置与注册表校验
nodeferry ssh scan --clusters --yes            # 信任全部控制面与计算节点（首次）
nodeferry ssh check 192.168.3.21 192.168.3.54  # 验证严格主机密钥 + 认证
nodeferry ssh scan <host> --yes --replace      # 主机重装、密钥变更后更新（支持哈希化条目）
nodeferry audit                                # 只读巡检（存在 FAIL 时退出码 1）
nodeferry audit --format json --quiet          # 接告警：failed=true 等价于退出码 1

nodeferry join --node 192.168.3.54 --to maas --plan                # 单集群接入：零副作用预检
nodeferry move --node 192.168.3.54 --from mlops --to maas --plan   # 跨集群平移：零副作用预检 + 计划
nodeferry move --node 192.168.3.54 --from mlops --to maas          # 真实执行
nodeferry move status                          # 查看最近作业台账
nodeferry move resume                          # 失败后从第一个未成功步骤继续
nodeferry move rollback                        # 用快照把节点恢复回源集群
```

## 两条编排命令

| 命令 | 步骤 | 适用 |
| --- | --- | --- |
| `join` | `preflight → target-prep → node-reset(仅 --reset) → render-proxy → join → verify` | 节点接入一套集群（没有源集群） |
| `move` | `preflight → snapshot → target-prep → source-cleanup → detach → render-proxy → join → verify` | 节点在两套集群之间平移 |

两者共用同一套 token 准备、代理渲染、`kubeadm join` 与验收实现，因此门禁与台账语义一致。
`join` 默认拒绝"节点上已有其它集群身份"的机器（那正是会串集群的情形），确认要复用时加 `--reset`，
工具会把旧身份归档到节点的 backup 目录后再清理。

## 平移的 8 个步骤

```
preflight → snapshot → target-prep → source-cleanup → detach → render-proxy → join → verify
   只读       回滚锚点      配置+token       删源侧对象        脱离旧身份    改代理指向     kubeadm join   验收
                        └──────────── 非破坏性 ───────────┘└──────────── 破坏性（⚠）────────────┘
```

**顺序即安全**：快照与 token 等"稍后必需的东西"全部在破坏性动作之前准备好。
因此中途失败不会把节点留在"既回不去也进不来"的状态：`resume` 继续，或用快照 `rollback`。
每一步都是 **Pre（门禁）→ Do（动作）→ Ver（验收）**，任一步不过就停下并写台账。

关键门禁举例：

- `detach` 后必须 `kubelet` 已停止且旧 `kubelet.conf` 已归档，否则拒绝下发代理（否则会串集群）；
- `render-proxy` 后节点 upstream 必须恰好等于目标集群控制面清单；
- `join` 后节点 CA 指纹必须等于目标集群 CA；
- `verify` 里 `Node.spec.podCIDR` 必须与 `CiliumNode.spec.ipam.podCIDRs` 一致（不一致会让 Cilium 按旧块分 IP）。

## 配置

优先级：**命令行参数 > `NODEFERRY_*` 环境变量 > 配置文件 > 内置默认值**。
配置文件搜索顺序：`--config` > `$NODEFERRY_CONFIG` > `./nodeferry.yaml` > `/etc/nodeferry/config.yaml`。

完整示例见 [`examples/nodeferry.yaml`](examples/nodeferry.yaml)。集群注册表是所有集群身份的唯一来源，
禁止在代码或脚本里硬编码集群名与 IP：

```yaml
clusters:
  - name: maas
    apiServer: 192.168.3.21                      # 主控制面：取 CA、签发 token 都走它
    controlPlanes: [192.168.3.21, 192.168.3.22, 192.168.3.23]   # 节点 nginx-proxy 的 upstream
    caFingerprint: cfb35f3c…36675                # 公钥 DER 的 sha256（64 位小写十六进制）
```

常用环境变量：`NODEFERRY_CONFIG`、`NODEFERRY_SSH_USER`、`NODEFERRY_SSH_IDENTITY`、
`NODEFERRY_SSH_KNOWN_HOSTS`、`NODEFERRY_SSH_CONCURRENCY`、`NODEFERRY_LOG_LEVEL`、`NODEFERRY_TOOLS_DIR`。

## 安全模型

- **严格主机密钥校验默认开启**：未知主机直接拒绝连接，并提示 `nodeferry ssh scan`；
  只有显式 `--insecure-host-key` 才关闭，且会打印显著警告。
- **token 不进命令行、不进日志**：以 0600 写在控制面，临时下发到节点 0600，`join` 后立即删除；
  台账只记录 CA hash。
- **CA 必须对得上**：每次动作前用注册表里的 CA 指纹核对"我连的是不是目标集群"，
  并校验 `kubeadm` 给出的 `--discovery-token-ca-cert-hash` 属于目标集群 CA。
- **取不到值 = 失败**：所有比较都要求两侧非空且格式合法，杜绝"空值比较通过"的假绿灯。

## 开发

```bash
make ci        # 格式检查 + go vet + go test -race + 构建（与 CI 完全一致）
make help      # 查看全部目标
```

版本号：唯一事实源是仓库根的 `VERSION` 文件，格式固定 `x.y.z`（`v` 前缀只属于 git tag）。
`make build` 读它、校验格式后注入二进制，`nodeferry version` 打印的就是它；git 的 SHA 与构建
时间只走 `Commit`/`Date` 字段。它表示**当前代码对应的版本号**，不得落后于 CHANGELOG 里最新的
已发布版本（可相等：发版提交上就等于刚发布的号；单测会强制）。发版：开新周期先把 `VERSION`
提到要发的号 → 把 `[Unreleased]` 改成 `[x.y.z] - 日期` 并新开空的 `[Unreleased]`，提交 →
`make tag`（打 `v<x.y.z>` 标签，不自动推送）→ 推送标签 `git push origin v<x.y.z>`。
推送标签后 GitHub Actions 的 `release` 工作流会校验"标签 == `VERSION`"、跑 `make ci`、构建
`linux/amd64`（附 sha256）并自动创建 Release（说明取自 CHANGELOG 对应版本段）；带标签的提交
因此天然满足"从 tag 构建出的二进制报的版本号 == tag"。标签自 `v0.2.0` 起，0.1.0 未打标签。

目录结构：

```
cmd/nodeferry/          入口（信号 → 退出码）
internal/cli/           cobra 命令、参数覆盖、日志与退出码
internal/config/        分层配置 + 校验
internal/registry/      集群注册表（集群身份的唯一来源）
internal/sshx/          SSH 传输层（严格主机密钥、参数安全引用、超时、stdin 管道）
internal/cluster/       client-go 封装（typed + dynamic，不 shell kubectl）
internal/nodefacts/     节点本地事实采集（一次往返、Go 内解析证书）
internal/audit/         Collect（I/O）→ Check（纯函数）→ Render
internal/move/          8 步状态机 + 台账 + 锁 + 内嵌节点脚本（join 与 move 共用）
legacy/                 V0.1 之前的 bash 实现（冻结对照版，见 legacy/README.md）
```

## 路线图

- **V0.1（当前）**：Go 编排 + 类型化门禁 + 台账；节点侧 kubeadm 相关动作复用已验证脚本（内嵌 + 哈希校验下发）。
- **V0.2**：把节点侧脚本原生移植进 Go（`kubeadm join` 编排、配置渲染、运行时清理），彻底去掉 shell 依赖；
  增加 `token` 的纯 API 实现（不经 `kubeadm` CLI）、`--json` 事件流、审计规则插件化。
- **V0.3**：多节点批量平移（分批 + 并发上限）、维护窗口调度、Prometheus 指标导出。

## 退出码

| 码 | 含义 |
| --- | --- |
| 0 | 成功 |
| 1 | 业务失败：巡检有 FAIL、门禁未通过、作业失败 |
| 2 | 用法错误：参数/标志写错、配置文件非法 |

日志走 stderr，报告走 stdout：\`audit --format json --quiet\` 可以直接喂给告警系统。

## 真机验证

在 maas / mlops 两套真实集群上做过：只读巡检对拍、跨集群平移往返、二进制就地部署、
接入预检。数字与结论见 [`docs/verification.md`](docs/verification.md)。

## 许可证

[Apache-2.0](LICENSE)
