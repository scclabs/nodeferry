# nodeferry

在**相互独立**（各自独立 CA 与 Pod CIDR）的 Kubernetes 集群之间摆渡同一批物理 GPU 计算节点：
只替换节点上的集群身份，**不重装** kubelet / containerd / CNI，也不重建镜像缓存，实测一台 **30–40 秒**。

重装一台机器要几十分钟并丢失本地镜像；而节点上的"集群身份"只有几处（`kubelet.conf`、
`ssl/ca.crt`、kubelet 客户端证书、nginx-proxy 的 upstream），按正确顺序换掉再 `kubeadm join`
即可。身份清单、判据与设计依据见 [docs/design.md](docs/design.md)。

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

工具链版本以 `go.mod` 为准（当前 `go1.27.3`）。若在受限环境（无法写全局 GOPATH），
先 `source ./.goenv` 把缓存放到项目内。

## 快速开始

```bash
cp examples/nodeferry.yaml nodeferry.yaml     # 按实际环境修改集群与路径
$EDITOR nodeferry.yaml

nodeferry registry validate                    # 配置与注册表校验
nodeferry ssh scan --clusters --yes            # 信任全部控制面与计算节点（首次）
nodeferry ssh check 192.168.3.21 192.168.3.54  # 验证严格主机密钥 + 认证
nodeferry ssh scan <host> --yes --replace      # 主机重装、密钥变更后更新
nodeferry audit                                # 只读巡检（存在 FAIL 时退出码 1）

nodeferry move --node 192.168.3.54 --to maas --plan                  # 零副作用预检（源集群自动判定）
nodeferry move --node 192.168.3.54 --from mlops --to maas --plan     # 显式锁定源集群（可选断言）
nodeferry move --node 192.168.3.54 --from mlops --to maas            # 真实执行
nodeferry move status                          # 查看最近作业台账
nodeferry move resume                          # 失败后从第一个未成功步骤继续
nodeferry move rollback                        # 用快照把节点恢复回源集群
```

## 只有一条编排命令：`move`

用户只需说清“把哪台机器搬到哪个集群”，**不需要先判断它算平移还是接入**。
节点当前属于哪套集群由工具自己判定（读节点上的 CA 指纹与集群注册表比对），
两种结果对应两条路径、同一个命令：

| 判定结果 | 路径 | 步骤 |
| --- | --- | --- |
| 节点属于某套已注册集群 | **有源**（可回滚回原集群） | `preflight → snapshot → target-prep → source-cleanup → detach → render-proxy → join → verify` |
| 节点不属于任何集群（新机/孤儿） | **无源**（无快照、无 rollback） | `preflight → target-prep → node-reset(仅 --reset) → render-proxy → join → verify` |

- 两条路径共用同一套 token 准备、代理渲染、`kubeadm join` 与验收实现，门禁与台账语义一致；
- 节点上存在“不属于源集群”的旧身份时默认**拒绝**（那正是会串集群的情形），确认要复用加 `--reset`；
- `--from` 是**可选断言**：写了就要求与判定结果一致，不一致直接拒绝（防复制粘贴/续跑时敲错源集群）。

无源路径覆盖的场景：新节点上线或重装后接入（不跑 ansible、不用 kubespray 的 scale.yml）；
节点被别人从源集群摘了、或源集群已下线/不可达；`move` 中途失败且台账丢了（节点已 detach 成孤儿）。
代价要说清楚：无源作业**没有 `rollback`**（没有源集群可回去）——要让节点离开目标集群，
再 `move` 到别的集群，或在节点上 `kubeadm reset`。裸机（只有 OS + IP）的先决准备见
`docs/runbook.md` §3.6。
## 平移的 8 个步骤

![工作原理：身份平移的 8 个步骤](docs/how-it-works.svg)

`preflight → snapshot → target-prep → source-cleanup → detach → render-proxy → join → verify`

**顺序即安全**：快照与 token 等"稍后必需的东西"全部在破坏性动作之前准备好，因此中途失败不会
把节点留在"既回不去也进不来"的状态：`resume` 继续，或用快照 `rollback`。每一步都是
**Pre（门禁）→ Do（动作）→ Ver（验收）**，任一步不过就停下并写台账。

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
- **token 不进命令行、不进日志**：以 0600 写在控制面，临时下发到节点 0600，`join` 步骤后立即删除；
  台账只记录 CA hash。
- **CA 必须对得上**：每次动作前用注册表里的 CA 指纹核对"我连的是不是目标集群"，
  并校验 `kubeadm` 给出的 `--discovery-token-ca-cert-hash` 属于目标集群 CA。
- **取不到值 = 失败**：所有比较都要求两侧非空且格式合法，杜绝"空值比较通过"的假绿灯。

## 退出码

| 码 | 含义 |
| --- | --- |
| 0 | 成功 |
| 1 | 业务失败：巡检有 FAIL、门禁未通过、作业失败 |
| 2 | 用法错误：参数/标志写错、配置文件非法 |

日志走 stderr，报告走 stdout：`audit --format json --quiet` 可以直接喂给告警系统。

## 开发

```bash
make ci        # 格式检查 + go vet + go test -race + 构建（与 CI 完全一致）
make help      # 查看全部目标
```

版本号唯一事实源是仓库根的 `VERSION` 文件（格式固定 `x.y.z`，`v` 前缀只属于 git tag），
`make build` 校验格式后注入二进制。发版：开新周期先把 `VERSION` 提到要发的号 → 把 CHANGELOG 的
`[Unreleased]` 改成 `[x.y.z] - 日期` 并新开一个空的 `[Unreleased]`，提交 → `make tag` →
`git push origin v<x.y.z>`；推送标签后 `release` 工作流会校验"标签 == `VERSION`"、构建
linux/amd64（附 sha256）并自动创建 Release。规则与不变量见 [CHANGELOG.md](CHANGELOG.md)。

分层、目录结构与后续阶段计划见 [docs/design.md](docs/design.md)。使用前提与判据命令见
[docs/requirements.md](docs/requirements.md)；支持的集群形态与组件版本见 [docs/compatibility.md](docs/compatibility.md)。

## 真机验证

在 maas / mlops 两套真实集群上做过：只读巡检对拍、跨集群平移往返、二进制就地部署、接入预检。
数字与结论见 [`docs/verification.md`](docs/verification.md)。

## 许可证

[Apache-2.0](LICENSE)
